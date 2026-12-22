// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_TLS_H
#define NETSVC_TLS_H

#include <openssl/ssl.h>

#include "netsvc_transport.h"

#ifdef __cplusplus
extern "C"
{
#endif

    /**
     * The TLS transport: OpenSSL over a non-blocking TCP socket, with the handshake
     * run step by step on the service thread. Every session verifies the peer's
     * chain, validity and name, and accepts TLS 1.2 or later only. recv returns
     * NETSVC_IO_CLOSED only for the peer's close_notify; an end of stream without
     * it, a reset or any other TLS or socket error is NETSVC_IO_ERROR.
     */
    extern const netsvc_transport netsvc_tls_transport;

    /**
     * Makes the closed connection `conn` a TLS connection: each open runs a
     * handshake with `ctx`, whose trust store and client credentials the caller set,
     * and checks the peer certificate against `host`, an IP address or a DNS name
     * that is also sent as SNI. Takes its own reference to `ctx`; `host` must stay
     * valid until netsvc_tls_release().
     *
     * @return 0 on success, -1 when the reference could not be taken.
     */
    int netsvc_tls_configure(netsvc_conn *conn, SSL_CTX *ctx, const char *host);

    /** True when `conn` holds a TLS context from netsvc_tls_configure(). */
    static inline bool netsvc_tls_configured(const netsvc_conn *conn)
    {
        return conn->tls_ctx != NULL;
    }

    /** Closes `conn` and makes it a plain TCP connection again, dropping its TLS context. */
    void netsvc_tls_release(netsvc_conn *conn);

#ifdef __cplusplus
}
#endif

#endif
