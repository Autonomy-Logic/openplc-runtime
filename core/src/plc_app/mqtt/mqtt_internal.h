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

/** Longest client private key in PEM, in bytes: the length of MQTT_CLIENT's CLIENT_KEY. */
#define MQTT_MAX_KEY_BYTES 2048

/** Longest payload and will payload, in bytes (Runtime v4 MQTT profile). */
#define MQTT_MAX_PAYLOAD_BYTES 1024

/** Publish and unsubscribe jobs one connection holds, in flight or finished and still readable. */
#define MQTT_JOBS_PER_CONNECTION 32

/** Bits of a job handle that hold the job's index in its connection. */
#define MQTT_JOB_INDEX_BITS 5

/** Subscriptions one connection holds (Runtime v4 MQTT profile). */
#define MQTT_SUBS_PER_CONNECTION 16

/** Bits of a subscription handle that hold the subscription's index in its connection. */
#define MQTT_SUB_INDEX_BITS 4

/** Messages one subscription queues until the program reads them. */
#define MQTT_QUEUE_DEPTH 16

/** Incoming packets one connection handles per service iteration at most. */
#define MQTT_RECEIVE_BOUND 16

/** A publish, subscribe, unsubscribe or PINGREQ not acknowledged within this ends with a timeout.
 */
#define MQTT_ACK_TIMEOUT_MS 10000u

/** Delay before the first retry of a failed or lost connection while enabled. */
#define MQTT_RETRY_FIRST_MS 1000u

/** Times the retry delay doubles after the first: 1, 2, 4, 8 and 16 s. */
#define MQTT_RETRY_DOUBLINGS 4u

/** Delay between retries once the doublings are spent. */
#define MQTT_RETRY_STEADY_MS 30000u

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

/** What a job does. */
typedef enum mqtt_job_kind
{
    MQTT_JOB_PUBLISH,
    MQTT_JOB_UNSUBSCRIBE
} mqtt_job_kind;

/**
 * State of a subscription, shared with the PLC tasks. QUEUED and SENT are the
 * program's request; RESTORE and RESTORE_SENT an active subscription waiting to
 * be subscribed again after a reconnection; ENDED keeps its last error readable.
 */
typedef enum mqtt_sub_state
{
    MQTT_SUB_FREE,
    MQTT_SUB_FILLING,
    MQTT_SUB_QUEUED,
    MQTT_SUB_SENT,
    MQTT_SUB_ACTIVE,
    MQTT_SUB_RESTORE,
    MQTT_SUB_RESTORE_SENT,
    MQTT_SUB_ENDED
} mqtt_sub_state;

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
 * One publish or unsubscribe job, its filter in `topic`. A PLC task claims it
 * with a compare-and-swap, fills it and queues it; the service ends it DONE or
 * FAILED. The handle changes on every claim, so a stale handle never reads it.
 * `read_handle` is the handle whose end job_poll returned, 0 when none.
 */
typedef struct mqtt_job
{
    _Atomic int state;
    _Atomic uint16_t handle;
    _Atomic uint16_t read_handle;
    _Atomic int error_code;
    uint8_t kind;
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

/** One received message waiting in a subscription's queue. */
typedef struct mqtt_message
{
    uint16_t topic_len;
    uint16_t payload_len;
    char topic[MQTT_MAX_STRING_BYTES];
    uint8_t payload[MQTT_MAX_PAYLOAD_BYTES];
} mqtt_message;

/**
 * One subscription. A PLC task claims it with a compare-and-swap and queues it;
 * the service subscribes, fills its queue and ends it. The atomics are read
 * without the lock; the queue is touched only under the slot lock.
 */
typedef struct mqtt_subscription
{
    _Atomic int state;
    _Atomic uint8_t handle;
    _Atomic int last_error;
    _Atomic uint32_t lost_count;
    uint8_t generation;
    uint8_t qos;
    uint16_t filter_len;
    uint16_t packet_id;
    uint32_t order;
    uint32_t finished_seq;
    uint64_t start_ms;
    char filter[MQTT_MAX_STRING_BYTES];
    uint8_t head;
    uint8_t count;
    mqtt_message queue[MQTT_QUEUE_DEPTH];
} mqtt_subscription;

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
    bool tls;
    char ca_cert_name[MQTT_MAX_STRING_BYTES];
    uint16_t ca_cert_name_len;
    char client_cert_name[MQTT_MAX_STRING_BYTES];
    uint16_t client_cert_name_len;
    char client_key[MQTT_MAX_KEY_BYTES];
    uint16_t client_key_len;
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
    mqtt_subscription subs[MQTT_SUBS_PER_CONNECTION];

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
    uint32_t retry_count;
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
    size_t in_skip;
    bool in_skip_id;
    size_t in_skip_tail;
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
 * Under the slot lock: empties the outgoing buffer, wiping it, and counts its
 * unsent bytes as flushed, so a later job's flush mark measures only bytes
 * queued after this call.
 */
void mqtt_session_discard_output(mqtt_connection *c);

/**
 * Under the slot lock, from the service thread or the stop path: sends
 * DISCONNECT when connected and it fits the socket at once, closes without
 * waiting, ends jobs in flight with CONNECTION_LOST and wipes the credentials.
 */
void mqtt_session_close(mqtt_connection *c, const char *why);

/** Reads one entry of the project certificate table: its PEM text, `pem_len` bytes. */
typedef openplc_mqtt_err (*mqtt_cert_reader)(const char *pem, size_t pem_len, void *arg);

/**
 * Finds the entry of the project certificate table whose name equals `name`
 * byte for byte and hands its PEM to `read` while the table cannot change.
 *
 * @return CERT_NAME_UNKNOWN when no entry has that name, otherwise what `read` returns.
 */
openplc_mqtt_err mqtt_certs_read(const char *name, size_t name_len, mqtt_cert_reader read,
                                 void *arg);

/**
 * Service thread, slot lock held: builds the TLS context of `c` from its
 * configuration (trust in the system CA bundle and the CA_CERT entry, the
 * CLIENT_CERT entry with CLIENT_KEY), hands it to the connection and wipes the
 * key copy, whatever the result.
 *
 * @return OK, CERT_NAME_UNKNOWN, CERT_INVALID, CLIENT_KEY_MISMATCH, or
 *         TLS_HANDSHAKE_FAILED when OpenSSL could not set TLS up.
 */
openplc_mqtt_err mqtt_tls_prepare(mqtt_connection *c);

/** Seeds the generated client IDs; called once at service start. */
void mqtt_session_seed_ids(void);

/** Prepares the subscriptions of a slot once, at service start. */
void mqtt_subs_init(mqtt_connection *c);

/** Rising edge of enable, slot lock held: drops the subscriptions of the slot's previous use. */
void mqtt_subs_reset(mqtt_connection *c);

/** True when a subscribe awaiting its SUBACK holds `packet_id`. */
bool mqtt_subs_packet_id_used(const mqtt_connection *c, uint16_t packet_id);

/** The subscription to subscribe next: one to restore, else the oldest the program queued, or NULL.
 */
mqtt_subscription *mqtt_subs_next_to_send(mqtt_connection *c);

/** Ends a subscription and empties its queue; `code` OK keeps the last error it had. */
void mqtt_subs_end(mqtt_connection *c, mqtt_subscription *s, openplc_mqtt_err code);

/** SUBSCRIBE for `s` was queued with `packet_id`: it now awaits its SUBACK, timed from `now`. */
void mqtt_subs_sent(mqtt_subscription *s, uint16_t packet_id, uint64_t now);

/**
 * Applies the return code of a SUBACK: 0 or 1 makes the subscribe awaiting
 * `packet_id` active, 0x80 ends it with SUBSCRIPTION_REFUSED. A SUBACK for no
 * pending subscribe is ignored.
 *
 * @return false when the return code breaks the protocol.
 */
bool mqtt_subs_on_suback(mqtt_connection *c, uint16_t packet_id, uint8_t code);

/** Applies an UNSUBACK for `filter`: every active subscription with that exact filter ends. */
void mqtt_subs_on_unsuback(mqtt_connection *c, const char *filter, size_t filter_len);

/**
 * Hands a received message to every active subscription whose filter matches
 * `topic`: queued when it fits the profile and the queue, otherwise refused
 * with TOO_LONG or QUEUE_OVERFLOW and counted as lost on overflow; an
 * overflow keeps a pending TOO_LONG.
 */
void mqtt_subs_deliver(mqtt_connection *c, const char *topic, size_t topic_len,
                       const uint8_t *payload, size_t payload_len);

/** Refuses a message whose topic or payload is over the profile maximum: TOO_LONG on every
 * matching subscription. */
void mqtt_subs_refuse_too_long(mqtt_connection *c, const char *topic, size_t topic_len);

/** Refuses a message whose topic is too long to buffer and is dropped unread: TOO_LONG on every
 * active subscription whose filter has a wildcard. */
void mqtt_subs_refuse_unread_topic(mqtt_connection *c);

/** Ends the subscribes awaiting a SUBACK for more than the acknowledgement timeout with
 * ACK_TIMEOUT. */
void mqtt_subs_settle(mqtt_connection *c, uint64_t now);

/** Connection not up: the program's subscribes in flight end with CONNECTION_LOST. */
void mqtt_subs_fail_pending(mqtt_connection *c);

/** Connection lost while enabled: in-flight requests end, active subscriptions wait to be
 * restored. */
void mqtt_subs_connection_lost(mqtt_connection *c);

/** Connection closed by the program or the stop path: every subscription ends with
 * CONNECTION_LOST. */
void mqtt_subs_close(mqtt_connection *c);

#endif
