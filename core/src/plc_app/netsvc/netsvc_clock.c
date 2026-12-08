// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "netsvc_clock.h"

#include <stdatomic.h>
#include <time.h>

/** Reads CLOCK_MONOTONIC in milliseconds; MSYS2/Cygwin serves it from QueryPerformanceCounter. */
static uint64_t monotonic_ms(void)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0)
        return 0;
    return (uint64_t)ts.tv_sec * 1000u + (uint64_t)ts.tv_nsec / 1000000u;
}

#ifdef OPENPLC_MQTT_TEST_HOOKS
/** Replacement time source set by a test; NULL reads the monotonic clock. */
static _Atomic(uint64_t (*)(void)) g_test_clock = NULL;

void netsvc_test_set_clock(uint64_t (*now_ms)(void))
{
    atomic_store_explicit(&g_test_clock, now_ms, memory_order_release);
}
#endif

uint64_t netsvc_now_ms(void)
{
#ifdef OPENPLC_MQTT_TEST_HOOKS
    uint64_t (*test_clock)(void) = atomic_load_explicit(&g_test_clock, memory_order_acquire);
    if (test_clock != NULL)
        return test_clock();
#endif
    return monotonic_ms();
}
