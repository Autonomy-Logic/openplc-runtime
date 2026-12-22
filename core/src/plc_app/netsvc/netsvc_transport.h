// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_TRANSPORT_H
#define NETSVC_TRANSPORT_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/socket.h>
#include <sys/types.h>

#ifdef __cplusplus
extern "C"
{
#endif

/** Transport call result: the peer closed the connection. */
#define NETSVC_IO_CLOSED (-1)

/** Transport call result: the connection failed. */
#define NETSVC_IO_ERROR (-2)

    /** Result of a non-blocking connect step. */
    typedef enum netsvc_connect_state
    {
        NETSVC_CONNECT_DONE,
        NETSVC_CONNECT_IN_PROGRESS,
        NETSVC_CONNECT_FAILED,
        NETSVC_CONNECT_CERT_INVALID,
        NETSVC_CONNECT_HANDSHAKE_FAILED
    } netsvc_connect_state;

    struct netsvc_conn;
    struct ssl_st;
    struct ssl_ctx_st;

    /** One transport behind a connection: plain TCP, or TLS on top of it. Every call returns at
     * once. */
    typedef struct netsvc_transport
    {
        /** Continues the connect after the socket got the events in `wait_events`: DONE once the
         * transport is up, CERT_INVALID or HANDSHAKE_FAILED when a TLS handshake failed. */
        netsvc_connect_state (*connect_step)(struct netsvc_conn *conn);
        /** Writes up to `len` bytes: the bytes taken, 0 when it would block, NETSVC_IO_CLOSED or
         * NETSVC_IO_ERROR. */
        ssize_t (*send)(struct netsvc_conn *conn, const uint8_t *buf, size_t len);
        /** Reads up to `cap` bytes: the bytes read, 0 when none are ready, NETSVC_IO_CLOSED when
         * the peer ended its side in order, NETSVC_IO_ERROR on a reset or failure. */
        ssize_t (*recv)(struct netsvc_conn *conn, uint8_t *buf, size_t cap);
        /** Closes the connection without waiting; the connection can be opened again. */
        void (*close)(struct netsvc_conn *conn);
    } netsvc_transport;

    /**
     * One connection of the network service: its socket, the transport driving it,
     * the poll events its connect step waits for and, for TLS, the context, the
     * peer name checked against its certificate and the session of the open socket.
     */
    typedef struct netsvc_conn
    {
        int fd;
        const netsvc_transport *transport;
        short wait_events;
        struct ssl_ctx_st *tls_ctx;
        const char *tls_host;
        struct ssl_st *tls;
        bool tls_failed;
    } netsvc_conn;

    /** The plain TCP transport over POSIX sockets. */
    extern const netsvc_transport netsvc_tcp_transport;

    /** Prepares a closed connection that uses `transport`, with no TLS context. */
    void netsvc_conn_init(netsvc_conn *conn, const netsvc_transport *transport);

    /**
     * Starts a non-blocking TCP connect to `addr`; the transport's connect_step
     * finishes it, TLS handshake included, each time the socket gets the events in
     * conn->wait_events.
     *
     * @return NETSVC_CONNECT_IN_PROGRESS or NETSVC_CONNECT_DONE with conn->fd open,
     *         NETSVC_CONNECT_FAILED with the connection closed, or the failed
     *         handshake's result when the connect completed at once.
     */
    netsvc_connect_state netsvc_conn_open(netsvc_conn *conn, const struct sockaddr *addr,
                                          socklen_t addr_len);

    /** True while the connection has a socket. */
    static inline int netsvc_conn_is_open(const netsvc_conn *conn)
    {
        return conn->fd >= 0;
    }

#ifdef __cplusplus
}
#endif

#endif
