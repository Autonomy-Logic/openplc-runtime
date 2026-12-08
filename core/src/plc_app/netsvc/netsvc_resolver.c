// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "netsvc_resolver.h"

#include <netdb.h>
#include <netinet/in.h>
#include <pthread.h>
#include <stdio.h>
#include <string.h>

#include "netsvc_host.h"

/** Keeps the first NETSVC_RESOLVE_MAX_ADDRS IPv4 and IPv6 addresses of `list`, with `port` set. */
static void keep_addresses(netsvc_addr_list *out, const struct addrinfo *list, uint16_t port)
{
    out->count = 0;
    for (const struct addrinfo *ai = list; ai != NULL && out->count < NETSVC_RESOLVE_MAX_ADDRS;
         ai                        = ai->ai_next)
    {
        struct sockaddr_storage *slot = &out->addrs[out->count];
        if (ai->ai_family == AF_INET && ai->ai_addrlen >= sizeof(struct sockaddr_in))
        {
            struct sockaddr_in sin;
            memcpy(&sin, ai->ai_addr, sizeof sin);
            sin.sin_port = htons(port);
            memset(slot, 0, sizeof *slot);
            memcpy(slot, &sin, sizeof sin);
            out->lens[out->count] = (socklen_t)sizeof sin;
        }
        else if (ai->ai_family == AF_INET6 && ai->ai_addrlen >= sizeof(struct sockaddr_in6))
        {
            struct sockaddr_in6 sin6;
            memcpy(&sin6, ai->ai_addr, sizeof sin6);
            sin6.sin6_port = htons(port);
            memset(slot, 0, sizeof *slot);
            memcpy(slot, &sin6, sizeof sin6);
            out->lens[out->count] = (socklen_t)sizeof sin6;
        }
        else
        {
            continue;
        }
        out->count++;
    }
}

/** Runs getaddrinfo for TCP with `flags`; returns its status, EAI_NONAME when no address is usable.
 */
static int lookup(const char *host, uint16_t port, int flags, netsvc_addr_list *out)
{
    struct addrinfo hints;
    memset(&hints, 0, sizeof hints);
    hints.ai_family       = AF_UNSPEC;
    hints.ai_socktype     = SOCK_STREAM;
    hints.ai_flags        = flags;
    struct addrinfo *list = NULL;
    int rc                = getaddrinfo(host, NULL, &hints, &list);
    out->count            = 0;
    if (rc == 0)
    {
        keep_addresses(out, list, port);
        freeaddrinfo(list);
        if (out->count == 0)
            rc = EAI_NONAME;
    }
    return rc;
}

/** Body of a lookup thread: resolves the request's host, then publishes DONE. */
static void *resolve_main(void *arg)
{
    netsvc_resolve_request *req = (netsvc_resolve_request *)arg;
    req->status                 = lookup(req->host, req->port, 0, &req->result);
    atomic_store_explicit(&req->state, NETSVC_RESOLVE_DONE, memory_order_release);
    return NULL;
}

bool netsvc_resolve_numeric(const char *host, uint16_t port, netsvc_addr_list *out)
{
    return lookup(host, port, AI_NUMERICHOST, out) == 0;
}

int netsvc_resolve_start(netsvc_resolve_request *req, const char *host, uint16_t port)
{
    if (atomic_load_explicit(&req->state, memory_order_acquire) == NETSVC_RESOLVE_RUNNING)
        return -1;
    snprintf(req->host, sizeof req->host, "%s", host);
    req->port         = port;
    req->status       = 0;
    req->result.count = 0;
    atomic_store_explicit(&req->state, NETSVC_RESOLVE_RUNNING, memory_order_release);

    pthread_attr_t attr;
    if (netsvc_thread_attr_init(&attr) != 0)
    {
        atomic_store_explicit(&req->state, NETSVC_RESOLVE_IDLE, memory_order_release);
        return -1;
    }
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    pthread_t thread;
    int rc = pthread_create(&thread, &attr, resolve_main, req);
    pthread_attr_destroy(&attr);
    if (rc != 0)
    {
        atomic_store_explicit(&req->state, NETSVC_RESOLVE_IDLE, memory_order_release);
        return -1;
    }
    return 0;
}

netsvc_resolve_state netsvc_resolve_poll(netsvc_resolve_request *req)
{
    return (netsvc_resolve_state)atomic_load_explicit(&req->state, memory_order_acquire);
}

void netsvc_resolve_reset(netsvc_resolve_request *req)
{
    int done = NETSVC_RESOLVE_DONE;
    atomic_compare_exchange_strong_explicit(&req->state, &done, NETSVC_RESOLVE_IDLE,
                                            memory_order_acq_rel, memory_order_acquire);
}
