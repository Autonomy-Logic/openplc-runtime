// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include "dlink_relay.h"

#include <libgen.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define RECV_TIMEOUT_MS 100
#define SILENCE_RECONNECT_MS 1000
#define RECONNECT_BACKOFF_MS 1000
#define RECONNECT_BACKOFF_MAX_MS 30000
/* A link that lasted less than this before it was lost again counts as unstable. */
#define STABLE_LINK_MS 10000
#define SLEEP_SLICE_MS 50

static void set_down_reason(dlink_relay_t *relay, const char *reason)
{
    pthread_mutex_lock(&relay->lock);
    snprintf(relay->down_reason, sizeof(relay->down_reason), "%s", reason);
    pthread_mutex_unlock(&relay->lock);
}

void dlink_relay_down_reason(dlink_relay_t *relay, char *out, size_t out_size)
{
    pthread_mutex_lock(&relay->lock);
    snprintf(out, out_size, "%s", relay->down_reason);
    pthread_mutex_unlock(&relay->lock);
}

bool dlink_relay_running(const dlink_relay_t *relay)
{
    return atomic_load(&relay->running);
}

bool dlink_relay_linked(const dlink_relay_t *relay)
{
    return atomic_load(&relay->linked);
}

void dlink_relay_sleep(const dlink_relay_t *relay, int ms)
{
    for (int t = 0; t < ms && dlink_relay_running(relay); t += SLEEP_SLICE_MS)
        dlink_sleep_ms(ms - t < SLEEP_SLICE_MS ? ms - t : SLEEP_SLICE_MS);
}

static void free_buffers(dlink_relay_t *relay)
{
    free(relay->rx_frame);
    free(relay->out_payload);
    relay->rx_frame = NULL;
    relay->out_payload = NULL;
    relay->rx_frame_size = 0;
}

/* Allocate the frame and output buffers for the largest active region each way. */
static int size_buffers(dlink_relay_t *relay, char *err, size_t err_size)
{
    size_t max_in = 0;
    size_t max_out = 0;
    for (int i = 0; i < DLINK_MAX_UNITS; i++) {
        const dlink_relay_unit_t *u = &relay->units[i];
        if (!u->active)
            continue;
        if (u->input_bytes > max_in)
            max_in = u->input_bytes;
        if (u->output_bytes > max_out)
            max_out = u->output_bytes;
    }
    free_buffers(relay);
    relay->rx_frame_size = DLINK_FRAME_HEADER + max_in;
    relay->rx_frame = malloc(relay->rx_frame_size);
    relay->out_payload = malloc(max_out > 0 ? max_out : 1u);
    if (relay->rx_frame == NULL || relay->out_payload == NULL ||
        dlink_reserve_outputs(&relay->link, max_out) != 0) {
        free_buffers(relay);
        snprintf(err, err_size, "out of memory for the relay buffers (%zu input, %zu output bytes)",
                 max_in, max_out);
        return -1;
    }
    return 0;
}

/* A bound unit the daemon opened no data session for exchanges nothing: leave it out. */
static void drop_units_without_session(dlink_relay_t *relay)
{
    const dlink_relay_ops_t *ops = relay->ops;
    for (int i = 0; i < DLINK_MAX_UNITS; i++) {
        dlink_relay_unit_t *u = &relay->units[i];
        if (!u->active || relay->link.open[i])
            continue;
        plugin_logger_warn(relay->logger,
                           "%s %s '%s' has no data session in %s; its I/O is not exchanged",
                           ops->bus, ops->unit_word, u->name, ops->daemon);
        u->active = false;
    }
}

/*
 * Connect, run the plugin's setup, open the data sessions and size the buffers. A bus started
 * for a configuration that cannot run is stopped before giving up.
 */
static int link_up(dlink_relay_t *relay, char *err, size_t err_size)
{
    const dlink_relay_ops_t *ops = relay->ops;
    dlink_session_t session;
    int rc = dlink_read_session(relay->link.profile, relay->session_file, &session, err, err_size);
    if (rc != 0)
        return rc;
    if (ops->connect(&relay->link, &session, err, err_size) != 0)
        return -1;

    memset(relay->units, 0, sizeof(relay->units));
    relay->priority = DLINK_DEFAULT_RELAY_PRIORITY;
    rc = ops->setup(relay, &session, err, err_size);
    if (rc != 0)
        goto fail;
    rc = -1;
    if (!dlink_relay_running(relay)) {
        snprintf(err, err_size, "stopping");
        goto fail;
    }
    char dir_buf[sizeof(relay->session_file)];
    snprintf(dir_buf, sizeof(dir_buf), "%s", relay->session_file);
    if (dlink_open_data(&relay->link, &session, dirname(dir_buf), err, err_size) != 0)
        goto fail;
    drop_units_without_session(relay);
    if (size_buffers(relay, err, err_size) != 0) {
        rc = DLINK_RELAY_CONFIG_ERROR;
        goto fail;
    }
    if (ops->linked != NULL)
        ops->linked(relay);
    atomic_store(&relay->linked, true);
    return 0;

fail:
    if (rc == DLINK_RELAY_CONFIG_ERROR && relay->link.ctl_fd >= 0 &&
        ops->teardown(&relay->link, true) != 0)
        plugin_logger_warn(relay->logger, "%s did not confirm that the %s bus stopped", ops->daemon,
                           ops->bus);
    dlink_close(&relay->link);
    free_buffers(relay);
    return rc;
}

/* Close a link that is lost; the daemon closes the sessions of a dead link by itself. */
static void link_down(dlink_relay_t *relay)
{
    atomic_store(&relay->linked, false);
    if (relay->link.ctl_fd >= 0)
        (void)relay->ops->teardown(&relay->link, false);
    dlink_close(&relay->link);
    free_buffers(relay);
}

/* Link setup runs at normal scheduling; the exchange runs at the relay priority. */
static void set_scheduling(dlink_relay_t *relay, bool realtime)
{
    int rc = realtime ? dlink_thread_realtime(relay->priority) : dlink_thread_normal();
    if (rc == 0)
        return;
    if (realtime)
        plugin_logger_warn(relay->logger, "relay: SCHED_FIFO(%d) unavailable: %s", relay->priority,
                           strerror(rc));
    else
        plugin_logger_warn(relay->logger, "relay: cannot return to SCHED_OTHER: %s", strerror(rc));
}

/* A configuration that cannot run will not run on retry: stop the PLC with the reason. */
static void fail_configuration(dlink_relay_t *relay, const char *err)
{
    plugin_logger_error(relay->logger, "%s configuration error: %s", relay->ops->bus, err);
    if (relay->args->request_plc_stop) {
        char reason[600];
        snprintf(reason, sizeof(reason), "%s configuration error: %s", relay->ops->bus, err);
        relay->args->request_plc_stop(reason);
    }
}

/* The first active unit that has sent no frame for SILENCE_RECONNECT_MS, or -1. */
static int silent_unit(const dlink_relay_t *relay, const uint64_t *last_rx, uint64_t now)
{
    for (int i = 0; i < DLINK_MAX_UNITS; i++)
        if (relay->units[i].active && now - last_rx[i] >= SILENCE_RECONNECT_MS)
            return i;
    return -1;
}

/*
 * The relay thread. A link lost again within STABLE_LINK_MS of coming up is unstable: its loss
 * is logged once per reason and each new attempt waits longer.
 */
static void *relay_main(void *arg)
{
    dlink_relay_t *relay = arg;
    const dlink_relay_ops_t *ops = relay->ops;
    int name_rc = pthread_setname_np(pthread_self(), ops->thread_name);
    if (name_rc != 0)
        plugin_logger_debug(relay->logger, "relay: cannot name the thread: %s", strerror(name_rc));

    uint64_t last_rx[DLINK_MAX_UNITS] = { 0 };
    uint64_t linked_at = 0;
    char err[512];
    char last_err[512] = "";
    char last_loss[512] = "";
    int loss_backoff = RECONNECT_BACKOFF_MS;
    bool was_down = false;
    bool announce = true;

    while (dlink_relay_running(relay)) {
        if (!dlink_relay_linked(relay)) {
            int rc = link_up(relay, err, sizeof(err));
            if (rc == DLINK_RELAY_CONFIG_ERROR) {
                set_down_reason(relay, err);
                fail_configuration(relay, err);
                break;
            }
            if (rc != 0) {
                if (!dlink_relay_running(relay))
                    break;
                if (ops->unlinked != NULL)
                    ops->unlinked(relay);
                if (strcmp(err, last_err) != 0) {
                    if (rc == DLINK_DISABLED)
                        plugin_logger_warn(relay->logger, "%s", err);
                    else
                        plugin_logger_warn(relay->logger, "%s link down, retrying; %s: %s",
                                           ops->daemon, ops->inputs_note, err);
                    snprintf(last_err, sizeof(last_err), "%s", err);
                    set_down_reason(relay, err);
                    announce = true;
                }
                was_down = true;
                dlink_relay_sleep(relay, RECONNECT_BACKOFF_MS);
                continue;
            }
            last_err[0] = '\0';
            set_down_reason(relay, "");
            if (announce)
                plugin_logger_info(relay->logger, "%s link %s", ops->daemon,
                                   was_down ? "restored" : "up");
            was_down = false;
            linked_at = dlink_now_ms();
            for (int i = 0; i < DLINK_MAX_UNITS; i++)
                last_rx[i] = linked_at;
            set_scheduling(relay, true);
        }

        dlink_frame_t frame;
        int rc = dlink_recv_inputs(&relay->link, relay->rx_frame, relay->rx_frame_size,
                                   RECV_TIMEOUT_MS, &frame);
        const dlink_relay_unit_t *unit = rc > 0 ? &relay->units[frame.unit] : NULL;
        if (unit != NULL &&
            (!unit->active || (ops->exact_input_len && frame.len != unit->input_bytes)))
            unit = NULL;
        uint64_t now = dlink_now_ms();
        if (unit != NULL)
            last_rx[frame.unit] = now;

        int silent = rc < 0 ? -1 : silent_unit(relay, last_rx, now);
        if (rc < 0 || silent >= 0) {
            set_scheduling(relay, false);
            if (rc < 0)
                snprintf(err, sizeof(err), "the data socket failed");
            else
                snprintf(err, sizeof(err), "%s '%s' sent no data for 1 s", ops->unit_word,
                         relay->units[silent].name);
            bool unstable = now - linked_at < STABLE_LINK_MS;
            if (!unstable) {
                last_loss[0] = '\0';
                loss_backoff = RECONNECT_BACKOFF_MS;
            }
            announce = strcmp(err, last_loss) != 0;
            if (announce)
                plugin_logger_warn(relay->logger, "%s link lost (%s); %s, reconnecting%s",
                                   ops->daemon, err, ops->inputs_note,
                                   unstable ? "; this is not logged again while it repeats" : "");
            snprintf(last_loss, sizeof(last_loss), "%s", err);
            set_down_reason(relay, err);
            link_down(relay);
            if (ops->unlinked != NULL)
                ops->unlinked(relay);
            was_down = true;
            if (unstable) {
                dlink_relay_sleep(relay, loss_backoff);
                loss_backoff = loss_backoff * 2 > RECONNECT_BACKOFF_MAX_MS ? RECONNECT_BACKOFF_MAX_MS
                                                                          : loss_backoff * 2;
            }
            continue;
        }
        if (unit == NULL)
            continue;

        ops->inputs(relay, &frame);
        relay->args->image_lock();
        ops->outputs(relay, frame.unit, relay->out_payload, unit->output_bytes);
        relay->args->image_unlock();
        if (dlink_send_outputs(&relay->link, frame.unit, relay->out_payload, unit->output_bytes,
                               true) != 0)
            atomic_fetch_add(&relay->send_failures, 1);
    }
    set_scheduling(relay, false);
    return NULL;
}

void dlink_relay_init(dlink_relay_t *relay, const dlink_relay_ops_t *ops, plugin_logger_t *logger,
                      plugin_runtime_args_t *args, const char *session_file,
                      const char *session_env)
{
    relay->ops = ops;
    relay->logger = logger;
    relay->args = args;
    const char *override = session_env != NULL ? getenv(session_env) : NULL;
    snprintf(relay->session_file, sizeof(relay->session_file), "%s",
             override != NULL && override[0] != '\0' ? override : session_file);
    ops->init_link(&relay->link);
    memset(relay->units, 0, sizeof(relay->units));
    relay->priority = DLINK_DEFAULT_RELAY_PRIORITY;
    atomic_store(&relay->running, false);
    atomic_store(&relay->linked, false);
    atomic_store(&relay->send_failures, 0);
    set_down_reason(relay, "");
}

int dlink_relay_start(dlink_relay_t *relay)
{
    if (relay->started)
        return 0;
    const plugin_runtime_args_t *a = relay->args;
    if (!a->image_lock || !a->image_unlock || !a->journal_write_bool || !a->journal_write_byte ||
        !a->journal_write_int || !a->journal_write_dint || !a->journal_write_lint) {
        plugin_logger_error(relay->logger, "runtime did not provide the image/journal entry points");
        return -1;
    }
    atomic_store(&relay->running, true);
    int rc = pthread_create(&relay->thread, NULL, relay_main, relay);
    if (rc != 0) {
        plugin_logger_error(relay->logger, "cannot create relay thread: %s", strerror(rc));
        atomic_store(&relay->running, false);
        return -1;
    }
    relay->started = true;
    return 0;
}

/* Connect the relay's link again from the stopping thread; false when the daemon is not there. */
static bool reconnect_for_stop(dlink_relay_t *relay)
{
    dlink_session_t session;
    char err[256];
    if (dlink_read_session(relay->link.profile, relay->session_file, &session, err, sizeof(err)) ==
            0 &&
        relay->ops->connect(&relay->link, &session, err, sizeof(err)) == 0)
        return true;
    dlink_close(&relay->link);
    return false;
}

/* The relay's connection may be gone or stale, so the bus is stopped over a fresh one if needed. */
void dlink_relay_stop(dlink_relay_t *relay)
{
    if (!relay->started)
        return;
    atomic_store(&relay->running, false);
    int rc = pthread_join(relay->thread, NULL);
    if (rc != 0)
        plugin_logger_warn(relay->logger, "cannot join the relay thread: %s", strerror(rc));
    relay->started = false;
    atomic_store(&relay->linked, false);

    const dlink_relay_ops_t *ops = relay->ops;
    bool stopped = relay->link.ctl_fd >= 0 && ops->teardown(&relay->link, true) == 0;
    if (!stopped && reconnect_for_stop(relay) && ops->teardown(&relay->link, true) != 0)
        plugin_logger_warn(relay->logger,
                           "%s did not confirm that the %s bus stopped; it may still be running",
                           ops->daemon, ops->bus);
    dlink_close(&relay->link);
    free_buffers(relay);
}
