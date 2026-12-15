// LD_PRELOAD shim for the UE5 stage process (T3.5): Unreal's TraceLog control server listens on
// 0.0.0.0:1985 and has no runtime switch in this precompiled-engine build. This shim rewrites a
// wildcard bind on the ports listed in VF_LOOPBACK_PORTS (comma separated, default "1985") to the
// loopback address. Every other bind is passed through unchanged.
#define _GNU_SOURCE
#include <arpa/inet.h>
#include <dlfcn.h>
#include <netinet/in.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>

typedef int (*bind_fn)(int, const struct sockaddr *, socklen_t);

static int port_listed(unsigned short port) {
    const char *list = getenv("VF_LOOPBACK_PORTS");
    if (!list || !*list) list = "1985";
    char buf[256];
    strncpy(buf, list, sizeof(buf) - 1);
    buf[sizeof(buf) - 1] = '\0';
    for (char *tok = strtok(buf, ","); tok; tok = strtok(NULL, ",")) {
        if (atoi(tok) == (int)port) return 1;
    }
    return 0;
}

int bind(int fd, const struct sockaddr *addr, socklen_t len) {
    static bind_fn real_bind = NULL;
    if (!real_bind) real_bind = (bind_fn)dlsym(RTLD_NEXT, "bind");
    if (addr && addr->sa_family == AF_INET && len >= (socklen_t)sizeof(struct sockaddr_in)) {
        struct sockaddr_in in4;
        memcpy(&in4, addr, sizeof(in4));
        if (in4.sin_addr.s_addr == htonl(INADDR_ANY) && port_listed(ntohs(in4.sin_port))) {
            in4.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
            return real_bind(fd, (const struct sockaddr *)&in4, sizeof(in4));
        }
    } else if (addr && addr->sa_family == AF_INET6 && len >= (socklen_t)sizeof(struct sockaddr_in6)) {
        struct sockaddr_in6 in6;
        memcpy(&in6, addr, sizeof(in6));
        if (memcmp(&in6.sin6_addr, &in6addr_any, sizeof(in6addr_any)) == 0 && port_listed(ntohs(in6.sin6_port))) {
            in6.sin6_addr = in6addr_loopback;
            return real_bind(fd, (const struct sockaddr *)&in6, sizeof(in6));
        }
    }
    return real_bind(fd, addr, len);
}
