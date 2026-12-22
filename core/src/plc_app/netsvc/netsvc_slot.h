// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_SLOT_H
#define NETSVC_SLOT_H

#include <pthread.h>
#include <stdbool.h>

#include "utils/rt_mutex.h"

#ifdef __cplusplus
extern "C"
{
#endif

    /**
     * Lock of one service slot. The service thread enters it with
     * netsvc_slot_enter(); a PLC task only ever calls netsvc_slot_try_enter(),
     * which never waits, and reports busy when it fails.
     */
    typedef struct netsvc_slot_lock
    {
        pthread_mutex_t mutex;
    } netsvc_slot_lock;

    /** Initialises a slot lock with priority inheritance where the platform has it; 0 on success.
     */
    static inline int netsvc_slot_lock_init(netsvc_slot_lock *lock)
    {
        return rt_mutex_init(&lock->mutex);
    }

    /** Takes the slot lock without waiting; true when taken. */
    static inline bool netsvc_slot_try_enter(netsvc_slot_lock *lock)
    {
        return pthread_mutex_trylock(&lock->mutex) == 0;
    }

    /** Takes the slot lock, waiting for it; service side and stop path only, never a PLC task. */
    static inline void netsvc_slot_enter(netsvc_slot_lock *lock)
    {
        pthread_mutex_lock(&lock->mutex);
    }

    /** Releases a slot lock taken by netsvc_slot_enter() or netsvc_slot_try_enter(). */
    static inline void netsvc_slot_leave(netsvc_slot_lock *lock)
    {
        pthread_mutex_unlock(&lock->mutex);
    }

#ifdef __cplusplus
}
#endif

#endif
