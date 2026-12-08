// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include "netsvc_host.h"

#include <sched.h>
#include <stdio.h>
#include <string.h>
#include <time.h>

#include "utils/log.h"

#if defined(__CYGWIN__) || defined(__MSYS__)
/**
 * Drops the calling thread one Windows priority level below the level it was
 * created at. Cygwin maps a POSIX priority p to the Windows level
 * (p / 2) - base of the process priority class, and reports (level + base) * 2,
 * so two POSIX steps below the inherited THREAD_PRIORITY_NORMAL are
 * THREAD_PRIORITY_BELOW_NORMAL.
 */
static void lower_service_priority(const char *name)
{
    struct sched_param sp;
    int policy = 0;
    int rc     = pthread_getschedparam(pthread_self(), &policy, &sp);
    if (rc == 0)
    {
        sp.sched_priority -= 2;
        rc = pthread_setschedparam(pthread_self(), SCHED_FIFO, &sp);
    }
    if (rc != 0)
    {
        log_warn("[netsvc] %s: could not lower the thread priority (%s)", name, strerror(rc));
        return;
    }
    if (pthread_getschedparam(pthread_self(), &policy, &sp) == 0)
        log_info("[netsvc] %s: Windows thread priority BELOW_NORMAL (POSIX priority %d)", name,
                 sp.sched_priority);
}
#else
/** Logs the scheduling the service thread runs with: SCHED_OTHER, below every SCHED_FIFO PLC task.
 */
static void lower_service_priority(const char *name)
{
    struct sched_param sp;
    int policy = 0;
    int rc     = pthread_getschedparam(pthread_self(), &policy, &sp);
    if (rc != 0)
    {
        log_warn("[netsvc] %s: could not read the thread scheduling (%s)", name, strerror(rc));
        return;
    }
    if (policy != SCHED_OTHER)
    {
        sp.sched_priority = 0;
        rc                = pthread_setschedparam(pthread_self(), SCHED_OTHER, &sp);
        if (rc != 0)
        {
            log_warn("[netsvc] %s: could not switch to SCHED_OTHER (%s)", name, strerror(rc));
            return;
        }
    }
    log_info("[netsvc] %s: SCHED_OTHER, below the SCHED_FIFO PLC tasks", name);
}
#endif

/** Body of the service thread: collect, wait at most NETSVC_MAX_WAIT_MS, service, until stopped. */
static void *host_main(void *arg)
{
    netsvc_host *host = (netsvc_host *)arg;
#if !defined(__CYGWIN__) && !defined(__MSYS__) && defined(__linux__)
    pthread_setname_np(pthread_self(), host->name);
#endif
    lower_service_priority(host->name);

    netsvc_poll_set *set = &host->set;
    while (atomic_load_explicit(&host->running, memory_order_acquire))
    {
        set->count = 0;
        host->ops->collect(host->ctx, set);
        if (set->count > 0)
        {
            if (poll(set->fds, (nfds_t)set->count, NETSVC_MAX_WAIT_MS) < 0)
            {
                for (size_t i = 0; i < set->count; ++i)
                    set->fds[i].revents = 0;
            }
        }
        else
        {
            struct timespec wait = {0, NETSVC_MAX_WAIT_MS * 1000000L};
            nanosleep(&wait, NULL);
        }
        host->ops->service(host->ctx, set);
    }
    return NULL;
}

int netsvc_thread_attr_init(pthread_attr_t *attr)
{
    int rc = pthread_attr_init(attr);
    if (rc != 0)
        return rc;
    rc = pthread_attr_setstacksize(attr, NETSVC_THREAD_STACK_BYTES);
    if (rc != 0)
    {
        pthread_attr_destroy(attr);
        return rc;
    }
#if !defined(__CYGWIN__) && !defined(__MSYS__)
    struct sched_param sp = {.sched_priority = 0};
    if (pthread_attr_setinheritsched(attr, PTHREAD_EXPLICIT_SCHED) != 0 ||
        pthread_attr_setschedpolicy(attr, SCHED_OTHER) != 0 ||
        pthread_attr_setschedparam(attr, &sp) != 0)
    {
        pthread_attr_setinheritsched(attr, PTHREAD_INHERIT_SCHED);
    }
#endif
    return 0;
}

int netsvc_host_start(netsvc_host *host, const char *name, const netsvc_host_ops *ops, void *ctx)
{
    if (host->started)
        return 0;
    host->ops = ops;
    host->ctx = ctx;
    snprintf(host->name, sizeof host->name, "%s", name);
    atomic_store_explicit(&host->running, true, memory_order_release);

    pthread_attr_t attr;
    int rc = netsvc_thread_attr_init(&attr);
    if (rc != 0)
    {
        log_error("[netsvc] %s: thread attributes failed (%s)", host->name, strerror(rc));
        return -1;
    }
    rc = pthread_create(&host->thread, &attr, host_main, host);
    pthread_attr_destroy(&attr);
    if (rc != 0)
    {
        atomic_store_explicit(&host->running, false, memory_order_release);
        log_error("[netsvc] %s: could not create the service thread (%s)", host->name,
                  strerror(rc));
        return -1;
    }
    host->started = true;
    return 0;
}

void netsvc_host_stop(netsvc_host *host)
{
    if (!host->started)
        return;
    atomic_store_explicit(&host->running, false, memory_order_release);
    pthread_join(host->thread, NULL);
    host->started = false;
}
