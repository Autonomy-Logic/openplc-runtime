// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include "netsvc_host.h"
#include "netsvc_priority.h"

#include <sched.h>
#include <stdio.h>
#include <string.h>
#include <time.h>

#include "utils/log.h"

#if defined(__CYGWIN__) || defined(__MSYS__)
/** Name of the Windows thread level behind a priority pthread_getschedparam reports. */
static const char *win_level_name(int reported, int base)
{
    if (reported <= NETSVC_CYGWIN_IDLE_PRIORITY)
        return "IDLE";
    if (reported >= 30)
        return "TIME_CRITICAL";
    switch ((reported >> 1) - base)
    {
    case -2:
        return "LOWEST";
    case -1:
        return "BELOW_NORMAL";
    case 0:
        return "NORMAL";
    case 1:
        return "ABOVE_NORMAL";
    case 2:
        return "HIGHEST";
    default:
        return "OTHER";
    }
}

/** Gives the calling thread `priority` through Cygwin; the priority Cygwin then reports, or -1. */
static int set_own_priority(const char *name, int priority)
{
    struct sched_param sp = {.sched_priority = priority};
    int policy            = 0;
    int rc                = pthread_setschedparam(pthread_self(), SCHED_FIFO, &sp);
    if (rc == 0)
        rc = pthread_getschedparam(pthread_self(), &policy, &sp);
    if (rc != 0)
    {
        log_warn("[netsvc] %s: could not set the thread priority (%s)", name, strerror(rc));
        return -1;
    }
    return sp.sched_priority;
}

/**
 * Reads the base priority of the process priority class: Cygwin reports
 * (LOWEST + base) * 2 for POSIX priority 4 outside the REALTIME class. When that
 * fails, the inherited THREAD_PRIORITY_NORMAL level, reported as base * 2, is used.
 */
static int read_win_base(const char *name, int inherited)
{
    struct sched_param sp = {.sched_priority = 4};
    int policy            = 0;
    if (pthread_setschedparam(pthread_self(), SCHED_FIFO, &sp) == 0 &&
        pthread_getschedparam(pthread_self(), &policy, &sp) == 0 &&
        sp.sched_priority > NETSVC_CYGWIN_IDLE_PRIORITY)
        return (sp.sched_priority >> 1) + 2;
    log_warn("[netsvc] %s: could not read the process priority class, assuming the inherited level "
             "is NORMAL",
             name);
    return inherited >> 1;
}

/** Puts the service thread one Windows level below `task_priority`'s level and logs both levels.
 */
static void follow_task_priority(netsvc_host *host, int task_priority)
{
    int base     = host->win_base;
    int task     = netsvc_cygwin_reported_priority(task_priority, base);
    int reported = set_own_priority(host->name, netsvc_cygwin_priority_below(task_priority, base));
    if (reported < 0)
        return;
    log_info("[netsvc] %s: Windows thread priority %s, the program's lowest task runs at %s",
             host->name, win_level_name(reported, base), win_level_name(task, base));
}

/** Starts the service thread below the inherited NORMAL level, at BELOW_NORMAL, until a program
 * starts. */
static void lower_service_priority(netsvc_host *host)
{
    struct sched_param sp;
    int policy = 0;
    int rc     = pthread_getschedparam(pthread_self(), &policy, &sp);
    if (rc != 0)
    {
        log_warn("[netsvc] %s: could not read the thread priority (%s)", host->name, strerror(rc));
        sp.sched_priority = 16;
    }
    int inherited  = sp.sched_priority;
    host->win_base = read_win_base(host->name, inherited);
    int reported =
        set_own_priority(host->name, netsvc_cygwin_priority_below(inherited, host->win_base));
    if (reported >= 0)
        log_info("[netsvc] %s: Windows thread priority %s until a program starts", host->name,
                 win_level_name(reported, host->win_base));
}

/** Applies a task_floor that netsvc_host_follow_tasks changed since the last iteration. */
static void update_service_priority(netsvc_host *host)
{
    int floor = atomic_load_explicit(&host->task_floor, memory_order_acquire);
    if (floor == host->applied_floor)
        return;
    host->applied_floor = floor;
    follow_task_priority(host, floor);
}

void netsvc_host_follow_tasks(netsvc_host *host, const int *task_fifo, size_t count)
{
    if (!host->started || count == 0)
        return;
    struct sched_param sp;
    int policy    = 0;
    int inherited = NETSVC_CYGWIN_IDLE_PRIORITY;
    if (pthread_getschedparam(pthread_self(), &policy, &sp) == 0)
        inherited = sp.sched_priority;
    int lowest = 0;
    for (size_t i = 0; i < count; ++i)
    {
        int p = (task_fifo[i] >= 1 && task_fifo[i] <= 32) ? task_fifo[i] : inherited;
        if (lowest == 0 || p < lowest)
            lowest = p;
    }
    atomic_store_explicit(&host->task_floor, lowest, memory_order_release);
}
#else
/** Logs the scheduling the service thread runs with: SCHED_OTHER, below every SCHED_FIFO PLC task.
 */
static void lower_service_priority(netsvc_host *host)
{
    const char *name = host->name;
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

/** SCHED_OTHER already runs below every SCHED_FIFO task, so there is nothing to follow. */
static void update_service_priority(netsvc_host *host)
{
    (void)host;
}

void netsvc_host_follow_tasks(netsvc_host *host, const int *task_fifo, size_t count)
{
    (void)host;
    (void)task_fifo;
    (void)count;
}
#endif

/** Body of the service thread: collect, wait at most NETSVC_MAX_WAIT_MS, service, until stopped. */
static void *host_main(void *arg)
{
    netsvc_host *host = (netsvc_host *)arg;
#if !defined(__CYGWIN__) && !defined(__MSYS__) && defined(__linux__)
    pthread_setname_np(pthread_self(), host->name);
#endif
    lower_service_priority(host);

    netsvc_poll_set *set = &host->set;
    while (atomic_load_explicit(&host->running, memory_order_acquire))
    {
        update_service_priority(host);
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
    atomic_store_explicit(&host->task_floor, 0, memory_order_relaxed);
    host->applied_floor = 0;
    host->win_base      = 0;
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
