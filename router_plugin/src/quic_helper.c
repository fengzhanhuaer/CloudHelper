#define _GNU_SOURCE
#include "engine.h"
#include <errno.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;

static int helper_start(vr_service *service)
{
    const char *binary = getenv("CHVR_QUIC_HELPER");
    if (!binary || !*binary || !*service->quic_socket || access(binary, X_OK))
        return -1;

    pthread_mutex_lock(&service->mutex);
    if (service->quic_pid > 0) {
        pid_t child = waitpid(service->quic_pid, NULL, WNOHANG);
        if (child > 0 || (child < 0 && errno == ECHILD))
            service->quic_pid = 0;
    }
    if (!service->quic_pid) {
        char parent[32];
        snprintf(parent, sizeof(parent), "%ld", (long)getpid());
        char *argv[] = {(char *)binary, service->quic_socket, parent, NULL};
        pid_t child;
        if (!posix_spawn(&child, binary, NULL, NULL, argv, environ))
            service->quic_pid = child;
    }
    int ready = service->quic_pid > 0;
    pthread_mutex_unlock(&service->mutex);
    return ready ? 0 : -1;
}

void vr_quic_helper_stop(vr_service *service)
{
    if (service->quic_pid <= 0)
        return;
    kill(service->quic_pid, SIGTERM);
    while (waitpid(service->quic_pid, NULL, 0) < 0 && errno == EINTR) {}
    service->quic_pid = 0;
    unlink(service->quic_socket);
}

static int wait_io(int fd, short events, uint64_t deadline)
{
    struct pollfd p = {fd, events, 0};
    uint64_t now;
    while ((now = vr_millis()) < deadline) {
        int rc = poll(&p, 1, (int)(deadline - now));
        if (rc < 0 && errno == EINTR)
            continue;
        return rc > 0 && (p.revents & events) ? 0 : -1;
    }
    return -1;
}

static int connect_helper(const char *path)
{
    struct sockaddr_un addr = {0};
    addr.sun_family = AF_UNIX;
    strcpy(addr.sun_path, path);
    uint64_t deadline = vr_millis() + 500;
    do {
        int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
        if (fd < 0)
            return -1;
        const int buffer = 32768;
        (void)setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &buffer, sizeof(buffer));
        if (!connect(fd, (struct sockaddr *)&addr, sizeof(addr)))
            return fd;
        int error = errno;
        close(fd);
        if (error != ENOENT && error != ECONNREFUSED && error != EAGAIN && error != EINTR)
            return -1;
        usleep(20000);
    } while (vr_millis() < deadline);
    return -1;
}

/* A nonnegative result transfers the connected stream. -2 is auth rejection. */
static int helper_request(vr_service *service,json_object *request)
{
    if (!request || helper_start(service))
        return -1;
    const char *data = json_object_to_json_string_ext(request, JSON_C_TO_STRING_PLAIN);
    size_t remaining = strlen(data);
    if (remaining >= 16384)
        return -1;
    int fd = connect_helper(service->quic_socket);
    if (fd < 0)
        return -1;
    uint64_t deadline = vr_millis() + 2700;
    int result = -1;
    while (remaining) {
        if (wait_io(fd, POLLOUT, deadline))
            goto done;
        ssize_t sent = send(fd, data, remaining, MSG_NOSIGNAL);
        if (sent < 0 && (errno == EINTR || errno == EAGAIN))
            continue;
        if (sent <= 0)
            goto done;
        data += sent;
        remaining -= (size_t)sent;
    }
    while (!wait_io(fd, POLLIN, deadline)) {
        unsigned char status;
        ssize_t received = recv(fd, &status, 1, 0);
        if (received < 0 && (errno == EINTR || errno == EAGAIN))
            continue;
        if (received == 1 && status == 1)
            return fd;
        if (received == 1 && status == 2)
            result = -2;
        break;
    }
done:
    close(fd);
    return result;
}

int vr_quic_helper_dial(vr_service *service,json_object *request)
{
    return helper_request(service,request);
}

static int receive_exact(int fd,void *data,size_t length,uint64_t deadline)
{
    unsigned char *cursor=data;
    while(length) {
        if(wait_io(fd,POLLIN,deadline))return -1;
        ssize_t received=recv(fd,cursor,length,0);
        if(received<0&&(errno==EINTR||errno==EAGAIN))continue;
        if(received<=0)return -1;
        cursor+=received;length-=(size_t)received;
    }
    return 0;
}

json_object *vr_quic_read_offer(int fd,uint64_t deadline)
{
    unsigned char size[2];
    if(receive_exact(fd,size,sizeof(size),deadline))return NULL;
    size_t length=(size_t)size[0]*256u+size[1];
    if(!length||length>=16384)return NULL;
    char *data=malloc(length);
    if(!data)return NULL;
    json_object *offer=receive_exact(fd,data,length,deadline)?NULL:vr_json_parse(data,length);
    OPENSSL_cleanse(data,length);
    free(data);
    return offer;
}

int vr_quic_accept_offer(int fd,int accepted,uint64_t deadline)
{
    unsigned char status=accepted?1:2,ready;
    if(wait_io(fd,POLLOUT,deadline)||send(fd,&status,1,MSG_NOSIGNAL)!=1)return -1;
    if(!accepted)return 0;
    return receive_exact(fd,&ready,1,deadline)||ready!=1?-1:0;
}

void vr_quic_listen_stop(vr_engine *e)
{
    if(e->quic_control>=0){close(e->quic_control);e->quic_control=-1;vr_platform_quic_stop();}
    if(e->quic_listener>=0){close(e->quic_listener);e->quic_listener=-1;}
    if(*e->quic_accept_path){unlink(e->quic_accept_path);*e->quic_accept_path=0;}
}

void vr_quic_listen_sync(vr_engine *e)
{
    if(!*e->quic_cert_path||!*e->service->quic_socket||!getenv("CHVR_QUIC_HELPER"))return;
    if(e->quic_control>=0) {
        struct pollfd p={e->quic_control,POLLIN,0};
        if(poll(&p,1,0)<=0)return;
        vr_quic_listen_stop(e);
    }
    if(access(e->quic_cert_path,R_OK))return;
    struct sockaddr_un addr={0};
    addr.sun_family=AF_UNIX;
    int length=snprintf(addr.sun_path,sizeof(addr.sun_path),"%s.in",e->service->quic_socket);
    if(length<0||length>=(int)sizeof(addr.sun_path))return;
    struct stat st;
    if(!lstat(addr.sun_path,&st)&&(!S_ISSOCK(st.st_mode)||st.st_uid!=geteuid()||unlink(addr.sun_path)))return;
    e->quic_listener=socket(AF_UNIX,SOCK_STREAM|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
    if(e->quic_listener<0)return;
    if(bind(e->quic_listener,(struct sockaddr *)&addr,sizeof(addr)))goto fail;
    strcpy(e->quic_accept_path,addr.sun_path);
    if(chmod(addr.sun_path,0600)||listen(e->quic_listener,4))goto fail;

    const vr_addresses *a=&e->addresses;
    json_object *request=json_object_new_object();
    json_object_object_add(request,"listen",json_object_new_boolean(1));
    json_object_object_add(request,"port",json_object_new_int(e->config.port));
    json_object_object_add(request,"accept_socket",json_object_new_string(addr.sun_path));
    json_object_object_add(request,"certificate",json_object_new_string(e->quic_cert_path));
    json_object_object_add(request,"lan",json_object_new_string(a->lan));
    json_object_object_add(request,"lan_if",json_object_new_string(a->lan_if));
    json_object_object_add(request,"wan_address",json_object_new_string(e->config.allow_wan?a->wan:""));
    json_object_object_add(request,"wan_if",json_object_new_string(e->config.allow_wan?a->wan_if:""));
    e->quic_control=helper_request(e->service,request);
    json_object_put(request);
    if(e->quic_control>=0) {
        if(vr_platform_quic_listen(&e->config,a))goto fail;
        vr_service_log(e->service,"link","HTTP/3 QUIC carrier listener ready");
        return;
    }
fail:
    vr_quic_listen_stop(e);
}
