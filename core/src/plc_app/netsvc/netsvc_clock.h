// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_CLOCK_H
#define NETSVC_CLOCK_H

#include <stdint.h>

#ifdef __cplusplus
extern "C"
{
#endif

    /**
     * Monotonic milliseconds, the only time source of the network service and its
     * protocols: CLOCK_MONOTONIC, or QueryPerformanceCounter on Windows, unless a
     * test replaced it.
     *
     * @return Milliseconds since an arbitrary fixed point.
     */
    uint64_t netsvc_now_ms(void);

#ifdef OPENPLC_MQTT_TEST_HOOKS
    /**
     * Replaces the time source of netsvc_now_ms(); test builds only.
     *
     * @param now_ms The replacement, or NULL to restore the monotonic clock.
     */
    void netsvc_test_set_clock(uint64_t (*now_ms)(void));
#endif

#ifdef __cplusplus
}
#endif

#endif
