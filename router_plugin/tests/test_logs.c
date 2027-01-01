#include "service.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>

int main(void)
{
    vr_service s={0};pthread_mutex_init(&s.mutex,NULL);
    assert(sizeof(s.logs)<256u*1024u);
    vr_service_log(&s,"link","connection failed");vr_service_log(&s,"link","connection failed");
    json_object *o=vr_service_logs(&s),*items=vr_member(o,"items");
    assert(json_object_array_length(items)==1);
    assert(json_object_get_int(vr_member(json_object_array_get_idx(items,0),"repeats"))==2);json_object_put(o);
    for(int i=0;i<80;i++){char message[32];snprintf(message,sizeof(message),"event %d",i);vr_service_log(&s,"service",message);}
    o=vr_service_logs(&s);items=vr_member(o,"items");assert(json_object_array_length(items)==64);
    assert(!strcmp(vr_string(json_object_array_get_idx(items,0),"message"),"event 16"));
    assert(!strcmp(vr_string(json_object_array_get_idx(items,63),"message"),"event 79"));json_object_put(o);
    vr_service_log(&s,"link","safe\nline");o=vr_service_logs(&s);items=vr_member(o,"items");
    assert(!strcmp(vr_string(json_object_array_get_idx(items,63),"message"),"safe line"));json_object_put(o);
    vr_service_log(&s,"controller","Control stream failed");
    o=vr_service_logs_result(&s,"26","req-1",10,0,"error");
    assert(!strcmp(vr_string(o,"type"),"logs_result")&&!strcmp(vr_string(o,"request_id"),"req-1")&&!strcmp(vr_string(o,"node_id"),"26"));
    assert(json_object_get_boolean(vr_member(o,"ok"))&&!strcmp(vr_string(o,"source"),"router_plugin"));
    items=vr_member(o,"entries");assert(json_object_array_length(items)==1);
    assert(!strcmp(vr_string(json_object_array_get_idx(items,0),"level"),"error"));
    assert(strstr(vr_string(o,"content"),"Control stream failed")!=NULL);
    json_object_put(o);
    o=vr_service_logs_result(&s,"26","req-2",5,0,"normal");
    items=vr_member(o,"entries");assert(json_object_array_length(items)==5);
    json_object_put(o);
    pthread_mutex_destroy(&s.mutex);puts("PASS: RAM-only log ring is bounded, ordered and merges repeated errors");return 0;
}
