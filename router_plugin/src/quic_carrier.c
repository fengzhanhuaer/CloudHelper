#define _GNU_SOURCE
#include "transport.h"
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <net/if.h>
#include <openssl/x509v3.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>
#include "picoquic.h"
#include "picosocks.h"
#include "h3zero_common.h"
#include "pico_webtransport.h"
#include "picotls/openssl.h"

#define APP_PROTOCOL "cloudhelper-vroute/1"
#define MAX_FLOWS 64
#define PIPE_INITIAL (32u*1024)
#define PIPE_MAX (2u*1024*1024)
#define PIPE_BUDGET (4u*1024*1024)
#define OPEN_MS 2300u

const char *const chvr_auth_names[CHVR_PICO_AUTH_FIELDS]={
    "authorization","x-codex-route-id","x-codex-mac","x-codex-source-node-id",
    "x-codex-relay-role","x-codex-user-auth-ticket","x-codex-auth-mode","x-codex-vrouter-carrier-slot"
};
static __thread json_object *connect_headers;

typedef struct {
    picoquic_cnx_t *connection;
    h3zero_stream_ctx_t *stream;
    int fd,attached,status,closed,active;
    uint64_t control,deadline;
    uint8_t *receive;
    uint64_t growth_at;
    size_t capacity,head,used,growth_bytes;
} carrier;

typedef struct {
    picoquic_quic_t *quic;
    struct sockaddr_storage local;
    carrier *flows[MAX_FLOWS];
    int udp,control;
    const char *accept_path;
    picohttp_server_parameters_t application;
    picohttp_server_path_item_t path;
} endpoint;

static int retryable(void) {return errno==EINTR||errno==EAGAIN||errno==EWOULDBLOCK;}
static pthread_mutex_t inbound_lock=PTHREAD_MUTEX_INITIALIZER;
static unsigned inbound_flows;
static pthread_mutex_t buffer_lock=PTHREAD_MUTEX_INITIALIZER;
static size_t buffer_bytes;

static int resize_buffer(carrier *flow,size_t size)
{
    pthread_mutex_lock(&buffer_lock);
    if(size>PIPE_BUDGET-buffer_bytes){
        pthread_mutex_unlock(&buffer_lock);
        return -1;
    }
    buffer_bytes+=size;
    pthread_mutex_unlock(&buffer_lock);

    uint8_t *data=malloc(size);
    if(!data){
        pthread_mutex_lock(&buffer_lock);
        buffer_bytes-=size;
        pthread_mutex_unlock(&buffer_lock);
        return -1;
    }
    if(flow->used) {
        size_t first=flow->capacity-flow->head;
        if(first>flow->used)first=flow->used;
        memcpy(data,flow->receive+flow->head,first);
        memcpy(data+first,flow->receive,flow->used-first);
    }
    free(flow->receive);
    pthread_mutex_lock(&buffer_lock);
    buffer_bytes-=flow->capacity;
    pthread_mutex_unlock(&buffer_lock);
    flow->receive=data;
    flow->capacity=size;
    flow->head=0;
    return 0;
}

static void free_buffer(carrier *flow)
{
    free(flow->receive);
    pthread_mutex_lock(&buffer_lock);
    buffer_bytes-=flow->capacity;
    pthread_mutex_unlock(&buffer_lock);
    flow->receive=NULL;
    flow->capacity=flow->used=0;
}

static carrier *allocate_inbound(void)
{
    pthread_mutex_lock(&inbound_lock);
    carrier *flow=inbound_flows<MAX_FLOWS?calloc(1,sizeof(*flow)):NULL;
    if(flow)inbound_flows++;
    pthread_mutex_unlock(&inbound_lock);
    return flow;
}

static void free_inbound(carrier *flow)
{
    if(flow->fd>=0)close(flow->fd);
    free_buffer(flow);
    free(flow);
    pthread_mutex_lock(&inbound_lock);
    inbound_flows--;
    pthread_mutex_unlock(&inbound_lock);
}

static int wait_fd(int fd,short events,uint64_t deadline)
{
    struct pollfd p={fd,events,0};
    uint64_t now;
    while((now=vr_millis())<deadline) {
        int n=poll(&p,1,(int)(deadline-now));
        if(n<0&&errno==EINTR)continue;
        return n>0&&(p.revents&events)?0:-1;
    }
    return -1;
}

static int unix_io(int fd,void *p,size_t length,int writing,uint64_t deadline)
{
    uint8_t *bytes=p;
    while(length) {
        if(wait_fd(fd,writing?POLLOUT:POLLIN,deadline))return -1;
        ssize_t n=writing?send(fd,bytes,length,MSG_NOSIGNAL):recv(fd,bytes,length,0);
        if(n<0&&retryable())continue;
        if(n<=0)return -1;
        bytes+=n;length-=(size_t)n;
    }
    return 0;
}

static json_object *read_request(int fd)
{
    struct json_tokener *parser=json_tokener_new();
    if(!parser)return NULL;
    uint64_t deadline=vr_millis()+1000;
    json_object *request=NULL;
    size_t total=0;
    while(!wait_fd(fd,POLLIN,deadline)) {
        char bytes[2048];
        ssize_t n=recv(fd,bytes,sizeof(bytes),0);
        if(n<0&&retryable())continue;
        if(n<=0||(total+=(size_t)n)>=16384)break;
        request=json_tokener_parse_ex(parser,bytes,(int)n);
        OPENSSL_cleanse(bytes,sizeof(bytes));
        if(json_tokener_get_error(parser)!=json_tokener_continue)break;
    }
    json_tokener_free(parser);
    return request;
}

uint8_t *chvr_pico_connect_headers(uint8_t *bytes,uint8_t *end)
{
    if(!connect_headers)return bytes;
    for(size_t i=0;bytes&&i<CHVR_PICO_AUTH_FIELDS;i++) {
        json_object *items=NULL;
        json_object_object_foreach(connect_headers,key,entry) {
            if(!strcasecmp(key,chvr_auth_names[i])){items=entry;break;}
        }
        if(!items||!json_object_is_type(items,json_type_array)||json_object_array_length(items)!=1)return NULL;
        const char *value=json_object_get_string(json_object_array_get_idx(items,0));
        if(!value||strpbrk(value,"\r\n"))return NULL;
        bytes=h3zero_qpack_literal_plus_name_encode(bytes,end,(const uint8_t *)chvr_auth_names[i],
            strlen(chvr_auth_names[i]),(const uint8_t *)value,strlen(value));
    }
    return bytes;
}

static int make_address(struct sockaddr_storage *addr,int family,const char *ip,int port)
{
    memset(addr,0,sizeof(*addr));
    if(family==AF_INET) {
        struct sockaddr_in *a=(struct sockaddr_in *)addr;a->sin_family=AF_INET;a->sin_port=htons((uint16_t)port);
        return inet_pton(family,ip,&a->sin_addr)==1?0:-1;
    }
    struct sockaddr_in6 *a=(struct sockaddr_in6 *)addr;a->sin6_family=AF_INET6;a->sin6_port=htons((uint16_t)port);
    return inet_pton(family,ip,&a->sin6_addr)==1?0:-1;
}

static int udp_open(endpoint *ep,int family,const char *ip,int port,const char *iface)
{
    if(make_address(&ep->local,family,ip,port))return -1;
    int fd=socket(family,SOCK_DGRAM|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
    if(fd<0)return -1;
    int one=1;
    if((family==AF_INET6&&setsockopt(fd,IPPROTO_IPV6,IPV6_V6ONLY,&one,sizeof(one)))||
       (*iface&&setsockopt(fd,SOL_SOCKET,SO_BINDTODEVICE,iface,strlen(iface)+1))||
       picoquic_socket_set_pkt_info(fd,family)||
       bind(fd,(struct sockaddr *)&ep->local,family==AF_INET?sizeof(struct sockaddr_in):sizeof(struct sockaddr_in6))) {
        close(fd);return -1;
    }
    socklen_t size=sizeof(ep->local);
    if(getsockname(fd,(struct sockaddr *)&ep->local,&size)){close(fd);return -1;}
    ep->udp=fd;return 0;
}

static void close_carrier(carrier *flow)
{
    if(flow->closed)return;
    flow->closed=1;
    if(flow->connection)picoquic_close(flow->connection,0);
}

static void enqueue(carrier *flow,const uint8_t *bytes,size_t length)
{
    if(length>flow->capacity-flow->used){close_carrier(flow);return;}
    size_t pos=(flow->head+flow->used)%flow->capacity;
    size_t first=flow->capacity-pos;
    if(first>length)first=length;
    memcpy(flow->receive+pos,bytes,first);
    memcpy(flow->receive,bytes+first,length-first);
    flow->used+=length;
}

static int stream_event(picoquic_cnx_t *cnx,uint8_t *bytes,size_t length,
    picohttp_call_back_event_t event,h3zero_stream_ctx_t *stream,void *opaque)
{
    carrier *flow=opaque;
    if(!flow||flow->closed)return 0;
    switch(event) {
    case picohttp_callback_connecting:
        flow->control=stream->stream_id;break;
    case picohttp_callback_connect_refused:
        if(stream->ps.stream_state.header.status==401||stream->ps.stream_state.header.status==403)flow->status=2;
        close_carrier(flow);break;
    case picohttp_callback_connect_accepted: {
        h3zero_callback_ctx_t *h3=picoquic_get_callback_context(cnx);
        const uint8_t *protocol=stream->ps.stream_state.header.wt_protocol;
        if(!protocol||strcmp((const char *)protocol,APP_PROTOCOL))return -1;
        h3zero_stream_ctx_t *data=picowt_create_local_stream(cnx,1,h3,stream->stream_id);
        if(!data)return -1;
        flow->stream=data;data->path_callback=stream_event;data->path_callback_ctx=flow;
        static const uint8_t marker=1;
        return picoquic_add_to_stream_with_ctx(cnx,data->stream_id,&marker,1,0,data);
    }
    case picohttp_callback_post_data:
    case picohttp_callback_post_fin:
        if(stream->stream_id==flow->control) {
            if(event==picohttp_callback_post_fin)close_carrier(flow);
            break;
        }
        if(flow->stream&&flow->stream!=stream)return -1;
        if(!flow->attached) {
            if(!length)break;
            int client=picoquic_is_client(cnx);
            if(bytes[0]!=(client?2:1))return -1;
            if(!flow->capacity&&resize_buffer(flow,PIPE_INITIAL))return -1;
            flow->stream=stream;flow->attached=1;
            if(!client) {
                static const uint8_t confirm=2;
                if(picoquic_add_to_stream_with_ctx(cnx,stream->stream_id,&confirm,1,0,stream))return -1;
            }
            static const uint8_t ready=1;
            if(send(flow->fd,&ready,1,MSG_NOSIGNAL)!=1)return -1;
            flow->status=1;
            picoquic_set_app_flow_control(cnx,stream->stream_id,1);
            bytes++;length--;
        }
        if(length)enqueue(flow,bytes,length);
        if(event==picohttp_callback_post_fin)close_carrier(flow);
        break;
    case picohttp_callback_provide_data: {
        uint8_t data[8192];
        if(length>sizeof(data))length=sizeof(data);
        ssize_t n=recv(flow->fd,data,length,0);
        if(n<=0) {
            if(n==0||!retryable())close_carrier(flow);
            flow->active=0;
            (void)picoquic_provide_stream_data_buffer(bytes,0,0,0);
            break;
        }
        uint8_t *out=picoquic_provide_stream_data_buffer(bytes,(size_t)n,0,1);
        if(!out)return -1;
        memcpy(out,data,(size_t)n);
        break;
    }
    case picohttp_callback_reset:
    case picohttp_callback_stop_sending:
        close_carrier(flow);break;
    case picohttp_callback_deregister:
        flow->connection=NULL;flow->closed=1;break;
    default:
        break;
    }
    return 0;
}

static void flush_carrier(carrier *flow)
{
    size_t length=flow->capacity-flow->head;
    if(length>flow->used)length=flow->used;
    ssize_t n=send(flow->fd,flow->receive+flow->head,length,MSG_NOSIGNAL);
    if(n<=0) {
        if(n==0||!retryable())close_carrier(flow);
        return;
    }
    flow->head=(flow->head+(size_t)n)%flow->capacity;
    flow->used-=(size_t)n;
    uint64_t now=vr_millis();
    if(now-flow->growth_at>=500) {
        flow->growth_at=now;
        flow->growth_bytes=0;
    }
    flow->growth_bytes+=(size_t)n;
    if(flow->used<flow->capacity/2&&flow->growth_bytes>=flow->capacity*3/4&&flow->capacity<PIPE_MAX) {
        (void)resize_buffer(flow,flow->capacity*2);
        flow->growth_bytes=0;
    }
    /* Grant only the space available after the local plugin consumes bytes. */
    if(flow->connection&&flow->stream&&flow->used<flow->capacity/2)
        picoquic_open_flow_control(flow->connection,flow->stream->stream_id,flow->capacity-flow->used);
}

static int packet_loop(endpoint *ep,int dialing)
{
    uint8_t packet[2048];
    for(;;) {
        struct pollfd fds[MAX_FLOWS+2]={{ep->udp,POLLIN,0},{ep->control,POLLIN,0}};
        for(size_t i=0;i<MAX_FLOWS;i++) {
            carrier *flow=ep->flows[i];
            fds[i+2]=(struct pollfd){flow&&!flow->closed?flow->fd:-1,
                flow&&flow->attached?(short)((flow->active?0:POLLIN)|(flow->used?POLLOUT:0)):0,0};
        }
        uint64_t current=picoquic_current_time();
        int64_t delay=picoquic_get_next_wake_delay(ep->quic,current,25000);
        int n=poll(fds,MAX_FLOWS+2,(int)((delay+999)/1000));
        if(n<0){if(errno==EINTR)continue;return -1;}
        if(fds[1].revents)return 0;
        if(fds[0].revents&(POLLERR|POLLHUP|POLLNVAL))return -1;
        if(fds[0].revents&POLLIN)for(int i=0;i<32;i++) {
            struct sockaddr_storage peer,local=ep->local;
            int iface=0;unsigned char ecn=0;
            int length=picoquic_recvmsg(ep->udp,&peer,&local,&iface,&ecn,packet,sizeof(packet));
            if(length<=0)break;
            int port=ep->local.ss_family==AF_INET?((struct sockaddr_in *)&ep->local)->sin_port:((struct sockaddr_in6 *)&ep->local)->sin6_port;
            if(local.ss_family==AF_INET)((struct sockaddr_in *)&local)->sin_port=(uint16_t)port;
            else if(local.ss_family==AF_INET6)((struct sockaddr_in6 *)&local)->sin6_port=(uint16_t)port;
            picoquic_incoming_packet(ep->quic,packet,(size_t)length,(struct sockaddr *)&peer,(struct sockaddr *)&local,iface,ecn,picoquic_current_time());
        }
        for(size_t i=0;i<MAX_FLOWS;i++) {
            carrier *flow=ep->flows[i];
            if(!flow)continue;
            if(!flow->attached&&vr_millis()>=flow->deadline)close_carrier(flow);
            if(fds[i+2].revents&(POLLERR|POLLHUP|POLLNVAL))close_carrier(flow);
            if(!flow->closed&&fds[i+2].revents&POLLOUT&&flow->used)flush_carrier(flow);
            if(!flow->closed&&fds[i+2].revents&POLLIN&&flow->stream)
                flow->active=!picoquic_mark_active_stream(flow->connection,flow->stream->stream_id,1,flow->stream);
            if(flow->closed&&!dialing&&flow->fd>=0){close(flow->fd);flow->fd=-1;}
            if(!flow->connection&&!dialing){free_inbound(flow);ep->flows[i]=NULL;}
        }
        for(int i=0;i<32;i++) {
            struct sockaddr_storage to,from;
            size_t length=0;int iface=0;
            if(picoquic_prepare_next_packet(ep->quic,picoquic_current_time(),packet,sizeof(packet),&length,&to,&from,&iface,NULL,NULL)||!length)break;
            int error;
            (void)picoquic_sendmsg(ep->udp,(struct sockaddr *)&to,(struct sockaddr *)&from,iface,(const char *)packet,(int)length,0,&error);
        }
        if(dialing&&ep->flows[0]->closed)return 0;
    }
}

static int authorize_inbound(endpoint *ep,picoquic_cnx_t *cnx,h3zero_stream_ctx_t *stream)
{
    char remote[INET6_ADDRSTRLEN];
    struct sockaddr *peer=NULL;
    picoquic_get_peer_addr(cnx,&peer);
    if(!peer)return -1;
    void *ip=peer->sa_family==AF_INET?(void *)&((struct sockaddr_in *)peer)->sin_addr:
        peer->sa_family==AF_INET6?(void *)&((struct sockaddr_in6 *)peer)->sin6_addr:NULL;
    if(!ip||!inet_ntop(peer->sa_family,ip,remote,sizeof(remote)))return -1;
    const h3zero_header_parts_t *parts=&stream->ps.stream_state.header;
    char *headers=malloc(16384);
    if(!headers)return -1;
    int ret=-1;
    size_t length=sizeof("CONNECT " VR_RELAY_PATH " HTTP/3\r\n")-1;
    memcpy(headers,"CONNECT " VR_RELAY_PATH " HTTP/3\r\n",length);
    for(size_t i=0;i<CHVR_PICO_AUTH_FIELDS;i++) {
        if(!parts->chvr_auth[i]||!parts->chvr_auth_length[i]){ret=-2;goto done;}
        int n=snprintf(headers+length,16384-length,"%s: %s\r\n",chvr_auth_names[i],(const char *)parts->chvr_auth[i]);
        if(n<0||(size_t)n>=16384-length-2)goto done;
        length+=(size_t)n;
    }
    memcpy(headers+length,"\r\n",3);
    json_object *offer=json_object_new_object();
    json_object_object_add(offer,"remote",json_object_new_string(remote));
    json_object_object_add(offer,"headers",json_object_new_string(headers));
    const char *wire=json_object_to_json_string_ext(offer,JSON_C_TO_STRING_PLAIN);
    length=strlen(wire);
    if(length<16384) {
        struct sockaddr_un addr={0};addr.sun_family=AF_UNIX;
        if(!vr_copy(addr.sun_path,sizeof(addr.sun_path),ep->accept_path)) {
            int fd=socket(AF_UNIX,SOCK_STREAM|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
            if(fd>=0) {
                uint8_t size[]={(uint8_t)(length>>8),(uint8_t)length},status=0;
                uint64_t deadline=vr_millis()+350;
                if(!connect(fd,(struct sockaddr *)&addr,sizeof(addr))&&
                   !unix_io(fd,size,sizeof(size),1,deadline)&&!unix_io(fd,(void *)wire,length,1,deadline)&&
                   !unix_io(fd,&status,1,0,deadline)) {
                    if(status==1)ret=fd;
                    if(status==2)ret=-2;
                }
                if(ret<0)close(fd);
            }
        }
    }
    json_object_put(offer);
done:
    OPENSSL_cleanse(headers,16384);free(headers);return ret;
}

static int incoming_request(picoquic_cnx_t *cnx,uint8_t *bytes,size_t length,
    picohttp_call_back_event_t event,h3zero_stream_ctx_t *stream,void *opaque)
{
    (void)bytes;(void)length;
    if(event!=picohttp_callback_connect)return -1;
    endpoint *ep=opaque;
    if(picowt_select_wt_protocol(stream,APP_PROTOCOL))return -1;
    size_t slot=0;
    while(slot<MAX_FLOWS&&ep->flows[slot])slot++;
    if(slot==MAX_FLOWS)return -1;
    carrier *flow=allocate_inbound();
    if(!flow)return -1;
    flow->fd=authorize_inbound(ep,cnx,stream);
    if(flow->fd<0){stream->chvr_reject_status=flow->fd==-2;free_inbound(flow);return -1;}
    flow->connection=cnx;flow->control=stream->stream_id;flow->deadline=vr_millis()+OPEN_MS;
    h3zero_callback_ctx_t *h3=picoquic_get_callback_context(cnx);
    if(h3zero_declare_stream_prefix(h3,flow->control,stream_event,flow)){free_inbound(flow);return -1;}
    stream->path_callback=stream_event;stream->path_callback_ctx=flow;
    ep->flows[slot]=flow;
    return 0;
}

static const char *public_request_method(h3zero_method_enum method)
{
    switch(method) {
    case h3zero_method_get: return "GET";
    case h3zero_method_head: return "HEAD";
    case h3zero_method_post: return "POST";
    case h3zero_method_put: return "PUT";
    case h3zero_method_delete: return "DELETE";
    case h3zero_method_options: return "OPTIONS";
    default: return "request";
    }
}

static uint8_t *public_header(uint8_t *bytes,uint8_t *end,const char *name,const char *value)
{
    if(!bytes)return NULL;
    return h3zero_qpack_literal_plus_name_encode(bytes,end,
        (const uint8_t *)name,strlen(name),(const uint8_t *)value,strlen(value));
}

static size_t write_public_frame(uint8_t *bytes,uint8_t type,const void *data,size_t length)
{
    /* Both frame payloads fit in a two-byte QUIC variable-length integer. */
    bytes[0]=type;
    bytes[1]=(uint8_t)(0x40|(length>>8));
    bytes[2]=(uint8_t)length;
    memcpy(bytes+3,data,length);
    return 3+length;
}

static int send_public_response(picoquic_cnx_t *cnx,h3zero_stream_ctx_t *stream,
    const vr_public_http_response *response,int head)
{
    uint8_t headers[256]={0,0}; /* QPACK field section with no dynamic references. */
    uint8_t *headers_end=headers+sizeof(headers);
    char status[16],content_length[24];
    size_t body_length=strlen(response->body);
    snprintf(status,sizeof(status),"%03d",response->status);
    snprintf(content_length,sizeof(content_length),"%zu",body_length);
    uint8_t *header_end=public_header(headers+2,headers_end,":status",status);
    header_end=public_header(header_end,headers_end,"content-type",response->content_type);
    header_end=public_header(header_end,headers_end,"content-length",content_length);
    if(response->status==401)
        header_end=public_header(header_end,headers_end,"www-authenticate","Bearer");
    if(!header_end)return -1;

    uint8_t frames[1024];
    size_t header_length=(size_t)(header_end-headers);
    if(!head&&body_length>sizeof(frames)-header_length-6)return -1;
    size_t offset=write_public_frame(frames,h3zero_frame_header,headers,header_length);
    if(!head&&body_length)
        offset+=write_public_frame(frames+offset,h3zero_frame_data,response->body,body_length);
    return picoquic_add_to_stream_with_ctx(cnx,stream->stream_id,frames,offset,1,stream);
}

/* Called only for non-CONNECT HTTP/3 request streams. */
int chvr_pico_public_request(picoquic_cnx_t *cnx,h3zero_stream_ctx_t *stream)
{
    const h3zero_header_parts_t *request=&stream->ps.stream_state.header;
    vr_public_http_response response;
    if(!vr_public_http_build(public_request_method(request->method),(const char *)request->path,request->path_length,&response)) {
        int rc=send_public_response(cnx,stream,&response,request->method==h3zero_method_head);
        json_object_put(response.payload);
        if(!rc)return 0;
    }
    return picoquic_reset_stream(cnx,stream->stream_id,H3ZERO_INTERNAL_ERROR);
}

typedef struct {
    ptls_openssl_override_verify_certificate_t callback;
    const char *host,*pin;
} verification;

static int verify_peer(ptls_openssl_override_verify_certificate_t *self,ptls_t *tls,int result,
    int openssl_error,X509 *leaf,STACK_OF(X509) *chain)
{
    (void)tls;(void)openssl_error;(void)chain;
    verification *v=(verification *)self;
    if(!leaf)return PTLS_ALERT_BAD_CERTIFICATE;
    if(*v->pin)return vr_tls_pinned(leaf,v->pin)?PTLS_ALERT_BAD_CERTIFICATE:0;
    if(result)return result;
    uint8_t ip[16];
    if(inet_pton(AF_INET,v->host,ip)==1||inet_pton(AF_INET6,v->host,ip)==1)
        return X509_check_ip_asc(leaf,v->host,0)==1?0:PTLS_ALERT_BAD_CERTIFICATE;
    return X509_check_host(leaf,v->host,0,0,NULL)==1?0:PTLS_ALERT_BAD_CERTIFICATE;
}

static void free_verifier(ptls_verify_certificate_t *v)
{
    ptls_openssl_verify_certificate_t *ssl=(ptls_openssl_verify_certificate_t *)v;
    ptls_openssl_dispose_verify_certificate(ssl);free(ssl);
}

static int configure_quic(endpoint *ep,const char *cert,const char *key)
{
    ep->quic=picoquic_create(cert?MAX_FLOWS:1,cert,key,NULL,"h3",
        cert?h3zero_callback:NULL,cert?&ep->application:NULL,NULL,NULL,NULL,picoquic_current_time(),NULL,NULL,NULL,0);
    if(!ep->quic)return -1;
    picowt_set_default_transport_parameters(ep->quic);
    picoquic_set_default_idle_timeout(ep->quic,90000);
    if(cert)picoquic_set_max_half_open_retry_threshold(ep->quic,4);
    picoquic_set_max_data_control(ep->quic,2*PIPE_MAX);
    picoquic_set_default_tp_value(ep->quic,picoquic_tp_initial_max_stream_data_bidi_local,PIPE_INITIAL);
    picoquic_set_default_tp_value(ep->quic,picoquic_tp_initial_max_stream_data_bidi_remote,PIPE_INITIAL);
    picoquic_set_default_tp_value(ep->quic,picoquic_tp_initial_max_stream_data_uni,4096);
    picoquic_set_default_tp_value(ep->quic,picoquic_tp_initial_max_streams_bidi,2);
    picoquic_set_default_tp_value(ep->quic,picoquic_tp_initial_max_streams_uni,3);
    picoquic_set_default_tp_value(ep->quic,picoquic_tp_initial_max_data,2*PIPE_INITIAL);
    return 0;
}

static void endpoint_close(endpoint *ep)
{
    if(ep->quic)picoquic_free(ep->quic);
    if(ep->udp>=0)close(ep->udp);
    if(ep->accept_path)for(size_t i=0;i<MAX_FLOWS;i++)if(ep->flows[i]) {
        free_inbound(ep->flows[i]);
    }
}

static int dial_one(int fd,json_object *request,const char *ip,uint64_t deadline)
{
    const char *host=vr_string(request,"host"),*pin=vr_string(request,"pin"),*iface=vr_string(request,"wan");
    int port=json_object_get_int(vr_member(request,"port"));
    int family=strchr(ip,':')?AF_INET6:AF_INET;
    char authority[284];struct sockaddr_storage peer;
    if((family==AF_INET6&&!*iface)||make_address(&peer,family,ip,port)||vr_hostport(host,port,authority,sizeof(authority)))return 0;
    endpoint ep={.udp=-1,.control=-1};
    carrier flow={.fd=fd,.deadline=deadline};
    ep.flows[0]=&flow;
    if(udp_open(&ep,family,family==AF_INET?"0.0.0.0":"::",0,iface)||configure_quic(&ep,NULL,NULL))goto done;
    verification verify={{verify_peer},host,pin};
    ptls_openssl_verify_certificate_t *ssl=calloc(1,sizeof(*ssl));
    if(!ssl)goto done;
    if(ptls_openssl_init_verify_certificate(ssl,NULL)){free(ssl);goto done;}
    static const char ca_file[]="/etc/ssl/certs/ca-certificates.crt";
    if(!*pin&&access(ca_file,R_OK)==0&&X509_STORE_load_locations(ssl->cert_store,ca_file,NULL)!=1) {
        free_verifier(&ssl->super);
        goto done;
    }
    ssl->override_callback=&verify.callback;
    picoquic_set_verify_certificate_callback(ep.quic,&ssl->super,free_verifier);

    picoquic_cnx_t *cnx=NULL;
    h3zero_callback_ctx_t *h3=NULL;
    h3zero_stream_ctx_t *control=NULL;
    const char *sni=!strncasecmp(host,"api_copilot_",12)?host:NULL;
    if(picowt_prepare_client_cnx(ep.quic,(struct sockaddr *)&peer,&cnx,&h3,&control,picoquic_current_time(),sni))goto done;
    flow.connection=cnx;
    connect_headers=vr_member(request,"headers");
    if(!picowt_connect(cnx,h3,control,authority,VR_RELAY_PATH,stream_event,&flow,"\"" APP_PROTOCOL "\"")&&
       !picoquic_start_client_cnx(cnx))packet_loop(&ep,1);
    connect_headers=NULL;
done:
    endpoint_close(&ep);free_buffer(&flow);return flow.status;
}

static void outbound(int fd,json_object *request)
{
    json_object *ips=vr_member(request,"ips");
    int port=json_object_get_int(vr_member(request,"port"));
    size_t count=ips&&json_object_is_type(ips,json_type_array)?json_object_array_length(ips):0;
    if(count<1||count>4||port<1||port>65535||!*vr_string(request,"host"))return;
    uint64_t deadline=vr_millis()+OPEN_MS;
    int status=0;
    for(size_t i=0;i<count&&vr_millis()<deadline;i++) {
        const char *ip=json_object_get_string(json_object_array_get_idx(ips,(int)i));
        if(!ip)continue;
        uint64_t attempt=vr_millis()+400;
        status=dial_one(fd,request,ip,i+1<count&&attempt<deadline?attempt:deadline);
        if(status)break;
    }
    if(status!=1) {
        uint8_t reply=(uint8_t)status;
        (void)send(fd,&reply,1,MSG_NOSIGNAL);
    }
}

static void *serve_endpoint(void *arg)
{
    endpoint *ep=arg;
    packet_loop(ep,0);
    shutdown(ep->control,SHUT_RDWR);
    return NULL;
}

static int prepare_listener(endpoint *ep,int fd,const char *accept_path,
    int family,const char *address,int port,const char *iface,const char *cert,const char *key)
{
    ep->udp=-1;ep->control=fd;ep->accept_path=accept_path;
    ep->path=(picohttp_server_path_item_t){
        .path=VR_RELAY_PATH,.path_length=sizeof(VR_RELAY_PATH)-1,.path_callback=incoming_request,
        .path_app_ctx=ep,.connect_protocol=H3ZERO_WEBTRANSPORT_H3_PROTOCOL,
        .connect_protocol_length=sizeof(H3ZERO_WEBTRANSPORT_H3_PROTOCOL)-1
    };
    ep->application.path_table=&ep->path;ep->application.path_table_nb=1;
    if(!*iface||udp_open(ep,family,address,port,iface)||configure_quic(ep,cert,key)) {
        endpoint_close(ep);ep->udp=-1;ep->quic=NULL;return -1;
    }
    return 0;
}

static int write_pem(const char *path,const char *pem)
{
    if(!*pem)return -1;
    int fd=open(path,O_WRONLY|O_CREAT|O_EXCL|O_CLOEXEC,0600);
    if(fd<0)return -1;
    FILE *file=fdopen(fd,"w");
    if(!file){close(fd);return -1;}
    int result=fputs(pem,file)<0;
    if(fclose(file))result=1;
    return result?-1:0;
}

static void inbound(int fd,json_object *request)
{
    const char *accept_path=vr_string(request,"accept_socket"),*lan_if=vr_string(request,"lan_if"),
        *wan_if=vr_string(request,"wan_if"),*lan=vr_string(request,"lan"),*wan=vr_string(request,"wan_address");
    int port=json_object_get_int(vr_member(request,"port"));
    if(!*accept_path||!*lan_if||port<1||port>65535)return;
    json_object *credential=vr_cache_load(vr_string(request,"certificate"));
    if(!credential)return;
    char dir[]="/tmp/chvr-quic-cert.XXXXXX",cert[80],key[80];
    if(!mkdtemp(dir)){json_object_put(credential);return;}
    snprintf(cert,sizeof(cert),"%s/cert",dir);snprintf(key,sizeof(key),"%s/key",dir);
    endpoint endpoints[3];memset(endpoints,0,sizeof(endpoints));
    size_t count=0;
    if(!write_pem(cert,vr_string(credential,"cert_pem"))&&!write_pem(key,vr_string(credential,"key_pem"))&&
       !prepare_listener(&endpoints[0],fd,accept_path,AF_INET,lan,port,lan_if,cert,key)) {
        count++;
        if(*wan_if&&strcmp(wan_if,lan_if)) {
            if(*wan&&strcmp(wan,lan)&&!prepare_listener(&endpoints[count],fd,accept_path,AF_INET,wan,port,wan_if,cert,key))count++;
            if(!prepare_listener(&endpoints[count],fd,accept_path,AF_INET6,"::",port,wan_if,cert,key))count++;
        }
    }
    unlink(cert);unlink(key);rmdir(dir);json_object_put(credential);
    if(!count)return;
    uint8_t ready=1;
    if(send(fd,&ready,1,MSG_NOSIGNAL)==1) {
        pthread_t threads[2];size_t started=0;
        for(size_t i=1;i<count;i++) {
            if(pthread_create(&threads[started],NULL,serve_endpoint,&endpoints[i]))break;
            started++;
        }
        serve_endpoint(&endpoints[0]);
        for(size_t i=0;i<started;i++)pthread_join(threads[i],NULL);
    }
    for(size_t i=0;i<count;i++)endpoint_close(&endpoints[i]);
}

static pthread_mutex_t workers_lock=PTHREAD_MUTEX_INITIALIZER;
static unsigned workers;

static void *serve_unix(void *arg)
{
    int fd=(int)(intptr_t)arg;
    int size=32768;
    (void)setsockopt(fd,SOL_SOCKET,SO_SNDBUF,&size,sizeof(size));
    json_object *request=read_request(fd);
    if(request) {
        if(json_object_get_boolean(vr_member(request,"listen")))inbound(fd,request);
        else outbound(fd,request);
        json_object_put(request);
    }
    close(fd);
    pthread_mutex_lock(&workers_lock);workers--;pthread_mutex_unlock(&workers_lock);
    return NULL;
}

int main(int argc,char **argv)
{
    if(argc==2&&!strcmp(argv[1],"--version")){puts("cloudhelper-router QUIC carrier (picoquic/picotls)");return 0;}
    if(argc!=3)return 2;
    char *end;
    long parent=strtol(argv[2],&end,10);
    if(*end||parent<=1||parent!=getppid())return 2;
    struct sockaddr_un addr={0};addr.sun_family=AF_UNIX;
    if(vr_copy(addr.sun_path,sizeof(addr.sun_path),argv[1]))return 2;
    umask(077);
    struct stat info;
    if(!lstat(addr.sun_path,&info)&&(!S_ISSOCK(info.st_mode)||info.st_uid!=geteuid()||unlink(addr.sun_path)))return 1;
    int fd=socket(AF_UNIX,SOCK_STREAM|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
    if(fd<0||bind(fd,(struct sockaddr *)&addr,sizeof(addr))||listen(fd,8))return 1;
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setdetachstate(&attr,PTHREAD_CREATE_DETACHED);
    pthread_attr_setstacksize(&attr,256*1024);
    while(getppid()==parent) {
        struct pollfd p={fd,POLLIN,0};
        if(poll(&p,1,1000)<=0)continue;
        int client=accept4(fd,NULL,NULL,SOCK_NONBLOCK|SOCK_CLOEXEC);
        if(client<0)continue;
        struct ucred cred;socklen_t length=sizeof(cred);
        if(getsockopt(client,SOL_SOCKET,SO_PEERCRED,&cred,&length)||cred.pid!=parent||cred.uid!=geteuid()){close(client);continue;}
        pthread_mutex_lock(&workers_lock);
        pthread_t worker;
        if(workers>=MAX_FLOWS+1||pthread_create(&worker,&attr,serve_unix,(void *)(intptr_t)client))close(client);
        else workers++;
        pthread_mutex_unlock(&workers_lock);
    }
    pthread_attr_destroy(&attr);
    close(fd);unlink(addr.sun_path);return 0;
}
