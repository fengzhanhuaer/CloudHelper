#include "engine.h"
#include <arpa/inet.h>
#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

static void submit(vr_engine *e,const char *text)
{json_object *o=vr_json_parse(text,strlen(text));assert(o);vr_monitor_submit(e,o);json_object_put(o);}
static json_object *result(vr_engine *e,unsigned timeout)
{
    uint64_t until=vr_millis()+timeout;char *text;
    while(!(text=vr_monitor_take(e))&&vr_millis()<until)poll(NULL,0,10);
    assert(text);json_object *o=vr_json_parse(text,strlen(text));free(text);assert(o);return o;
}
int main(int argc,char **argv)
{
    vr_engine *e=calloc(1,sizeof(*e));assert(e);vr_service service={0};e->service=&service;
    pthread_mutex_init(&e->mutex,NULL);strcpy(e->config.node_id,"7");strcpy(e->addresses.wan_if,"lo");assert(!vr_monitor_start(e));
    /* Go omits the tasks field when no tasks exist. Stock json-c does not
       accept NULL in json_object_array_length, unlike modern host libraries. */
    submit(e,"{\"type\":\"network_monitor_tasks\"}");
    submit(e,"{\"type\":\"network_monitor_tasks\",\"tasks\":null}");
    submit(e,"{\"type\":\"network_monitor_tasks\",\"tasks\":[]}");
    submit(e,"{\"type\":\"route_probe_tasks\"}");
    submit(e,"{\"type\":\"route_probe_tasks\",\"route_probe_tasks\":null}");
    submit(e,"{\"type\":\"route_probe_tasks\",\"route_probe_tasks\":[]}");
    if(argc==2&&!strcmp(argv[1],"--empty-tasks")) {
        vr_monitor_stop(e);pthread_mutex_destroy(&e->mutex);free(e);
        puts("PASS: omitted/null/empty controller tasks on stock json-c");return 0;
    }
    submit(e,"{\"type\":\"network_monitor_test\",\"request_id\":\"dual\",\"targets\":[\"127.0.0.1\",\"::1\",\"::1\"],\"count\":3,\"timeout_ms\":300}");
    json_object *o=result(e,3000),*rows=vr_member(o,"results");assert(!strcmp(vr_string(o,"request_id"),"dual")&&!strcmp(vr_string(o,"node_id"),"7"));
    assert(json_object_array_length(rows)==2);
    for(size_t i=0;i<2;i++){json_object *r=json_object_array_get_idx(rows,i);assert(json_object_get_int(vr_member(r,"sent"))==3);assert(json_object_get_int(vr_member(r,"received"))==3);assert(json_object_get_double(vr_member(r,"loss_percent"))==0);assert(vr_member(r,"latency_avg_ms"));assert(!strcmp(vr_string(r,"ip_family"),i?"ipv6":"ipv4"));}json_object_put(o);
    submit(e,"{\"type\":\"network_monitor_test\",\"request_id\":\"invalid\",\"targets\":[\"127.0.0.1; reboot\"]}");
    o=result(e,500);assert(!json_object_get_boolean(vr_member(o,"ok"))&&!*vr_string(o,"task_id"));json_object_put(o);
    /* No route is an error/100% loss, never a successful zero-ms sample. */
    submit(e,"{\"type\":\"network_monitor_test\",\"request_id\":\"loss\",\"targets\":[\"2001:db8::dead\"],\"count\":1,\"timeout_ms\":300}");
    o=result(e,1500);json_object *r=json_object_array_get_idx(vr_member(o,"results"),0);assert(json_object_get_int(vr_member(r,"received"))==0&&json_object_get_double(vr_member(r,"loss_percent"))==100&&*vr_string(r,"error"));json_object_put(o);
    submit(e,"{\"type\":\"network_monitor_tasks\",\"tasks\":[{\"id\":\"scheduled\",\"enabled\":true,\"targets\":[\"127.0.0.1\"],\"count\":1,\"cycle_sec\":5}]}");
    o=result(e,1500);assert(!strcmp(vr_string(o,"task_id"),"scheduled")&&json_object_get_int(vr_member(o,"cycle_sec"))==5);json_object_put(o);
    /* TCP Ping against a real loopback listener. */
    {
        int lfd=socket(AF_INET,SOCK_STREAM,0);assert(lfd>=0);
        struct sockaddr_in sa={0};sa.sin_family=AF_INET;sa.sin_addr.s_addr=htonl(INADDR_LOOPBACK);
        assert(bind(lfd,(struct sockaddr *)&sa,sizeof(sa))==0&&listen(lfd,4)==0);
        socklen_t slen=sizeof(sa);assert(getsockname(lfd,(struct sockaddr *)&sa,&slen)==0);
        int port=(int)ntohs(sa.sin_port);
        char req[256];snprintf(req,sizeof(req),"{\"type\":\"network_monitor_test\",\"request_id\":\"tcp1\",\"protocol\":\"tcp\",\"targets\":[\"127.0.0.1:%d\"],\"count\":2,\"timeout_ms\":500}",port);
        submit(e,req);
        o=result(e,2000);assert(!strcmp(vr_string(o,"request_id"),"tcp1")&&json_object_get_boolean(vr_member(o,"ok")));
        json_object *tr=json_object_array_get_idx(vr_member(o,"results"),0);
        assert(!strcmp(vr_string(tr,"protocol"),"tcp")&&json_object_get_int(vr_member(tr,"received"))==2&&json_object_get_double(vr_member(tr,"loss_percent"))==0);
        json_object_put(o);close(lfd);
    }
    /* UDP Ping against a closed loopback port (ECONNREFUSED proves reachability). */
    {
        int ufd=socket(AF_INET,SOCK_DGRAM,0);assert(ufd>=0);
        struct sockaddr_in sa={0};sa.sin_family=AF_INET;sa.sin_addr.s_addr=htonl(INADDR_LOOPBACK);
        assert(bind(ufd,(struct sockaddr *)&sa,sizeof(sa))==0);
        socklen_t slen=sizeof(sa);assert(getsockname(ufd,(struct sockaddr *)&sa,&slen)==0);
        int port=(int)ntohs(sa.sin_port);close(ufd);
        char req[256];snprintf(req,sizeof(req),"{\"type\":\"network_monitor_test\",\"request_id\":\"udp1\",\"protocol\":\"udp\",\"targets\":[\"127.0.0.1:%d\"],\"count\":2,\"timeout_ms\":500}",port);
        submit(e,req);
        o=result(e,2000);assert(!strcmp(vr_string(o,"request_id"),"udp1")&&json_object_get_boolean(vr_member(o,"ok")));
        json_object *ur=json_object_array_get_idx(vr_member(o,"results"),0);
        assert(!strcmp(vr_string(ur,"protocol"),"udp")&&json_object_get_int(vr_member(ur,"received"))==2);
        json_object_put(o);
    }
    /* Route Probe against 127.0.0.1 (reaches destination at hop 1, reports IP & latency without ASN). */
    submit(e,"{\"type\":\"route_probe_test\",\"request_id\":\"rp1\",\"task_id\":\"rp_local\",\"target\":\"127.0.0.1\",\"max_hops\":10,\"timeout_ms\":500}");
    o=result(e,3000);
    assert(!strcmp(vr_string(o,"type"),"route_probe_result")&&!strcmp(vr_string(o,"request_id"),"rp1")&&!strcmp(vr_string(o,"task_id"),"rp_local"));
    assert(json_object_get_boolean(vr_member(o,"ok"))&&json_object_get_boolean(vr_member(o,"reached"))&&json_object_get_int(vr_member(o,"hop_count"))==1);
    json_object *hops=vr_member(o,"hops");assert(json_object_array_length(hops)==1);
    json_object *h0=json_object_array_get_idx(hops,0);
    assert(json_object_get_int(vr_member(h0,"hop"))==1&&!strcmp(vr_string(h0,"ip"),"127.0.0.1")&&!vr_member(h0,"asn"));
    json_object_put(o);
    submit(e,"{\"type\":\"route_probe_test\",\"request_id\":\"rp_bad\",\"target\":\"127.0.0.1; id\"}");
    o=result(e,500);assert(!strcmp(vr_string(o,"type"),"route_probe_result")&&!json_object_get_boolean(vr_member(o,"ok")));json_object_put(o);
    submit(e,"{\"type\":\"network_monitor_tasks\",\"tasks\":[{\"id\":\"cancel\",\"enabled\":true,\"targets\":[\"192.0.2.1\"],\"count\":10,\"timeout_ms\":5000}]}");
    poll(NULL,0,60);submit(e,"{\"type\":\"network_monitor_tasks\",\"tasks\":[]}");poll(NULL,0,150);
    char *pending;while((pending=vr_monitor_take(e)))free(pending);
    uint64_t start=vr_millis();vr_monitor_stop(e);assert(vr_millis()-start<500);pthread_mutex_destroy(&e->mutex);free(e);
    puts("PASS: real IPv4/IPv6 ICMP, TCP/UDP ping, route probe, errors/loss, periodic tasks and bounded cancellation");return 0;
}
