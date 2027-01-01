#define _POSIX_C_SOURCE 200809L
#include "service.h"
#include <ctype.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

static void format_utc(time_t t,char out[32])
{
    struct tm tm;
    if(!gmtime_r(&t,&tm)||!strftime(out,32,"%Y-%m-%dT%H:%M:%SZ",&tm)) {
        snprintf(out,32,"1970-01-01T00:00:00Z");
    }
}

static int contains_icase(const char *haystack,const char *needle)
{
    if(!haystack||!needle||!*needle)return 0;
    size_t nlen=strlen(needle);
    for(const char *p=haystack;*p;p++) {
        size_t i=0;
        while(i<nlen&&p[i]&&tolower((unsigned char)p[i])==tolower((unsigned char)needle[i]))i++;
        if(i==nlen)return 1;
    }
    return 0;
}

static int log_level_rank(const char *level)
{
    if(!level||!*level)return 0;
    if(contains_icase(level,"error")||contains_icase(level,"err"))return 2;
    if(contains_icase(level,"warn"))return 1;
    return 0;
}

static const char *normalize_min_level(const char *raw)
{
    if(!raw||!*raw)return "normal";
    if(contains_icase(raw,"error"))return "error";
    if(contains_icase(raw,"warn"))return "warning";
    if(contains_icase(raw,"real"))return "realtime";
    return "normal";
}

static const char *classify_log_level(const char *message)
{
    if(contains_icase(message,"fail")||contains_icase(message,"error")||
       contains_icase(message,"invalid")||contains_icase(message,"timeout")||
       contains_icase(message,"cannot")||contains_icase(message,"closed")||
       contains_icase(message,"reject")||contains_icase(message,"denied")||
       contains_icase(message,"drop"))return "error";
    if(contains_icase(message,"warn")||contains_icase(message,"retry")||
       contains_icase(message,"backoff")||contains_icase(message,"full")||
       contains_icase(message,"pressure")||contains_icase(message,"paused"))return "warning";
    return "normal";
}

void vr_service_log(vr_service *s,const char *component,const char *message)
{
    if(!message || !*message)return;
    char text[240],source[16];snprintf(text,sizeof(text),"%s",message);snprintf(source,sizeof(source),"%s",component);
    for(size_t i=0;text[i];i++)if((unsigned char)text[i]<32)text[i]=' ';
    pthread_mutex_lock(&s->mutex);
    if(s->log_count) {
        vr_log_entry *last=&s->logs[(s->log_head+VR_LOG_MAX-1)%VR_LOG_MAX];
        if(!strcmp(last->component,source)&&!strcmp(last->message,text)) {
            if(last->repeats<1000000)last->repeats++;
            last->at=time(NULL);pthread_mutex_unlock(&s->mutex);return;
        }
    }
    vr_log_entry *entry=&s->logs[s->log_head];entry->at=time(NULL);entry->repeats=1;
    strcpy(entry->component,source);strcpy(entry->message,text);
    s->log_head=(s->log_head+1)%VR_LOG_MAX;if(s->log_count<VR_LOG_MAX)s->log_count++;
    pthread_mutex_unlock(&s->mutex);
    fprintf(stderr,"virtual router [%s]: %s\n",source,text);
}

json_object *vr_service_logs(vr_service *s)
{
    json_object *o=json_object_new_object(),*items=json_object_new_array();
    pthread_mutex_lock(&s->mutex);
    for(size_t i=0;i<s->log_count;i++) {
        vr_log_entry *entry=&s->logs[(s->log_head+VR_LOG_MAX-s->log_count+i)%VR_LOG_MAX];
        json_object *v=json_object_new_object();
        json_object_object_add(v,"time",json_object_new_int64(entry->at));
        json_object_object_add(v,"component",json_object_new_string(entry->component));
        json_object_object_add(v,"message",json_object_new_string(entry->message));
        json_object_object_add(v,"repeats",json_object_new_int64(entry->repeats));json_object_array_add(items,v);
    }
    pthread_mutex_unlock(&s->mutex);
    json_object_object_add(o,"ok",json_object_new_boolean(1));json_object_object_add(o,"items",items);return o;
}

json_object *vr_service_logs_result(vr_service *s,const char *node_id,const char *request_id,int lines,int since_minutes,const char *min_level)
{
    if(lines<=0)lines=200;
    if(lines>2000)lines=2000;
    if(since_minutes<0)since_minutes=0;
    const char *norm_level=normalize_min_level(min_level);
    int min_rank=log_level_rank(norm_level);
    time_t now=time(NULL);

    vr_log_entry snapshot[VR_LOG_MAX];
    size_t count=0;
    if(s) {
        pthread_mutex_lock(&s->mutex);
        count=s->log_count;
        if(count>VR_LOG_MAX)count=VR_LOG_MAX;
        for(size_t i=0;i<count;i++) {
            snapshot[i]=s->logs[(s->log_head+VR_LOG_MAX-count+i)%VR_LOG_MAX];
        }
        pthread_mutex_unlock(&s->mutex);
    }

    size_t matched[VR_LOG_MAX];
    size_t match_count=0;
    for(size_t i=0;i<count;i++) {
        if(since_minutes>0&&now>=snapshot[i].at&&(now-snapshot[i].at)>(time_t)since_minutes*60)continue;
        const char *lvl=classify_log_level(snapshot[i].message);
        if(log_level_rank(lvl)<min_rank)continue;
        matched[match_count++]=i;
    }

    size_t start=0;
    if(match_count>(size_t)lines)start=match_count-(size_t)lines;

    json_object *entries=json_object_new_array();
    size_t content_cap=32768;
    char *content=malloc(content_cap);
    size_t content_len=0;
    if(content)content[0]=0;

    for(size_t k=start;k<match_count;k++) {
        const vr_log_entry *e=&snapshot[matched[k]];
        char ts[32];
        format_utc(e->at,ts);
        const char *lvl=classify_log_level(e->message);
        char msg[320];
        if(e->repeats>1)snprintf(msg,sizeof(msg),"[%s] %s (x%u)",e->component,e->message,e->repeats);
        else snprintf(msg,sizeof(msg),"[%s] %s",e->component,e->message);
        char line[400];
        snprintf(line,sizeof(line),"%s [%s] %s",ts,lvl,msg);

        json_object *item=json_object_new_object();
        json_object_object_add(item,"time",json_object_new_string(ts));
        json_object_object_add(item,"level",json_object_new_string(lvl));
        json_object_object_add(item,"message",json_object_new_string(msg));
        json_object_object_add(item,"line",json_object_new_string(line));
        json_object_array_add(entries,item);

        if(content) {
            size_t llen=strlen(line);
            size_t need=content_len+(content_len?1:0)+llen+1;
            if(need<=content_cap) {
                if(content_len)content[content_len++]='\n';
                memcpy(content+content_len,line,llen);
                content_len+=llen;
                content[content_len]=0;
            }
        }
    }

    char now_ts[32];
    format_utc(now,now_ts);
    json_object *o=json_object_new_object();
    json_object_object_add(o,"type",json_object_new_string("logs_result"));
    json_object_object_add(o,"request_id",json_object_new_string(request_id?request_id:""));
    json_object_object_add(o,"node_id",json_object_new_string(node_id?node_id:""));
    json_object_object_add(o,"ok",json_object_new_boolean(1));
    json_object_object_add(o,"source",json_object_new_string("router_plugin"));
    json_object_object_add(o,"file_path",json_object_new_string("memory://router_plugin"));
    json_object_object_add(o,"lines",json_object_new_int(lines));
    json_object_object_add(o,"since_minutes",json_object_new_int(since_minutes));
    json_object_object_add(o,"min_level",json_object_new_string(norm_level));
    json_object_object_add(o,"content",json_object_new_string(content?content:""));
    json_object_object_add(o,"entries",entries);
    json_object_object_add(o,"timestamp",json_object_new_string(now_ts));
    free(content);
    return o;
}
