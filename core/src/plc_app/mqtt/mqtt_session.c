// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include <fcntl.h>
#include <poll.h>
#include <stdio.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

#include "core_mqtt_serializer.h"
#include "mqtt_internal.h"
#include "mqtt_topic.h"
#include "netsvc/netsvc_clock.h"
#include "netsvc/netsvc_text.h"
#include "netsvc/netsvc_tls.h"
#include "utils/log.h"

/** Seed of the generated client IDs: random per process, so IDs differ across devices and restarts.
 */
static uint64_t g_id_seed;

/** Generated client IDs so far in this process; service thread only. */
static uint64_t g_id_count;

/** SplitMix64 step: a bijective 64-bit mix. */
static uint64_t mix64(uint64_t x)
{
    x += 0x9e3779b97f4a7c15ULL;
    x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9ULL;
    x = (x ^ (x >> 27)) * 0x94d049bb133111ebULL;
    return x ^ (x >> 31);
}

void mqtt_session_seed_ids(void)
{
    uint64_t seed = 0;
    int fd        = open("/dev/urandom", O_RDONLY | O_CLOEXEC);
    if (fd >= 0)
    {
        if (read(fd, &seed, sizeof seed) != (ssize_t)sizeof seed)
            seed = 0;
        close(fd);
    }
    if (seed == 0)
    {
        struct timespec ts;
        clock_gettime(CLOCK_REALTIME, &ts);
        seed =
            mix64(((uint64_t)ts.tv_sec << 32) ^ (uint64_t)ts.tv_nsec ^ ((uint64_t)getpid() << 16));
    }
    g_id_seed = seed;
}

/** Writes "openplc" and 16 characters of [0-9A-Za-z] unique to this process and call. */
static void generate_client_id(mqtt_connection *c)
{
    static const char alphabet[] = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    static const char prefix[]   = "openplc";
    const size_t prefix_len      = sizeof prefix - 1;
    uint64_t x                   = mix64(g_id_seed ^ mix64(++g_id_count) ^ c->number);
    uint64_t y                   = mix64(x);
    memcpy(c->generated_id, prefix, prefix_len);
    for (size_t i = prefix_len; i < MQTT_GENERATED_ID_LEN; ++i)
    {
        uint64_t *v        = i < prefix_len + 8 ? &x : &y;
        c->generated_id[i] = alphabet[*v % 62u];
        *v /= 62u;
    }
    c->generated_id[MQTT_GENERATED_ID_LEN] = '\0';
}

/** Short category text of an error code for log lines. */
static const char *describe(openplc_mqtt_err code)
{
    switch (code)
    {
    case OPENPLC_MQTT_ERR_NAME_RESOLUTION:
        return "name resolution failed";
    case OPENPLC_MQTT_ERR_BROKER_UNREACHABLE:
        return "broker unreachable";
    case OPENPLC_MQTT_ERR_AUTH_REFUSED:
        return "authentication refused";
    case OPENPLC_MQTT_ERR_CONNECT_REFUSED:
        return "connection refused by the broker";
    case OPENPLC_MQTT_ERR_CONNECTION_LOST:
        return "connection lost";
    case OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION:
        return "protocol violation by the broker";
    case OPENPLC_MQTT_ERR_CERT_INVALID:
        return "certificate invalid";
    case OPENPLC_MQTT_ERR_CERT_NAME_UNKNOWN:
        return "certificate name not in the project certificate list";
    case OPENPLC_MQTT_ERR_CLIENT_KEY_MISMATCH:
        return "client key does not match the client certificate";
    case OPENPLC_MQTT_ERR_CLIENT_CERT_REQUIRES_TLS:
        return "a client certificate requires TLS";
    case OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED:
        return "TLS handshake failed";
    case OPENPLC_MQTT_ERR_TOO_LONG:
        return "an input is too long";
    case OPENPLC_MQTT_ERR_INVALID_INPUT:
        return "invalid input";
    default:
        return "error";
    }
}

int mqtt_session_init(mqtt_connection *c, uint8_t number)
{
    c->number     = number;
    c->poll_index = -1;
    c->phase      = MQTT_PHASE_WAIT_RETRY;
    netsvc_conn_init(&c->conn, &netsvc_tcp_transport);
    atomic_init(&c->state, MQTT_SLOT_FREE);
    atomic_init(&c->connected, false);
    atomic_init(&c->connecting, false);
    atomic_init(&c->error_code, OPENPLC_MQTT_ERR_OK);
    atomic_init(&c->next_order, 0);
    atomic_init(&c->resolve.state, NETSVC_RESOLVE_IDLE);
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        atomic_init(&c->jobs[i].state, MQTT_JOB_FREE);
        atomic_init(&c->jobs[i].handle, 0);
        atomic_init(&c->jobs[i].read_handle, 0);
        atomic_init(&c->jobs[i].error_code, OPENPLC_MQTT_ERR_OK);
    }
    mqtt_subs_init(c);
    return netsvc_slot_lock_init(&c->lock);
}

/** Ends a job: DONE, or FAILED with `code`, readable by job_poll until the slot is taken again. */
static void finish_job(mqtt_connection *c, mqtt_job *j, mqtt_job_state state, openplc_mqtt_err code)
{
    j->finished_seq = ++c->finished_seq;
    atomic_store_explicit(&j->error_code, code, memory_order_relaxed);
    atomic_store_explicit(&j->state, state, memory_order_release);
}

/** Ends every queued or sent job with `code`; jobs already ended keep their result. */
static void fail_pending_jobs(mqtt_connection *c, openplc_mqtt_err code)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        int s = atomic_load_explicit(&c->jobs[i].state, memory_order_acquire);
        if (s == MQTT_JOB_QUEUED || s == MQTT_JOB_SENT)
            finish_job(c, &c->jobs[i], MQTT_JOB_FAILED, code);
    }
}

/** Ends the program's publishes, unsubscribes and subscribes in flight while the connection is not
 * up. */
static void fail_pending_requests(mqtt_connection *c)
{
    fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    mqtt_subs_fail_pending(c);
}

/** Free room in the outgoing buffer, after moving unsent bytes to its start. */
static size_t out_room(mqtt_connection *c)
{
    if (c->out_head > 0)
    {
        size_t pending = c->out_tail - c->out_head;
        memmove(c->out, c->out + c->out_head, pending);
        netsvc_secure_zero(c->out + pending, c->out_tail - pending);
        c->out_head = 0;
        c->out_tail = pending;
    }
    return MQTT_OUT_BUFFER_BYTES - c->out_tail;
}

/** Writes queued bytes until the socket would block; -1 when the connection failed. */
static int flush_out(mqtt_connection *c, uint64_t now)
{
    while (c->out_head < c->out_tail)
    {
        ssize_t n =
            c->conn.transport->send(&c->conn, c->out + c->out_head, c->out_tail - c->out_head);
        if (n < 0)
            return -1;
        if (n == 0)
            break;
        c->out_head += (size_t)n;
        c->out_flushed_total += (uint64_t)n;
        c->last_tx_ms = now;
    }
    if (c->out_head == c->out_tail && c->out_tail > 0)
    {
        netsvc_secure_zero(c->out, c->out_tail);
        c->out_head = 0;
        c->out_tail = 0;
    }
    return 0;
}

/** Queues a two-byte control packet (PINGREQ, DISCONNECT) serialized by `serialize`; false when it
 * does not fit. */
static bool queue_control(mqtt_connection *c, MQTTStatus_t (*serialize)(const MQTTFixedBuffer_t *))
{
    if (out_room(c) < 2u)
        return false;
    MQTTFixedBuffer_t buf = {c->out + c->out_tail, 2u};
    if (serialize(&buf) != MQTTSuccess)
        return false;
    c->out_tail += 2u;
    c->out_queued_total += 2u;
    return true;
}

void mqtt_session_discard_output(mqtt_connection *c)
{
    netsvc_secure_zero(c->out, sizeof c->out);
    c->out_head          = 0;
    c->out_tail          = 0;
    c->out_flushed_total = c->out_queued_total;
}

/** Closes the socket and drops buffered bytes, wiping them. */
static void drop_socket(mqtt_connection *c)
{
    if (netsvc_conn_is_open(&c->conn))
        c->conn.transport->close(&c->conn);
    mqtt_session_discard_output(c);
    netsvc_secure_zero(c->in, c->in_len);
    c->in_len       = 0;
    c->in_skip      = 0;
    c->in_skip_id   = false;
    c->in_skip_tail = 0;
    c->ping_pending = false;
}

/** Delay before the next attempt after `failures` failures in a row: 1, 2, 4, 8 and 16 s, then 30
 * s. */
static uint32_t retry_delay_ms(uint32_t failures)
{
    if (failures > MQTT_RETRY_DOUBLINGS)
        return MQTT_RETRY_STEADY_MS;
    return MQTT_RETRY_FIRST_MS << failures;
}

/** Ends an attempt or a connection with `code` and schedules the retry on the backoff. */
static void fail_connection(mqtt_connection *c, openplc_mqtt_err code, uint64_t now)
{
    bool was_connected = c->phase == MQTT_PHASE_CONNECTED;
    drop_socket(c);
    netsvc_resolve_reset(&c->resolve);
    fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    mqtt_subs_connection_lost(c);
    atomic_store_explicit(&c->error_code, code, memory_order_relaxed);
    atomic_store_explicit(&c->connected, false, memory_order_release);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    uint32_t delay = retry_delay_ms(c->retry_count);
    if (c->retry_count <= MQTT_RETRY_DOUBLINGS)
        c->retry_count++;
    c->phase       = MQTT_PHASE_WAIT_RETRY;
    c->retry_at_ms = now + delay;
    if (was_connected || code != c->logged_error)
    {
        log_warn("[mqtt] connection %u: %s; next attempt in %u ms, backing off to every %u ms "
                 "while enabled",
                 (unsigned)c->number, describe(code), (unsigned)delay, MQTT_RETRY_STEADY_MS);
        c->logged_error = code;
    }
}

/** Queues CONNECT for the snapshotted configuration; false when it cannot be serialized. */
static bool queue_connect(mqtt_connection *c)
{
    const mqtt_config *cfg = &c->cfg;
    MQTTConnectInfo_t info;
    memset(&info, 0, sizeof info);
    info.cleanSession     = true;
    info.keepAliveSeconds = cfg->keep_alive_s;
    if (cfg->client_id_len > 0)
    {
        info.pClientIdentifier      = cfg->client_id;
        info.clientIdentifierLength = cfg->client_id_len;
    }
    else
    {
        info.pClientIdentifier      = c->generated_id;
        info.clientIdentifierLength = MQTT_GENERATED_ID_LEN;
    }
    if (cfg->username_len > 0)
    {
        info.pUserName      = cfg->username;
        info.userNameLength = cfg->username_len;
    }
    if (cfg->password_len > 0)
    {
        info.pPassword      = cfg->password;
        info.passwordLength = cfg->password_len;
    }

    MQTTPublishInfo_t will;
    memset(&will, 0, sizeof will);
    const MQTTPublishInfo_t *will_ptr = NULL;
    if (cfg->will_topic_len > 0)
    {
        will.qos             = cfg->will_qos == 1 ? MQTTQoS1 : MQTTQoS0;
        will.retain          = cfg->will_retain;
        will.pTopicName      = cfg->will_topic;
        will.topicNameLength = cfg->will_topic_len;
        will.pPayload        = cfg->will_payload;
        will.payloadLength   = cfg->will_payload_len;
        will_ptr             = &will;
    }

    size_t remaining = 0;
    size_t size      = 0;
    if (MQTT_GetConnectPacketSize(&info, will_ptr, &remaining, &size) != MQTTSuccess)
        return false;
    if (size > out_room(c))
        return false;
    MQTTFixedBuffer_t buf = {c->out + c->out_tail, MQTT_OUT_BUFFER_BYTES - c->out_tail};
    if (MQTT_SerializeConnect(&info, will_ptr, remaining, &buf) != MQTTSuccess)
        return false;
    c->out_tail += size;
    c->out_queued_total += size;
    return true;
}

/** TCP is up: queue CONNECT and wait for the CONNACK. */
static void send_connect(mqtt_connection *c, uint64_t now)
{
    netsvc_resolve_reset(&c->resolve);
    if (!queue_connect(c))
    {
        fail_connection(c, OPENPLC_MQTT_ERR_INVALID_INPUT, now);
        return;
    }
    c->phase = MQTT_PHASE_MQTT_CONNECTING;
    if (flush_out(c, now) != 0)
        fail_connection(c, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, now);
}

static void connect_next_address(mqtt_connection *c, uint64_t now);

/**
 * Acts on a connect step of the transport: CONNECT once it is up, a wait while
 * it is in progress, the next address when TCP failed, and CERT_INVALID or
 * TLS_HANDSHAKE_FAILED when the TLS handshake failed.
 */
static void after_connect_step(mqtt_connection *c, netsvc_connect_state r, uint64_t now)
{
    switch (r)
    {
    case NETSVC_CONNECT_DONE:
        send_connect(c, now);
        break;
    case NETSVC_CONNECT_IN_PROGRESS:
        c->phase = MQTT_PHASE_TCP_CONNECTING;
        break;
    case NETSVC_CONNECT_CERT_INVALID:
        fail_connection(c, OPENPLC_MQTT_ERR_CERT_INVALID, now);
        break;
    case NETSVC_CONNECT_HANDSHAKE_FAILED:
        fail_connection(c, OPENPLC_MQTT_ERR_TLS_HANDSHAKE_FAILED, now);
        break;
    case NETSVC_CONNECT_FAILED:
        if (netsvc_conn_is_open(&c->conn))
            c->conn.transport->close(&c->conn);
        c->addr_index++;
        connect_next_address(c, now);
        break;
    }
}

/** Tries the resolved addresses from `addr_index` until a connect starts. */
static void connect_next_address(mqtt_connection *c, uint64_t now)
{
    while (c->addr_index < c->addrs.count)
    {
        size_t i               = c->addr_index;
        netsvc_connect_state r = netsvc_conn_open(
            &c->conn, (const struct sockaddr *)&c->addrs.addrs[i], c->addrs.lens[i]);
        if (r != NETSVC_CONNECT_FAILED)
        {
            after_connect_step(c, r, now);
            return;
        }
        c->addr_index++;
    }
    fail_connection(c, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, now);
}

/** Starts a lookup for the broker, or waits for one still running from an earlier attempt. */
static void start_lookup(mqtt_connection *c, uint64_t now)
{
    netsvc_resolve_state s = netsvc_resolve_poll(&c->resolve);
    if (s == NETSVC_RESOLVE_RUNNING)
    {
        c->phase = MQTT_PHASE_RESOLVING;
        return;
    }
    netsvc_resolve_reset(&c->resolve);
    if (netsvc_resolve_start(&c->resolve, c->cfg.broker, c->cfg.port) != 0)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_NAME_RESOLUTION, now);
        return;
    }
    c->phase = MQTT_PHASE_RESOLVING;
}

/** Refuses the configuration with `code` before any connection: no attempt follows until the next
 * enable. */
static void refuse_config(mqtt_connection *c, openplc_mqtt_err code)
{
    c->config_error = code;
    c->phase        = MQTT_PHASE_CONFIG_ERROR;
    atomic_store_explicit(&c->error_code, code, memory_order_relaxed);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    log_warn("[mqtt] connection %u: not connecting, %s", (unsigned)c->number, describe(code));
}

/** Starts one connection attempt: TLS set up on the first one, resolve the broker, then connect. */
static void begin_attempt(mqtt_connection *c, uint64_t now)
{
    if (c->cfg.tls && !netsvc_tls_configured(&c->conn))
    {
        openplc_mqtt_err err = mqtt_tls_prepare(c);
        if (err != OPENPLC_MQTT_ERR_OK)
        {
            refuse_config(c, err);
            return;
        }
    }
    atomic_store_explicit(&c->connecting, true, memory_order_release);
    c->attempt_deadline_ms = now + c->cfg.connect_timeout_ms;
    c->addr_index          = 0;
    if (c->cfg.client_id_len == 0 && c->generated_id[0] == '\0')
        generate_client_id(c);
    if (netsvc_resolve_numeric(c->cfg.broker, c->cfg.port, &c->addrs))
    {
        connect_next_address(c, now);
        return;
    }
    start_lookup(c, now);
}

/** Waits for the lookup within the attempt's deadline. */
static void step_resolving(mqtt_connection *c, uint64_t now)
{
    netsvc_resolve_state s = netsvc_resolve_poll(&c->resolve);
    if (s == NETSVC_RESOLVE_DONE)
    {
        const netsvc_resolve_request *r = &c->resolve;
        if (strcmp(r->host, c->cfg.broker) != 0 || r->port != c->cfg.port)
        {
            start_lookup(c, now);
            return;
        }
        if (r->status != 0 || r->result.count == 0)
        {
            fail_connection(c, OPENPLC_MQTT_ERR_NAME_RESOLUTION, now);
            return;
        }
        c->addrs = r->result;
        netsvc_resolve_reset(&c->resolve);
        connect_next_address(c, now);
        return;
    }
    if (s == NETSVC_RESOLVE_IDLE)
    {
        start_lookup(c, now);
        return;
    }
    if (now >= c->attempt_deadline_ms)
        fail_connection(c, OPENPLC_MQTT_ERR_NAME_RESOLUTION, now);
}

/** Waits for the TCP connect and the TLS handshake within the attempt's deadline, moving to the
 * next address on a TCP refusal. */
static void step_tcp_connecting(mqtt_connection *c, short revents, uint64_t now)
{
    if (revents != 0)
    {
        netsvc_connect_state r = c->conn.transport->connect_step(&c->conn);
        if (r != NETSVC_CONNECT_IN_PROGRESS)
        {
            after_connect_step(c, r, now);
            return;
        }
    }
    if (now >= c->attempt_deadline_ms)
        fail_connection(c, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, now);
}

/** Maps a CONNACK return code to the client's error code: 4 and 5 are authentication, 1 to 3
 * refusal. */
static openplc_mqtt_err connack_error(uint8_t code)
{
    if (code == 4u || code == 5u)
        return OPENPLC_MQTT_ERR_AUTH_REFUSED;
    if (code >= 1u && code <= 3u)
        return OPENPLC_MQTT_ERR_CONNECT_REFUSED;
    return OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION;
}

/** The broker accepted CONNECT. */
static void enter_connected(mqtt_connection *c, uint64_t now)
{
    c->phase          = MQTT_PHASE_CONNECTED;
    c->ping_pending   = false;
    c->last_tx_ms     = now;
    c->next_packet_id = 0;
    c->retry_count    = 0;
    atomic_store_explicit(&c->error_code, OPENPLC_MQTT_ERR_OK, memory_order_relaxed);
    atomic_store_explicit(&c->connected, true, memory_order_release);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    c->logged_error = OPENPLC_MQTT_ERR_OK;
    log_info("[mqtt] connection %u: connected", (unsigned)c->number);
}

/** True when a publish job waits for `packet_id`'s PUBACK or an unsubscribe job for its UNSUBACK.
 */
static bool job_holds_packet_id(const mqtt_job *j, uint16_t packet_id)
{
    return atomic_load_explicit(&j->state, memory_order_acquire) == MQTT_JOB_SENT &&
           (j->kind == MQTT_JOB_UNSUBSCRIBE || j->qos == 1u) && j->packet_id == packet_id;
}

/** Next packet identifier not held by a publish, subscribe or unsubscribe awaiting its
 * acknowledgement. */
static uint16_t next_packet_id(mqtt_connection *c)
{
    for (;;)
    {
        c->next_packet_id = (uint16_t)(c->next_packet_id + 1u);
        if (c->next_packet_id == 0)
            continue;
        bool used = mqtt_subs_packet_id_used(c, c->next_packet_id);
        for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION && !used; ++i)
            used = job_holds_packet_id(&c->jobs[i], c->next_packet_id);
        if (!used)
            return c->next_packet_id;
    }
}

/** The job of `kind` waiting for `packet_id`'s acknowledgement, or NULL. */
static mqtt_job *job_awaiting(mqtt_connection *c, mqtt_job_kind kind, uint16_t packet_id)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        mqtt_job *j = &c->jobs[i];
        if (j->kind == kind && job_holds_packet_id(j, packet_id))
            return j;
    }
    return NULL;
}

/** A PUBACK ends the QoS 1 publish waiting for that packet identifier. */
static void handle_puback(mqtt_connection *c, uint16_t packet_id)
{
    mqtt_job *j = job_awaiting(c, MQTT_JOB_PUBLISH, packet_id);
    if (j != NULL)
        finish_job(c, j, MQTT_JOB_DONE, OPENPLC_MQTT_ERR_OK);
}

/** An UNSUBACK ends the unsubscribe waiting for that packet identifier and the subscriptions it
 * drops. */
static void handle_unsuback(mqtt_connection *c, uint16_t packet_id)
{
    mqtt_job *j = job_awaiting(c, MQTT_JOB_UNSUBSCRIBE, packet_id);
    if (j == NULL)
        return;
    mqtt_subs_on_unsuback(c, j->topic, j->topic_len);
    finish_job(c, j, MQTT_JOB_DONE, OPENPLC_MQTT_ERR_OK);
}

/** True when the outgoing buffer has room for a PUBACK beside the control reserve. */
static bool puback_fits(mqtt_connection *c)
{
    return out_room(c) >= 4u + MQTT_CONTROL_RESERVE_BYTES;
}

/** Queues the PUBACK of a received QoS 1 publish; the caller checked puback_fits(). */
static void queue_puback(mqtt_connection *c, uint16_t packet_id)
{
    MQTTFixedBuffer_t buf = {c->out + c->out_tail, 4u};
    if (MQTT_SerializeAck(&buf, MQTT_PACKET_TYPE_PUBACK, packet_id) != MQTTSuccess)
        return;
    c->out_tail += 4u;
    c->out_queued_total += 4u;
}

/** Drops the first `n` buffered bytes. */
static void consume_in(mqtt_connection *c, size_t n)
{
    memmove(c->in, c->in + n, c->in_len - n);
    c->in_len -= n;
}

/** Result of reading the socket. */
typedef enum read_result
{
    READ_OK,
    READ_LOST,
    READ_VIOLATION
} read_result;

/** Result of handling the packet at the start of the incoming buffer. */
typedef enum packet_result
{
    PACKET_DONE,
    PACKET_PARTIAL,
    PACKET_WAIT,
    PACKET_STALL,
    PACKET_VIOLATION
} packet_result;

/**
 * Handles a PUBLISH from the broker, whole or, when larger than the incoming
 * buffer, from its first bytes. Bounds are checked before coreMQTT reads the
 * topic and packet identifier; the payload of a larger packet is dropped unread,
 * and so is a topic too long to buffer. A topic or payload over the profile
 * maximum is refused with TOO_LONG, never stored.
 *
 * @param buffered Bytes after the fixed header in the buffer, at most the remaining length.
 * @param consumed Receives the bytes to drop from the buffer on DONE and PARTIAL.
 * @return DONE when the packet was handled whole; PARTIAL when the rest of it is
 *         to be dropped; WAIT for more bytes; STALL when no PUBACK fits yet;
 *         VIOLATION when it breaks the protocol.
 */
static packet_result handle_publish(mqtt_connection *c, MQTTPacketInfo_t *pkt, size_t buffered,
                                    size_t *consumed)
{
    uint8_t flags    = (uint8_t)(pkt->type & 0x0Fu);
    uint8_t qos      = (uint8_t)((flags >> 1) & 0x03u);
    size_t id_len    = qos == 1u ? 2u : 0u;
    size_t remaining = pkt->remainingLength;
    bool whole       = buffered == remaining;
    if (qos > 1u || (qos == 0u && (flags & 0x08u) != 0))
        return PACKET_VIOLATION;
    if (qos == 1u && !puback_fits(c))
        return PACKET_STALL;
    if (!whole)
    {
        if (buffered < 2u)
            return PACKET_WAIT;
        size_t topic_len = ((size_t)pkt->pRemainingData[0] << 8) | pkt->pRemainingData[1];
        size_t head      = 2u + topic_len + id_len;
        if (head > remaining)
            return PACKET_VIOLATION;
        if (pkt->headerLength + head > MQTT_IN_BUFFER_BYTES)
        {
            *consumed       = pkt->headerLength + 2u;
            c->in_skip      = topic_len;
            c->in_skip_id   = qos == 1u;
            c->in_skip_tail = remaining - head;
            mqtt_subs_refuse_unread_topic(c);
            return PACKET_PARTIAL;
        }
        if (buffered < head)
            return PACKET_WAIT;
    }

    uint16_t packet_id = 0;
    MQTTPublishInfo_t info;
    memset(&info, 0, sizeof info);
    if (MQTT_DeserializePublish(pkt, &packet_id, &info) != MQTTSuccess)
        return PACKET_VIOLATION;
    if (!mqtt_topic_name_valid(info.pTopicName, info.topicNameLength))
        return PACKET_VIOLATION;
    if (info.topicNameLength > MQTT_MAX_STRING_BYTES || info.payloadLength > MQTT_MAX_PAYLOAD_BYTES)
        mqtt_subs_refuse_too_long(c, info.pTopicName, info.topicNameLength);
    else
        mqtt_subs_deliver(c, info.pTopicName, info.topicNameLength, (const uint8_t *)info.pPayload,
                          info.payloadLength);
    if (qos == 1u)
        queue_puback(c, packet_id);
    *consumed = pkt->headerLength + buffered;
    if (whole)
        return PACKET_DONE;
    c->in_skip = remaining - buffered;
    return PACKET_PARTIAL;
}

/** Handles the packet at the start of the buffer; CONNACK is taken only while connecting. */
static packet_result handle_packet(mqtt_connection *c, MQTTPacketInfo_t *pkt, size_t buffered,
                                   size_t *consumed, uint64_t now)
{
    uint16_t packet_id   = 0;
    bool session_present = false;
    uint8_t type         = pkt->type;
    if ((type & 0xF0u) == MQTT_PACKET_TYPE_PUBLISH && c->phase == MQTT_PHASE_CONNECTED)
        return handle_publish(c, pkt, buffered, consumed);
    if (buffered < pkt->remainingLength)
        return PACKET_VIOLATION;
    *consumed = pkt->headerLength + pkt->remainingLength;
    if (type == MQTT_PACKET_TYPE_CONNACK && c->phase == MQTT_PHASE_MQTT_CONNECTING)
    {
        MQTTStatus_t st = MQTT_DeserializeAck(pkt, &packet_id, &session_present);
        if (st == MQTTSuccess)
        {
            enter_connected(c, now);
            return PACKET_DONE;
        }
        if (st == MQTTServerRefused && pkt->remainingLength == 2u)
        {
            fail_connection(c, connack_error(pkt->pRemainingData[1]), now);
            return PACKET_DONE;
        }
        return PACKET_VIOLATION;
    }
    if (c->phase != MQTT_PHASE_CONNECTED)
        return PACKET_VIOLATION;
    MQTTStatus_t st = MQTT_DeserializeAck(pkt, &packet_id, &session_present);
    switch (type)
    {
    case MQTT_PACKET_TYPE_PUBACK:
        if (st != MQTTSuccess)
            return PACKET_VIOLATION;
        handle_puback(c, packet_id);
        return PACKET_DONE;
    case MQTT_PACKET_TYPE_SUBACK:
        if ((st != MQTTSuccess && st != MQTTServerRefused) || pkt->remainingLength != 3u ||
            !mqtt_subs_on_suback(c, packet_id, pkt->pRemainingData[2]))
            return PACKET_VIOLATION;
        return PACKET_DONE;
    case MQTT_PACKET_TYPE_UNSUBACK:
        if (st != MQTTSuccess)
            return PACKET_VIOLATION;
        handle_unsuback(c, packet_id);
        return PACKET_DONE;
    case MQTT_PACKET_TYPE_PINGRESP:
        if (st != MQTTSuccess)
            return PACKET_VIOLATION;
        c->ping_pending = false;
        return PACKET_DONE;
    default:
        return PACKET_VIOLATION;
    }
}

/**
 * Drops the bytes left of a PUBLISH larger than the incoming buffer, reading its
 * packet identifier on the way when its topic was too long to buffer.
 *
 * @return DONE once the packet is dropped whole, WAIT for more bytes, STALL
 *         when no PUBACK fits yet, VIOLATION for a packet identifier 0.
 */
static packet_result skip_incoming(mqtt_connection *c)
{
    for (;;)
    {
        if (c->in_skip > 0)
        {
            size_t n = c->in_skip < c->in_len ? c->in_skip : c->in_len;
            consume_in(c, n);
            c->in_skip -= n;
            if (c->in_skip > 0)
                return PACKET_WAIT;
        }
        if (!c->in_skip_id)
            return PACKET_DONE;
        if (c->in_len < 2u)
            return PACKET_WAIT;
        if (!puback_fits(c))
            return PACKET_STALL;
        uint16_t packet_id = (uint16_t)(((unsigned)c->in[0] << 8) | c->in[1]);
        if (packet_id == 0)
            return PACKET_VIOLATION;
        consume_in(c, 2u);
        queue_puback(c, packet_id);
        c->in_skip_id   = false;
        c->in_skip      = c->in_skip_tail;
        c->in_skip_tail = 0;
    }
}

/**
 * Handles the buffered packets, at most MQTT_RECEIVE_BOUND per service
 * iteration counted in `handled`; `stop` is set when the bound is reached or a
 * PUBACK does not fit, so the caller reads no more this iteration.
 */
static read_result parse_incoming(mqtt_connection *c, uint64_t now, int *handled, bool *stop)
{
    while (*handled < MQTT_RECEIVE_BOUND)
    {
        packet_result r;
        size_t consumed = 0;
        if (c->in_skip > 0 || c->in_skip_id)
        {
            r = skip_incoming(c);
        }
        else
        {
            if (c->in_len == 0)
                return READ_OK;
            MQTTPacketInfo_t pkt;
            memset(&pkt, 0, sizeof pkt);
            size_t available = c->in_len;
            MQTTStatus_t st  = MQTT_ProcessIncomingPacketTypeAndLength(c->in, &available, &pkt);
            if (st == MQTTNeedMoreBytes || st == MQTTNoDataAvailable)
                return READ_OK;
            if (st != MQTTSuccess)
                return READ_VIOLATION;
            size_t total = pkt.headerLength + pkt.remainingLength;
            if (total > c->in_len && total <= MQTT_IN_BUFFER_BYTES)
                return READ_OK;
            if (total > c->in_len && (pkt.type & 0xF0u) != MQTT_PACKET_TYPE_PUBLISH)
                return READ_VIOLATION;
            size_t buffered    = (total > c->in_len ? c->in_len : total) - pkt.headerLength;
            pkt.pRemainingData = c->in + pkt.headerLength;
            r                  = handle_packet(c, &pkt, buffered, &consumed, now);
            if (c->phase == MQTT_PHASE_WAIT_RETRY)
                return READ_OK;
            if (r == PACKET_DONE || r == PACKET_PARTIAL)
                consume_in(c, consumed);
        }
        switch (r)
        {
        case PACKET_DONE:
            (*handled)++;
            break;
        case PACKET_PARTIAL:
            break;
        case PACKET_WAIT:
            return READ_OK;
        case PACKET_STALL:
            *stop = true;
            return READ_OK;
        case PACKET_VIOLATION:
            return READ_VIOLATION;
        }
    }
    *stop = true;
    return READ_OK;
}

/**
 * Reads what the socket has and handles the packets, within the receive bound.
 * The broker ending its side of the stream in the middle of a packet is a
 * protocol violation; at a packet boundary, or by a reset, it is a loss.
 */
static read_result read_incoming(mqtt_connection *c, uint64_t now)
{
    int handled = 0;
    for (int round = 0;; ++round)
    {
        bool stop     = false;
        read_result r = parse_incoming(c, now, &handled, &stop);
        if (r != READ_OK || stop || round == 8 || c->phase == MQTT_PHASE_WAIT_RETRY)
            return r;
        if (c->in_len == MQTT_IN_BUFFER_BYTES)
            return READ_VIOLATION;
        ssize_t n =
            c->conn.transport->recv(&c->conn, c->in + c->in_len, MQTT_IN_BUFFER_BYTES - c->in_len);
        if (n == NETSVC_IO_CLOSED)
            return c->in_len > 0 || c->in_skip > 0 || c->in_skip_id ? READ_VIOLATION : READ_LOST;
        if (n < 0)
            return READ_LOST;
        if (n == 0)
            return READ_OK;
        c->in_len += (size_t)n;
    }
}

/** Waits for the CONNACK within the attempt's deadline; a close, reset or timeout before it is
 * BROKER_UNREACHABLE. */
static void step_mqtt_connecting(mqtt_connection *c, uint64_t now)
{
    if (flush_out(c, now) != 0)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, now);
        return;
    }
    read_result r = read_incoming(c, now);
    if (r == READ_LOST)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, now);
        return;
    }
    if (r == READ_VIOLATION)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION, now);
        return;
    }
    if (c->phase == MQTT_PHASE_MQTT_CONNECTING && now >= c->attempt_deadline_ms)
        fail_connection(c, OPENPLC_MQTT_ERR_BROKER_UNREACHABLE, now);
}

/** The queued job started first, or NULL. */
static mqtt_job *oldest_queued(mqtt_connection *c)
{
    mqtt_job *oldest = NULL;
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        mqtt_job *j = &c->jobs[i];
        if (atomic_load_explicit(&j->state, memory_order_acquire) != MQTT_JOB_QUEUED)
            continue;
        if (oldest == NULL || (int32_t)(j->order - oldest->order) < 0)
            oldest = j;
    }
    return oldest;
}

/** Result of serializing one request into the outgoing buffer. */
typedef enum send_result
{
    SEND_QUEUED,
    SEND_NO_ROOM,
    SEND_FAILED
} send_result;

/** Serializes a publish job, taking a packet identifier at QoS 1 (0 at QoS 0); `size` receives
 * its length. */
static send_result serialize_publish(mqtt_connection *c, const mqtt_job *j, uint16_t *packet_id,
                                     size_t *size)
{
    MQTTPublishInfo_t info;
    memset(&info, 0, sizeof info);
    info.qos             = j->qos == 1u ? MQTTQoS1 : MQTTQoS0;
    info.retain          = j->retain;
    info.pTopicName      = j->topic;
    info.topicNameLength = j->topic_len;
    info.pPayload        = j->payload;
    info.payloadLength   = j->payload_len;
    size_t remaining     = 0;
    if (MQTT_GetPublishPacketSize(&info, &remaining, size) != MQTTSuccess)
        return SEND_FAILED;
    if (*size + MQTT_CONTROL_RESERVE_BYTES > out_room(c))
        return SEND_NO_ROOM;
    *packet_id            = j->qos == 1u ? next_packet_id(c) : 0u;
    MQTTFixedBuffer_t buf = {c->out + c->out_tail, MQTT_OUT_BUFFER_BYTES - c->out_tail};
    if (MQTT_SerializePublish(&info, *packet_id, remaining, &buf) != MQTTSuccess)
        return SEND_FAILED;
    return SEND_QUEUED;
}

/** Serializes SUBSCRIBE, or UNSUBSCRIBE when `unsubscribe`, for one filter with a new packet
 * identifier. */
static send_result serialize_filter(mqtt_connection *c, bool unsubscribe, const char *filter,
                                    uint16_t filter_len, uint8_t qos, uint16_t *packet_id,
                                    size_t *size)
{
    MQTTSubscribeInfo_t info;
    memset(&info, 0, sizeof info);
    info.qos               = qos == 1u ? MQTTQoS1 : MQTTQoS0;
    info.pTopicFilter      = filter;
    info.topicFilterLength = filter_len;
    size_t remaining       = 0;
    MQTTStatus_t st        = unsubscribe ? MQTT_GetUnsubscribePacketSize(&info, 1, &remaining, size)
                                         : MQTT_GetSubscribePacketSize(&info, 1, &remaining, size);
    if (st != MQTTSuccess)
        return SEND_FAILED;
    if (*size + MQTT_CONTROL_RESERVE_BYTES > out_room(c))
        return SEND_NO_ROOM;
    *packet_id            = next_packet_id(c);
    MQTTFixedBuffer_t buf = {c->out + c->out_tail, MQTT_OUT_BUFFER_BYTES - c->out_tail};
    st = unsubscribe ? MQTT_SerializeUnsubscribe(&info, 1, *packet_id, remaining, &buf)
                     : MQTT_SerializeSubscribe(&info, 1, *packet_id, remaining, &buf);
    return st == MQTTSuccess ? SEND_QUEUED : SEND_FAILED;
}

/** Sends one queued publish or unsubscribe job; false when it waits for room. */
static bool send_job(mqtt_connection *c, mqtt_job *j)
{
    uint16_t packet_id = 0;
    size_t size        = 0;
    send_result r      = j->kind == MQTT_JOB_UNSUBSCRIBE
                             ? serialize_filter(c, true, j->topic, j->topic_len, 0, &packet_id, &size)
                             : serialize_publish(c, j, &packet_id, &size);
    if (r == SEND_NO_ROOM)
        return false;
    if (r == SEND_FAILED)
    {
        finish_job(c, j, MQTT_JOB_FAILED, OPENPLC_MQTT_ERR_INVALID_INPUT);
        return true;
    }
    c->out_tail += size;
    c->out_queued_total += size;
    j->packet_id  = packet_id;
    j->flush_mark = c->out_queued_total;
    atomic_store_explicit(&j->state, MQTT_JOB_SENT, memory_order_release);
    return true;
}

/** Sends SUBSCRIBE for a queued or restored subscription; false when it waits for room. */
static bool send_subscribe(mqtt_connection *c, mqtt_subscription *s, uint64_t now)
{
    uint16_t packet_id = 0;
    size_t size        = 0;
    send_result r = serialize_filter(c, false, s->filter, s->filter_len, s->qos, &packet_id, &size);
    if (r == SEND_NO_ROOM)
        return false;
    if (r == SEND_FAILED)
    {
        mqtt_subs_end(c, s, OPENPLC_MQTT_ERR_INVALID_INPUT);
        return true;
    }
    c->out_tail += size;
    c->out_queued_total += size;
    mqtt_subs_sent(s, packet_id, now);
    return true;
}

/**
 * Sends what waits, while the outgoing buffer has room: subscriptions to
 * restore first, then the program's publishes, subscribes and unsubscribes in
 * the order they were started.
 */
static void start_queued_requests(mqtt_connection *c, uint64_t now)
{
    for (;;)
    {
        mqtt_subscription *s = mqtt_subs_next_to_send(c);
        mqtt_job *j          = oldest_queued(c);
        bool sub_first       = s != NULL && (j == NULL ||
                                       atomic_load_explicit(&s->state, memory_order_acquire) ==
                                           MQTT_SUB_RESTORE ||
                                       (int32_t)(s->order - j->order) < 0);
        bool sent            = sub_first ? send_subscribe(c, s, now) : j != NULL && send_job(c, j);
        if (!sent)
            return;
    }
}

/** Ends QoS 0 publishes once written to the socket, and requests past the acknowledgement timeout.
 */
static void settle_jobs(mqtt_connection *c, uint64_t now)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        mqtt_job *j = &c->jobs[i];
        int s       = atomic_load_explicit(&j->state, memory_order_acquire);
        if (s == MQTT_JOB_SENT && j->kind == MQTT_JOB_PUBLISH && j->qos == 0u &&
            c->out_flushed_total >= j->flush_mark)
            finish_job(c, j, MQTT_JOB_DONE, OPENPLC_MQTT_ERR_OK);
        else if ((s == MQTT_JOB_QUEUED || s == MQTT_JOB_SENT) && now >= j->start_ms &&
                 now - j->start_ms >= MQTT_ACK_TIMEOUT_MS)
            finish_job(c, j, MQTT_JOB_FAILED, OPENPLC_MQTT_ERR_ACK_TIMEOUT);
    }
    mqtt_subs_settle(c, now);
}

/** Sends PINGREQ after a keep-alive period without sending; the connection is lost when no PINGRESP
 * comes. */
static bool keep_alive(mqtt_connection *c, uint64_t now)
{
    if (c->cfg.keep_alive_s == 0)
        return true;
    if (c->ping_pending)
        return now - c->ping_sent_ms < MQTT_ACK_TIMEOUT_MS;
    if (now - c->last_tx_ms >= (uint64_t)c->cfg.keep_alive_s * 1000u &&
        queue_control(c, MQTT_SerializePingreq))
    {
        c->ping_pending = true;
        c->ping_sent_ms = now;
    }
    return true;
}

/** Services an established connection: reads, sends, acknowledgements, timeouts and keep-alive. */
static void step_connected(mqtt_connection *c, uint64_t now)
{
    read_result r = read_incoming(c, now);
    if (r == READ_LOST)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_CONNECTION_LOST, now);
        return;
    }
    if (r == READ_VIOLATION)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION, now);
        return;
    }
    start_queued_requests(c, now);
    if (!keep_alive(c, now) || flush_out(c, now) != 0)
    {
        fail_connection(c, OPENPLC_MQTT_ERR_CONNECTION_LOST, now);
        return;
    }
    settle_jobs(c, now);
}

int mqtt_session_poll_fd(const mqtt_connection *c, short *events)
{
    if (!netsvc_conn_is_open(&c->conn))
        return -1;
    switch (c->phase)
    {
    case MQTT_PHASE_TCP_CONNECTING:
        *events = c->conn.wait_events;
        break;
    case MQTT_PHASE_MQTT_CONNECTING:
    case MQTT_PHASE_CONNECTED:
        *events = (short)(POLLIN | (c->out_head < c->out_tail ? POLLOUT : 0));
        break;
    default:
        return -1;
    }
    return c->conn.fd;
}

void mqtt_session_step(mqtt_connection *c, short revents, uint64_t now)
{
    if (c->fresh)
    {
        c->fresh = false;
        if (c->phase == MQTT_PHASE_CONFIG_ERROR)
            log_warn("[mqtt] connection %u: not connecting, %s", (unsigned)c->number,
                     describe(c->config_error));
    }
    switch (c->phase)
    {
    case MQTT_PHASE_CONFIG_ERROR:
        fail_pending_requests(c);
        break;
    case MQTT_PHASE_WAIT_RETRY:
        fail_pending_requests(c);
        if (now >= c->retry_at_ms)
            begin_attempt(c, now);
        break;
    case MQTT_PHASE_RESOLVING:
        fail_pending_requests(c);
        step_resolving(c, now);
        break;
    case MQTT_PHASE_TCP_CONNECTING:
        fail_pending_requests(c);
        step_tcp_connecting(c, revents, now);
        break;
    case MQTT_PHASE_MQTT_CONNECTING:
        fail_pending_requests(c);
        step_mqtt_connecting(c, now);
        break;
    case MQTT_PHASE_CONNECTED:
        step_connected(c, now);
        break;
    }
}

/** Reads and drops what the peer sent, so closing sends FIN rather than a reset that could discard
 * DISCONNECT. */
static void drain_incoming(mqtt_connection *c)
{
    uint8_t scratch[256];
    for (int round = 0; round < 16; ++round)
    {
        if (c->conn.transport->recv(&c->conn, scratch, sizeof scratch) <= 0)
            break;
    }
}

void mqtt_session_close(mqtt_connection *c, const char *why)
{
    uint64_t now  = netsvc_now_ms();
    bool was_open = netsvc_conn_is_open(&c->conn);
    if (c->phase == MQTT_PHASE_CONNECTED && was_open)
    {
        if (queue_control(c, MQTT_SerializeDisconnect))
            flush_out(c, now);
        drain_incoming(c);
    }
    drop_socket(c);
    netsvc_tls_release(&c->conn);
    netsvc_resolve_reset(&c->resolve);
    fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    mqtt_subs_close(c);
    netsvc_secure_zero(c->cfg.password, sizeof c->cfg.password);
    netsvc_secure_zero(c->cfg.username, sizeof c->cfg.username);
    netsvc_secure_zero(c->cfg.client_key, sizeof c->cfg.client_key);
    c->cfg.password_len   = 0;
    c->cfg.username_len   = 0;
    c->cfg.client_key_len = 0;
    c->generated_id[0]    = '\0';
    c->phase              = MQTT_PHASE_WAIT_RETRY;
    atomic_store_explicit(&c->error_code, OPENPLC_MQTT_ERR_OK, memory_order_relaxed);
    atomic_store_explicit(&c->connected, false, memory_order_release);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    log_info("[mqtt] connection %u: closed (%s)", (unsigned)c->number, why);
}
