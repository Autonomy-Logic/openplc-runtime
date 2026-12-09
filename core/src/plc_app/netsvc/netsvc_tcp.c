// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "netsvc_transport.h"

#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <unistd.h>

#ifndef MSG_NOSIGNAL
#define MSG_NOSIGNAL 0
#endif

/** Finishes a non-blocking connect: reads the socket's pending error once it is writable. */
static netsvc_connect_state tcp_connect_step(netsvc_conn *conn)
{
    int err       = 0;
    socklen_t len = sizeof err;
    if (getsockopt(conn->fd, SOL_SOCKET, SO_ERROR, &err, &len) != 0)
        return NETSVC_CONNECT_FAILED;
    if (err == 0)
        return NETSVC_CONNECT_DONE;
    if (err == EINPROGRESS || err == EALREADY)
        return NETSVC_CONNECT_IN_PROGRESS;
    return NETSVC_CONNECT_FAILED;
}

/** Non-blocking send that never raises SIGPIPE. */
static ssize_t tcp_send(netsvc_conn *conn, const uint8_t *buf, size_t len)
{
    for (;;)
    {
        ssize_t n = send(conn->fd, buf, len, MSG_NOSIGNAL);
        if (n >= 0)
            return n;
        if (errno == EINTR)
            continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK)
            return 0;
        return errno == EPIPE || errno == ECONNRESET ? NETSVC_IO_CLOSED : NETSVC_IO_ERROR;
    }
}

/** Non-blocking receive; a zero-byte read is the peer's orderly close, a reset is an error. */
static ssize_t tcp_recv(netsvc_conn *conn, uint8_t *buf, size_t cap)
{
    for (;;)
    {
        ssize_t n = recv(conn->fd, buf, cap, 0);
        if (n > 0)
            return n;
        if (n == 0)
            return NETSVC_IO_CLOSED;
        if (errno == EINTR)
            continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK)
            return 0;
        return NETSVC_IO_ERROR;
    }
}

/** Closes the socket at once; unsent bytes are dropped. */
static void tcp_close(netsvc_conn *conn)
{
    if (conn->fd >= 0)
    {
        close(conn->fd);
        conn->fd = -1;
    }
}

const netsvc_transport netsvc_tcp_transport = {
    .connect_step = tcp_connect_step,
    .send         = tcp_send,
    .recv         = tcp_recv,
    .close        = tcp_close,
};

void netsvc_conn_init(netsvc_conn *conn, const netsvc_transport *transport)
{
    conn->fd          = -1;
    conn->transport   = transport;
    conn->wait_events = 0;
    conn->tls_ctx     = NULL;
    conn->tls_host    = NULL;
    conn->tls         = NULL;
    conn->tls_failed  = false;
}

netsvc_connect_state netsvc_conn_open(netsvc_conn *conn, const struct sockaddr *addr,
                                      socklen_t addr_len)
{
    int fd = socket(addr->sa_family, SOCK_STREAM, 0);
    if (fd < 0)
        return NETSVC_CONNECT_FAILED;
    int flags = fcntl(fd, F_GETFL, 0);
    if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) != 0 ||
        fcntl(fd, F_SETFD, FD_CLOEXEC) != 0)
    {
        close(fd);
        return NETSVC_CONNECT_FAILED;
    }
    int one = 1;
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one);
    conn->fd               = fd;
    conn->wait_events      = POLLOUT;
    netsvc_connect_state r = NETSVC_CONNECT_FAILED;
    if (connect(fd, addr, addr_len) == 0)
        r = conn->transport->connect_step(conn);
    else if (errno == EINPROGRESS || errno == EINTR)
        r = NETSVC_CONNECT_IN_PROGRESS;
    if (r == NETSVC_CONNECT_FAILED)
        conn->transport->close(conn);
    return r;
}
