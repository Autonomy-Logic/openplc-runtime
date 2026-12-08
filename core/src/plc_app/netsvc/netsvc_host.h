// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_HOST_H
#define NETSVC_HOST_H

#include <poll.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>

#ifdef __cplusplus
extern "C"
{
#endif

/** Longest a service loop iteration waits for socket readiness or a timer. */
#define NETSVC_MAX_WAIT_MS 10

/** Sockets one service loop iteration can wait on. */
#define NETSVC_MAX_FDS 64

/** Stack size of every network service thread, so a locked address space does not pin the default
 * stacks. */
#define NETSVC_THREAD_STACK_BYTES (256u * 1024u)

    /** Sockets one service loop iteration waits on, with the events each asks for and, after the
     * wait, got. */
    typedef struct netsvc_poll_set
    {
        struct pollfd fds[NETSVC_MAX_FDS];
        size_t count;
    } netsvc_poll_set;

    /** What a protocol runs on the service thread at each iteration. */
    typedef struct netsvc_host_ops
    {
        /** Adds the sockets to wait on; called with an empty set. */
        void (*collect)(void *ctx, netsvc_poll_set *set);
        /** Services every connection after the wait, with the events `set` got. */
        void (*service)(void *ctx, const netsvc_poll_set *set);
    } netsvc_host_ops;

    /** One non-real-time service thread running a protocol's loop. */
    typedef struct netsvc_host
    {
        pthread_t thread;
        atomic_bool running;
        bool started;
        const netsvc_host_ops *ops;
        void *ctx;
        char name[16];
        netsvc_poll_set set;
    } netsvc_host;

    /**
     * Creates the service thread below the PLC task threads: SCHED_OTHER on Linux,
     * THREAD_PRIORITY_BELOW_NORMAL on Windows (MSYS2), and logs the priority it got.
     * Each iteration collects sockets, waits at most NETSVC_MAX_WAIT_MS and services.
     *
     * @param host Host to start; not running.
     * @param name Thread name, at most 15 characters are kept.
     * @param ops The protocol's loop callbacks.
     * @param ctx Passed to every callback.
     * @return 0 on success, -1 when the thread could not be created.
     */
    int netsvc_host_start(netsvc_host *host, const char *name, const netsvc_host_ops *ops,
                          void *ctx);

    /** Asks the service thread to finish its iteration and joins it; does nothing when not started.
     */
    void netsvc_host_stop(netsvc_host *host);

    /**
     * Fills `attr` for a network service helper thread: SCHED_OTHER where the
     * platform takes it, and NETSVC_THREAD_STACK_BYTES of stack.
     *
     * @return 0 on success, an errno value otherwise.
     */
    int netsvc_thread_attr_init(pthread_attr_t *attr);

#ifdef __cplusplus
}
#endif

#endif
