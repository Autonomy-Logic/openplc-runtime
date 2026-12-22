// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_PRIORITY_H
#define NETSVC_PRIORITY_H

#ifdef __cplusplus
extern "C"
{
#endif

/** POSIX priority Cygwin maps to THREAD_PRIORITY_IDLE, the lowest level the service takes. */
#define NETSVC_CYGWIN_IDLE_PRIORITY 2

    /**
     * Mirrors Cygwin's sched_set_thread_priority and sched_get_thread_priority
     * (winsup/cygwin/sched.cc) outside the REALTIME class: the priority
     * pthread_getschedparam reports for a thread after pthread_setschedparam
     * gave it `posix_priority`. The reported value orders the Windows levels:
     * IDLE is 2, TIME_CRITICAL is 30, the others are (level + base) * 2.
     *
     * @param posix_priority Priority passed to pthread_setschedparam.
     * @param base Base priority of the process priority class (8 for NORMAL).
     * @return The reported priority, or -1 when Cygwin refuses the value (outside 1..32).
     */
    int netsvc_cygwin_reported_priority(int posix_priority, int base);

    /**
     * POSIX priority that puts the service thread one Windows level below the
     * level `task_priority` gives a task thread, and never below IDLE: the
     * highest priority whose reported level is lower, or
     * NETSVC_CYGWIN_IDLE_PRIORITY when there is none.
     *
     * @param task_priority A priority in 1..32 that a task thread runs at.
     * @param base Base priority of the process priority class.
     * @return A priority in NETSVC_CYGWIN_IDLE_PRIORITY..32.
     */
    int netsvc_cygwin_priority_below(int task_priority, int base);

#ifdef __cplusplus
}
#endif

#endif
