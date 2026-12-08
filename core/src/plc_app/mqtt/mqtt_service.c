// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "mqtt_service.h"

#include <pthread.h>
#include <string.h>
#include <time.h>

#include "mqtt_internal.h"
#include "netsvc/netsvc_clock.h"
#include "netsvc/netsvc_host.h"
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
#endif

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

/** True when `len` bytes of `text` hold a NUL or an MQTT wildcard, which a topic name cannot. */
static bool has_wildcard_or_nul(const char *text, size_t len)
{
    for (size_t i = 0; i < len; ++i)
    {
        if (text[i] == '+' || text[i] == '#' || text[i] == '\0')
            return true;
    }
    return false;
}

/** Copies an optional string input; a NULL pointer or zero length is unset. */
static openplc_mqtt_err copy_text(char *dst, uint16_t *dst_len, const char *src, size_t len)
{
    *dst_len = 0;
    if (src == NULL || len == 0)
        return OPENPLC_MQTT_ERR_OK;
    if (len > MQTT_MAX_STRING_BYTES)
        return OPENPLC_MQTT_ERR_TOO_LONG;
    if (memchr(src, '\0', len) != NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    memcpy(dst, src, len);
    *dst_len = (uint16_t)len;
    return OPENPLC_MQTT_ERR_OK;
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
    out->password_len   = 0;
    out->username_len   = 0;
    out->client_id_len  = 0;
    out->will_topic_len = 0;
    out->broker[0]      = '\0';
    if (cfg == NULL)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;
    if (cfg->tls || cfg->client_cert_name_len > 0 || cfg->client_key_len > 0)
        return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    if (cfg->broker == NULL || cfg->broker_len == 0)
        return OPENPLC_MQTT_ERR_INVALID_INPUT;

    uint16_t broker_len  = 0;
    openplc_mqtt_err err = copy_text(out->broker, &broker_len, cfg->broker, cfg->broker_len);
    if (err != OPENPLC_MQTT_ERR_OK)
        return err;
    out->broker[broker_len] = '\0';
    out->port               = cfg->port != 0 ? cfg->port : (uint16_t)MQTT_DEFAULT_PORT;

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
    if (err == OPENPLC_MQTT_ERR_OK && out->will_topic_len > 0)
    {
        if (has_wildcard_or_nul(out->will_topic, out->will_topic_len) || cfg->will_qos > 1u ||
            (cfg->will_payload == NULL && cfg->will_payload_len > 0))
            err = OPENPLC_MQTT_ERR_INVALID_INPUT;
        else if (cfg->will_payload_len > MQTT_MAX_PAYLOAD_BYTES)
            err = OPENPLC_MQTT_ERR_TOO_LONG;
    }
    if (err != OPENPLC_MQTT_ERR_OK)
        return err;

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

    reset_jobs(c);
    c->config_error = snapshot_config(&c->cfg, cfg);
    c->phase =
        c->config_error == OPENPLC_MQTT_ERR_OK ? MQTT_PHASE_WAIT_RETRY : MQTT_PHASE_CONFIG_ERROR;
    c->fresh           = true;
    c->retry_at_ms     = 0;
    c->out_head        = 0;
    c->out_tail        = 0;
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

/** Claims a free job, or the job that ended longest ago; NULL when every job is in flight. */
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
        for (size_t i = 0; i < MQTT_JOBS_PER_CONNECTION; ++i)
        {
            int s = atomic_load_explicit(&c->jobs[i].state, memory_order_acquire);
            if (s != MQTT_JOB_DONE && s != MQTT_JOB_FAILED)
                continue;
            uint32_t at = c->jobs[i].finished_seq;
            if (best == MQTT_JOBS_PER_CONNECTION || (int32_t)(at - best_at) < 0)
            {
                best       = i;
                best_state = s;
                best_at    = at;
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
    if (has_wildcard_or_nul(topic, topic_len))
        return OPENPLC_MQTT_ERR_INVALID_INPUT;

    mqtt_connection *c = slot_conn(slot);
    if (c == NULL || atomic_load_explicit(&c->state, memory_order_acquire) != MQTT_SLOT_ACTIVE ||
        !atomic_load_explicit(&c->connected, memory_order_acquire))
        return OPENPLC_MQTT_ERR_NOT_CONNECTED;

    size_t index = 0;
    mqtt_job *j  = claim_job(c, &index);
    if (j == NULL)
        return OPENPLC_MQTT_ERR_LIMIT_REACHED;

    atomic_store_explicit(&j->handle, 0, memory_order_release);
    j->generation = (uint16_t)((j->generation + 1u) & ((1u << (16 - MQTT_JOB_INDEX_BITS)) - 1u));
    if (j->generation == 0)
        j->generation = 1;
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
    if (!st->error)
        st->error_code = OPENPLC_MQTT_ERR_OK;
    return st->error ? st->error_code : OPENPLC_MQTT_ERR_OK;
}

/** C1 subscribe_start: subscriptions are not in this runtime yet. */
static openplc_mqtt_err svc_subscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                            uint8_t qos, uint8_t *sub_out)
{
    (void)slot;
    (void)filter;
    (void)filter_len;
    (void)qos;
    (void)sub_out;
    return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
}

/** C1 unsubscribe_start: subscriptions are not in this runtime yet. */
static openplc_mqtt_err svc_unsubscribe_start(uint8_t slot, const char *filter, size_t filter_len,
                                              uint16_t *job_out)
{
    (void)slot;
    (void)filter;
    (void)filter_len;
    (void)job_out;
    return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
}

/** C1 subscription_poll: subscriptions are not in this runtime yet. */
static openplc_mqtt_err svc_subscription_poll(uint8_t slot, uint8_t sub,
                                              openplc_mqtt_subscription_status *st)
{
    (void)slot;
    (void)sub;
    if (st != NULL)
    {
        st->subscribed      = false;
        st->lost_count      = 0;
        st->last_error_code = OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
    }
    return OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
}

/** C1 receive_pop: subscriptions are not in this runtime yet. */
static int svc_receive_pop(uint8_t slot, uint8_t sub, char *topic, size_t topic_cap,
                           size_t *topic_len_out, uint8_t *payload, size_t payload_cap,
                           size_t *payload_len_out)
{
    (void)slot;
    (void)sub;
    (void)topic;
    (void)topic_cap;
    (void)payload;
    (void)payload_cap;
    if (topic_len_out != NULL)
        *topic_len_out = 0;
    if (payload_len_out != NULL)
        *payload_len_out = 0;
    return -(int)OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET;
}

/** The operations bound into programs. */
static const openplc_mqtt_ops g_ops = {
    .client_poll       = svc_client_poll,
    .publish_start     = svc_publish_start,
    .subscribe_start   = svc_subscribe_start,
    .unsubscribe_start = svc_unsubscribe_start,
    .job_poll          = svc_job_poll,
    .subscription_poll = svc_subscription_poll,
    .receive_pop       = svc_receive_pop,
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
#endif
