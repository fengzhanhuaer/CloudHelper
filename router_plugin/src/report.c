#define _GNU_SOURCE
#include "platform.h"
#include <arpa/inet.h>
#include <dirent.h>
#include <errno.h>
#include <ifaddrs.h>
#include <net/if.h>
#include <inttypes.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/sysinfo.h>
#include <time.h>

int vr_public_ip(const char *text,int family,char *out,size_t cap)
{
    char value[64];size_t n=strcspn(text," \t\r\n");
    if(!n||n>=sizeof(value))return -1;
    for(const char *p=text+n;*p;p++)if(*p!=' '&&*p!='\t'&&*p!='\r'&&*p!='\n')return -1;
    memcpy(value,text,n);value[n]=0;uint8_t b[16];
    if(inet_pton(family,value,b)!=1)return -1;
    if(family==AF_INET) {
        if(!b[0]||b[0]==10||b[0]==127||b[0]>=224||(b[0]==169&&b[1]==254)||
           (b[0]==172&&b[1]>=16&&b[1]<=31)||(b[0]==192&&b[1]==168)||
           (b[0]==100&&b[1]>=64&&b[1]<=127)||(b[0]==198&&(b[1]==18||b[1]==19)))return -1;
    } else if(family!=AF_INET6||(b[0]&0xe0)!=0x20)return -1;
    return inet_ntop(family,b,out,(socklen_t)cap)?0:-1;
}
static void add_ip(json_object *list,const char *ip)
{
    if(!*ip)return;
    for(size_t i=0;i<(size_t)json_object_array_length(list);i++)if(!strcmp(json_object_get_string(json_object_array_get_idx(list,i)),ip))return;
    json_object_array_add(list,json_object_new_string(ip));
}
int vr_report_addresses(json_object *o,const char *public4,const char *public6)
{
    json_object *v4=vr_member(o,"ipv4"),*v6=json_object_new_array();int has6=0;struct ifaddrs *addresses=NULL;
    if(!getifaddrs(&addresses)) {
        for(struct ifaddrs *a=addresses;a;a=a->ifa_next) {
            if(!a->ifa_addr||!(a->ifa_flags&IFF_UP)||(a->ifa_flags&IFF_LOOPBACK)||!strncmp(a->ifa_name,"chvr",4))continue;
            char ip[46];int family=a->ifa_addr->sa_family;
            if(family==AF_INET6) {
                struct sockaddr_in6 *sa=(struct sockaddr_in6 *)a->ifa_addr;
                if(inet_ntop(family,&sa->sin6_addr,ip,sizeof(ip))&&!vr_public_ip(ip,family,ip,sizeof(ip))){add_ip(v6,ip);has6=1;}
            }
        }
        freeifaddrs(addresses);
    }
    char ip[46];if(!vr_public_ip(public4,AF_INET,ip,sizeof(ip)))add_ip(v4,ip);
    if(has6&&!vr_public_ip(public6,AF_INET6,ip,sizeof(ip)))add_ip(v6,ip);
    json_object_object_add(o,"ipv6",v6);return has6;
}

static int counter(const char *root,const char *iface,const char *key,uint64_t *value)
{
    if(!*iface)return -1;
    for(const char *p=iface;*p;p++)if(!((*p>='a'&&*p<='z')||(*p>='A'&&*p<='Z')||(*p>='0'&&*p<='9')||*p=='_'||*p=='-'||*p=='.'))return -1;
    char path[512];if(snprintf(path,sizeof(path),"%s/%s/statistics/%s_bytes",root,iface,key)>=(int)sizeof(path))return -1;
    FILE *f=fopen(path,"r");if(!f)return -1;char tail;int ok=fscanf(f,"%" SCNu64 " %c",value,&tail)==1;fclose(f);return ok?0:-1;
}
int vr_cpu_sample(const char *stat_path,vr_cpu_sampler *s,double *percent)
{
    if(!stat_path||!s)return -1;
    FILE *f=fopen(stat_path,"r");if(!f)return -1;
    char line[512];char *ok=fgets(line,sizeof(line),f);fclose(f);
    if(!ok||strncmp(line,"cpu",3)||(line[3]!=' '&&line[3]!='\t'))return -1;
    uint64_t vals[16];size_t count=0;const char *p=line+3;
    while(*p&&count<16) {
        while(*p==' '||*p=='\t')p++;
        if(!*p||*p=='\r'||*p=='\n')break;
        char *end=NULL;errno=0;unsigned long long v=strtoull(p,&end,10);
        if(errno||end==p||(*end&&*end!=' '&&*end!='\t'&&*end!='\r'&&*end!='\n'))return -1;
        vals[count++]=(uint64_t)v;p=end;
    }
    if(count<4)return -1;
    uint64_t total=0;for(size_t i=0;i<count;i++)total+=vals[i];
    uint64_t idle=vals[3]+(count>4?vals[4]:0);
    if(!s->has_prev){s->total=total;s->idle=idle;s->has_prev=1;return 1;}
    if(total<=s->total||idle<s->idle){if(total<s->total||idle<s->idle){s->total=total;s->idle=idle;}return 1;}
    uint64_t dt=total-s->total,di=idle-s->idle;s->total=total;s->idle=idle;
    if(di>dt)return 1;
    double pct=(double)(dt-di)*100.0/(double)dt;
    if(pct<0.0)pct=0.0;
    if(pct>100.0)pct=100.0;
    pct=(double)((int)(pct*10.0+0.5))/10.0;
    if(percent)*percent=pct;
    return 0;
}

typedef struct {
    uint64_t prev_rx, prev_tx;
    int64_t prev_ms;
    int has_prev;
    uint64_t last_rx_bps, last_tx_bps;
    int has_rate;
} vr_net_rate_sampler;

static int64_t vr_monotonic_ms(void)
{
    struct timespec ts;
    if(clock_gettime(CLOCK_MONOTONIC,&ts)!=0)return 0;
    return (int64_t)ts.tv_sec*1000LL+(int64_t)(ts.tv_nsec/1000000L);
}

static int vr_net_rate_sample(vr_net_rate_sampler *s,uint64_t rx,uint64_t tx,int available,int64_t now_ms,uint64_t *rx_bps,uint64_t *tx_bps)
{
    if(!s||!available||now_ms<=0) {
        if(s){s->has_prev=0;s->has_rate=0;}
        return 0;
    }
    if(!s->has_prev) {
        s->prev_rx=rx;s->prev_tx=tx;s->prev_ms=now_ms;s->has_prev=1;
        return 0;
    }
    int64_t dt_ms=now_ms-s->prev_ms;
    if(dt_ms<250) {
        if(s->has_rate){*rx_bps=s->last_rx_bps;*tx_bps=s->last_tx_bps;return 1;}
        return 0;
    }
    if(rx<s->prev_rx||tx<s->prev_tx) {
        s->prev_rx=rx;s->prev_tx=tx;s->prev_ms=now_ms;s->has_rate=0;
        return 0;
    }
    double sec=(double)dt_ms/1000.0;
    uint64_t r=(uint64_t)((double)(rx-s->prev_rx)/sec+0.5);
    uint64_t t=(uint64_t)((double)(tx-s->prev_tx)/sec+0.5);
    s->prev_rx=rx;s->prev_tx=tx;s->prev_ms=now_ms;
    s->last_rx_bps=r;s->last_tx_bps=t;s->has_rate=1;
    *rx_bps=r;*tx_bps=t;
    return 1;
}

static void vr_parse_sockstat_file(const char *path,int *tcp,int *tcp_ok,int *udp,int *udp_ok)
{
    FILE *f=fopen(path,"r");if(!f)return;
    char line[512];
    while(fgets(line,sizeof(line),f)) {
        char *colon=strchr(line,':');if(!colon)continue;
        *colon=0;
        const char *proto=line;while(*proto==' '||*proto=='\t')proto++;
        int is_tcp=!strcmp(proto,"TCP")||!strcmp(proto,"TCP6");
        int is_udp=!strcmp(proto,"UDP")||!strcmp(proto,"UDP6");
        if(!is_tcp&&!is_udp)continue;
        const char *p=strstr(colon+1,"inuse");
        if(!p)continue;
        p+=5;
        while(*p==' '||*p=='\t')p++;
        char *end=NULL;errno=0;long v=strtol(p,&end,10);
        if(errno||end==p||v<0)continue;
        if(is_tcp){*tcp+=(int)v;*tcp_ok=1;}
        else {*udp+=(int)v;*udp_ok=1;}
    }
    fclose(f);
}

static int vr_count_proc_net_lines(const char *path,int *out)
{
    FILE *f=fopen(path,"r");if(!f)return 0;
    char line[512];int header=0,count=0;
    while(fgets(line,sizeof(line),f)) {
        const char *p=line;while(*p==' '||*p=='\t')p++;
        if(!*p||*p=='\r'||*p=='\n')continue;
        if(!header){header=1;continue;}
        count++;
    }
    fclose(f);
    if(!header)return 0;
    *out=count;return 1;
}

static void vr_read_connections(int *tcp,int *tcp_ok,int *udp,int *udp_ok)
{
    *tcp=0;*tcp_ok=0;*udp=0;*udp_ok=0;
    vr_parse_sockstat_file("/proc/net/sockstat",tcp,tcp_ok,udp,udp_ok);
    vr_parse_sockstat_file("/proc/net/sockstat6",tcp,tcp_ok,udp,udp_ok);
    if(!*tcp_ok) {
        int n=0;
        if(vr_count_proc_net_lines("/proc/net/tcp",&n)){*tcp+=n;*tcp_ok=1;}
        if(vr_count_proc_net_lines("/proc/net/tcp6",&n)){*tcp+=n;*tcp_ok=1;}
    }
    if(!*udp_ok) {
        int n=0;
        if(vr_count_proc_net_lines("/proc/net/udp",&n)){*udp+=n;*udp_ok=1;}
        if(vr_count_proc_net_lines("/proc/net/udp6",&n)){*udp+=n;*udp_ok=1;}
    }
}

static int vr_read_process_count(const struct sysinfo *info,int info_ok,int *out)
{
    DIR *dir=opendir("/proc");
    if(dir) {
        int count=0;struct dirent *ent;
        while((ent=readdir(dir))!=NULL) {
            const char *p=ent->d_name;if(!*p)continue;
            int all_digits=1;
            for(;*p;p++)if(*p<'0'||*p>'9'){all_digits=0;break;}
            if(all_digits)count++;
        }
        closedir(dir);
        if(count>0){*out=count;return 1;}
    }
    if(info_ok&&info->procs>0){*out=(int)info->procs;return 1;}
    return 0;
}

json_object *vr_probe_report(const vr_config *c,const vr_addresses *a,const char *net_root)
{
    static pthread_mutex_t cpu_mu=PTHREAD_MUTEX_INITIALIZER;
    static vr_cpu_sampler cpu_state={0};
    static vr_net_rate_sampler net_rate_state={0};
    json_object *o=json_object_new_object(),*ips=json_object_new_array(),*system=json_object_new_object();
    json_object_object_add(o,"type",json_object_new_string("report"));json_object_object_add(o,"node_id",json_object_new_string(c->node_id));
    json_object_object_add(o,"platform",json_object_new_string("desktop"));json_object_object_add(o,"os",json_object_new_string("linux"));
    json_object_object_add(o,"arch",json_object_new_string("arm"));json_object_object_add(o,"build_kind",json_object_new_string(VR_KIND));
    json_object_object_add(o,"version",json_object_new_string(VR_VERSION));
    json_object_object_add(o,"router_plugin_upgrade",json_object_new_boolean(1));
    if(*a->lan)json_object_array_add(ips,json_object_new_string(a->lan));
    if(*a->wan&&strcmp(a->wan,a->lan))json_object_array_add(ips,json_object_new_string(a->wan));
    json_object_object_add(o,"ipv4",ips);json_object_object_add(o,"lan_ip",json_object_new_string(a->lan));
    json_object_object_add(o,"wan_ip",json_object_new_string(a->wan));
    uint64_t rx=0,tx=0;int available=*a->wan&&!counter(net_root,a->wan_if,"rx",&rx)&&!counter(net_root,a->wan_if,"tx",&tx);
    json_object_object_add(system,"network_traffic_available",json_object_new_boolean(available));
    if(available){json_object_object_add(system,"network_rx_bytes",json_object_new_int64((int64_t)rx));json_object_object_add(system,"network_tx_bytes",json_object_new_int64((int64_t)tx));}
    double cpu_pct=0.0;
    uint64_t rx_bps=0,tx_bps=0;int rate_ok=0;
    pthread_mutex_lock(&cpu_mu);
    int cpu_rc=vr_cpu_sample("/proc/stat",&cpu_state,&cpu_pct);
    rate_ok=vr_net_rate_sample(&net_rate_state,rx,tx,available,vr_monotonic_ms(),&rx_bps,&tx_bps);
    pthread_mutex_unlock(&cpu_mu);
    json_object_object_add(system,"network_rate_available",json_object_new_boolean(rate_ok));
    if(rate_ok){json_object_object_add(system,"network_rx_bytes_per_sec",json_object_new_int64((int64_t)rx_bps));json_object_object_add(system,"network_tx_bytes_per_sec",json_object_new_int64((int64_t)tx_bps));}
    if(!cpu_rc)json_object_object_add(system,"cpu_percent",json_object_new_double(cpu_pct));
    struct sysinfo info;int info_ok=!sysinfo(&info);
    if(info_ok) {
        json_object_object_add(o,"machine_uptime_seconds",json_object_new_int64(info.uptime));
        json_object_object_add(system,"memory_total_bytes",json_object_new_int64((int64_t)info.totalram*info.mem_unit));
        json_object_object_add(system,"memory_used_bytes",json_object_new_int64((int64_t)(info.totalram-info.freeram-info.bufferram)*info.mem_unit));
    }
    int tcp_cnt=0,tcp_ok=0,udp_cnt=0,udp_ok=0,proc_cnt=0;
    vr_read_connections(&tcp_cnt,&tcp_ok,&udp_cnt,&udp_ok);
    if(tcp_ok)json_object_object_add(system,"tcp_connections",json_object_new_int(tcp_cnt));
    if(udp_ok)json_object_object_add(system,"udp_connections",json_object_new_int(udp_cnt));
    if(vr_read_process_count(&info,info_ok,&proc_cnt))json_object_object_add(system,"process_count",json_object_new_int(proc_cnt));
    json_object_object_add(o,"system",system);json_object_object_add(o,"gateway_proxy",vr_gateway_json(&c->gateway));return o;
}
