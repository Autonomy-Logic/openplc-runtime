// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Fake time for the MQTT host tests: a millisecond counter installed as the
// network service's clock through the netsvc_test_set_clock seam
// (OPENPLC_MQTT_TEST_HOOKS). Only the test advances it, so it never moves
// while the test waits in real time. Test tooling only; it has no tests of its own.

#ifndef MQTT_FAKE_CLOCK_H
#define MQTT_FAKE_CLOCK_H

#include "netsvc/netsvc_clock.h"

#include <atomic>
#include <cstdint>

namespace fake_clock
{

/** Fake reading at install; far from 0 so no timer of the service starts at zero. */
constexpr uint64_t START_MS = 1000000;

inline std::atomic<uint64_t> g_now_ms{START_MS};

/** The fake time, in milliseconds. */
inline uint64_t now_ms()
{
    return g_now_ms.load();
}

extern "C" inline uint64_t fake_clock_read(void)
{
    return g_now_ms.load();
}

/** Makes the network service read the fake time from now on. */
inline void install()
{
    netsvc_test_set_clock(&fake_clock_read);
}

/** Moves the fake time forward by `ms`. */
inline void advance(uint64_t ms)
{
    g_now_ms.fetch_add(ms);
}

}  // namespace fake_clock

#endif
