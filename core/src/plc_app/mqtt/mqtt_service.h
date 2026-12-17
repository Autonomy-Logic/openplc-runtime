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
     * Hands the loaded program's certificate table to the service: the first
     * `count` entries of `table`, published together. NULL or a count of 0 hands
     * over an empty table. The table must stay valid until the next call; the
     * service reads it only on its own thread while it sets up a TLS connection,
     * copying what it needs, and keeps no pointer into it.
     *
     * @param table The program's openplc_project_certs, or NULL.
     * @param count The program's openplc_project_certs_count.
     */
    void mqtt_service_set_project_certs(const openplc_project_cert *table, size_t count);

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

    /**
     * Test builds only: `hook` runs on the calling thread, with the slot number, each time a block
     * call holds a slot lock it took with a try-lock (claim_slot, client_poll, receive_pop); NULL
     * removes it.
     */
    void mqtt_service_test_on_block_lock(void (*hook)(uint8_t slot));
#endif

#ifdef __cplusplus
}
#endif

#endif
