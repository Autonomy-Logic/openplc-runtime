// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "netsvc_priority.h"

/** Windows thread levels Cygwin passes to SetThreadPriority outside the REALTIME class. */
enum
{
    WIN_LEVEL_LOWEST  = -2,
    WIN_LEVEL_HIGHEST = 2
};

int netsvc_cygwin_reported_priority(int posix_priority, int base)
{
    if (posix_priority < 1 || posix_priority > 32)
        return -1;
    int half = posix_priority >> 1;
    if (half <= 1)
        return NETSVC_CYGWIN_IDLE_PRIORITY;
    if (half >= 15)
        return 30;
    int level = half - base;
    if (level < WIN_LEVEL_LOWEST)
        level = WIN_LEVEL_LOWEST;
    else if (level > WIN_LEVEL_HIGHEST)
        level = WIN_LEVEL_HIGHEST;
    return (level + base) << 1;
}

int netsvc_cygwin_priority_below(int task_priority, int base)
{
    int task_level = netsvc_cygwin_reported_priority(task_priority, base);
    for (int p = task_priority - 1; p > NETSVC_CYGWIN_IDLE_PRIORITY; --p)
    {
        if (netsvc_cygwin_reported_priority(p, base) < task_level)
            return p;
    }
    return NETSVC_CYGWIN_IDLE_PRIORITY;
}
