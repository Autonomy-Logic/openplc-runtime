// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "netsvc_tls.h"

#include <errno.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/socket.h>

#include <openssl/bio.h>
#include <openssl/err.h>
#include <openssl/x509_vfy.h>
#include <openssl/x509v3.h>

#ifndef MSG_NOSIGNAL
#define MSG_NOSIGNAL 0
#endif

/** The socket BIO method of TLS sessions; sends never raise SIGPIPE. */
static BIO_METHOD *g_bio_method;

/** Guards the one-time creation of g_bio_method. */
static pthread_once_t g_bio_once = PTHREAD_ONCE_INIT;

/** The socket a BIO of g_bio_method drives. */
static int bio_fd(BIO *bio)
{
    return (int)(intptr_t)BIO_get_data(bio);
}

/** Non-blocking send with MSG_NOSIGNAL; a full socket asks OpenSSL to retry. */
static int bio_write(BIO *bio, const char *data, int len)
{
    BIO_clear_retry_flags(bio);
    for (;;)
    {
        ssize_t n = send(bio_fd(bio), data, (size_t)len, MSG_NOSIGNAL);
        if (n >= 0)
            return (int)n;
        if (errno == EINTR)
            continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK)
            BIO_set_retry_write(bio);
        return -1;
    }
}

/** Non-blocking receive; a zero-byte read marks the end of stream for BIO_eof(). */
static int bio_read(BIO *bio, char *data, int len)
{
    BIO_clear_retry_flags(bio);
    for (;;)
    {
        ssize_t n = recv(bio_fd(bio), data, (size_t)len, 0);
        if (n > 0)
            return (int)n;
        if (n == 0)
        {
            BIO_set_flags(bio, BIO_FLAGS_IN_EOF);
            return 0;
        }
        if (errno == EINTR)
            continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK)
            BIO_set_retry_read(bio);
        return -1;
    }
}

/** The controls TLS sessions use: flush, end of stream and the socket. */
static long bio_ctrl(BIO *bio, int cmd, long num, void *ptr)
{
    (void)num;
    switch (cmd)
    {
    case BIO_CTRL_FLUSH:
        return 1;
    case BIO_CTRL_EOF:
        return BIO_test_flags(bio, BIO_FLAGS_IN_EOF) != 0;
    case BIO_C_GET_FD:
        if (ptr != NULL)
            *(int *)ptr = bio_fd(bio);
        return bio_fd(bio);
    default:
        return 0;
    }
}

/** A new BIO drives no socket until its data is set. */
static int bio_create(BIO *bio)
{
    BIO_set_data(bio, (void *)(intptr_t)-1);
    BIO_set_init(bio, 1);
    return 1;
}

/** The socket belongs to the connection, so destroying the BIO leaves it open. */
static int bio_destroy(BIO *bio)
{
    BIO_set_data(bio, NULL);
    BIO_set_init(bio, 0);
    return 1;
}

/** Creates g_bio_method once per process; it stays NULL when OpenSSL cannot allocate it. */
static void create_bio_method(void)
{
    int type = BIO_get_new_index();
    if (type == -1)
        return;
    BIO_METHOD *m = BIO_meth_new(type | BIO_TYPE_SOURCE_SINK, "netsvc socket");
    if (m == NULL)
        return;
    if (BIO_meth_set_write(m, bio_write) != 1 || BIO_meth_set_read(m, bio_read) != 1 ||
        BIO_meth_set_ctrl(m, bio_ctrl) != 1 || BIO_meth_set_create(m, bio_create) != 1 ||
        BIO_meth_set_destroy(m, bio_destroy) != 1)
    {
        BIO_meth_free(m);
        return;
    }
    g_bio_method = m;
}

/**
 * Creates the TLS session of the open socket: peer verification on, TLS 1.2 or
 * later, the peer name checked as an IP address or, otherwise, as a DNS name also
 * sent as SNI. Returns 0, or -1 with no session.
 */
static int start_session(netsvc_conn *conn)
{
    pthread_once(&g_bio_once, create_bio_method);
    if (g_bio_method == NULL)
        return -1;
    SSL *ssl = SSL_new(conn->tls_ctx);
    if (ssl == NULL)
        return -1;
    BIO *bio = BIO_new(g_bio_method);
    if (bio == NULL)
    {
        SSL_free(ssl);
        return -1;
    }
    BIO_set_data(bio, (void *)(intptr_t)conn->fd);
    SSL_set_bio(ssl, bio, bio);
    SSL_set_verify(ssl, SSL_VERIFY_PEER, NULL);
    SSL_set_mode(ssl, SSL_MODE_ENABLE_PARTIAL_WRITE | SSL_MODE_ACCEPT_MOVING_WRITE_BUFFER);

    X509_VERIFY_PARAM *param = SSL_get0_param(ssl);
    X509_VERIFY_PARAM_set_hostflags(param, X509_CHECK_FLAG_NO_PARTIAL_WILDCARDS);
    bool ok = SSL_set_min_proto_version(ssl, TLS1_2_VERSION) == 1;
    if (ok && X509_VERIFY_PARAM_set1_ip_asc(param, conn->tls_host) != 1)
        ok = X509_VERIFY_PARAM_set1_host(param, conn->tls_host, 0) == 1 &&
             SSL_set_tlsext_host_name(ssl, conn->tls_host) == 1;
    if (!ok)
    {
        SSL_free(ssl);
        return -1;
    }
    SSL_set_connect_state(ssl);
    conn->tls        = ssl;
    conn->tls_failed = false;
    return 0;
}

/** Finishes the TCP connect, then advances the handshake by what the socket allows. */
static netsvc_connect_state tls_connect_step(netsvc_conn *conn)
{
    if (conn->tls == NULL)
    {
        netsvc_connect_state tcp = netsvc_tcp_transport.connect_step(conn);
        if (tcp != NETSVC_CONNECT_DONE)
            return tcp;
        if (start_session(conn) != 0)
        {
            ERR_clear_error();
            return NETSVC_CONNECT_HANDSHAKE_FAILED;
        }
    }
    ERR_clear_error();
    int rc = SSL_connect(conn->tls);
    if (rc == 1)
    {
        conn->wait_events = 0;
        return NETSVC_CONNECT_DONE;
    }
    int err = SSL_get_error(conn->tls, rc);
    if (err == SSL_ERROR_WANT_READ || err == SSL_ERROR_WANT_WRITE)
    {
        conn->wait_events = err == SSL_ERROR_WANT_READ ? POLLIN : POLLOUT;
        return NETSVC_CONNECT_IN_PROGRESS;
    }
    conn->tls_failed = true;
    long verify      = SSL_get_verify_result(conn->tls);
    ERR_clear_error();
    return verify != X509_V_OK ? NETSVC_CONNECT_CERT_INVALID : NETSVC_CONNECT_HANDSHAKE_FAILED;
}

/** Maps a failed SSL_read or SSL_write: 0 to retry, CLOSED for close_notify, otherwise ERROR. */
static ssize_t io_result(netsvc_conn *conn, int rc)
{
    int err = SSL_get_error(conn->tls, rc);
    ERR_clear_error();
    if (err == SSL_ERROR_WANT_READ || err == SSL_ERROR_WANT_WRITE)
        return 0;
    if (err == SSL_ERROR_ZERO_RETURN)
        return NETSVC_IO_CLOSED;
    conn->tls_failed = true;
    return NETSVC_IO_ERROR;
}

/** Encrypts and writes up to `len` bytes; a retry may pass the same bytes from another address. */
static ssize_t tls_send(netsvc_conn *conn, const uint8_t *buf, size_t len)
{
    if (conn->tls == NULL || conn->tls_failed)
        return NETSVC_IO_ERROR;
    ERR_clear_error();
    int rc = SSL_write(conn->tls, buf, len > INT_MAX ? INT_MAX : (int)len);
    return rc > 0 ? rc : io_result(conn, rc);
}

/** Reads and decrypts up to `cap` bytes. */
static ssize_t tls_recv(netsvc_conn *conn, uint8_t *buf, size_t cap)
{
    if (conn->tls == NULL || conn->tls_failed)
        return NETSVC_IO_ERROR;
    ERR_clear_error();
    int rc = SSL_read(conn->tls, buf, cap > INT_MAX ? INT_MAX : (int)cap);
    return rc > 0 ? rc : io_result(conn, rc);
}

/** Sends close_notify when the session is sound and it fits the socket at once, then closes. */
static void tls_close(netsvc_conn *conn)
{
    if (conn->tls != NULL)
    {
        if (!conn->tls_failed && SSL_is_init_finished(conn->tls))
        {
            ERR_clear_error();
            SSL_shutdown(conn->tls);
        }
        SSL_free(conn->tls);
        conn->tls = NULL;
        ERR_clear_error();
    }
    conn->tls_failed  = false;
    conn->wait_events = 0;
    netsvc_tcp_transport.close(conn);
}

const netsvc_transport netsvc_tls_transport = {
    .connect_step = tls_connect_step,
    .send         = tls_send,
    .recv         = tls_recv,
    .close        = tls_close,
};

int netsvc_tls_configure(netsvc_conn *conn, SSL_CTX *ctx, const char *host)
{
    if (ctx == NULL || host == NULL || SSL_CTX_up_ref(ctx) != 1)
        return -1;
    netsvc_tls_release(conn);
    conn->transport = &netsvc_tls_transport;
    conn->tls_ctx   = ctx;
    conn->tls_host  = host;
    return 0;
}

void netsvc_tls_release(netsvc_conn *conn)
{
    if (netsvc_conn_is_open(conn))
        conn->transport->close(conn);
    if (conn->tls_ctx != NULL)
        SSL_CTX_free(conn->tls_ctx);
    netsvc_conn_init(conn, &netsvc_tcp_transport);
}
