#define _GNU_SOURCE
#include "engine.h"
#include <arpa/inet.h>
#include <ctype.h>
#include <curl/curl.h>
#include <errno.h>
#include <net/if.h>
#include <netdb.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <unistd.h>

#define TASKS 32
#define ROUTE_TASKS 32
#define TARGETS 20
#define TARGET_TEXT_MAX 264
#define RESULTS 16
#define ROUTE_MAX_HOPS_CAP 64
#define ROUTE_PROBES_PER_HOP 2

typedef enum {
    PROTO_ICMP = 0,
    PROTO_TCP  = 1,
    PROTO_UDP  = 2,
    PROTO_HTTP = 3
} monitor_proto;

typedef struct {
    char id[129],request[129],targets[TARGETS][TARGET_TEXT_MAX];
    monitor_proto proto;
    int count,timeout,cycle,length;uint64_t due;unsigned revision;
} monitor_job;

typedef struct {
    char id[129],request[129],target[TARGET_TEXT_MAX];
    int max_hops,timeout,cycle;uint64_t due;unsigned revision;
} route_job;

struct vr_monitor {
    vr_engine *engine;pthread_t thread;pthread_mutex_t mutex;
    int stop;
    unsigned revision,route_revision;
    monitor_job tasks[TASKS],once[4];size_t count,once_count;
    route_job route_tasks[ROUTE_TASKS],route_once[4];size_t route_count,route_once_count;
    char *results[RESULTS];size_t head,length;
};

typedef struct {
    int fd,family,received,waiting;struct sockaddr_storage address;socklen_t address_len;
    uint16_t id,sequence;uint8_t request[24];double sent_ms,min,max,sum;
    char resolved[46];
    const char *error;
} echo_target;

typedef struct {
    int hop,timeout,received;
    char ip[46];
    double latency_ms,latencies[ROUTE_PROBES_PER_HOP],loss_percent;
} route_hop;

static int clamp(int n,int low,int high,int fallback)
{return n<=0?fallback:n<low?low:n>high?high:n;}

static double now_ms_fine(void)
{
    struct timespec ts;
    if(clock_gettime(CLOCK_MONOTONIC,&ts)==0)return (double)ts.tv_sec*1000.0+(double)ts.tv_nsec/1000000.0;
    return (double)vr_millis();
}

static double round2(double v)
{
    if(v>=0.0)return (double)((long long)(v*100.0+0.5))/100.0;
    return -(double)((long long)(-v*100.0+0.5))/100.0;
}

static void timestamp(char out[32])
{time_t now=time(NULL);struct tm tm;gmtime_r(&now,&tm);strftime(out,32,"%Y-%m-%dT%H:%M:%SZ",&tm);}

static int canceled(vr_monitor *m,const monitor_job *j)
{pthread_mutex_lock(&m->mutex);int stop=m->stop||(!*j->request&&j->revision!=m->revision);pthread_mutex_unlock(&m->mutex);return stop;}

static int route_canceled(vr_monitor *m,const route_job *j)
{pthread_mutex_lock(&m->mutex);int stop=m->stop||(!*j->request&&j->revision!=m->route_revision);pthread_mutex_unlock(&m->mutex);return stop;}

static const char *proto_name(monitor_proto p)
{
    switch(p) {
        case PROTO_TCP:  return "tcp";
        case PROTO_UDP:  return "udp";
        case PROTO_HTTP: return "http";
        default:         return "icmp";
    }
}

static int parse_proto(const char *raw,monitor_proto *out)
{
    if(!raw||!*raw||!strcasecmp(raw,"icmp")||!strcasecmp(raw,"ping")||!strcasecmp(raw,"icmpping")||!strcasecmp(raw,"icmp_ping")){*out=PROTO_ICMP;return 0;}
    if(!strcasecmp(raw,"tcp")||!strcasecmp(raw,"tcpping")||!strcasecmp(raw,"tcp_ping")){*out=PROTO_TCP;return 0;}
    if(!strcasecmp(raw,"udp")||!strcasecmp(raw,"udpping")||!strcasecmp(raw,"udp_ping")){*out=PROTO_UDP;return 0;}
    if(!strcasecmp(raw,"http")||!strcasecmp(raw,"https")||!strcasecmp(raw,"httpping")||!strcasecmp(raw,"http_ping")){*out=PROTO_HTTP;return 0;}
    return -1;
}

static void put_result(vr_monitor *m,json_object *o)
{
    const char *wire=json_object_to_json_string_ext(o,JSON_C_TO_STRING_PLAIN);size_t n=strlen(wire);if(n>16382)return;
    char *copy=malloc(n+2);if(!copy)return;memcpy(copy,wire,n);copy[n]='\n';copy[n+1]=0;
    pthread_mutex_lock(&m->mutex);
    if(m->length==RESULTS){free(m->results[m->head]);m->head=(m->head+1)%RESULTS;m->length--;}
    m->results[(m->head+m->length++)%RESULTS]=copy;pthread_mutex_unlock(&m->mutex);
}

static int is_valid_host(const char *host)
{
    if(!host||!*host)return 0;
    size_t n=strlen(host);if(n>253)return 0;
    uint8_t ip[16];
    if(inet_pton(AF_INET,host,ip)==1||inet_pton(AF_INET6,host,ip)==1)return 1;
    if(host[0]=='.'||host[n-1]=='.'||host[0]=='-'||host[n-1]=='-')return 0;
    for(size_t i=0;i<n;i++) {
        unsigned char c=(unsigned char)host[i];
        if(!((c>='a'&&c<='z')||(c>='A'&&c<='Z')||(c>='0'&&c<='9')||c=='.'||c=='-'))return 0;
    }
    return 1;
}

static void lower_copy(char *dst,size_t cap,const char *src)
{
    size_t i=0;
    for(;src[i]&&i+1<cap;i++)dst[i]=(char)tolower((unsigned char)src[i]);
    dst[i]=0;
}

static int split_host_port(const char *text,char host[254],int *port_out)
{
    if(!text||!*text)return -1;
    const char *p=text,*port_str=NULL;size_t hlen=0;
    if(*p=='[') {
        const char *close=strchr(p+1,']');
        if(!close||close[1]!=':')return -1;
        hlen=(size_t)(close-(p+1));
        if(hlen==0||hlen>=254)return -1;
        memcpy(host,p+1,hlen);host[hlen]=0;
        port_str=close+2;
    } else {
        const char *colon=strrchr(p,':');
        if(!colon||strchr(p,':')!=colon)return -1;
        hlen=(size_t)(colon-p);
        if(hlen==0||hlen>=254)return -1;
        memcpy(host,p,hlen);host[hlen]=0;
        port_str=colon+1;
    }
    if(!*port_str)return -1;
    char *end=NULL;long port=strtol(port_str,&end,10);
    if(!end||*end||port<1||port>65535)return -1;
    if(!is_valid_host(host))return -1;
    *port_out=(int)port;return 0;
}

static int normalize_host_target(const char *raw,char out[TARGET_TEXT_MAX])
{
    if(!raw)return -1;
    while(*raw&&isspace((unsigned char)*raw))raw++;
    size_t n=strlen(raw);
    while(n>0&&isspace((unsigned char)raw[n-1]))n--;
    if(n==0||n>=TARGET_TEXT_MAX)return -1;
    char buf[TARGET_TEXT_MAX];memcpy(buf,raw,n);buf[n]=0;
    if(n>=2&&buf[0]=='['&&buf[n-1]==']'){memmove(buf,buf+1,n-2);buf[n-2]=0;}
    uint8_t ip[16];char canonical[46];
    int family=inet_pton(AF_INET,buf,ip)==1?AF_INET:inet_pton(AF_INET6,buf,ip)==1?AF_INET6:0;
    if(family&&inet_ntop(family,ip,canonical,sizeof(canonical)))return vr_copy(out,TARGET_TEXT_MAX,canonical);
    if(!is_valid_host(buf))return -1;
    lower_copy(out,TARGET_TEXT_MAX,buf);
    return 0;
}

static int normalize_net_target(monitor_proto proto,const char *raw,char out[TARGET_TEXT_MAX])
{
    if(!raw)return -1;
    while(*raw&&isspace((unsigned char)*raw))raw++;
    size_t n=strlen(raw);
    while(n>0&&isspace((unsigned char)raw[n-1]))n--;
    if(n==0||n>=TARGET_TEXT_MAX)return -1;
    char buf[TARGET_TEXT_MAX];memcpy(buf,raw,n);buf[n]=0;

    if(proto==PROTO_ICMP)return normalize_host_target(buf,out);

    if(proto==PROTO_TCP||proto==PROTO_UDP) {
        const char *p=buf;
        if(proto==PROTO_TCP&&!strncasecmp(p,"tcp://",6))p+=6;
        else if(proto==PROTO_UDP&&!strncasecmp(p,"udp://",6))p+=6;
        char host[254];int port=0;
        if(split_host_port(p,host,&port)) {
            char bare[TARGET_TEXT_MAX];
            if(proto==PROTO_TCP&&!normalize_host_target(p,bare)&&!vr_copy(host,sizeof(host),bare)) {
                port=443;
            } else {
                return -1;
            }
        }
        uint8_t ip[16];char canonical[46];
        if(inet_pton(AF_INET,host,ip)==1&&inet_ntop(AF_INET,ip,canonical,sizeof(canonical))) {
            return snprintf(out,TARGET_TEXT_MAX,"%s:%d",canonical,port)<TARGET_TEXT_MAX?0:-1;
        }
        if(inet_pton(AF_INET6,host,ip)==1&&inet_ntop(AF_INET6,ip,canonical,sizeof(canonical))) {
            return snprintf(out,TARGET_TEXT_MAX,"[%s]:%d",canonical,port)<TARGET_TEXT_MAX?0:-1;
        }
        char lower[254];lower_copy(lower,sizeof(lower),host);
        return snprintf(out,TARGET_TEXT_MAX,"%s:%d",lower,port)<TARGET_TEXT_MAX?0:-1;
    }

    /* PROTO_HTTP */
    for(size_t i=0;i<n;i++)if((unsigned char)buf[i]<=0x20||(unsigned char)buf[i]==0x7f)return -1;
    char full[TARGET_TEXT_MAX];
    if(!strstr(buf,"://")) {
        if(snprintf(full,sizeof(full),"https://%s",buf)>=(int)sizeof(full))return -1;
    } else {
        if(strncasecmp(buf,"http://",7)&&strncasecmp(buf,"https://",8))return -1;
        if(vr_copy(full,sizeof(full),buf))return -1;
    }
    const char *authority=strstr(full,"://")+3;
    const char *slash=strpbrk(authority,"/?#");
    size_t auth_len=slash?(size_t)(slash-authority):strlen(authority);
    if(auth_len==0||auth_len>=254)return -1;
    char auth[254];memcpy(auth,authority,auth_len);auth[auth_len]=0;
    char host[254];int port=0;
    if(auth[0]=='[') {
        const char *close=strchr(auth+1,']');if(!close)return -1;
        if(close[1]==':'){if(split_host_port(auth,host,&port))return -1;}
        else if(close[1]==0){size_t hl=(size_t)(close-(auth+1));if(!hl||hl>=sizeof(host))return -1;memcpy(host,auth+1,hl);host[hl]=0;if(!is_valid_host(host))return -1;}
        else return -1;
    } else if(strchr(auth,':')) {
        if(split_host_port(auth,host,&port))return -1;
    } else {
        if(!is_valid_host(auth))return -1;
    }
    return vr_copy(out,TARGET_TEXT_MAX,full);
}

static int parse_job(json_object *o,monitor_job *j,int task)
{
    memset(j,0,sizeof(*j));
    if(vr_copy(task?j->id:j->request,129,vr_string(o,task?"id":"request_id"))||!(task?*j->id:*j->request))return -1;
    if(parse_proto(vr_string(o,"protocol"),&j->proto))return -1;
    j->count=clamp(json_object_get_int(vr_member(o,"count")),1,10,4);
    j->timeout=clamp(json_object_get_int(vr_member(o,"timeout_ms")),300,5000,1000);
    j->cycle=clamp(json_object_get_int(vr_member(o,"cycle_sec")),5,86400,60);
    json_object *targets=vr_member(o,"targets");
    if(!json_object_is_type(targets,json_type_array))return -1;
    for(size_t i=0;i<(size_t)json_object_array_length(targets);i++) {
        json_object *v=json_object_array_get_idx(targets,i);if(!json_object_is_type(v,json_type_string))return -1;
        char normalized[TARGET_TEXT_MAX];
        if(normalize_net_target(j->proto,json_object_get_string(v),normalized))return -1;
        int duplicate=0;for(int k=0;k<j->length;k++)if(!strcmp(j->targets[k],normalized))duplicate=1;
        if(duplicate)continue;
        if(j->length>=TARGETS)return -1;
        strcpy(j->targets[j->length++],normalized);
    }
    return j->length?0:-1;
}

static int parse_route_job(json_object *o,route_job *j,int task)
{
    memset(j,0,sizeof(*j));
    if(vr_copy(task?j->id:j->request,129,vr_string(o,task?"id":"request_id"))||!(task?*j->id:*j->request))return -1;
    if(!task)vr_copy(j->id,129,vr_string(o,"task_id"));
    const char *raw_target=vr_string(o,"target");
    if(!*raw_target) {
        json_object *targets=vr_member(o,"targets");
        if(json_object_is_type(targets,json_type_array)&&json_object_array_length(targets)>0) {
            json_object *first=json_object_array_get_idx(targets,0);
            if(json_object_is_type(first,json_type_string))raw_target=json_object_get_string(first);
        }
    }
    if(normalize_host_target(raw_target,j->target))return -1;
    j->max_hops=clamp(json_object_get_int(vr_member(o,"max_hops")),5,ROUTE_MAX_HOPS_CAP,30);
    j->timeout=clamp(json_object_get_int(vr_member(o,"timeout_ms")),300,5000,1500);
    j->cycle=clamp(json_object_get_int(vr_member(o,"cycle_sec")),60,86400,1800);
    return 0;
}

/* Resolve host (IP literal or domain) to sockaddr_storage and canonical IP string. */
static int resolve_host_addr(vr_monitor *m,const char *host,int port,const char *wan_if,
                             struct sockaddr_storage *addr_out,socklen_t *len_out,
                             int *family_out,char ip_out[46])
{
    memset(addr_out,0,sizeof(*addr_out));
    struct sockaddr_in *v4=(struct sockaddr_in *)addr_out;
    struct sockaddr_in6 *v6=(struct sockaddr_in6 *)addr_out;
    if(inet_pton(AF_INET,host,&v4->sin_addr)==1) {
        v4->sin_family=AF_INET;v4->sin_port=htons((uint16_t)port);
        *len_out=sizeof(*v4);*family_out=AF_INET;
        inet_ntop(AF_INET,&v4->sin_addr,ip_out,46);
        return 0;
    }
    if(inet_pton(AF_INET6,host,&v6->sin6_addr)==1) {
        v6->sin6_family=AF_INET6;v6->sin6_port=htons((uint16_t)port);
        if(IN6_IS_ADDR_LINKLOCAL(&v6->sin6_addr)&&wan_if&&*wan_if)v6->sin6_scope_id=if_nametoindex(wan_if);
        *len_out=sizeof(*v6);*family_out=AF_INET6;
        inet_ntop(AF_INET6,&v6->sin6_addr,ip_out,46);
        return 0;
    }
    /* Prefer router WAN-bound upstream DNS to avoid Fake IP responses from dnsmasq. */
    char resolved4[16]="";
    if(m&&m->engine&&!vr_resolve_config4(host,&m->engine->config,wan_if?wan_if:"",resolved4)&&
       inet_pton(AF_INET,resolved4,&v4->sin_addr)==1) {
        v4->sin_family=AF_INET;v4->sin_port=htons((uint16_t)port);
        *len_out=sizeof(*v4);*family_out=AF_INET;
        vr_copy(ip_out,46,resolved4);
        return 0;
    }
    struct addrinfo hints,*res=NULL;
    memset(&hints,0,sizeof(hints));hints.ai_family=AF_UNSPEC;hints.ai_socktype=SOCK_DGRAM;
    if(getaddrinfo(host,NULL,&hints,&res)!=0||!res)return -1;
    struct addrinfo *pick=res;
    for(struct addrinfo *cur=res;cur;cur=cur->ai_next)if(cur->ai_family==AF_INET){pick=cur;break;}
    int rc=-1;
    if(pick->ai_family==AF_INET) {
        memcpy(v4,pick->ai_addr,sizeof(*v4));v4->sin_port=htons((uint16_t)port);
        *len_out=sizeof(*v4);*family_out=AF_INET;
        inet_ntop(AF_INET,&v4->sin_addr,ip_out,46);rc=0;
    } else if(pick->ai_family==AF_INET6) {
        memcpy(v6,pick->ai_addr,sizeof(*v6));v6->sin6_port=htons((uint16_t)port);
        if(IN6_IS_ADDR_LINKLOCAL(&v6->sin6_addr)&&wan_if&&*wan_if)v6->sin6_scope_id=if_nametoindex(wan_if);
        *len_out=sizeof(*v6);*family_out=AF_INET6;
        inet_ntop(AF_INET6,&v6->sin6_addr,ip_out,46);rc=0;
    }
    freeaddrinfo(res);
    return rc;
}

static int is_loopback_addr(int family,const struct sockaddr_storage *addr)
{
    if(family==AF_INET) {
        const struct sockaddr_in *v4=(const struct sockaddr_in *)addr;
        return (ntohl(v4->sin_addr.s_addr)>>24)==127;
    }
    if(family==AF_INET6) {
        const struct sockaddr_in6 *v6=(const struct sockaddr_in6 *)addr;
        return IN6_IS_ADDR_LOOPBACK(&v6->sin6_addr);
    }
    return 0;
}

/* ======================== ICMP Network Monitor ======================== */
static void open_echo(vr_monitor *m,echo_target *t,const char *target,const char *wan)
{
    memset(t,0,sizeof(*t));t->fd=-1;
    if(resolve_host_addr(m,target,0,wan,&t->address,&t->address_len,&t->family,t->resolved)) {
        t->error="DNS resolution failed";return;
    }
    t->fd=socket(t->family,SOCK_RAW|SOCK_NONBLOCK|SOCK_CLOEXEC,t->family==AF_INET?IPPROTO_ICMP:IPPROTO_ICMPV6);
    if(t->fd<0){t->error="ICMP socket unavailable";return;}
    if(t->family==AF_INET6&&(!*wan||setsockopt(t->fd,SOL_SOCKET,SO_BINDTODEVICE,wan,(socklen_t)(strlen(wan)+1)))){t->error="IPv6 WAN interface unavailable";close(t->fd);t->fd=-1;return;}
    if(connect(t->fd,(struct sockaddr *)&t->address,t->address_len)){t->error="ICMP target unreachable";close(t->fd);t->fd=-1;return;}
    char random[33];if(vr_random_hex(random,16)){t->error="ICMP random unavailable";close(t->fd);t->fd=-1;return;}
    /* Request identifier plus unpredictable echoed data prevents unrelated
       traffic (including other root ping processes) from counting as replies. */
    memcpy(t->request+8,random,16);t->id=(uint16_t)vr_checksum(random,32);
    t->request[4]=(uint8_t)(t->id>>8);t->request[5]=(uint8_t)t->id;
}

static int echo_reply(echo_target *t,const uint8_t *b,size_t n)
{
    if(t->family==AF_INET){if(n<20||b[0]>>4!=4)return 0;size_t ihl=(b[0]&15)*4u;if(ihl<20||ihl>n)return 0;b+=ihl;n-=ihl;}
    return n==sizeof(t->request)&&b[0]==(t->family==AF_INET?0:129)&&b[1]==0&&
        !memcmp(b+4,t->request+4,sizeof(t->request)-4)&&
        (t->family!=AF_INET||!vr_checksum(b,n));
}

static void add_target_result_json(json_object *results,const char *target,monitor_proto proto,
                                   int family,int sent,int received,double min_ms,double avg_ms,
                                   double max_ms,const char *error)
{
    json_object *r=json_object_new_object();
    json_object_object_add(r,"target",json_object_new_string(target));
    json_object_object_add(r,"protocol",json_object_new_string(proto_name(proto)));
    json_object_object_add(r,"ip_family",json_object_new_string(family==AF_INET6?"ipv6":family==AF_INET?"ipv4":""));
    json_object_object_add(r,"sent",json_object_new_int(sent));
    json_object_object_add(r,"received",json_object_new_int(received));
    json_object_object_add(r,"loss_percent",json_object_new_double(sent>0?round2((double)(sent-received)*100.0/(double)sent):100.0));
    if(received>0) {
        json_object_object_add(r,"latency_min_ms",json_object_new_double(round2(min_ms)));
        json_object_object_add(r,"latency_avg_ms",json_object_new_double(round2(avg_ms)));
        json_object_object_add(r,"latency_max_ms",json_object_new_double(round2(max_ms)));
    } else {
        json_object_object_add(r,"error",json_object_new_string(error&&*error?error:"probe timeout"));
    }
    json_object_array_add(results,r);
}

static void run_icmp_targets(vr_monitor *m,const monitor_job *j,const char *wan_if,json_object *results)
{
    echo_target targets[TARGETS];struct pollfd fds[TARGETS];
    for(int i=0;i<j->length;i++)open_echo(m,&targets[i],j->targets[i],wan_if);
    for(int round=0;round<j->count&&!canceled(m,j);round++) {
        int waiting=0;
        for(int i=0;i<j->length;i++) {
            echo_target *t=&targets[i];t->waiting=0;if(t->fd<0)continue;
            t->sequence=(uint16_t)(round+1);t->request[0]=t->family==AF_INET?8:128;t->request[2]=t->request[3]=0;
            t->request[6]=(uint8_t)(t->sequence>>8);t->request[7]=(uint8_t)t->sequence;
            if(t->family==AF_INET){uint16_t sum=vr_checksum(t->request,sizeof(t->request));t->request[2]=(uint8_t)(sum>>8);t->request[3]=(uint8_t)sum;}
            t->sent_ms=now_ms_fine();
            if(send(t->fd,t->request,sizeof(t->request),0)==(ssize_t)sizeof(t->request)){t->waiting=1;waiting++;}else t->error="ICMP send failed";
        }
        uint64_t deadline=vr_millis()+(uint64_t)j->timeout;
        while(waiting&&!canceled(m,j)) {
            uint64_t now=vr_millis();if(now>=deadline)break;
            for(int i=0;i<j->length;i++)fds[i]=(struct pollfd){targets[i].waiting?targets[i].fd:-1,POLLIN,0};
            int delay=(int)(deadline-now);if(delay>100)delay=100;
            int rc=poll(fds,(nfds_t)j->length,delay);if(rc<0&&errno==EINTR)continue;if(rc<0)break;
            for(int i=0;i<j->length;i++)if(targets[i].waiting&&fds[i].revents) {
                echo_target *t=&targets[i];uint8_t bytes[2048];
                /* Bound draining under unsolicited ICMP traffic. */
                for(int k=0;k<16;k++){ssize_t n=recv(t->fd,bytes,sizeof(bytes),0);if(n<=0)break;if(!echo_reply(t,bytes,(size_t)n))continue;
                    double latency=now_ms_fine()-t->sent_ms;if(latency<0)latency=0;
                    if(!t->received||latency<t->min)t->min=latency;
                    if(latency>t->max)t->max=latency;
                    t->sum+=latency;t->received++;t->waiting=0;waiting--;break;}
                if(fds[i].revents&(POLLERR|POLLHUP|POLLNVAL)){if(t->waiting){t->waiting=0;waiting--;}t->error="ICMP target unreachable";}
            }
        }
    }
    for(int i=0;i<j->length;i++) {
        echo_target *t=&targets[i];if(t->fd>=0)close(t->fd);
        add_target_result_json(results,j->targets[i],PROTO_ICMP,t->family,j->count,t->received,
                               t->min,t->received?t->sum/(double)t->received:0,t->max,
                               t->error?t->error:"ICMP timeout");
    }
}

/* ======================== TCP Ping Network Monitor ======================== */
static void run_tcp_target(vr_monitor *m,const monitor_job *j,const char *target,const char *wan_if,json_object *results)
{
    char host[254],resolved[46]="";int port=0,family=0;
    struct sockaddr_storage addr;socklen_t addr_len=0;
    if(split_host_port(target,host,&port)||resolve_host_addr(m,host,port,wan_if,&addr,&addr_len,&family,resolved)) {
        add_target_result_json(results,target,PROTO_TCP,family,j->count,0,0,0,0,"TCP target resolve failed");
        return;
    }
    int received=0;double min_ms=0,max_ms=0,sum_ms=0;const char *last_err="TCP timeout";
    for(int i=0;i<j->count&&!canceled(m,j);i++) {
        int fd=socket(family,SOCK_STREAM|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
        if(fd<0){last_err="TCP socket unavailable";continue;}
        if(wan_if&&*wan_if&&!is_loopback_addr(family,&addr)) {
            (void)setsockopt(fd,SOL_SOCKET,SO_BINDTODEVICE,wan_if,(socklen_t)(strlen(wan_if)+1));
        }
        double start=now_ms_fine();
        int rc=connect(fd,(struct sockaddr *)&addr,addr_len);
        int ok=0;
        if(rc==0) {
            ok=1;
        } else if(errno==EINPROGRESS) {
            uint64_t deadline=vr_millis()+(uint64_t)j->timeout;
            while(!canceled(m,j)) {
                uint64_t now=vr_millis();if(now>=deadline){last_err="TCP timeout";break;}
                int delay=(int)(deadline-now);if(delay>100)delay=100;
                struct pollfd pfd={fd,POLLOUT,0};
                int prc=poll(&pfd,1,delay);
                if(prc<0&&errno==EINTR)continue;
                if(prc<0){last_err="TCP poll failed";break;}
                if(prc==0)continue;
                int so_err=0;socklen_t so_len=sizeof(so_err);
                if(getsockopt(fd,SOL_SOCKET,SO_ERROR,&so_err,&so_len)==0&&so_err==0){ok=1;}
                else{last_err=so_err==ECONNREFUSED?"TCP connection refused":"TCP connect failed";}
                break;
            }
        } else {
            last_err=errno==ECONNREFUSED?"TCP connection refused":"TCP connect failed";
        }
        double elapsed=now_ms_fine()-start;if(elapsed<0)elapsed=0;
        close(fd);
        if(ok) {
            if(!received||elapsed<min_ms)min_ms=elapsed;
            if(elapsed>max_ms)max_ms=elapsed;
            sum_ms+=elapsed;received++;
        }
    }
    add_target_result_json(results,target,PROTO_TCP,family,j->count,received,min_ms,received?sum_ms/(double)received:0,max_ms,last_err);
}

/* ======================== UDP Ping Network Monitor ======================== */
static size_t build_udp_payload(int port,int seq,uint8_t buf[64])
{
    if(port==53) {
        uint16_t id=(uint16_t)(0x4348+seq);
        static const uint8_t dns_tail[]={0x01,0x00,0x00,0x01,0x00,0x00,0x00,0x00,0x00,0x00,0x00,0x00,0x02,0x00,0x01};
        buf[0]=(uint8_t)(id>>8);buf[1]=(uint8_t)id;
        memcpy(buf+2,dns_tail,sizeof(dns_tail));
        return 2+sizeof(dns_tail);
    }
    if(port==123) {
        memset(buf,0,48);buf[0]=0x1b;return 48;
    }
    int n=snprintf((char *)buf,64,"CH_UDP_PING_%04d",seq);
    return n>0?(size_t)n:12;
}

static void run_udp_target(vr_monitor *m,const monitor_job *j,const char *target,const char *wan_if,json_object *results)
{
    char host[254],resolved[46]="";int port=0,family=0;
    struct sockaddr_storage addr;socklen_t addr_len=0;
    if(split_host_port(target,host,&port)||resolve_host_addr(m,host,port,wan_if,&addr,&addr_len,&family,resolved)) {
        add_target_result_json(results,target,PROTO_UDP,family,j->count,0,0,0,0,"UDP target resolve failed");
        return;
    }
    int received=0;double min_ms=0,max_ms=0,sum_ms=0;const char *last_err="UDP timeout";
    for(int i=0;i<j->count&&!canceled(m,j);i++) {
        int fd=socket(family,SOCK_DGRAM|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
        if(fd<0){last_err="UDP socket unavailable";continue;}
        if(wan_if&&*wan_if&&!is_loopback_addr(family,&addr)) {
            (void)setsockopt(fd,SOL_SOCKET,SO_BINDTODEVICE,wan_if,(socklen_t)(strlen(wan_if)+1));
        }
        if(connect(fd,(struct sockaddr *)&addr,addr_len)!=0){close(fd);last_err="UDP connect failed";continue;}
        uint8_t payload[64];size_t plen=build_udp_payload(port,i,payload);
        double start=now_ms_fine();
        if(send(fd,payload,plen,0)!=(ssize_t)plen){close(fd);last_err="UDP send failed";continue;}
        int ok=0;
        uint64_t deadline=vr_millis()+(uint64_t)j->timeout;
        while(!canceled(m,j)) {
            uint64_t now=vr_millis();if(now>=deadline){last_err="UDP timeout";break;}
            int delay=(int)(deadline-now);if(delay>100)delay=100;
            struct pollfd pfd={fd,POLLIN,0};
            int prc=poll(&pfd,1,delay);
            if(prc<0&&errno==EINTR)continue;
            if(prc<0){last_err="UDP poll failed";break;}
            if(prc==0)continue;
            uint8_t rbuf[512];
            ssize_t rn=recv(fd,rbuf,sizeof(rbuf),0);
            if(rn>=0||(rn<0&&errno==ECONNREFUSED)){ok=1;}
            else{last_err="UDP recv failed";}
            break;
        }
        double elapsed=now_ms_fine()-start;if(elapsed<0)elapsed=0;
        close(fd);
        if(ok) {
            if(!received||elapsed<min_ms)min_ms=elapsed;
            if(elapsed>max_ms)max_ms=elapsed;
            sum_ms+=elapsed;received++;
        }
    }
    add_target_result_json(results,target,PROTO_UDP,family,j->count,received,min_ms,received?sum_ms/(double)received:0,max_ms,last_err);
}

/* ======================== HTTP Ping Network Monitor ======================== */
typedef struct {vr_monitor *m;const monitor_job *j;} http_cancel_ctx;
static size_t http_discard_cb(char *ptr,size_t size,size_t nmemb,void *userdata)
{(void)ptr;(void)userdata;return size*nmemb;}
static int http_progress_cb(void *clientp,curl_off_t a,curl_off_t b,curl_off_t c,curl_off_t d)
{(void)a;(void)b;(void)c;(void)d;http_cancel_ctx *ctx=clientp;return canceled(ctx->m,ctx->j);}

static int extract_url_host_port(const char *url,char host[254],int *port_out)
{
    int is_https=!strncasecmp(url,"https://",8);
    const char *authority=strstr(url,"://");if(!authority)return -1;
    authority+=3;
    const char *slash=strpbrk(authority,"/?#");
    size_t len=slash?(size_t)(slash-authority):strlen(authority);
    if(len==0||len>=254)return -1;
    char auth[254];memcpy(auth,authority,len);auth[len]=0;
    if(auth[0]=='[') {
        const char *close=strchr(auth+1,']');if(!close)return -1;
        if(close[1]==':')return split_host_port(auth,host,port_out);
        size_t hl=(size_t)(close-(auth+1));if(!hl||hl>=254)return -1;
        memcpy(host,auth+1,hl);host[hl]=0;*port_out=is_https?443:80;return 0;
    }
    if(strchr(auth,':'))return split_host_port(auth,host,port_out);
    if(vr_copy(host,254,auth))return -1;
    *port_out=is_https?443:80;return 0;
}

static void run_http_target(vr_monitor *m,const monitor_job *j,const char *target,const char *wan_if,json_object *results)
{
    CURL *curl=curl_easy_init();
    if(!curl){add_target_result_json(results,target,PROTO_HTTP,0,j->count,0,0,0,0,"curl unavailable");return;}
    char host[254]="",resolved4[16]="";int port=0,family=0;
    struct curl_slist *resolve_list=NULL;
    if(!extract_url_host_port(target,host,&port)) {
        uint8_t ip[16];
        if(inet_pton(AF_INET,host,ip)==1)family=AF_INET;
        else if(inet_pton(AF_INET6,host,ip)==1)family=AF_INET6;
        else if(m&&m->engine&&!vr_resolve_config4(host,&m->engine->config,wan_if?wan_if:"",resolved4)) {
            char entry[320];
            if(snprintf(entry,sizeof(entry),"%s:%d:%s",host,port,resolved4)<(int)sizeof(entry)) {
                resolve_list=curl_slist_append(NULL,entry);
                family=AF_INET;
            }
        }
    }
    http_cancel_ctx cctx={m,j};
    curl_easy_setopt(curl,CURLOPT_URL,target);
    curl_easy_setopt(curl,CURLOPT_PROXY,"");
    if(wan_if&&*wan_if&&strcmp(wan_if,"lo")!=0&&strcmp(host,"127.0.0.1")!=0&&strcmp(host,"::1")!=0) {
        curl_easy_setopt(curl,CURLOPT_INTERFACE,wan_if);
    }
    if(resolve_list)curl_easy_setopt(curl,CURLOPT_RESOLVE,resolve_list);
    curl_easy_setopt(curl,CURLOPT_SSL_VERIFYPEER,0L);
    curl_easy_setopt(curl,CURLOPT_SSL_VERIFYHOST,0L);
    curl_easy_setopt(curl,CURLOPT_FOLLOWLOCATION,0L);
    curl_easy_setopt(curl,CURLOPT_FORBID_REUSE,1L);
    curl_easy_setopt(curl,CURLOPT_FRESH_CONNECT,1L);
    curl_easy_setopt(curl,CURLOPT_USERAGENT,"CloudHelper-Probe/1.0");
    curl_easy_setopt(curl,CURLOPT_CONNECTTIMEOUT_MS,(long)j->timeout);
    curl_easy_setopt(curl,CURLOPT_TIMEOUT_MS,(long)j->timeout);
    curl_easy_setopt(curl,CURLOPT_NOSIGNAL,1L);
    curl_easy_setopt(curl,CURLOPT_WRITEFUNCTION,http_discard_cb);
    curl_easy_setopt(curl,CURLOPT_NOPROGRESS,0L);
    curl_easy_setopt(curl,CURLOPT_XFERINFOFUNCTION,http_progress_cb);
    curl_easy_setopt(curl,CURLOPT_XFERINFODATA,&cctx);

    int received=0,use_get=0;double min_ms=0,max_ms=0,sum_ms=0;
    char err_buf[96]="HTTP timeout";
    for(int i=0;i<j->count&&!canceled(m,j);i++) {
        if(!use_get){curl_easy_setopt(curl,CURLOPT_NOBODY,1L);}
        else{curl_easy_setopt(curl,CURLOPT_NOBODY,0L);curl_easy_setopt(curl,CURLOPT_HTTPGET,1L);}
        double start=now_ms_fine();
        CURLcode rc=curl_easy_perform(curl);
        double elapsed=now_ms_fine()-start;if(elapsed<0)elapsed=0;
        long status=0;curl_easy_getinfo(curl,CURLINFO_RESPONSE_CODE,&status);
        if(rc==CURLE_OK&&!use_get&&(status==405||status==501)) {
            use_get=1;
            curl_easy_setopt(curl,CURLOPT_NOBODY,0L);curl_easy_setopt(curl,CURLOPT_HTTPGET,1L);
            start=now_ms_fine();rc=curl_easy_perform(curl);
            elapsed=now_ms_fine()-start;if(elapsed<0)elapsed=0;
            status=0;curl_easy_getinfo(curl,CURLINFO_RESPONSE_CODE,&status);
        }
        char *primary_ip=NULL;
        if(family==0&&curl_easy_getinfo(curl,CURLINFO_PRIMARY_IP,&primary_ip)==CURLE_OK&&primary_ip&&*primary_ip) {
            family=strchr(primary_ip,':')?AF_INET6:AF_INET;
        }
        if(rc!=CURLE_OK){vr_copy(err_buf,sizeof(err_buf),curl_easy_strerror(rc));continue;}
        if(status>=500){snprintf(err_buf,sizeof(err_buf),"HTTP %ld",status);continue;}
        if(!received||elapsed<min_ms)min_ms=elapsed;
        if(elapsed>max_ms)max_ms=elapsed;
        sum_ms+=elapsed;received++;
    }
    if(resolve_list)curl_slist_free_all(resolve_list);
    curl_easy_cleanup(curl);
    add_target_result_json(results,target,PROTO_HTTP,family,j->count,received,min_ms,received?sum_ms/(double)received:0,max_ms,err_buf);
}

static json_object *run_job(vr_monitor *m,const monitor_job *j)
{
    char started[32];timestamp(started);
    vr_addresses addresses=vr_engine_addresses(m->engine);
    json_object *o=json_object_new_object(),*results=json_object_new_array();
    json_object_object_add(o,"type",json_object_new_string("network_monitor_result"));
    json_object_object_add(o,"node_id",json_object_new_string(m->engine->config.node_id));
    json_object_object_add(o,"ok",json_object_new_boolean(1));
    json_object_object_add(o,"count",json_object_new_int(j->count));
    json_object_object_add(o,"timeout_ms",json_object_new_int(j->timeout));
    if(*j->id){json_object_object_add(o,"task_id",json_object_new_string(j->id));json_object_object_add(o,"cycle_sec",json_object_new_int(j->cycle));}
    if(*j->request)json_object_object_add(o,"request_id",json_object_new_string(j->request));

    if(j->proto==PROTO_ICMP) {
        run_icmp_targets(m,j,addresses.wan_if,results);
    } else if(j->proto==PROTO_TCP) {
        for(int i=0;i<j->length&&!canceled(m,j);i++)run_tcp_target(m,j,j->targets[i],addresses.wan_if,results);
    } else if(j->proto==PROTO_UDP) {
        for(int i=0;i<j->length&&!canceled(m,j);i++)run_udp_target(m,j,j->targets[i],addresses.wan_if,results);
    } else {
        for(int i=0;i<j->length&&!canceled(m,j);i++)run_http_target(m,j,j->targets[i],addresses.wan_if,results);
    }

    json_object_object_add(o,"results",results);
    json_object_object_add(o,"started_at",json_object_new_string(started));
    timestamp(started);
    json_object_object_add(o,"timestamp",json_object_new_string(started));
    json_object_object_add(o,"finished_at",json_object_new_string(started));
    return o;
}

/* ======================== Route Probe (Pure C Raw ICMP/ICMPv6 TTL) ======================== */
static int match_route_icmp_reply(int family,const uint8_t *buf,size_t n,
                                  uint16_t probe_id,uint16_t expected_seq,int *reached_out)
{
    *reached_out=0;
    if(family==AF_INET) {
        if(n<20||(buf[0]>>4)!=4)return 0;
        size_t ihl=(size_t)(buf[0]&0x0f)*4u;
        if(ihl<20||ihl+8>n)return 0;
        const uint8_t *icmp=buf+ihl;size_t ilen=n-ihl;
        uint8_t type=icmp[0],code=icmp[1];
        if(type==0&&code==0) {
            uint16_t id=(uint16_t)((icmp[4]<<8)|icmp[5]);
            uint16_t seq=(uint16_t)((icmp[6]<<8)|icmp[7]);
            if(id==probe_id&&seq==expected_seq){*reached_out=1;return 1;}
            return 0;
        }
        if(type==11||type==3) {
            if(ilen<8+20+8)return 0;
            const uint8_t *inner=icmp+8;size_t inner_len=ilen-8;
            if((inner[0]>>4)!=4||inner[9]!=IPPROTO_ICMP)return 0;
            size_t inner_ihl=(size_t)(inner[0]&0x0f)*4u;
            if(inner_ihl<20||inner_ihl+8>inner_len)return 0;
            const uint8_t *orig=inner+inner_ihl;
            if(orig[0]!=8)return 0;
            uint16_t id=(uint16_t)((orig[4]<<8)|orig[5]);
            uint16_t seq=(uint16_t)((orig[6]<<8)|orig[7]);
            if(id==probe_id&&seq==expected_seq){*reached_out=(type==3)?1:0;return 1;}
        }
        return 0;
    }
    if(family==AF_INET6) {
        if(n<8)return 0;
        uint8_t type=buf[0],code=buf[1];
        if(type==129&&code==0) {
            uint16_t id=(uint16_t)((buf[4]<<8)|buf[5]);
            uint16_t seq=(uint16_t)((buf[6]<<8)|buf[7]);
            if(id==probe_id&&seq==expected_seq){*reached_out=1;return 1;}
            return 0;
        }
        if(type==3||type==1) {
            if(n<8+40+8)return 0;
            const uint8_t *inner=buf+8;
            if((inner[0]>>4)!=6||inner[6]!=IPPROTO_ICMPV6)return 0;
            const uint8_t *orig=inner+40;
            if(orig[0]!=128)return 0;
            uint16_t id=(uint16_t)((orig[4]<<8)|orig[5]);
            uint16_t seq=(uint16_t)((orig[6]<<8)|orig[7]);
            if(id==probe_id&&seq==expected_seq){*reached_out=(type==1)?1:0;return 1;}
        }
    }
    return 0;
}

static json_object *run_route_probe_job(vr_monitor *m,const route_job *j)
{
    char started[32];timestamp(started);
    vr_addresses addresses=vr_engine_addresses(m->engine);
    json_object *o=json_object_new_object();
    json_object_object_add(o,"type",json_object_new_string("route_probe_result"));
    json_object_object_add(o,"node_id",json_object_new_string(m->engine->config.node_id));
    json_object_object_add(o,"target",json_object_new_string(j->target));
    json_object_object_add(o,"method",json_object_new_string("icmp-ttl"));
    json_object_object_add(o,"max_hops",json_object_new_int(j->max_hops));
    json_object_object_add(o,"timeout_ms",json_object_new_int(j->timeout));
    if(*j->id){json_object_object_add(o,"task_id",json_object_new_string(j->id));json_object_object_add(o,"cycle_sec",json_object_new_int(j->cycle));}
    if(*j->request)json_object_object_add(o,"request_id",json_object_new_string(j->request));

    struct sockaddr_storage dest;socklen_t dest_len=0;int family=0;char resolved_ip[46]="";
    if(resolve_host_addr(m,j->target,0,addresses.wan_if,&dest,&dest_len,&family,resolved_ip)) {
        json_object_object_add(o,"ok",json_object_new_boolean(0));
        json_object_object_add(o,"reached",json_object_new_boolean(0));
        json_object_object_add(o,"hop_count",json_object_new_int(0));
        json_object_object_add(o,"total_latency_ms",json_object_new_double(-1.0));
        json_object_object_add(o,"error",json_object_new_string("DNS resolution failed"));
        json_object_object_add(o,"started_at",json_object_new_string(started));
        timestamp(started);
        json_object_object_add(o,"timestamp",json_object_new_string(started));
        json_object_object_add(o,"finished_at",json_object_new_string(started));
        return o;
    }
    json_object_object_add(o,"resolved_ip",json_object_new_string(resolved_ip));
    json_object_object_add(o,"ip_family",json_object_new_string(family==AF_INET6?"ipv6":"ipv4"));

    int fd=socket(family,SOCK_RAW|SOCK_NONBLOCK|SOCK_CLOEXEC,family==AF_INET?IPPROTO_ICMP:IPPROTO_ICMPV6);
    if(fd<0) {
        json_object_object_add(o,"ok",json_object_new_boolean(0));
        json_object_object_add(o,"reached",json_object_new_boolean(0));
        json_object_object_add(o,"hop_count",json_object_new_int(0));
        json_object_object_add(o,"total_latency_ms",json_object_new_double(-1.0));
        json_object_object_add(o,"error",json_object_new_string("ICMP raw socket unavailable"));
        json_object_object_add(o,"started_at",json_object_new_string(started));
        timestamp(started);
        json_object_object_add(o,"timestamp",json_object_new_string(started));
        json_object_object_add(o,"finished_at",json_object_new_string(started));
        return o;
    }
    if(family==AF_INET6) {
        if(!*addresses.wan_if||setsockopt(fd,SOL_SOCKET,SO_BINDTODEVICE,addresses.wan_if,(socklen_t)(strlen(addresses.wan_if)+1))) {
            close(fd);
            json_object_object_add(o,"ok",json_object_new_boolean(0));
            json_object_object_add(o,"reached",json_object_new_boolean(0));
            json_object_object_add(o,"hop_count",json_object_new_int(0));
            json_object_object_add(o,"total_latency_ms",json_object_new_double(-1.0));
            json_object_object_add(o,"error",json_object_new_string("IPv6 WAN interface unavailable"));
            json_object_object_add(o,"started_at",json_object_new_string(started));
            timestamp(started);
            json_object_object_add(o,"timestamp",json_object_new_string(started));
            json_object_object_add(o,"finished_at",json_object_new_string(started));
            return o;
        }
    } else if(*addresses.wan_if&&!is_loopback_addr(family,&dest)) {
        (void)setsockopt(fd,SOL_SOCKET,SO_BINDTODEVICE,addresses.wan_if,(socklen_t)(strlen(addresses.wan_if)+1));
    }

    char random[33];uint16_t probe_id=0x4348;
    if(!vr_random_hex(random,16))probe_id=(uint16_t)vr_checksum(random,32);

    route_hop *hops=calloc(ROUTE_MAX_HOPS_CAP,sizeof(*hops));
    int hop_count=0,reached=0,consec_timeouts=0;
    const char *run_err=NULL;

    if(!hops) {
        run_err="out of memory";
    } else {
        uint8_t pkt[24];
        memset(pkt,0,sizeof(pkt));
        memcpy(pkt+8,random,16);
        pkt[4]=(uint8_t)(probe_id>>8);pkt[5]=(uint8_t)probe_id;

        for(int ttl=1;ttl<=j->max_hops&&!route_canceled(m,j);ttl++) {
            int set_rc=(family==AF_INET)
                ? setsockopt(fd,IPPROTO_IP,IP_TTL,&ttl,sizeof(ttl))
                : setsockopt(fd,IPPROTO_IPV6,IPV6_UNICAST_HOPS,&ttl,sizeof(ttl));
            if(set_rc!=0){run_err="failed to set TTL";break;}

            route_hop *h=&hops[hop_count];
            h->hop=ttl;h->timeout=1;h->latency_ms=-1.0;h->loss_percent=100.0;
            int hop_reached=0;

            for(int p=0;p<ROUTE_PROBES_PER_HOP&&!route_canceled(m,j);p++) {
                uint16_t seq=(uint16_t)((ttl<<4)|p);
                pkt[0]=(uint8_t)(family==AF_INET?8:128);pkt[1]=0;pkt[2]=0;pkt[3]=0;
                pkt[6]=(uint8_t)(seq>>8);pkt[7]=(uint8_t)seq;
                if(family==AF_INET){uint16_t sum=vr_checksum(pkt,sizeof(pkt));pkt[2]=(uint8_t)(sum>>8);pkt[3]=(uint8_t)sum;}

                double sent=now_ms_fine();
                if(sendto(fd,pkt,sizeof(pkt),0,(struct sockaddr *)&dest,dest_len)!=(ssize_t)sizeof(pkt)) {
                    continue;
                }
                uint64_t deadline=vr_millis()+(uint64_t)j->timeout;
                int matched=0;
                while(!matched&&!route_canceled(m,j)) {
                    uint64_t now=vr_millis();if(now>=deadline)break;
                    int delay=(int)(deadline-now);if(delay>50)delay=50;
                    struct pollfd pfd={fd,POLLIN,0};
                    int prc=poll(&pfd,1,delay);
                    if(prc<0&&errno==EINTR)continue;
                    if(prc<=0)continue;
                    for(int k=0;k<16;k++) {
                        uint8_t rbuf[1500];struct sockaddr_storage from;socklen_t from_len=sizeof(from);
                        ssize_t rn=recvfrom(fd,rbuf,sizeof(rbuf),0,(struct sockaddr *)&from,&from_len);
                        if(rn<=0)break;
                        int is_dest=0;
                        if(!match_route_icmp_reply(family,rbuf,(size_t)rn,probe_id,seq,&is_dest))continue;
                        double rtt=now_ms_fine()-sent;if(rtt<0)rtt=0;
                        char src_ip[46]="";
                        if(family==AF_INET)inet_ntop(AF_INET,&((struct sockaddr_in *)&from)->sin_addr,src_ip,sizeof(src_ip));
                        else inet_ntop(AF_INET6,&((struct sockaddr_in6 *)&from)->sin6_addr,src_ip,sizeof(src_ip));
                        if(!h->ip[0]&&src_ip[0])vr_copy(h->ip,sizeof(h->ip),src_ip);
                        if(h->received<ROUTE_PROBES_PER_HOP)h->latencies[h->received]=round2(rtt);
                        h->received++;h->timeout=0;
                        if(is_dest||!strcmp(src_ip,resolved_ip))hop_reached=1;
                        matched=1;break;
                    }
                }
            }

            if(h->received>0) {
                double sum=0;for(int p=0;p<h->received;p++)sum+=h->latencies[p];
                h->latency_ms=round2(sum/(double)h->received);
                h->loss_percent=round2((double)(ROUTE_PROBES_PER_HOP-h->received)*100.0/(double)ROUTE_PROBES_PER_HOP);
                consec_timeouts=0;
            } else {
                consec_timeouts++;
            }
            hop_count++;
            if(hop_reached){reached=1;break;}
            if(consec_timeouts>=5)break;
        }
    }
    close(fd);

    /* Trim excessive trailing timeouts when destination was not reached. */
    if(!reached&&hops&&hop_count>0) {
        int last_ok=-1;
        for(int i=hop_count-1;i>=0;i--)if(!hops[i].timeout&&hops[i].ip[0]){last_ok=i;break;}
        if(last_ok>=0&&last_ok+4<hop_count)hop_count=last_ok+4;
        else if(last_ok<0&&hop_count>5)hop_count=5;
    }

    double total_latency=-1.0;
    if(hops&&hop_count>0) {
        for(int i=hop_count-1;i>=0;i--) {
            if(!hops[i].timeout&&hops[i].latency_ms>=0){total_latency=hops[i].latency_ms;break;}
        }
    }

    json_object *hops_arr=json_object_new_array();
    for(int i=0;hops&&i<hop_count;i++) {
        json_object *ho=json_object_new_object();
        json_object_object_add(ho,"hop",json_object_new_int(hops[i].hop));
        if(hops[i].ip[0])json_object_object_add(ho,"ip",json_object_new_string(hops[i].ip));
        json_object_object_add(ho,"timeout",json_object_new_boolean(hops[i].timeout));
        json_object_object_add(ho,"latency_ms",json_object_new_double(hops[i].latency_ms));
        json_object_object_add(ho,"loss_percent",json_object_new_double(hops[i].loss_percent));
        if(hops[i].received>0) {
            json_object *lats=json_object_new_array();
            for(int p=0;p<hops[i].received;p++)json_object_array_add(lats,json_object_new_double(hops[i].latencies[p]));
            json_object_object_add(ho,"latencies_ms",lats);
        }
        json_object_array_add(hops_arr,ho);
    }
    free(hops);

    json_object_object_add(o,"hops",hops_arr);
    json_object_object_add(o,"hop_count",json_object_new_int(hop_count));
    json_object_object_add(o,"reached",json_object_new_boolean(reached));
    json_object_object_add(o,"total_latency_ms",json_object_new_double(total_latency));
    json_object_object_add(o,"ok",json_object_new_boolean(hop_count>0&&!run_err));
    if(run_err)json_object_object_add(o,"error",json_object_new_string(run_err));
    json_object_object_add(o,"started_at",json_object_new_string(started));
    timestamp(started);
    json_object_object_add(o,"timestamp",json_object_new_string(started));
    json_object_object_add(o,"finished_at",json_object_new_string(started));
    return o;
}

/* ======================== Worker & Lifecycle ======================== */
static void *worker(void *arg)
{
    vr_monitor *m=arg;
    for(;;) {
        monitor_job net_job;route_job rp_job;
        int have_net=0,have_route=0;
        pthread_mutex_lock(&m->mutex);
        if(m->stop){pthread_mutex_unlock(&m->mutex);break;}
        if(m->once_count) {
            net_job=m->once[0];m->once_count--;
            memmove(m->once,m->once+1,m->once_count*sizeof(net_job));
            have_net=1;
        } else if(m->route_once_count) {
            rp_job=m->route_once[0];m->route_once_count--;
            memmove(m->route_once,m->route_once+1,m->route_once_count*sizeof(rp_job));
            have_route=1;
        } else {
            uint64_t now=vr_millis();
            size_t first_net=m->count;
            for(size_t i=0;i<m->count;i++)if(m->tasks[i].due<=now&&(first_net==m->count||m->tasks[i].due<m->tasks[first_net].due))first_net=i;
            if(first_net<m->count) {
                net_job=m->tasks[first_net];m->tasks[first_net].due=now+(uint64_t)net_job.cycle*1000;
                have_net=1;
            } else {
                size_t first_rp=m->route_count;
                for(size_t i=0;i<m->route_count;i++)if(m->route_tasks[i].due<=now&&(first_rp==m->route_count||m->route_tasks[i].due<m->route_tasks[first_rp].due))first_rp=i;
                if(first_rp<m->route_count) {
                    rp_job=m->route_tasks[first_rp];m->route_tasks[first_rp].due=now+(uint64_t)rp_job.cycle*1000;
                    have_route=1;
                }
            }
        }
        pthread_mutex_unlock(&m->mutex);
        if(have_net) {
            json_object *o=run_job(m,&net_job);
            if(!canceled(m,&net_job))put_result(m,o);
            json_object_put(o);
        } else if(have_route) {
            json_object *o=run_route_probe_job(m,&rp_job);
            if(!route_canceled(m,&rp_job))put_result(m,o);
            json_object_put(o);
        } else {
            poll(NULL,0,50);
        }
    }
    return NULL;
}

int vr_monitor_start(vr_engine *e)
{
    vr_monitor *m=calloc(1,sizeof(*m));if(!m)return -1;m->engine=e;pthread_mutex_init(&m->mutex,NULL);
    pthread_attr_t attr;pthread_attr_init(&attr);pthread_attr_setstacksize(&attr,128*1024);
    int rc=pthread_create(&m->thread,&attr,worker,m);pthread_attr_destroy(&attr);
    if(rc){pthread_mutex_destroy(&m->mutex);free(m);return -1;}e->monitor=m;return 0;
}

void vr_monitor_stop(vr_engine *e)
{
    vr_monitor *m=e->monitor;if(!m)return;
    pthread_mutex_lock(&m->mutex);m->stop=1;pthread_mutex_unlock(&m->mutex);pthread_join(m->thread,NULL);
    for(size_t i=0;i<RESULTS;i++)free(m->results[i]);
    pthread_mutex_destroy(&m->mutex);free(m);e->monitor=NULL;
}

void vr_monitor_submit(vr_engine *e,json_object *message)
{
    vr_monitor *m=e->monitor;if(!m)return;
    const char *type=vr_string(message,"type");
    if(!strcmp(type,"network_monitor_tasks")) {
        json_object *tasks=vr_member(message,"tasks");if(tasks&&!json_object_is_type(tasks,json_type_array))return;
        /* Empty controller snapshots may omit tasks (Go omitempty). Stock
           json-c dereferences NULL here; treat omitted/null as an empty list. */
        size_t n=tasks?(size_t)json_object_array_length(tasks):0;
        if(n>TASKS){vr_service_log(e->service,"ping","Too many network monitor tasks (maximum 32)");return;}
        monitor_job *next=calloc(TASKS,sizeof(*next));if(!next)return;size_t count=0;int valid=1;
        for(size_t i=0;i<n;i++) {
            json_object *task=json_object_array_get_idx(tasks,i);
            if(!json_object_get_boolean(vr_member(task,"enabled")))continue;
            if(parse_job(task,&next[count],1)){valid=0;break;}
            int duplicate=0;for(size_t j=0;j<count;j++)if(!strcmp(next[j].id,next[count].id))duplicate=1;
            if(!duplicate)count++;
        }
        if(valid) {
            pthread_mutex_lock(&m->mutex);m->revision++;
            for(size_t i=0;i<count;i++) {
                next[i].revision=m->revision;
                for(size_t k=0;k<m->count;k++) {
                    if(!strcmp(next[i].id,m->tasks[k].id)&&next[i].proto==m->tasks[k].proto&&
                       !memcmp(next[i].targets,m->tasks[k].targets,sizeof(next[i].targets))&&
                       next[i].length==m->tasks[k].length&&next[i].count==m->tasks[k].count&&
                       next[i].timeout==m->tasks[k].timeout&&next[i].cycle==m->tasks[k].cycle) {
                        next[i].due=m->tasks[k].due;
                    }
                }
            }
            memcpy(m->tasks,next,count*sizeof(*next));m->count=count;pthread_mutex_unlock(&m->mutex);
        } else {
            vr_service_log(e->service,"ping","Invalid network monitor tasks; retaining current tasks");
        }
        free(next);
    } else if(!strcmp(type,"route_probe_tasks")) {
        json_object *tasks=vr_member(message,"route_probe_tasks");
        if(tasks&&!json_object_is_type(tasks,json_type_array))return;
        size_t n=tasks?(size_t)json_object_array_length(tasks):0;
        if(n>ROUTE_TASKS){vr_service_log(e->service,"ping","Too many route probe tasks (maximum 32)");return;}
        route_job *next=calloc(ROUTE_TASKS,sizeof(*next));if(!next)return;size_t count=0;int valid=1;
        for(size_t i=0;i<n;i++) {
            json_object *task=json_object_array_get_idx(tasks,i);
            if(!json_object_get_boolean(vr_member(task,"enabled")))continue;
            if(parse_route_job(task,&next[count],1)){valid=0;break;}
            int duplicate=0;for(size_t j=0;j<count;j++)if(!strcmp(next[j].id,next[count].id))duplicate=1;
            if(!duplicate)count++;
        }
        if(valid) {
            pthread_mutex_lock(&m->mutex);m->route_revision++;
            for(size_t i=0;i<count;i++) {
                next[i].revision=m->route_revision;
                for(size_t k=0;k<m->route_count;k++) {
                    if(!strcmp(next[i].id,m->route_tasks[k].id)&&!strcmp(next[i].target,m->route_tasks[k].target)&&
                       next[i].max_hops==m->route_tasks[k].max_hops&&next[i].timeout==m->route_tasks[k].timeout&&
                       next[i].cycle==m->route_tasks[k].cycle) {
                        next[i].due=m->route_tasks[k].due;
                    }
                }
            }
            memcpy(m->route_tasks,next,count*sizeof(*next));m->route_count=count;pthread_mutex_unlock(&m->mutex);
        } else {
            vr_service_log(e->service,"ping","Invalid route probe tasks; retaining current tasks");
        }
        free(next);
    } else if(!strcmp(type,"route_probe_test")) {
        route_job job;const char *error=NULL;
        if(parse_route_job(message,&job,0))error="invalid route probe request";
        else {
            pthread_mutex_lock(&m->mutex);
            if(m->route_once_count<4)m->route_once[m->route_once_count++]=job;
            else error="route probe busy";
            pthread_mutex_unlock(&m->mutex);
        }
        if(error) {
            json_object *o=json_object_new_object();
            json_object_object_add(o,"type",json_object_new_string("route_probe_result"));
            json_object_object_add(o,"node_id",json_object_new_string(e->config.node_id));
            json_object_object_add(o,"request_id",json_object_new_string(vr_string(message,"request_id")));
            if(*vr_string(message,"task_id"))json_object_object_add(o,"task_id",json_object_new_string(vr_string(message,"task_id")));
            json_object_object_add(o,"target",json_object_new_string(vr_string(message,"target")));
            json_object_object_add(o,"ok",json_object_new_boolean(0));
            json_object_object_add(o,"reached",json_object_new_boolean(0));
            json_object_object_add(o,"hop_count",json_object_new_int(0));
            json_object_object_add(o,"total_latency_ms",json_object_new_double(-1.0));
            json_object_object_add(o,"error",json_object_new_string(error));
            char tbuf[32];timestamp(tbuf);json_object_object_add(o,"timestamp",json_object_new_string(tbuf));
            put_result(m,o);json_object_put(o);
        }
    } else {
        monitor_job job;const char *error=NULL;
        if(parse_job(message,&job,0))error="invalid network monitor request";
        else {
            pthread_mutex_lock(&m->mutex);
            if(m->once_count<4)m->once[m->once_count++]=job;
            else error="network monitor busy";
            pthread_mutex_unlock(&m->mutex);
        }
        if(error) {
            json_object *o=json_object_new_object();
            json_object_object_add(o,"type",json_object_new_string("network_monitor_result"));
            json_object_object_add(o,"node_id",json_object_new_string(e->config.node_id));
            json_object_object_add(o,"request_id",json_object_new_string(vr_string(message,"request_id")));
            json_object_object_add(o,"ok",json_object_new_boolean(0));
            json_object_object_add(o,"error",json_object_new_string(error));
            char tbuf[32];timestamp(tbuf);json_object_object_add(o,"timestamp",json_object_new_string(tbuf));
            put_result(m,o);json_object_put(o);
        }
    }
}

char *vr_monitor_take(vr_engine *e)
{
    vr_monitor *m=e->monitor;if(!m)return NULL;char *wire=NULL;pthread_mutex_lock(&m->mutex);
    if(m->length){wire=m->results[m->head];m->results[m->head]=NULL;m->head=(m->head+1)%RESULTS;m->length--;}
    pthread_mutex_unlock(&m->mutex);return wire;
}
