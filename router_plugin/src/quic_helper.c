#define _GNU_SOURCE
#include "engine.h"
#include <errno.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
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
int vr_quic_helper_dial(vr_service *service, json_object *request)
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
