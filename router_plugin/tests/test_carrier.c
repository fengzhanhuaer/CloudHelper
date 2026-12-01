#define _GNU_SOURCE
#include "engine.h"
#include <assert.h>
#include <poll.h>
#include <netinet/tcp.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>
#include <openssl/err.h>

static unsigned delivered,received_slots;
void vr_link_frame(vr_link *l,const vr_frame *f,char path[VR_PATH_MAX][129],size_t count)
{delivered++;if(f->main==99){strcpy(path[0],"dispatch-mutated-path");return;}
 if(f->main==2&&f->sub==1)received_slots|=1u<<l->slot;
 if(f->main==8)vr_tcp_frame(l->engine,f,path,count);else vr_measure_frame(l->engine,l,f,path,count);}

static void test_ingress(vr_engine *e,vr_link *l)
{
    const char *controls[]={"{", "{\"path\":[\"9\",\"7\"]}",
        "{\"path\":[\"9\",\"8\",\"7\"]}", "{\"path\":[\"8\",\"7\",\"8\"]}",
        "{\"path\":[\"1\",\"2\",\"3\",\"8\",\"7\"]}",
        "{\"path\":[\"8\",\"7\"]}", "{}", "{\"path\":[]}", "{\"path\":null}", ""};
    unsigned before=delivered;uint8_t bytes[256];size_t n;vr_decoder decoder={0};
    for(size_t i=0;i<sizeof(controls)/sizeof(*controls);i++) {
        vr_frame frame={99,0,(const uint8_t *)controls[i],(const uint8_t *)"{}",strlen(controls[i]),2};
        assert(!vr_frame_encode(&frame,bytes,sizeof(bytes),&n));
        /* Bad business frames must not poison subsequent frames on the same
           decoder/carrier; authorization is still enforced for every frame. */
        assert(!vr_decoder_feed(&decoder,bytes,n,vr_link_receive,l));
        assert(delivered==before+(i<5?0:(unsigned)i-4));
    }
    /* A cached path cannot authorize a different frame; equality includes all
       control bytes. Dispatch may mutate its path (ping reverses it). */
    const char *valid="{\"path\":[\"8\",\"7\"]}";
    vr_frame frame={99,0,(const uint8_t *)valid,(const uint8_t *)"{}",strlen(valid),2};
    assert(!vr_link_receive(&frame,l));unsigned cached=delivered;
    assert(l->ingress_count==2&&!strcmp(l->ingress_path[0],"8"));
    assert(!vr_link_receive(&frame,l));assert(delivered==cached+1&&!strcmp(l->ingress_path[0],"8"));
    const char *forged="{\"path\":[\"9\",\"7\"]}";frame.control=(const uint8_t *)forged;
    assert(!vr_link_receive(&frame,l));assert(delivered==cached+1);
    vr_link_close(l,"");assert(!l->ingress_count);
    assert(!e->links[0].ssl);fputs("PASS: Probe ingress fallback, authorization and frame-local rejection\n",stderr);
}

int __wrap_vr_platform_quic_listen(const vr_config *config,const vr_addresses *addresses)
{(void)config;(void)addresses;return 0;}

void __wrap_vr_platform_quic_stop(void) {}

static void tick(vr_engine *e)
{
    vr_handshakes_poll(e,0);
    if(e->lan>=0){int fd=accept4(e->lan,NULL,NULL,SOCK_CLOEXEC);if(fd>=0)vr_link_accept(e,fd);}
    if(e->quic_listener>=0) {
        int fd=accept4(e->quic_listener,NULL,NULL,SOCK_NONBLOCK|SOCK_CLOEXEC);
        if(fd>=0)vr_link_accept_quic(e,fd);
    }
    struct pollfd fds[VR_CARRIER_MAX+VR_TCP_POLL_MAX];
    for(size_t i=0;i<e->link_count;i++) {
        vr_link *l=&e->links[i];if(!vr_link_live(l))vr_link_dial(l);
        fds[i]=(struct pollfd){l->fd,(short)(POLLIN|(l->used?(l->write_events?l->write_events:POLLOUT):0)),0};
    }
    size_t count=vr_tcp_pollfds(e,fds+e->link_count);
    assert(poll(fds,e->link_count+count,10)>=0);
    /* Certificate parsing/curl can leave a thread-local OpenSSL error. A
       nonblocking WANT_READ/WANT_WRITE must not misclassify that old error. */
    ERR_put_error(ERR_LIB_PEM,0,PEM_R_NO_START_LINE,__FILE__,__LINE__);
    vr_links_close_failed(e->links,e->link_count,fds);
    vr_links_poll(e->links,e->link_count,fds);
    if(count)vr_tcp_poll(e,fds+e->link_count);
    vr_measure_tick(e);
}

static int active(vr_engine *e)
{int count=0;for(size_t i=0;i<e->link_count;i++)if(vr_link_live(&e->links[i]))count++;return count;}

static void test_tcp_proxy(vr_engine *e)
{
    const char *text="[{\"id\":\"interop-tcp\",\"action\":\"probe_exit\",\"exit_node_id\":\"8\",\"entries\":[\"cidr:203.0.113.0/24\"]}]";
    /* This helper has real carriers but intentionally no kernel TUN. */
    json_object_object_add(e->policy,"route_rules",vr_json_parse(text,strlen(text)));
    int pair[2];assert(!socketpair(AF_UNIX,SOCK_STREAM|SOCK_NONBLOCK,0,pair));
    assert(!vr_tcp_attach(e,pair[1],"203.0.113.5",443));
    const char *payload="existing-probe-tcp-protocol";size_t n=strlen(payload),got=0;char reply[64];
    assert(write(pair[0],payload,n)==(ssize_t)n);uint64_t deadline=vr_millis()+10000;
    while(got<n&&vr_millis()<deadline){tick(e);ssize_t k=read(pair[0],reply+got,n-got);if(k>0)got+=(size_t)k;}
    assert(got==n&&!memcmp(payload,reply,n));close(pair[0]);
    deadline=vr_millis()+100;while(vr_millis()<deadline)tick(e);vr_tcp_stop(e);
    puts("PASS: C transparent TCP to existing Go Probe main=8 over real TLS carriers");fflush(stdout);
}

static void test_hot_update(vr_engine *e,int expected)
{
    SSL *ssl[VR_CARRIER_SLOTS];int fd[VR_CARRIER_SLOTS];uint64_t session[VR_CARRIER_SLOTS];
    for(int i=0;i<expected;i++){ssl[i]=e->links[i].ssl;fd[i]=e->links[i].fd;session[i]=e->links[i].session;}
    for(int revision=0;revision<8;revision++) {
        const char *text=json_object_to_json_string_ext(e->snapshot,JSON_C_TO_STRING_PLAIN);
        e->next_policy=vr_json_parse(text,strlen(text));assert(e->next_policy);
        json_object *policy=vr_member(e->next_policy,"virtual_router"),*rules=json_object_new_array(),*rule=json_object_new_object();
        json_object_object_add(rule,"id",json_object_new_string("hot-update-fixture"));
        json_object_object_add(rule,"action",json_object_new_string(revision%2?"reject":"direct"));
        json_object *entries=json_object_new_array();json_object_array_add(entries,json_object_new_string("domain:fixture.example"));
        json_object_object_add(rule,"entries",entries);json_object_array_add(rules,rule);json_object_object_add(policy,"route_rules",rules);
        assert(vr_policy_apply_pending(e)==1&&!e->refresh);
        assert(vr_policy_match(e->policy,"fixture.example",NULL).action==(revision%2?VR_REJECT:VR_DIRECT));
        uint64_t until=vr_millis()+50;while(vr_millis()<until)tick(e);
        for(int i=0;i<expected;i++)assert(e->links[i].ssl==ssl[i]&&e->links[i].fd==fd[i]&&e->links[i].session==session[i]);
    }
    puts("PASS: eight real policy updates retained every authenticated TLS carrier");fflush(stdout);
}

static void test_pool(vr_engine *e)
{
    assert(vr_carrier_slot("GET / HTTP/1.1\r\n\r\n")==0);
    assert(vr_carrier_slot("GET / HTTP/1.1\r\nX-Codex-VRouter-Carrier-Slot: \r\n\r\n")==0);
    assert(vr_carrier_slot("GET / HTTP/1.1\r\nx-codex-vrouter-carrier-slot: 1\r\n\r\n")==1);
    const char *invalid[]={"-1","2","264","oops","1oops","99999999999999999999999999999999999999999","0\r\nX-Codex-VRouter-Carrier-Slot: 1"};
    for(size_t i=0;i<sizeof(invalid)/sizeof(*invalid);i++) {
        char header[256];snprintf(header,sizeof(header),"GET / HTTP/1.1\r\nX-Codex-VRouter-Carrier-Slot: %s\r\n\r\n",invalid[i]);
        assert(vr_carrier_slot(header)<0);
    }
    /* Use real SSL objects, without a network, to exercise the production
       selection/queue/status paths and prove they remain bounded. */
    SSL_CTX *ctx=SSL_CTX_new(TLS_method());assert(ctx);
    for(size_t i=0;i<e->link_count;i++){e->links[i].ssl=SSL_new(ctx);assert(e->links[i].ssl);e->links[i].session=++e->carrier_session;}
    uint8_t packet[28]={0x45,0,0,28,0,0,0,0,64,17,0,0,10,0,0,1,10,0,0,2,0,0,1,187,0,8,0,0};
    uint8_t reverse[28];vr_frame f={1,1,NULL,packet,0,sizeof(packet)};
    unsigned seen=0;vr_link *first=NULL;
    for(unsigned port=1000;port<1064;port+=2) {
        packet[20]=(uint8_t)(port>>8);packet[21]=(uint8_t)port;
        vr_link *l=vr_carrier_select(e,"8",&f);assert(l&&l->slot==(int)((port-1000)/2%VR_CARRIER_SLOTS));seen|=1u<<l->slot;if(!first)first=l;
        printf("FLOW %u %d\n",port,l->slot);
        memcpy(reverse,packet,sizeof(packet));memcpy(reverse+12,packet+16,4);memcpy(reverse+16,packet+12,4);
        memcpy(reverse+20,packet+22,2);memcpy(reverse+22,packet+20,2);f.data=reverse;
        assert(vr_carrier_select(e,"8",&f)==l);f.data=packet;
    }
    assert(seen==(1u<<VR_CARRIER_SLOTS)-1);
    vr_link *selected=vr_carrier_select(e,"8",&f),*other=&e->links[(selected->slot+1)%VR_CARRIER_SLOTS];
    uint64_t other_session=other->session;
    vr_link_close(other,"");assert(vr_carrier_select(e,"8",&f)==selected);
    other->ssl=SSL_new(ctx);other->session=++e->carrier_session;assert(other->session!=other_session);
    assert(vr_carrier_select(e,"8",&f)==selected); /* recovered slots don't steal flows */
    char path[VR_PATH_MAX][129]={{"7"},{"8"}};
    size_t queued=0;while(!vr_send(e,1,1,path,2,packet,sizeof(packet)))queued++;
    assert(queued&&selected->used<VR_TX_CAP&&selected->tx_memory<=VR_TX_CAP);
    assert(vr_carrier_select(e,"8",&f)==selected); /* full queues cannot reorder onto another slot */
    vr_link_close(selected,"");vr_link *fallback=vr_carrier_select(e,"8",&f);assert(fallback&&fallback!=selected);
    selected->ssl=SSL_new(ctx);selected->session=++e->carrier_session;
    assert(vr_carrier_select(e,"8",&f)==fallback);
    const char *open="{\"session_id\":\"00112233445566778899AABBCCDDEEFF\"}";
    vr_frame proxy={8,1,NULL,(const uint8_t *)open,0,strlen(open)};
    vr_link *bound=vr_carrier_select(e,"8",&proxy);
    uint8_t data[17]={0x00,0x11,0x22,0x33,0x44,0x55,0x66,0x77,0x88,0x99,0xaa,0xbb,0xcc,0xdd,0xee,0xff,1};
    proxy.sub=3;proxy.data=data;proxy.data_len=sizeof(data);assert(vr_carrier_select(e,"8",&proxy)==bound);
    json_object *rows=vr_links_status(e);assert(json_object_array_length(rows)==1);
    assert(json_object_get_int(vr_member(json_object_array_get_idx(rows,0),"carrier_count"))==VR_CARRIER_SLOTS);json_object_put(rows);
    for(size_t i=0;i<e->link_count;i++){vr_link_close(&e->links[i],"");e->links[i].retry=0;}
    memset(e->bindings,0,sizeof(e->bindings));SSL_CTX_free(ctx);
    fputs("PASS: flow affinity, symmetric keys, recovery, backpressure and bounded status\n",stderr);
}

int main(int argc,char **argv)
{
    assert(argc==2);signal(SIGPIPE,SIG_IGN);
    vr_engine *e=calloc(1,sizeof(*e));assert(e);vr_service s={0};e->service=&s;e->lan=-1;
    e->quic_listener=e->quic_control=-1;
    const char *helper_socket=getenv("CHVR_QUIC_TEST_SOCKET");
    if(helper_socket)assert(!vr_copy(s.quic_socket,sizeof(s.quic_socket),helper_socket));
    pthread_mutex_init(&e->mutex,NULL);pthread_mutex_init(&s.mutex,NULL);vr_config_default(&e->config);strcpy(e->config.node_id,"7");strcpy(e->addresses.wan_if,"lo");
    char buffer[32768];size_t len;assert(!vr_read_file(argv[1],buffer,sizeof(buffer),&len));e->policy=vr_json_parse(buffer,len);assert(e->policy);
    e->snapshot=json_object_new_object();json_object_object_add(e->snapshot,"virtual_router",e->policy);
    strcpy(e->cidr,vr_string(e->policy,"fake_ip_cidr"));strcpy(e->own_ip,"198.18.0.7");
    assert(!vr_links_add(e,json_object_array_get_idx(vr_member(e->policy,"topology_rules"),0)));vr_link *l=&e->links[0];
    test_ingress(e,l);
    test_pool(e);
    if(json_object_get_boolean(vr_member(e->policy,"test_server"))) {
        e->tls=vr_tls_server_context(vr_string(e->policy,"test_cert"),vr_string(e->policy,"test_key"));assert(e->tls);
        int port=json_object_get_int(vr_member(e->policy,"test_port"));
        e->lan=vr_bind4("127.0.0.1",port,1);assert(e->lan>=0);
        const char *cert=vr_string(e->policy,"test_quic_certificate");
        if(*cert) {
            strcpy(e->addresses.lan_if,"lo");
            strcpy(e->addresses.lan,"127.0.0.1");
            assert(!vr_copy(e->quic_cert_path,sizeof(e->quic_cert_path),cert));
            int previous_port=e->config.port;
            e->config.port=port;
            vr_quic_listen_sync(e);
            e->config.port=previous_port;
            assert(e->quic_listener>=0&&e->quic_control>=0);
        }
        puts("READY");fflush(stdout);
    }
    int expected=VR_CARRIER_SLOTS;
    uint64_t deadline=vr_millis()+15000;
    while(active(e)!=expected&&vr_millis()<deadline)tick(e);
    if(!vr_link_live(l))fprintf(stderr,"carrier: %s\n",l->error);
    assert(vr_link_live(l)&&active(e)==expected);
    for(size_t i=0;i<e->link_count;i++) {
        assert(vr_link_live(&e->links[i])&&e->links[i].binary_path);
        assert(e->links[i].quic==!strcmp(vr_string(l->rule,"route_layer"),"http3"));
    }
    deadline=vr_millis()+5000;while(received_slots!=(unsigned)((1<<expected)-1)&&vr_millis()<deadline)tick(e);
    assert(received_slots==(unsigned)((1<<expected)-1));
    puts("PASS: Probe VR frames received on every physical slot");fflush(stdout);
    test_hot_update(e,expected);
    test_tcp_proxy(e);
    for(size_t i=0;i<e->link_count;i++)if(vr_link_live(&e->links[i]))assert(!vr_link_keepalive(&e->links[i],VR_KEEPALIVE_PING));
    deadline=vr_millis()+1000;while(vr_millis()<deadline)tick(e);
    uint64_t primary_session=e->links[0].session, secondary_session=e->links[1].session;
    vr_link_close(&e->links[1],"test detach");e->links[1].retry=0;
    assert(active(e)==1);
    deadline=vr_millis()+15000;while(active(e)!=expected&&vr_millis()<deadline)tick(e);
    assert(active(e)==expected&&e->links[1].session!=secondary_session&&e->links[0].session==primary_session);
    puts("PASS: two carriers, isolated detach and reconnect");fflush(stdout);
    int no_delay=0;socklen_t no_delay_length=sizeof(no_delay);
    if(!l->quic)assert(!getsockopt(l->fd,IPPROTO_TCP,TCP_NODELAY,&no_delay,&no_delay_length)&&no_delay==1);
    /* All native and vendor ABI fixtures run on a Linux kernel supporting
       NOTSENT_LOWAT. Both incoming and outgoing carrier paths must apply it. */
    unsigned low=0;socklen_t low_length=sizeof(low);
    if(!l->quic)assert(!getsockopt(l->fd,IPPROTO_TCP,25,&low,&low_length)&&low==VR_TX_WRITE_MAX);
    int small_buffer=4096;assert(!setsockopt(l->fd,SOL_SOCKET,SO_SNDBUF,&small_buffer,sizeof(small_buffer)));
    const char *kinds[]={"ping","upload","download"};
    for(unsigned i=0;i<3;i++) {
        strcpy(s.measure_node,"8");strcpy(s.measure_kind,kinds[i]);json_object_put(s.measurement);s.measurement=json_object_new_object();
        json_object_object_add(s.measurement,"running",json_object_new_boolean(1));json_object_object_add(s.measurement,"kind",json_object_new_string(kinds[i]));
        deadline=vr_millis()+VR_SPEED_TIMEOUT_MS+5000;
        while(json_object_get_boolean(vr_member(s.measurement,"running"))&&vr_millis()<deadline)tick(e);
        json_object *result=vr_member(s.measurement,"result");
        if(!result||!json_object_get_boolean(vr_member(result,"ok")))fprintf(stderr,"measurement: %s\n",json_object_to_json_string(s.measurement));
        assert(result&&json_object_get_boolean(vr_member(result,"ok")));
        if(i){int64_t bytes=json_object_get_int64(vr_member(result,"bytes"));
            if(bytes<=0||bytes>VR_SPEED_BYTES)fprintf(stderr,"measurement bounds: %s\n",json_object_to_json_string(result));
            assert(bytes>0&&bytes<=VR_SPEED_BYTES);}
        printf("PASS: C to existing Probe %s\n",kinds[i]);fflush(stdout);
    }
    vr_handshakes_poll(e,1);for(size_t i=0;i<e->link_count;i++)vr_link_close(&e->links[i],"");json_object_put(e->snapshot);json_object_put(s.measurement);
    vr_quic_listen_stop(e);
    vr_quic_helper_stop(&s);
    for(size_t i=0;i<4;i++)json_object_put(e->receives[i].message);
    if(e->lan>=0)close(e->lan);
    SSL_CTX_free(e->tls);
    json_object_put(e->speed_send);pthread_mutex_destroy(&s.mutex);pthread_mutex_destroy(&e->mutex);free(e);return 0;
}
