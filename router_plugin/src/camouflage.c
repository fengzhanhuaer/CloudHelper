#define _GNU_SOURCE
#include "transport.h"
#include <stdio.h>
#include <string.h>

int vr_public_http_build(const char *method,const char *path,size_t path_length,vr_public_http_response *response)
{
    *response=(vr_public_http_response){404,"Not Found","text/plain; charset=utf-8","404 page not found\n",NULL};
    const char *query=path?memchr(path,'?',path_length):NULL;
    if(query)path_length=(size_t)(query-path);
    if(path&&path_length==1&&path[0]=='/') {
        json_object *payload=json_object_new_object();
        if(!payload)return -1;
        response->payload=payload;
        if(!strcmp(method,"GET")) {
            response->status=200;
            response->reason="OK";
            char timestamp[32];
            time_t now=time(NULL);
            struct tm utc;
            gmtime_r(&now,&utc);
            strftime(timestamp,sizeof(timestamp),"%Y-%m-%dT%H:%M:%SZ",&utc);
            json_object_object_add(payload,"message",json_object_new_string("OpenAI-compatible API endpoint"));
            json_object_object_add(payload,"api_base",json_object_new_string("/v1"));
            json_object_object_add(payload,"version",json_object_new_string(VR_VERSION));
            json_object_object_add(payload,"timestamp",json_object_new_string(timestamp));
        } else {
            response->status=405;
            response->reason="Method Not Allowed";
            json_object *error=json_object_new_object();
            if(!error){json_object_put(payload);response->payload=NULL;return -1;}
            char message[96];
            snprintf(message,sizeof(message),"Method %s is not allowed for this endpoint.",method);
            json_object_object_add(error,"message",json_object_new_string(message));
            json_object_object_add(error,"type",json_object_new_string("invalid_request_error"));
            json_object_object_add(error,"param",NULL);json_object_object_add(error,"code",json_object_new_string("method_not_allowed"));json_object_object_add(payload,"error",error);
        }
    } else if(path&&path_length>=3&&!memcmp(path,"/v1",3)&&(path_length==3||path[3]=='/')) {
        *response=(vr_public_http_response){401,"Unauthorized","application/json; charset=utf-8",
            "{\"error\":{\"message\":\"Incorrect API key provided.\",\"type\":\"invalid_request_error\",\"param\":null,\"code\":\"invalid_api_key\"}}",NULL};
    }
    if(response->payload){
        response->body=json_object_to_json_string_ext(response->payload,JSON_C_TO_STRING_PLAIN);
        response->content_type="application/json; charset=utf-8";
    }
    return 0;
}

int vr_http_camouflage(SSL *ssl,const char *request,uint64_t deadline)
{
    char method[16],path[2048],protocol[16];
    if(sscanf(request,"%15s %2047s %15s",method,path,protocol)!=3||strncmp(protocol,"HTTP/1.",7))return -1;
    size_t path_length=strcspn(path,"?");
    if(path_length==sizeof(VR_RELAY_PATH)-1&&!memcmp(path,VR_RELAY_PATH,path_length))return 0;
    vr_public_http_response response;
    if(vr_public_http_build(method,path,path_length,&response))return -1;
    char header[320];
    size_t n=strlen(response.body);
    int length=snprintf(header,sizeof(header),"HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %zu\r\nConnection: close\r\n%s\r\n",
        response.status,response.reason,response.content_type,n,response.status==401?"WWW-Authenticate: Bearer\r\n":"");
    int rc=length<0||length>=(int)sizeof(header)||vr_tls_io(ssl,1,header,(size_t)length,deadline)||
        (strcmp(method,"HEAD")&&vr_tls_io(ssl,1,(void *)response.body,n,deadline));
    json_object_put(response.payload);
    if(!rc)SSL_shutdown(ssl); /* Send close_notify for curl/Schannel. */
    return rc?-1:1;
}
