// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_RESOLVER_H
#define NETSVC_RESOLVER_H

#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/socket.h>

#ifdef __cplusplus
extern "C"
{
#endif

/** Addresses kept from one lookup. */
#define NETSVC_RESOLVE_MAX_ADDRS 4

/** Longest host name a lookup takes, terminator excluded. */
#define NETSVC_HOST_MAX 255

    /** TCP addresses of one host, port included, in the resolver's order. */
    typedef struct netsvc_addr_list
    {
        size_t count;
        struct sockaddr_storage addrs[NETSVC_RESOLVE_MAX_ADDRS];
        socklen_t lens[NETSVC_RESOLVE_MAX_ADDRS];
    } netsvc_addr_list;

    /** State of a lookup. */
    typedef enum netsvc_resolve_state
    {
        NETSVC_RESOLVE_IDLE,
        NETSVC_RESOLVE_RUNNING,
        NETSVC_RESOLVE_DONE
    } netsvc_resolve_state;

    /**
     * One name lookup, owned by a connection for the life of the process. The
     * lookup runs on its own detached thread, so a resolver that never answers
     * holds neither the PLC scan, nor the service loop, nor a stop; the record
     * stays RUNNING until that thread ends.
     */
    typedef struct netsvc_resolve_request
    {
        _Atomic int state;
        char host[NETSVC_HOST_MAX + 1];
        uint16_t port;
        int status;
        netsvc_addr_list result;
    } netsvc_resolve_request;

    /**
     * Parses `host` as a numeric IPv4 or IPv6 address, without a lookup.
     *
     * @return true with `out` filled when `host` is numeric; false otherwise.
     */
    bool netsvc_resolve_numeric(const char *host, uint16_t port, netsvc_addr_list *out);

    /**
     * Starts a lookup of `host` on a detached thread.
     *
     * @return 0 when started; -1 when the request is still RUNNING or the thread
     *         could not be created.
     */
    int netsvc_resolve_start(netsvc_resolve_request *req, const char *host, uint16_t port);

    /** Reads the request's state; a DONE request's status and result are valid until
     * netsvc_resolve_reset(). */
    netsvc_resolve_state netsvc_resolve_poll(netsvc_resolve_request *req);

    /** Drops a DONE result so the request can start again; a RUNNING lookup is left to finish. */
    void netsvc_resolve_reset(netsvc_resolve_request *req);

#ifdef __cplusplus
}
#endif

#endif
