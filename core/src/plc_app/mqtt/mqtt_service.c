// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "mqtt_service.h"

#include <pthread.h>
#include <signal.h>
#include <string.h>
#include <time.h>

#include "mqtt_internal.h"
#include "mqtt_topic.h"
#include "netsvc/netsvc_clock.h"
#include "netsvc/netsvc_host.h"
#include "netsvc/netsvc_text.h"
#include "task_policy.h"
#include "utils/log.h"

/** Every connection slot, allocated before any program runs; slot number n is g_conns[n - 1]. */
static mqtt_connection g_conns[MQTT_MAX_CONNECTIONS];

/** The service thread. */
static netsvc_host g_host;

/** True between a successful mqtt_service_start() and mqtt_service_stop(). */
static atomic_bool g_running;

/** Result of the one-time slot initialisation; 0 when every slot lock was created. */
static int g_init_result = -1;

/** Guards the one-time slot initialisation. */
static pthread_once_t g_init_once = PTHREAD_ONCE_INIT;

#ifdef OPENPLC_MQTT_TEST_HOOKS
/** Slot the service thread is told to stay inside, 0 for none; test builds only. */
static _Atomic int g_hold_slot;

/** Function a test runs while a block call holds a slot lock it took with a try-lock. */
typedef void (*block_lock_hook)(uint8_t slot);

/** The installed block-lock hook, NULL for none; test builds only. */
static _Atomic(block_lock_hook) g_block_lock_hook;
#endif

/** Runs the test builds' block-lock hook, if one is installed, while a block call holds `c`'s lock.
 */
static void block_lock_taken(const mqtt_connection *c)
{
#ifdef OPENPLC_MQTT_TEST_HOOKS
    block_lock_hook hook = atomic_load_explicit(&g_block_lock_hook, memory_order_acquire);
    if (hook != NULL)
        hook(c->number);
#else
    (void)c;
#endif
}

/** Blocks PLC_TASK_ABORT_SIGNAL in the calling thread and saves its previous mask in `old`; false
 * when the mask was not changed. */
static bool abort_signal_block(sigset_t *old)
{
    sigset_t abort_set;
    sigemptyset(&abort_set);
    sigaddset(&abort_set, PLC_TASK_ABORT_SIGNAL);
    return pthread_sigmask(SIG_BLOCK, &abort_set, old) == 0;
}

/** Restores the mask abort_signal_block saved when it changed it; an abort raised meanwhile is
 * delivered here. */
static void abort_signal_restore(bool blocked, const sigset_t *old)
{
    if (blocked)
        pthread_sigmask(SIG_SETMASK, old, NULL);
}

/** Creates every slot's lock and resets its state; runs once per process. */
static void init_slots(void)
{
    int rc = 0;
    for (uint8_t i = 0; i < MQTT_MAX_CONNECTIONS; ++i)
    {
        if (mqtt_session_init(&g_conns[i], (uint8_t)(i + 1u)) != 0)
            rc = -1;
    }
    mqtt_session_seed_ids();
    g_init_result = rc;
}

/** The slot behind a program's slot number, or NULL for 0 and out-of-range numbers. */
static mqtt_connection *slot_conn(uint8_t slot)
{
    if (slot == 0 || slot > MQTT_MAX_CONNECTIONS)
        return NULL;
    return &g_conns[slot - 1u];
}

/** Copies an optional string input of at most `cap` bytes; a NULL pointer or zero length is unset.
 */
static openplc_mqtt_err copy_bounded(char *dst, size_t cap, uint16_t *dst_len, const char *src,
                                     size_t len)
{
    *dst_len = 0;
    if (src == NULL || len == 0)
        return OPENPLC_MQTT_ERR_OK;
    if (len > cap)
        return OPENPLC_MQTT_ERR_TOO_LONG;
    if (memchr(src, '\0', len) != NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    memcpy(dst, src, len);
    *dst_len = (uint16_t)len;
    return OPENPLC_MQTT_ERR_OK;
}

/** Copies an optional string input of at most MQTT_MAX_STRING_BYTES. */
static openplc_mqtt_err copy_text(char *dst, uint16_t *dst_len, const char *src, size_t len)
{
    return copy_bounded(dst, MQTT_MAX_STRING_BYTES, dst_len, src, len);
}

/** Converts a millisecond input to whole seconds, rounding up, at most 65535; 0 takes the default.
 */
static uint16_t keep_alive_seconds(uint32_t ms)
{
    uint32_t value = ms == 0 ? MQTT_DEFAULT_KEEP_ALIVE_MS : ms;
    uint32_t s     = (value + 999u) / 1000u;
    return s > 65535u ? 65535u : (uint16_t)s;
}

/** Snapshots and checks the block's configuration into `out`; returns the first problem found, or
 * OK. */
static openplc_mqtt_err snapshot_config(mqtt_config *out, const openplc_mqtt_client_config *cfg)
{
    out->password_len         = 0;
    out->username_len         = 0;
    out->client_id_len        = 0;
    out->will_topic_len       = 0;
    out->ca_cert_name_len     = 0;
    out->client_cert_name_len = 0;
    out->client_key_len       = 0;
    out->tls                  = false;
    out->broker[0]            = '\0';
    if (cfg == NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    bool client_credentials = (cfg->client_cert_name != NULL && cfg->client_cert_name_len > 0) ||
                              (cfg->client_key != NULL && cfg->client_key_len > 0);
    if (!cfg->tls && client_credentials)
        return OPENPLC_MQTT_ERR_CLIENT_CERT_REQUIRES_TLS;
    if (cfg->broker == NULL || cfg->broker_len == 0)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;

    uint16_t broker_len  = 0;
    openplc_mqtt_err err = copy_text(out->broker, &broker_len, cfg->broker, cfg->broker_len);
    if (err != OPENPLC_MQTT_ERR_OK)
        return err;
    out->broker[broker_len] = '\0';
    out->tls                = cfg->tls;
    out->port               = cfg->port != 0 ? cfg->port
                              : cfg->tls     ? (uint16_t)MQTT_DEFAULT_TLS_PORT
                                             : (uint16_t)MQTT_DEFAULT_PORT;

    err = copy_text(out->client_id, &out->client_id_len, cfg->client_id, cfg->client_id_len);
    if (err == OPENPLC_MQTT_ERR_OK)
        err = copy_text(out->username, &out->username_len, cfg->username, cfg->username_len);
    if (err == OPENPLC_MQTT_ERR_OK)
        err = copy_text(out->password, &out->password_len, cfg->password, cfg->password_len);
    if (err == OPENPLC_MQTT_ERR_OK && out->password_len > 0 && out->username_len == 0)
        err = OPENPLC_MQTT_ERR_INVALID_INPUT;
    if (err == OPENPLC_MQTT_ERR_OK)
        err =
            copy_text(out->will_topic, &out->will_topic_len, cfg->will_topic, cfg->will_topic_len);
    if (err == OPENPLC_MQTT_ERR_OK && cfg->tls)
        err = copy_text(out->ca_cert_name, &out->ca_cert_name_len, cfg->ca_cert_name,
                        cfg->ca_cert_name_len);
    if (err == OPENPLC_MQTT_ERR_OK && cfg->tls)
        err = copy_text(out->client_cert_name, &out->client_cert_name_len, cfg->client_cert_name,
                        cfg->client_cert_name_len);
    if (err == OPENPLC_MQTT_ERR_OK && cfg->tls)
        err = copy_bounded(out->client_key, sizeof out->client_key, &out->client_key_len,
                           cfg->client_key, cfg->client_key_len);
    if (err == OPENPLC_MQTT_ERR_OK && out->will_topic_len > 0)
    {
        if (!mqtt_topic_name_valid(out->will_topic, out->will_topic_len) || cfg->will_qos > 1u ||
            (cfg->will_payload == NULL && cfg->will_payload_len > 0))
            err = OPENPLC_MQTT_ERR_INVALID_INPUT;
        else if (cfg->will_payload_len > MQTT_MAX_PAYLOAD_BYTES)
            err = OPENPLC_MQTT_ERR_TOO_LONG;
    }
    if (err != OPENPLC_MQTT_ERR_OK)
    {
        netsvc_secure_zero(out->client_key, sizeof out->client_key);
        out->client_key_len = 0;
        return err;
    }

    out->will_payload_len = out->will_topic_len > 0 ? cfg->will_payload_len : 0;
    if (out->will_payload_len > 0)
        memcpy(out->will_payload, cfg->will_payload, out->will_payload_len);
    out->will_qos     = cfg->will_qos;
    out->will_retain  = cfg->will_retain;
    out->keep_alive_s = keep_alive_seconds(cfg->keep_alive_ms);
    out->connect_timeout_ms =
        cfg->connect_timeout_ms != 0 ? cfg->connect_timeout_ms : MQTT_DEFAULT_CONNECT_TIMEOUT_MS;
    return OPENPLC_MQTT_ERR_OK;
}

/** Fills a client status from the slot's published state. */
static void read_status(mqtt_connection *c, openplc_mqtt_client_status *st)
{
    st->connected  = atomic_load_explicit(&c->connected, memory_order_acquire);
    st->busy       = atomic_load_explicit(&c->connecting, memory_order_acquire);
    st->error_code = (openplc_mqtt_err)atomic_load_explicit(&c->error_code, memory_order_relaxed);
    st->error      = st->error_code != OPENPLC_MQTT_ERR_OK;
}

/** Return value of client_poll for a filled status. */
static openplc_mqtt_err status_result(const openplc_mqtt_client_status *st)
{
    return st->error ? st->error_code : OPENPLC_MQTT_ERR_OK;
}

/** Reports `code` as the client's error. */
static openplc_mqtt_err report_error(openplc_mqtt_client_status *st, openplc_mqtt_err code)
{
    st->error      = true;
    st->error_code = code;
    return code;
}

/** Drops the jobs of the slot's previous use, so their handles answer CONNECTION_LOST from now on.
 */
static void reset_jobs(mqtt_connection *c)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        mqtt_job *j = &c->jobs[i];
        if (atomic_load_explicit(&j->state, memory_order_acquire) == MQTT_JOB_FILLING)
            continue;
        atomic_store_explicit(&j->handle, 0, memory_order_release);
        atomic_store_explicit(&j->state, MQTT_JOB_FREE, memory_order_release);
    }
}

/** Rising edge of enable: takes a free slot, snapshots the configuration and hands the slot to the
 * service. */
static openplc_mqtt_err claim_slot(uint8_t *slot, const openplc_mqtt_client_config *cfg,
                                   openplc_mqtt_client_status *st)
{
    mqtt_connection *c = NULL;
    for (size_t i = 0; i < MQTT_MAX_CONNECTIONS && c == NULL; ++i)
    {
        int expected = MQTT_SLOT_FREE;
        if (atomic_compare_exchange_strong_explicit(&g_conns[i].state, &expected,
                                                    MQTT_SLOT_CLAIMING, memory_order_acq_rel,
                                                    memory_order_acquire))
            c = &g_conns[i];
    }
    if (c == NULL)
        return report_error(st, OPENPLC_MQTT_ERR_LIMIT_REACHED);
    if (!netsvc_slot_try_enter(&c->lock))
    {
        atomic_store_explicit(&c->state, MQTT_SLOT_FREE, memory_order_release);
        st->busy = true;
        return OPENPLC_MQTT_ERR_OK;
    }
    block_lock_taken(c);

    reset_jobs(c);
    mqtt_subs_reset(c);
    c->config_error = snapshot_config(&c->cfg, cfg);
    c->phase =
        c->config_error == OPENPLC_MQTT_ERR_OK ? MQTT_PHASE_WAIT_RETRY : MQTT_PHASE_CONFIG_ERROR;
    c->fresh       = true;
    c->retry_at_ms = 0;
    c->retry_count = 0;
    mqtt_session_discard_output(c);
    c->in_len          = 0;
    c->ping_pending    = false;
    c->logged_error    = OPENPLC_MQTT_ERR_OK;
    c->generated_id[0] = '\0';
    atomic_store_explicit(&c->error_code, c->config_error, memory_order_relaxed);
    atomic_store_explicit(&c->connected, false, memory_order_release);
    atomic_store_explicit(&c->connecting, c->config_error == OPENPLC_MQTT_ERR_OK,
                          memory_order_release);
    atomic_store_explicit(&c->state, MQTT_SLOT_ACTIVE, memory_order_release);
    netsvc_slot_leave(&c->lock);

    *slot = c->number;
    read_status(c, st);
    return status_result(st);
}

/** C1 client_poll: edges by try-lock only, status from the slot's atomics; never waits. */
static openplc_mqtt_err svc_client_poll(uint8_t *slot, const openplc_mqtt_client_config *cfg,
                                        bool enable, openplc_mqtt_client_status *st)
{
    if (st == NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    st->connected  = false;
    st->busy       = false;
    st->error      = false;
    st->error_code = OPENPLC_MQTT_ERR_OK;
    if (slot == NULL)
        return report_error(st, OPENPLC_MQTT_ERR_INVALID_INPUT);

    if (*slot > MQTT_MAX_CONNECTIONS)
    {
        *slot = 0;
        return report_error(st, OPENPLC_MQTT_ERR_INVALID_INPUT);
    }
    mqtt_connection *c = slot_conn(*slot);
    if (c != NULL && atomic_load_explicit(&c->state, memory_order_acquire) != MQTT_SLOT_ACTIVE)
    {
        *slot = 0;
        c     = NULL;
    }
    if (c == NULL)
        return enable ? claim_slot(slot, cfg, st) : OPENPLC_MQTT_ERR_OK;

    if (!netsvc_slot_try_enter(&c->lock))
    {
        read_status(c, st);
        st->busy = true;
        return status_result(st);
    }
    block_lock_taken(c);
    if (!enable)
    {
        atomic_store_explicit(&c->state, MQTT_SLOT_CLOSING, memory_order_release);
        netsvc_slot_leave(&c->lock);
        *slot = 0;
        return OPENPLC_MQTT_ERR_OK;
    }
    netsvc_slot_leave(&c->lock);
    read_status(c, st);
    return status_result(st);
}

/** True when job_poll returned the end of the job's current use. */
static bool job_end_read(mqtt_job *j)
{
    uint16_t handle = atomic_load_explicit(&j->handle, memory_order_acquire);
    return handle != 0 && atomic_load_explicit(&j->read_handle, memory_order_acquire) == handle;
}

/** Claims a free job, else the finished job that ended longest ago among those whose end was read,
 * else the one that ended longest ago; NULL when every job is in flight. */
static mqtt_job *claim_job(mqtt_connection *c, size_t *index_out)
{
    for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
    {
        int expected = MQTT_JOB_FREE;
        if (atomic_compare_exchange_strong_explicit(&c->jobs[i].state, &expected, MQTT_JOB_FILLING,
                                                    memory_order_acq_rel, memory_order_acquire))
        {
            *index_out = i;
            return &c->jobs[i];
        }
    }
    for (size_t attempt = 0; attempt < MQTT_JOBS_PER_CONNECTION; ++attempt)
    {
        size_t best      = MQTT_JOBS_PER_CONNECTION;
        int best_state   = MQTT_JOB_FREE;
        uint32_t best_at = 0;
        bool best_read   = false;
        for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
        {
            int s = atomic_load_explicit(&c->jobs[i].state, memory_order_acquire);
            if (s != MQTT_JOB_DONE && s != MQTT_JOB_FAILED)
                continue;
            uint32_t at = c->jobs[i].finished_seq;
            bool read   = job_end_read(&c->jobs[i]);
            if (best == MQTT_JOBS_PER_CONNECTION || (read && !best_read) ||
                (read == best_read && (int32_t)(at - best_at) < 0))
            {
                best       = i;
                best_state = s;
                best_at    = at;
                best_read  = read;
            }
        }
        if (best == MQTT_JOBS_PER_CONNECTION)
            return NULL;
        if (atomic_compare_exchange_strong_explicit(&c->jobs[best].state, &best_state,
                                                    MQTT_JOB_FILLING, memory_order_acq_rel,
                                                    memory_order_acquire))
        {
            *index_out = best;
            return &c->jobs[best];
        }
    }
    return NULL;
}

/** The slot behind `slot` when it is active and connected, or NULL. */
static mqtt_connection *connected_conn(uint8_t slot)
{
    mqtt_connection *c = slot_conn(slot);
    if (c == NULL || atomic_load_explicit(&c->state, memory_order_acquire) != MQTT_SLOT_ACTIVE ||
        !atomic_load_explicit(&c->connected, memory_order_acquire))
        return NULL;
    return c;
}

/**
 * Claims a job of `slot`'s connection, copies `topic` and `payload` into it and
 * queues it for the service; the inputs were checked by the caller.
 *
 * @return OPENPLC_MQTT_ERR_OK with the handle in `job_out`, NOT_CONNECTED or LIMIT_REACHED.
 */
static openplc_mqtt_err start_job(uint8_t slot, mqtt_job_kind kind, const char *topic,
                                  size_t topic_len, const uint8_t *payload, size_t payload_len,
                                  uint8_t qos, bool retain, uint16_t *job_out)
{
    mqtt_connection *c = connected_conn(slot);
    if (c == NULL)
        return OPENPLC_MQTT_ERR_NOT_CONNECTED;

    size_t index = 0;
    mqtt_job *j  = claim_job(c, &index);
    if (j == NULL)
        return OPENPLC_MQTT_ERR_LIMIT_REACHED;

    atomic_store_explicit(&j->handle, 0, memory_order_release);
    atomic_store_explicit(&j->read_handle, 0, memory_order_release);
    j->generation = (uint16_t)((j->generation + 1u) & ((1u << (16 - MQTT_JOB_INDEX_BITS)) - 1u));
    if (j->generation == 0)
        j->generation = 1;
    j->kind = (uint8_t)kind;
    memcpy(j->topic, topic, topic_len);
    j->topic_len = (uint16_t)topic_len;
    if (payload_len > 0)
        memcpy(j->payload, payload, payload_len);
    j->payload_len = payload_len;
    j->qos         = qos;
    j->retain      = retain;
    j->start_ms    = netsvc_now_ms();
    j->order       = atomic_fetch_add_explicit(&c->next_order, 1u, memory_order_relaxed);
    atomic_store_explicit(&j->error_code, OPENPLC_MQTT_ERR_OK, memory_order_relaxed);

    uint16_t handle = (uint16_t)((j->generation << MQTT_JOB_INDEX_BITS) | index);
    atomic_store_explicit(&j->handle, handle, memory_order_release);
    atomic_store_explicit(&j->state, MQTT_JOB_QUEUED, memory_order_release);
    *job_out = handle;
    return OPENPLC_MQTT_ERR_OK;
}

/** C1 publish_start: checks the inputs, copies topic and payload into a free job and queues it;
 * never waits. */
static openplc_mqtt_err svc_publish_start(uint8_t slot, const char *topic, size_t topic_len,
                                          const uint8_t *payload, size_t payload_len, uint8_t qos,
                                          bool retain, uint16_t *job_out)
{
    if (job_out == NULL || slot > MQTT_MAX_CONNECTIONS)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    if (topic == NULL || topic_len == 0 || qos > 1u || (payload == NULL && payload_len > 0))
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    if (topic_len > MQTT_MAX_STRING_BYTES || payload_len > MQTT_MAX_PAYLOAD_BYTES)
        return OPENPLC_MQTT_ERR_TOO_LONG;
    if (!mqtt_topic_name_valid(topic, topic_len))
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    return start_job(slot, MQTT_JOB_PUBLISH, topic, topic_len, payload, payload_len, qos, retain,
                     job_out);
}

/** C1 job_poll: reads a job by the slot it started on; a handle of an earlier use answers
 * CONNECTION_LOST. */
static openplc_mqtt_err svc_job_poll(uint8_t slot, uint16_t job, openplc_mqtt_job_status *st)
{
    if (st == NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    st->busy       = false;
    st->done       = false;
    st->error      = true;
    st->error_code = OPENPLC_MQTT_ERR_CONNECTION_LOST;
    if (slot > MQTT_MAX_CONNECTIONS || job == 0)
    {
        st->error_code = OPENPLC_MQTT_ERR_INVALID_INPUT;
        return st->error_code;
    }
    mqtt_connection *c = slot_conn(slot);
    if (c == NULL)
        return st->error_code;

    mqtt_job *j     = &c->jobs[job & ((1u << MQTT_JOB_INDEX_BITS) - 1u)];
    uint16_t before = atomic_load_explicit(&j->handle, memory_order_acquire);
    int state       = atomic_load_explicit(&j->state, memory_order_acquire);
    int code        = atomic_load_explicit(&j->error_code, memory_order_acquire);
    uint16_t after  = atomic_load_explicit(&j->handle, memory_order_acquire);
    if (before != job || after != job)
        return st->error_code;

    switch (state)
    {
    case MQTT_JOB_QUEUED:
    case MQTT_JOB_SENT:
        st->busy  = true;
        st->error = false;
        break;
    case MQTT_JOB_DONE:
        st->done  = true;
        st->error = false;
        break;
    case MQTT_JOB_FAILED:
        st->error_code = (openplc_mqtt_err)code;
        break;
    default:
        break;
    }
    if (state == MQTT_JOB_DONE || state == MQTT_JOB_FAILED)
        atomic_store_explicit(&j->read_handle, job, memory_order_release);
    if (!st->error)
        st->error_code = OPENPLC_MQTT_ERR_OK;
    return st->error ? st->error_code : OPENPLC_MQTT_ERR_OK;
}

/** Checks a topic filter: TOO_LONG over MQTT_MAX_STRING_BYTES, then INVALID_INPUT when empty or
 * malformed, else OK. */
static openplc_mqtt_err check_filter(const char *filter, size_t filter_len)
{
    if (filter_len > MQTT_MAX_STRING_BYTES)
        return OPENPLC_MQTT_ERR_TOO_LONG;
    if (!mqtt_topic_filter_valid(filter, filter_len))
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    return OPENPLC_MQTT_ERR_OK;
}

/** Claims a free subscription, or the one that ended longest ago; NULL when all 16 are in use. */
static mqtt_subscription *claim_sub(mqtt_connection *c, size_t *index_out)
{
    for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
    {
        int expected = MQTT_SUB_FREE;
        if (atomic_compare_exchange_strong_explicit(&c->subs[i].state, &expected, MQTT_SUB_FILLING,
                                                    memory_order_acq_rel, memory_order_acquire))
        {
            *index_out = i;
            return &c->subs[i];
        }
    }
    for (size_t attempt = 0; attempt < MQTT_SUBS_PER_CONNECTION; ++attempt)
    {
        size_t best      = MQTT_SUBS_PER_CONNECTION;
        uint32_t best_at = 0;
        for (size_t i = 0; i < MQTT_SUBS_PER_CONNECTION; ++i)
        {
            if (atomic_load_explicit(&c->subs[i].state, memory_order_acquire) != MQTT_SUB_ENDED)
                continue;
            uint32_t at = c->subs[i].finished_seq;
            if (best == MQTT_SUBS_PER_CONNECTION || (int32_t)(at - best_at) < 0)
            {
                best    = i;
                best_at = at;
            }
        }
        if (best == MQTT_SUBS_PER_CONNECTION)
            return NULL;
        int expected = MQTT_SUB_ENDED;
        if (atomic_compare_exchange_strong_explicit(&c->subs[best].state, &expected,
                                                    MQTT_SUB_FILLING, memory_order_acq_rel,
                                                    memory_order_acquire))
        {
            *index_out = best;
            return &c->subs[best];
        }
    }
    return NULL;
}

/** C1 subscribe_start: checks the filter, claims one of the connection's 16 subscriptions and
 * queues its SUBSCRIBE; never waits. */
static openplc_mqtt_err svc_subscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                            uint8_t qos, uint8_t *sub_out)
{
    if (sub_out == NULL || slot > MQTT_MAX_CONNECTIONS || qos > 1u)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    openplc_mqtt_err filter_err = check_filter(filter, filter_len);
    if (filter_err != OPENPLC_MQTT_ERR_OK)
        return filter_err;
    mqtt_connection *c = connected_conn(slot);
    if (c == NULL)
        return OPENPLC_MQTT_ERR_NOT_CONNECTED;

    size_t index         = 0;
    mqtt_subscription *s = claim_sub(c, &index);
    if (s == NULL)
        return OPENPLC_MQTT_ERR_LIMIT_REACHED;

    atomic_store_explicit(&s->handle, 0, memory_order_release);
    s->generation = (uint8_t)((s->generation + 1u) & ((1u << (8 - MQTT_SUB_INDEX_BITS)) - 1u));
    if (s->generation == 0)
        s->generation = 1;
    memcpy(s->filter, filter, filter_len);
    s->filter_len = (uint16_t)filter_len;
    s->qos        = qos;
    s->start_ms   = netsvc_now_ms();
    s->order      = atomic_fetch_add_explicit(&c->next_order, 1u, memory_order_relaxed);
    atomic_store_explicit(&s->last_error, OPENPLC_MQTT_ERR_OK, memory_order_relaxed);
    atomic_store_explicit(&s->lost_count, 0, memory_order_relaxed);

    uint8_t handle = (uint8_t)((s->generation << MQTT_SUB_INDEX_BITS) | index);
    atomic_store_explicit(&s->handle, handle, memory_order_release);
    atomic_store_explicit(&s->state, MQTT_SUB_QUEUED, memory_order_release);
    *sub_out = handle;
    return OPENPLC_MQTT_ERR_OK;
}

/** C1 unsubscribe_start: checks the filter and queues an UNSUBSCRIBE job; never waits. */
static openplc_mqtt_err svc_unsubscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                              uint16_t *job_out)
{
    if (job_out == NULL || slot > MQTT_MAX_CONNECTIONS)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    openplc_mqtt_err filter_err = check_filter(filter, filter_len);
    if (filter_err != OPENPLC_MQTT_ERR_OK)
        return filter_err;
    return start_job(slot, MQTT_JOB_UNSUBSCRIBE, filter, filter_len, NULL, 0, 0, false, job_out);
}

/** The subscription behind `sub` of `c`; the caller compares its handle. */
static mqtt_subscription *sub_entry(mqtt_connection *c, uint8_t sub)
{
    return &c->subs[sub & ((1u << MQTT_SUB_INDEX_BITS) - 1u)];
}

/** C1 subscription_poll: reads a subscription's atomics by the slot it started on; a handle of an
 * earlier use answers CONNECTION_LOST. A TOO_LONG it reads is returned once and reset to OK by a
 * compare-exchange, so a code stored after the read stays. */
static openplc_mqtt_err svc_subscription_poll(uint8_t slot, uint8_t sub,
                                              openplc_mqtt_subscription_status *st)
{
    if (st == NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    st->subscribed      = false;
    st->lost_count      = 0;
    st->last_error_code = OPENPLC_MQTT_ERR_CONNECTION_LOST;
    if (slot > MQTT_MAX_CONNECTIONS || sub == 0)
    {
        st->last_error_code = OPENPLC_MQTT_ERR_INVALID_INPUT;
        return st->last_error_code;
    }
    mqtt_connection *c = slot_conn(slot);
    if (c == NULL)
        return st->last_error_code;

    mqtt_subscription *s = sub_entry(c, sub);
    uint8_t before       = atomic_load_explicit(&s->handle, memory_order_acquire);
    int state            = atomic_load_explicit(&s->state, memory_order_acquire);
    int code             = atomic_load_explicit(&s->last_error, memory_order_acquire);
    uint32_t lost        = atomic_load_explicit(&s->lost_count, memory_order_acquire);
    uint8_t after        = atomic_load_explicit(&s->handle, memory_order_acquire);
    if (before != sub || after != sub)
        return st->last_error_code;

    if (code == OPENPLC_MQTT_ERR_TOO_LONG)
    {
        int expected = OPENPLC_MQTT_ERR_TOO_LONG;
        atomic_compare_exchange_strong_explicit(&s->last_error, &expected, OPENPLC_MQTT_ERR_OK,
                                                memory_order_acq_rel, memory_order_acquire);
    }
    st->subscribed      = state == MQTT_SUB_ACTIVE;
    st->lost_count      = lost;
    st->last_error_code = (openplc_mqtt_err)code;
    return st->last_error_code;
}

/** C1 receive_pop: takes the slot lock with a try-lock only and pops the oldest queued message;
 * returns 0 while the service holds the slot. */
static int svc_receive_pop(uint8_t slot, uint8_t sub, char *topic, size_t topic_cap,
                           size_t *topic_len_out, uint8_t *payload, size_t payload_cap,
                           size_t *payload_len_out)
{
    if (topic_len_out == NULL || payload_len_out == NULL)
        return -(int)OPENPLC_MQTT_ERR_INVALID_INPUT;
    *topic_len_out   = 0;
    *payload_len_out = 0;
    if (slot > MQTT_MAX_CONNECTIONS || sub == 0 || (topic == NULL && topic_cap > 0) ||
        (payload == NULL && payload_cap > 0))
        return -(int)OPENPLC_MQTT_ERR_INVALID_INPUT;
    mqtt_connection *c = slot_conn(slot);
    if (c == NULL || !netsvc_slot_try_enter(&c->lock))
        return 0;
    block_lock_taken(c);

    mqtt_subscription *s = sub_entry(c, sub);
    int state            = atomic_load_explicit(&s->state, memory_order_acquire);
    bool has_queue =
        state == MQTT_SUB_ACTIVE || state == MQTT_SUB_RESTORE || state == MQTT_SUB_RESTORE_SENT;
    if (!has_queue || atomic_load_explicit(&s->handle, memory_order_acquire) != sub ||
        s->count == 0)
    {
        netsvc_slot_leave(&c->lock);
        return 0;
    }
    const mqtt_message *m = &s->queue[s->head];
    s->head               = (uint8_t)((s->head + 1u) % MQTT_QUEUE_DEPTH);
    s->count--;
    int result = -(int)OPENPLC_MQTT_ERR_TOO_LONG;
    if (m->topic_len <= topic_cap && m->payload_len <= payload_cap)
    {
        if (m->topic_len > 0)
            memcpy(topic, m->topic, m->topic_len);
        if (m->payload_len > 0)
            memcpy(payload, m->payload, m->payload_len);
        *topic_len_out   = m->topic_len;
        *payload_len_out = m->payload_len;
        result           = 1;
    }
    netsvc_slot_leave(&c->lock);
    return result;
}

/** client_poll with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static openplc_mqtt_err masked_client_poll(uint8_t *slot, const openplc_mqtt_client_config *cfg,
                                           bool enable, openplc_mqtt_client_status *st)
{
    sigset_t old;
    bool blocked            = abort_signal_block(&old);
    openplc_mqtt_err result = svc_client_poll(slot, cfg, enable, st);
    abort_signal_restore(blocked, &old);
    return result;
}

/** publish_start with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static openplc_mqtt_err masked_publish_start(uint8_t slot, const char *topic, size_t topic_len,
                                             const uint8_t *payload, size_t payload_len,
                                             uint8_t qos, bool retain, uint16_t *job_out)
{
    sigset_t old;
    bool blocked = abort_signal_block(&old);
    openplc_mqtt_err result =
        svc_publish_start(slot, topic, topic_len, payload, payload_len, qos, retain, job_out);
    abort_signal_restore(blocked, &old);
    return result;
}

/** subscribe_start with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static openplc_mqtt_err masked_subscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                               uint8_t qos, uint8_t *sub_out)
{
    sigset_t old;
    bool blocked            = abort_signal_block(&old);
    openplc_mqtt_err result = svc_subscribe_start(slot, filter, filter_len, qos, sub_out);
    abort_signal_restore(blocked, &old);
    return result;
}

/** unsubscribe_start with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static openplc_mqtt_err masked_unsubscribe_start(uint8_t slot, const char *filter,
                                                 size_t filter_len, uint16_t *job_out)
{
    sigset_t old;
    bool blocked            = abort_signal_block(&old);
    openplc_mqtt_err result = svc_unsubscribe_start(slot, filter, filter_len, job_out);
    abort_signal_restore(blocked, &old);
    return result;
}

/** job_poll with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static openplc_mqtt_err masked_job_poll(uint8_t slot, uint16_t job, openplc_mqtt_job_status *st)
{
    sigset_t old;
    bool blocked            = abort_signal_block(&old);
    openplc_mqtt_err result = svc_job_poll(slot, job, st);
    abort_signal_restore(blocked, &old);
    return result;
}

/** subscription_poll with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static openplc_mqtt_err masked_subscription_poll(uint8_t slot, uint8_t sub,
                                                 openplc_mqtt_subscription_status *st)
{
    sigset_t old;
    bool blocked            = abort_signal_block(&old);
    openplc_mqtt_err result = svc_subscription_poll(slot, sub, st);
    abort_signal_restore(blocked, &old);
    return result;
}

/** receive_pop with PLC_TASK_ABORT_SIGNAL blocked from entry to return. */
static int masked_receive_pop(uint8_t slot, uint8_t sub, char *topic, size_t topic_cap,
                              size_t *topic_len_out, uint8_t *payload, size_t payload_cap,
                              size_t *payload_len_out)
{
    sigset_t old;
    bool blocked = abort_signal_block(&old);
    int result   = svc_receive_pop(slot, sub, topic, topic_cap, topic_len_out, payload, payload_cap,
                                   payload_len_out);
    abort_signal_restore(blocked, &old);
    return result;
}

/** The operations bound into programs; each runs with PLC_TASK_ABORT_SIGNAL blocked, so a watchdog
 * abort lands after the call, never inside a slot lock. */
static const openplc_mqtt_ops g_ops = {
    .client_poll       = masked_client_poll,
    .publish_start     = masked_publish_start,
    .subscribe_start   = masked_subscribe_start,
    .unsubscribe_start = masked_unsubscribe_start,
    .job_poll          = masked_job_poll,
    .subscription_poll = masked_subscription_poll,
    .receive_pop       = masked_receive_pop,
};

/** Loop step: adds the socket of every connection that waits on one. */
static void collect(void *ctx, netsvc_poll_set *set)
{
    (void)ctx;
    for (size_t i = 0; i < MQTT_MAX_CONNECTIONS; ++i)
    {
        mqtt_connection *c = &g_conns[i];
        netsvc_slot_enter(&c->lock);
        c->poll_index = -1;
        short events  = 0;
        int fd        = atomic_load_explicit(&c->state, memory_order_acquire) == MQTT_SLOT_ACTIVE
                            ? mqtt_session_poll_fd(c, &events)
                            : -1;
        if (fd >= 0 && set->count < NETSVC_MAX_FDS)
        {
            c->poll_index                = (int)set->count;
            set->fds[set->count].fd      = fd;
            set->fds[set->count].events  = events;
            set->fds[set->count].revents = 0;
            set->count++;
        }
        netsvc_slot_leave(&c->lock);
    }
}

#ifdef OPENPLC_MQTT_TEST_HOOKS
/** Stays inside the slot's service step while a test holds it. */
static void wait_while_held(const mqtt_connection *c)
{
    while (atomic_load_explicit(&g_hold_slot, memory_order_acquire) == c->number &&
           atomic_load_explicit(&g_host.running, memory_order_acquire))
    {
        struct timespec pause = {0, 1000000L};
        nanosleep(&pause, NULL);
    }
}
#endif

/** Loop step: closes released slots and advances active ones, each under its lock. */
static void service(void *ctx, const netsvc_poll_set *set)
{
    (void)ctx;
    for (size_t i = 0; i < MQTT_MAX_CONNECTIONS; ++i)
    {
        mqtt_connection *c = &g_conns[i];
        netsvc_slot_enter(&c->lock);
#ifdef OPENPLC_MQTT_TEST_HOOKS
        wait_while_held(c);
#endif
        int state = atomic_load_explicit(&c->state, memory_order_acquire);
        if (state == MQTT_SLOT_CLOSING)
        {
            mqtt_session_close(c, "disabled by the program");
            atomic_store_explicit(&c->state, MQTT_SLOT_FREE, memory_order_release);
        }
        else if (state == MQTT_SLOT_ACTIVE)
        {
            short revents = 0;
            if (c->poll_index >= 0 && (size_t)c->poll_index < set->count &&
                set->fds[c->poll_index].fd == c->conn.fd)
                revents = set->fds[c->poll_index].revents;
            mqtt_session_step(c, revents, netsvc_now_ms());
        }
        netsvc_slot_leave(&c->lock);
    }
}

/** The service's loop callbacks on the network service host. */
static const netsvc_host_ops g_loop = {
    .collect = collect,
    .service = service,
};

int mqtt_service_start(void)
{
    pthread_once(&g_init_once, init_slots);
    if (g_init_result != 0)
    {
        log_error("[mqtt] could not create the connection slot locks");
        return -1;
    }
    if (atomic_load_explicit(&g_running, memory_order_acquire))
        return 0;
    if (netsvc_host_start(&g_host, "mqtt_service", &g_loop, NULL) != 0)
        return -1;
    atomic_store_explicit(&g_running, true, memory_order_release);
    log_info("[mqtt] service started, %d connection slots", MQTT_MAX_CONNECTIONS);
    return 0;
}

const openplc_mqtt_ops *mqtt_service_ops(void)
{
    return atomic_load_explicit(&g_running, memory_order_acquire) ? &g_ops : NULL;
}

void mqtt_service_follow_tasks(const int *task_fifo, size_t count)
{
    if (atomic_load_explicit(&g_running, memory_order_acquire))
        netsvc_host_follow_tasks(&g_host, task_fifo, count);
}

void mqtt_service_close_all(void)
{
    if (g_init_result != 0)
        return;
    for (size_t i = 0; i < MQTT_MAX_CONNECTIONS; ++i)
    {
        mqtt_connection *c = &g_conns[i];
        netsvc_slot_enter(&c->lock);
        int state = atomic_load_explicit(&c->state, memory_order_acquire);
        if (state == MQTT_SLOT_ACTIVE || state == MQTT_SLOT_CLOSING)
        {
            mqtt_session_close(c, "program stopped");
            atomic_store_explicit(&c->state, MQTT_SLOT_FREE, memory_order_release);
        }
        netsvc_slot_leave(&c->lock);
    }
}

void mqtt_service_stop(void)
{
    if (!atomic_load_explicit(&g_running, memory_order_acquire))
        return;
    atomic_store_explicit(&g_running, false, memory_order_release);
    mqtt_service_close_all();
    netsvc_host_stop(&g_host);
    log_info("[mqtt] service stopped");
}

#ifdef OPENPLC_MQTT_TEST_HOOKS
void mqtt_service_test_hold_slot(uint8_t slot, bool hold)
{
    atomic_store_explicit(&g_hold_slot, hold ? slot : 0, memory_order_release);
}

void mqtt_service_test_on_block_lock(void (*hook)(uint8_t slot))
{
    atomic_store_explicit(&g_block_lock_hook, hook, memory_order_release);
}
#endif
