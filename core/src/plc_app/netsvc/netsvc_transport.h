// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_TRANSPORT_H
#define NETSVC_TRANSPORT_H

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
        NETSVC_CONNECT_FAILED
    } netsvc_connect_state;

    struct netsvc_conn;

    /** One transport behind a connection: plain TCP here, TLS on top of it later. Every call
     * returns at once. */
    typedef struct netsvc_transport
    {
        /** Continues the connect after the socket became writable or the wait ended. */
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

    /** One connection of the network service: its socket and the transport driving it. */
    typedef struct netsvc_conn
    {
        int fd;
        const netsvc_transport *transport;
    } netsvc_conn;

    /** The plain TCP transport over POSIX sockets. */
    extern const netsvc_transport netsvc_tcp_transport;

    /** Prepares a closed connection that uses `transport`. */
    void netsvc_conn_init(netsvc_conn *conn, const netsvc_transport *transport);

    /**
     * Starts a non-blocking TCP connect to `addr`; the transport's connect_step
     * finishes it once the socket is writable.
     *
     * @return NETSVC_CONNECT_IN_PROGRESS or NETSVC_CONNECT_DONE with conn->fd open,
     *         NETSVC_CONNECT_FAILED with the connection closed.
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
