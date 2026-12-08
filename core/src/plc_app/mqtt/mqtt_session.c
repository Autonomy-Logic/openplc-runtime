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
#include "netsvc/netsvc_clock.h"
#include "netsvc/netsvc_text.h"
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
    case OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET:
        return "TLS and client certificates are not supported on this target";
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
        atomic_init(&c->jobs[i].error_code, OPENPLC_MQTT_ERR_OK);
    }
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

/** Closes the socket and drops buffered bytes, wiping them. */
static void drop_socket(mqtt_connection *c)
{
    if (netsvc_conn_is_open(&c->conn))
        c->conn.transport->close(&c->conn);
    netsvc_secure_zero(c->out, sizeof c->out);
    netsvc_secure_zero(c->in, c->in_len);
    c->out_head     = 0;
    c->out_tail     = 0;
    c->in_len       = 0;
    c->ping_pending = false;
}

/** Ends an attempt or a connection with `code` and schedules the retry. */
static void fail_connection(mqtt_connection *c, openplc_mqtt_err code, uint64_t now)
{
    bool was_connected = c->phase == MQTT_PHASE_CONNECTED;
    drop_socket(c);
    netsvc_resolve_reset(&c->resolve);
    fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    atomic_store_explicit(&c->error_code, code, memory_order_relaxed);
    atomic_store_explicit(&c->connected, false, memory_order_release);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    c->phase       = MQTT_PHASE_WAIT_RETRY;
    c->retry_at_ms = now + MQTT_RETRY_DELAY_MS;
    if (was_connected || code != c->logged_error)
    {
        log_warn("[mqtt] connection %u: %s; retrying every %u ms while enabled",
                 (unsigned)c->number, describe(code), MQTT_RETRY_DELAY_MS);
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

/** Tries the resolved addresses from `addr_index` until a TCP connect starts. */
static void connect_next_address(mqtt_connection *c, uint64_t now)
{
    while (c->addr_index < c->addrs.count)
    {
        size_t i               = c->addr_index;
        netsvc_connect_state r = netsvc_conn_open(
            &c->conn, (const struct sockaddr *)&c->addrs.addrs[i], c->addrs.lens[i]);
        if (r == NETSVC_CONNECT_IN_PROGRESS)
        {
            c->phase = MQTT_PHASE_TCP_CONNECTING;
            return;
        }
        if (r == NETSVC_CONNECT_DONE)
        {
            send_connect(c, now);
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

/** Starts one connection attempt: resolve the broker, then connect. */
static void begin_attempt(mqtt_connection *c, uint64_t now)
{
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

/** Waits for the TCP connect within the attempt's deadline, moving to the next address on a
 * refusal. */
static void step_tcp_connecting(mqtt_connection *c, short revents, uint64_t now)
{
    if (revents != 0)
    {
        netsvc_connect_state r = c->conn.transport->connect_step(&c->conn);
        if (r == NETSVC_CONNECT_DONE)
        {
            send_connect(c, now);
            return;
        }
        if (r == NETSVC_CONNECT_FAILED)
        {
            c->conn.transport->close(&c->conn);
            c->addr_index++;
            connect_next_address(c, now);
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
    atomic_store_explicit(&c->error_code, OPENPLC_MQTT_ERR_OK, memory_order_relaxed);
    atomic_store_explicit(&c->connected, true, memory_order_release);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    c->logged_error = OPENPLC_MQTT_ERR_OK;
    log_info("[mqtt] connection %u: connected", (unsigned)c->number);
}

/** Next packet identifier not held by a publish awaiting its PUBACK. */
static uint16_t next_packet_id(mqtt_connection *c)
{
    for (;;)
    {
        c->next_packet_id = (uint16_t)(c->next_packet_id + 1u);
        if (c->next_packet_id == 0)
            continue;
        bool used = false;
        for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION && !used; ++i)
        {
            const mqtt_job *j = &c->jobs[i];
            used = atomic_load_explicit(&j->state, memory_order_acquire) == MQTT_JOB_SENT &&
                   j->qos == 1u && j->packet_id == c->next_packet_id;
        }
        if (!used)
            return c->next_packet_id;
    }
}

/** A PUBACK ends the QoS 1 job waiting for that packet identifier. */
static void handle_puback(mqtt_connection *c, uint16_t packet_id)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        mqtt_job *j = &c->jobs[i];
        if (atomic_load_explicit(&j->state, memory_order_acquire) == MQTT_JOB_SENT &&
            j->qos == 1u && j->packet_id == packet_id)
        {
            finish_job(c, j, MQTT_JOB_DONE, OPENPLC_MQTT_ERR_OK);
            return;
        }
    }
}

/** Result of reading the socket. */
typedef enum read_result
{
    READ_OK,
    READ_LOST,
    READ_VIOLATION
} read_result;

/** Handles one complete packet; CONNACK is taken only while connecting. */
static read_result handle_packet(mqtt_connection *c, MQTTPacketInfo_t *pkt, uint64_t now)
{
    uint16_t packet_id   = 0;
    bool session_present = false;
    uint8_t type         = pkt->type;
    if (type == MQTT_PACKET_TYPE_CONNACK && c->phase == MQTT_PHASE_MQTT_CONNECTING)
    {
        MQTTStatus_t st = MQTT_DeserializeAck(pkt, &packet_id, &session_present);
        if (st == MQTTSuccess)
        {
            enter_connected(c, now);
            return READ_OK;
        }
        if (st == MQTTServerRefused && pkt->remainingLength == 2u)
        {
            fail_connection(c, connack_error(pkt->pRemainingData[1]), now);
            return READ_OK;
        }
        return READ_VIOLATION;
    }
    if (c->phase != MQTT_PHASE_CONNECTED)
        return READ_VIOLATION;
    if (type == MQTT_PACKET_TYPE_PUBACK)
    {
        if (MQTT_DeserializeAck(pkt, &packet_id, &session_present) != MQTTSuccess)
            return READ_VIOLATION;
        handle_puback(c, packet_id);
        return READ_OK;
    }
    if (type == MQTT_PACKET_TYPE_PINGRESP)
    {
        if (MQTT_DeserializeAck(pkt, &packet_id, &session_present) != MQTTSuccess)
            return READ_VIOLATION;
        c->ping_pending = false;
        return READ_OK;
    }
    return READ_VIOLATION;
}

/** Splits the buffered bytes into packets and handles each complete one. */
static read_result parse_incoming(mqtt_connection *c, uint64_t now)
{
    while (c->in_len > 0)
    {
        MQTTPacketInfo_t pkt;
        memset(&pkt, 0, sizeof pkt);
        size_t available = c->in_len;
        MQTTStatus_t st  = MQTT_ProcessIncomingPacketTypeAndLength(c->in, &available, &pkt);
        if (st == MQTTNeedMoreBytes || st == MQTTNoDataAvailable)
            return READ_OK;
        if (st != MQTTSuccess)
            return READ_VIOLATION;
        size_t total = pkt.headerLength + pkt.remainingLength;
        if (total > MQTT_IN_BUFFER_BYTES)
            return READ_VIOLATION;
        if (total > c->in_len)
            return READ_OK;
        pkt.pRemainingData = c->in + pkt.headerLength;
        read_result r      = handle_packet(c, &pkt, now);
        if (r != READ_OK || c->phase == MQTT_PHASE_WAIT_RETRY)
            return r;
        memmove(c->in, c->in + total, c->in_len - total);
        c->in_len -= total;
    }
    return READ_OK;
}

/** Reads what the socket has and handles the complete packets. */
static read_result read_incoming(mqtt_connection *c, uint64_t now)
{
    for (int round = 0; round < 8; ++round)
    {
        if (c->in_len == MQTT_IN_BUFFER_BYTES)
            return READ_VIOLATION;
        ssize_t n =
            c->conn.transport->recv(&c->conn, c->in + c->in_len, MQTT_IN_BUFFER_BYTES - c->in_len);
        if (n < 0)
            return READ_LOST;
        if (n == 0)
            return READ_OK;
        c->in_len += (size_t)n;
        read_result r = parse_incoming(c, now);
        if (r != READ_OK || c->phase == MQTT_PHASE_WAIT_RETRY)
            return r;
    }
    return READ_OK;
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

/** Serializes queued publishes, oldest first, while the outgoing buffer has room for them. */
static void start_queued_jobs(mqtt_connection *c)
{
    for (mqtt_job *j = oldest_queued(c); j != NULL; j = oldest_queued(c))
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
        size_t size          = 0;
        if (MQTT_GetPublishPacketSize(&info, &remaining, &size) != MQTTSuccess)
        {
            finish_job(c, j, MQTT_JOB_FAILED, OPENPLC_MQTT_ERR_INVALID_INPUT);
            continue;
        }
        if (size + MQTT_CONTROL_RESERVE_BYTES > out_room(c))
            return;
        uint16_t packet_id    = j->qos == 1u ? next_packet_id(c) : 0u;
        MQTTFixedBuffer_t buf = {c->out + c->out_tail, MQTT_OUT_BUFFER_BYTES - c->out_tail};
        if (MQTT_SerializePublish(&info, packet_id, remaining, &buf) != MQTTSuccess)
        {
            finish_job(c, j, MQTT_JOB_FAILED, OPENPLC_MQTT_ERR_INVALID_INPUT);
            continue;
        }
        c->out_tail += size;
        c->out_queued_total += size;
        j->packet_id  = packet_id;
        j->flush_mark = c->out_queued_total;
        atomic_store_explicit(&j->state, MQTT_JOB_SENT, memory_order_release);
    }
}

/** Ends QoS 0 jobs once written to the socket, and jobs past the acknowledgement timeout. */
static void settle_jobs(mqtt_connection *c, uint64_t now)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        mqtt_job *j = &c->jobs[i];
        int s       = atomic_load_explicit(&j->state, memory_order_acquire);
        if (s == MQTT_JOB_SENT && j->qos == 0u && c->out_flushed_total >= j->flush_mark)
            finish_job(c, j, MQTT_JOB_DONE, OPENPLC_MQTT_ERR_OK);
        else if ((s == MQTT_JOB_QUEUED || s == MQTT_JOB_SENT) && now >= j->start_ms &&
                 now - j->start_ms >= MQTT_ACK_TIMEOUT_MS)
            finish_job(c, j, MQTT_JOB_FAILED, OPENPLC_MQTT_ERR_ACK_TIMEOUT);
    }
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
    start_queued_jobs(c);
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
        *events = POLLOUT;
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
        fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
        break;
    case MQTT_PHASE_WAIT_RETRY:
        fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
        if (now >= c->retry_at_ms)
            begin_attempt(c, now);
        break;
    case MQTT_PHASE_RESOLVING:
        fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
        step_resolving(c, now);
        break;
    case MQTT_PHASE_TCP_CONNECTING:
        fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
        step_tcp_connecting(c, revents, now);
        break;
    case MQTT_PHASE_MQTT_CONNECTING:
        fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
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
    netsvc_resolve_reset(&c->resolve);
    fail_pending_jobs(c, OPENPLC_MQTT_ERR_CONNECTION_LOST);
    netsvc_secure_zero(c->cfg.password, sizeof c->cfg.password);
    netsvc_secure_zero(c->cfg.username, sizeof c->cfg.username);
    c->cfg.password_len = 0;
    c->cfg.username_len = 0;
    c->generated_id[0]  = '\0';
    c->phase            = MQTT_PHASE_WAIT_RETRY;
    atomic_store_explicit(&c->error_code, OPENPLC_MQTT_ERR_OK, memory_order_relaxed);
    atomic_store_explicit(&c->connected, false, memory_order_release);
    atomic_store_explicit(&c->connecting, false, memory_order_release);
    log_info("[mqtt] connection %u: closed (%s)", (unsigned)c->number, why);
}
