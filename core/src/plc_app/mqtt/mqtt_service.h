// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef MQTT_SERVICE_H
#define MQTT_SERVICE_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "include/openplc_mqtt_bind.h"

#ifdef __cplusplus
extern "C"
{
#endif

    /**
     * Starts the MQTT service thread on the network service; plc_main calls it once
     * at start-up. Connection slots are static, so nothing is allocated later.
     *
     * @return 0 on success (also when already running), -1 when the thread could not start.
     */
    int mqtt_service_start(void);

    /** The operations table symbols_init binds into a program; NULL while the service is not
     * running. */
    const openplc_mqtt_ops *mqtt_service_ops(void);

    /**
     * Program start: moves the service thread below the program's task threads on
     * Windows, as netsvc_host_follow_tasks describes; does nothing while the service
     * is not running.
     *
     * @param task_fifo The SCHED_FIFO priority of each task (plc_task_fifo_priority).
     * @param count Number of tasks.
     * Call it from the thread that creates the task threads, before it creates them.
     */
    void mqtt_service_follow_tasks(const int *task_fifo, size_t count);

    /**
     * Stop path: closes every connection without waiting for the network, sending
     * DISCONNECT only when it fits the socket at once, and frees every slot. Jobs in
     * flight end with OPENPLC_MQTT_ERR_CONNECTION_LOST.
     */
    void mqtt_service_close_all(void);

    /** Closes all connections, then stops and joins the service thread; plc_main calls it at exit.
     */
    void mqtt_service_stop(void);

#ifdef OPENPLC_MQTT_TEST_HOOKS
    /**
     * Test builds only: with `hold` true the service thread stays inside the part
     * of its loop that services `slot`, holding that slot's lock, until it is
     * called again with `hold` false.
     */
    void mqtt_service_test_hold_slot(uint8_t slot, bool hold);
#endif

#ifdef __cplusplus
}
#endif

#endif
