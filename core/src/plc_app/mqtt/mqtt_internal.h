// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef MQTT_INTERNAL_H
#define MQTT_INTERNAL_H

#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "include/openplc_mqtt.h"
#include "netsvc/netsvc_resolver.h"
#include "netsvc/netsvc_slot.h"
#include "netsvc/netsvc_transport.h"

/** Connection slots of Runtime v4; slot numbers seen by programs are 1 to this. */
#define MQTT_MAX_CONNECTIONS 16

/** Longest broker, client ID, username, password and topic, in bytes (Runtime v4 MQTT profile). */
#define MQTT_MAX_STRING_BYTES 254

/** Longest payload and will payload, in bytes (Runtime v4 MQTT profile). */
#define MQTT_MAX_PAYLOAD_BYTES 1024

/** Publish jobs one connection holds, in flight or finished and still readable. */
#define MQTT_JOBS_PER_CONNECTION 32

/** Bits of a job handle that hold the job's index in its connection. */
#define MQTT_JOB_INDEX_BITS 5

/** A publish or a PINGREQ not acknowledged within this ends with a timeout. */
#define MQTT_ACK_TIMEOUT_MS 10000u

/** Delay before a failed or lost connection is tried again while enabled. */
#define MQTT_RETRY_DELAY_MS 1000u

/** Keep-alive when the block gives none. */
#define MQTT_DEFAULT_KEEP_ALIVE_MS 30000u

/** Connect timeout, name resolution included, when the block gives none. */
#define MQTT_DEFAULT_CONNECT_TIMEOUT_MS 10000u

/** Broker port of a plain connection when PORT is 0. */
#define MQTT_DEFAULT_PORT 1883u

/** Broker port of a TLS connection when PORT is 0. */
#define MQTT_DEFAULT_TLS_PORT 8883u

/** Length of a generated client ID: the MQTT 3.1.1 limit every broker accepts. */
#define MQTT_GENERATED_ID_LEN 23

/** Bytes queued for the socket per connection. */
#define MQTT_OUT_BUFFER_BYTES 8192u

/** Bytes of incoming packets buffered per connection. */
#define MQTT_IN_BUFFER_BYTES 2048u

/** Room a publish leaves in the outgoing buffer, so PINGREQ and DISCONNECT always fit. */
#define MQTT_CONTROL_RESERVE_BYTES 16u

/** State of a connection slot, shared with the PLC tasks. */
typedef enum mqtt_slot_state
{
    MQTT_SLOT_FREE,
    MQTT_SLOT_CLAIMING,
    MQTT_SLOT_ACTIVE,
    MQTT_SLOT_CLOSING
} mqtt_slot_state;

/** State of a publish job, shared with the PLC tasks. */
typedef enum mqtt_job_state
{
    MQTT_JOB_FREE,
    MQTT_JOB_FILLING,
    MQTT_JOB_QUEUED,
    MQTT_JOB_SENT,
    MQTT_JOB_DONE,
    MQTT_JOB_FAILED
} mqtt_job_state;

/** Where a connection is in its life; service thread only. */
typedef enum mqtt_phase
{
    MQTT_PHASE_WAIT_RETRY,
    MQTT_PHASE_RESOLVING,
    MQTT_PHASE_TCP_CONNECTING,
    MQTT_PHASE_MQTT_CONNECTING,
    MQTT_PHASE_CONNECTED,
    MQTT_PHASE_CONFIG_ERROR
} mqtt_phase;

/**
 * One publish job. A PLC task claims it with a compare-and-swap, fills it and
 * publishes it QUEUED; the service sends it and ends it DONE or FAILED. The
 * handle changes on every claim, so a stale handle never reads a newer job.
 */
typedef struct mqtt_job
{
    _Atomic int state;
    _Atomic uint16_t handle;
    _Atomic int error_code;
    uint16_t generation;
    uint32_t order;
    uint32_t finished_seq;
    uint64_t start_ms;
    uint8_t qos;
    bool retain;
    uint16_t topic_len;
    size_t payload_len;
    char topic[MQTT_MAX_STRING_BYTES];
    uint8_t payload[MQTT_MAX_PAYLOAD_BYTES];
    uint16_t packet_id;
    uint64_t flush_mark;
} mqtt_job;

/** The configuration snapshotted on the rising edge of enable. */
typedef struct mqtt_config
{
    char broker[MQTT_MAX_STRING_BYTES + 1];
    uint16_t port;
    char client_id[MQTT_MAX_STRING_BYTES];
    uint16_t client_id_len;
    char username[MQTT_MAX_STRING_BYTES];
    uint16_t username_len;
    char password[MQTT_MAX_STRING_BYTES];
    uint16_t password_len;
    uint16_t keep_alive_s;
    uint32_t connect_timeout_ms;
    char will_topic[MQTT_MAX_STRING_BYTES];
    uint16_t will_topic_len;
    uint8_t will_payload[MQTT_MAX_PAYLOAD_BYTES];
    size_t will_payload_len;
    uint8_t will_qos;
    bool will_retain;
} mqtt_config;

/**
 * One connection slot. The atomics are read by PLC tasks without the lock; the
 * configuration is written by a PLC task under the lock while the slot is
 * CLAIMING; everything below `config_error` belongs to the service thread,
 * which touches it only under the lock.
 */
typedef struct mqtt_connection
{
    netsvc_slot_lock lock;
    uint8_t number;
    _Atomic int state;
    atomic_bool connected;
    atomic_bool connecting;
    _Atomic int error_code;
    _Atomic uint32_t next_order;
    mqtt_job jobs[MQTT_JOBS_PER_CONNECTION];

    mqtt_config cfg;
    openplc_mqtt_err config_error;

    mqtt_phase phase;
    bool fresh;
    netsvc_conn conn;
    netsvc_resolve_request resolve;
    netsvc_addr_list addrs;
    size_t addr_index;
    int poll_index;
    uint64_t attempt_deadline_ms;
    uint64_t retry_at_ms;
    uint64_t last_tx_ms;
    bool ping_pending;
    uint64_t ping_sent_ms;
    uint8_t out[MQTT_OUT_BUFFER_BYTES];
    size_t out_head;
    size_t out_tail;
    uint64_t out_queued_total;
    uint64_t out_flushed_total;
    uint8_t in[MQTT_IN_BUFFER_BYTES];
    size_t in_len;
    uint16_t next_packet_id;
    uint32_t finished_seq;
    char generated_id[MQTT_GENERATED_ID_LEN + 1];
    openplc_mqtt_err logged_error;
    bool logged_connected;
} mqtt_connection;

/** Prepares a connection slot once, at service start; 0 on success. */
int mqtt_session_init(mqtt_connection *c, uint8_t number);

/** Service thread: the socket and events the connection waits on, or -1 for none. */
int mqtt_session_poll_fd(const mqtt_connection *c, short *events);

/** Service thread, under the slot lock: advances an ACTIVE connection with the events its socket
 * got. */
void mqtt_session_step(mqtt_connection *c, short revents, uint64_t now_ms);

/**
 * Under the slot lock, from the service thread or the stop path: sends
 * DISCONNECT when connected and it fits the socket at once, closes without
 * waiting, ends jobs in flight with CONNECTION_LOST and wipes the credentials.
 */
void mqtt_session_close(mqtt_connection *c, const char *why);

/** Seeds the generated client IDs; called once at service start. */
void mqtt_session_seed_ids(void);

#endif
