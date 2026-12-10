// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file profinet_plugin.c
 * @brief PROFINET client plugin: relays process data between opennet and the image tables.
 *
 * The IO-Controller is opennet, a separate process:
 *   start_loop: start the shared relay (daemon_link/dlink_relay.h) and the poll thread
 *   relay:      this file gives it the setup (configure, start, bind the layout to
 *               profinet_iomapping.json) and the per-frame copies between frames and image
 *   poll:       fetch opennet's alarms and device states, log them, render the statistics
 *   stop_loop:  stop both threads, close the sessions and stop the networks
 * While opennet is unreachable or a device is not exchanging valid data, the mapped inputs go
 * to their safe state and the plugin reports itself degraded; the PLC keeps running.
 */

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "cJSON.h"
#include "daemon_link/dlink_relay.h"
#include "opennet_link.h"
#include "plugin_logger.h"
#include "plugin_types.h"
#include "profinet_iomap.h"

#define READY_TIMEOUT_MS 5000
#define POLL_INTERVAL_MS 500
#define POLL_SLICE_MS 50
#define POLL_TIMEOUT_MS 5000

/** Run-time state of one mapped device, indexed by its ordinal in the mapping. */
typedef struct {
    atomic_int up;      /* relay: 1 exchanging valid data, 0 not, -1 no frame seen yet */
    atomic_uint missed; /* relay: input frames in which the device had no valid data */
    /* poll thread only */
    char state[20];
    char mac[18];
    char logged_error[200];
    char last_alarm[160];
    unsigned losses;
} device_rt_t;

/** opennet's counters of one mapped network; poll thread only. */
typedef struct {
    double cycle_count, overruns, watchdog_trips, frames_dropped;
} network_rt_t;

static plugin_logger_t g_logger;
static plugin_runtime_args_t g_args;
static dlink_relay_t g_relay = DLINK_RELAY_INITIALIZER;
static pn_iomap_t g_map;
static pn_bound_map_t g_bound;
static bool g_have_map = false;
static device_rt_t *g_dev; /* g_map.device_total elements */
static network_rt_t g_net[PN_IOMAP_MAX_NETWORKS];

static pthread_t g_poll;
static bool g_poll_started = false;
static atomic_bool g_poll_ok = false; /* the poll thread's last exchange with opennet worked */

static pthread_mutex_t g_stats_lock = PTHREAD_MUTEX_INITIALIZER;
static char g_stats[PLUGIN_STATS_SLOT_SIZE] = "{\"state\":\"stopped\"}";

/* --- relay callbacks ----------------------------------------------------------------------- */

/* The highest controller.task_priority of the bus configuration, 0 when it gives none. */
static int busconfig_priority(const char *path)
{
    char err[256];
    char *text = path[0] != '\0' ? iec_io_read_file(path, err, sizeof(err)) : NULL;
    cJSON *root = text ? cJSON_Parse(text) : NULL;
    free(text);
    int priority = 0;
    const cJSON *n;
    cJSON_ArrayForEach(n, root)
    {
        const cJSON *config = cJSON_GetObjectItemCaseSensitive(n, "config");
        const cJSON *controller = cJSON_GetObjectItemCaseSensitive(config, "controller");
        const cJSON *p = cJSON_GetObjectItemCaseSensitive(controller, "task_priority");
        if (cJSON_IsNumber(p) && p->valueint > priority)
            priority = p->valueint;
    }
    cJSON_Delete(root);
    return priority;
}

/* Fetch the layout and bind it, waiting for networks that are still starting. */
static int bind_layout(dlink_relay_t *relay, char *err, size_t err_size)
{
    for (int waited = 0;; waited += 100) {
        cJSON *layout = NULL;
        if (onl_layout(&relay->link, &layout, err, err_size) != 0)
            return -1;
        int rc = pn_iomap_bind(&g_map, layout, &g_args, &g_bound, err, err_size);
        cJSON_Delete(layout);
        if (rc == 0)
            return 0;
        if (rc == PN_IOMAP_CONFIG_ERROR)
            return DLINK_RELAY_CONFIG_ERROR;
        if (waited >= READY_TIMEOUT_MS || !dlink_relay_running(relay))
            return -1;
        dlink_sleep_ms(100);
    }
}

/* Prefix @p err with what opennet refused. */
static void explain_refusal(const char *what, char *err, size_t err_size)
{
    char reason[300];
    snprintf(reason, sizeof(reason), "%s", err);
    snprintf(err, err_size, "%s: %s", what, reason);
}

/* Load the bus configuration, start the networks and bind the mapping to their layout. */
static int relay_setup(dlink_relay_t *relay, const dlink_session_t *session, char *err,
                       size_t err_size)
{
    if (session->busconfig[0] == '\0') {
        snprintf(err, err_size, "the session file %s names no bus configuration",
                 relay->session_file);
        return -1;
    }
    int rc = onl_configure(&relay->link, session->busconfig, err, err_size);
    if (rc == ONL_REFUSED) {
        explain_refusal("opennet rejected the bus configuration", err, err_size);
        return DLINK_RELAY_CONFIG_ERROR;
    }
    if (rc != 0 || !dlink_relay_running(relay))
        return -1;
    relay->priority = dlink_relay_priority(busconfig_priority(session->busconfig));

    rc = onl_start(&relay->link, err, err_size);
    if (rc == ONL_REFUSED)
        explain_refusal("opennet could not start the networks", err, err_size);
    if (rc != 0 || !dlink_relay_running(relay))
        return -1;
    rc = bind_layout(relay, err, err_size);
    if (rc != 0)
        return rc;
    for (int i = 0; i < PN_IOMAP_MAX_NETWORKS; i++) {
        const pn_bound_network_t *n = &g_bound.networks[i];
        dlink_relay_unit_t *u = &relay->units[i];
        u->active = n->active;
        u->input_bytes = n->input_bytes;
        u->output_bytes = n->output_bytes;
        snprintf(u->name, sizeof(u->name), "%s", n->name);
    }
    return 0;
}

static void relay_linked(dlink_relay_t *relay)
{
    for (int i = 0; i < PN_IOMAP_MAX_NETWORKS; i++) {
        const pn_bound_network_t *n = &g_bound.networks[i];
        if (relay->units[i].active)
            plugin_logger_info(&g_logger,
                               "Network '%s': %d device(s), %d output(s) bound (regions %u/%u bytes)",
                               n->name, n->device_count, n->output_count, n->input_bytes,
                               n->output_bytes);
    }
}

/* A refusal means there was nothing to close or stop; only a missing answer is a failure. */
static int relay_teardown(dlink_t *link, bool stop_networks)
{
    char err[128];
    int rc = onl_close_data(link, err, sizeof(err));
    if (rc >= 0 && stop_networks)
        rc = onl_stop(link, err, sizeof(err));
    return rc < 0 ? -1 : 0;
}

/* Every mapped device stops exchanging: its inputs go to their safe state. */
static void relay_unlinked(dlink_relay_t *relay)
{
    (void)relay;
    for (int ni = 0; ni < g_map.network_count; ni++) {
        const pn_iomap_network_t *net = &g_map.networks[ni];
        for (int di = 0; di < net->device_count; di++) {
            const pn_iomap_device_t *dev = &net->devices[di];
            if (atomic_exchange(&g_dev[dev->ordinal].up, 0) != 0)
                pn_iomap_apply_safe_state(dev, &g_args);
        }
    }
}

/* Publish one input frame: per device, its inputs when it has valid data, else its safe state. */
static void relay_inputs(dlink_relay_t *relay, const dlink_frame_t *frame)
{
    (void)relay;
    const pn_bound_network_t *net = &g_bound.networks[frame->unit];
    const uint8_t wanted = ONL_DEVICE_RUNNING | ONL_DEVICE_DATA_VALID;
    for (int di = 0; di < net->device_count; di++) {
        const pn_bound_device_t *bd = &net->devices[di];
        device_rt_t *rt = &g_dev[bd->source->ordinal];
        bool valid = (frame->flags & DLINK_FLAG_VALID) &&
                     (frame->payload[bd->status_byte] & wanted) == wanted;
        if (valid) {
            pn_iomap_publish_inputs(bd, frame->payload, &g_args);
            atomic_store(&rt->up, 1);
        } else {
            atomic_fetch_add(&rt->missed, 1);
            if (atomic_exchange(&rt->up, 0) != 0)
                pn_iomap_apply_safe_state(bd->source, &g_args);
        }
    }
}

static void relay_outputs(dlink_relay_t *relay, int unit, uint8_t *payload, size_t len)
{
    (void)relay;
    pn_iomap_collect_outputs(&g_bound.networks[unit], payload, len);
}

static const dlink_relay_ops_t RELAY_OPS = {
    .bus = "PROFINET",
    .daemon = "opennet",
    .unit_word = "network",
    .thread_name = "pn-relay",
    .inputs_note = "the PLC keeps running with the inputs in their safe state",
    .exact_input_len = true,
    .init_link = onl_init,
    .connect = onl_connect,
    .setup = relay_setup,
    .linked = relay_linked,
    .teardown = relay_teardown,
    .unlinked = relay_unlinked,
    .inputs = relay_inputs,
    .outputs = relay_outputs,
};

/* --- poll thread: alarms, device states, statistics ------------------------------------------ */

static const char *text_of(const cJSON *obj, const char *field, const char *fallback)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    return cJSON_IsString(v) ? v->valuestring : fallback;
}

/* "0x0001" style text of a number or string field. */
static void hex_of(const cJSON *obj, const char *field, char *out, size_t out_size)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    if (cJSON_IsString(v))
        snprintf(out, out_size, "%s", v->valuestring);
    else if (cJSON_IsNumber(v))
        snprintf(out, out_size, "0x%04X", (unsigned)v->valueint);
    else
        snprintf(out, out_size, "?");
}

static const pn_iomap_device_t *find_device(const char *network, const char *reference)
{
    for (int ni = 0; ni < g_map.network_count; ni++) {
        const pn_iomap_network_t *net = &g_map.networks[ni];
        if (strcmp(net->name, network) != 0)
            continue;
        for (int di = 0; di < net->device_count; di++)
            if (strcmp(net->devices[di].reference, reference) == 0)
                return &net->devices[di];
    }
    return NULL;
}

static void append(char *out, size_t out_size, const char *fmt, const char *a, const char *b)
{
    size_t used = strlen(out);
    if (used < out_size)
        snprintf(out + used, out_size - used, fmt, a, b);
}

/*
 * Log one entry of opennet's alarm ring and keep its short text as the device's last alarm. An
 * alarm whose diagnoses all disappear reports a fault that is gone, so it is logged as info.
 */
static void log_alarm(const cJSON *entry)
{
    const char *network = text_of(entry, "network", "?");
    const char *device = text_of(entry, "device", "?");
    const pn_iomap_device_t *dev = find_device(network, device);
    char brief[160];
    char line[512];

    if (strcmp(text_of(entry, "kind", ""), "abort") == 0) {
        const cJSON *status = cJSON_GetObjectItemCaseSensitive(entry, "pnio_status");
        const char *code = text_of(status, "code", "?");
        snprintf(brief, sizeof(brief), "AR ended by %s: %s", text_of(entry, "source", "?"),
                 text_of(status, "text", code));
        plugin_logger_warn(&g_logger, "PROFINET device '%s' (network '%s'): %s", device, network,
                           brief);
    } else {
        char subslot[16];
        hex_of(entry, "subslot", subslot, sizeof(subslot));
        const cJSON *type = cJSON_GetObjectItemCaseSensitive(entry, "type");
        const cJSON *slot = cJSON_GetObjectItemCaseSensitive(entry, "slot");
        snprintf(brief, sizeof(brief), "%s slot %d subslot %s",
                 text_of(type, "text", text_of(type, "code", "alarm")),
                 cJSON_IsNumber(slot) ? slot->valueint : -1, subslot);

        snprintf(line, sizeof(line), "PROFINET alarm: device '%s' (network '%s') slot %d subslot %s: "
                 "%s (%s), specifier",
                 device, network, cJSON_IsNumber(slot) ? slot->valueint : -1, subslot,
                 text_of(type, "text", "alarm"), text_of(type, "code", "?"));
        const cJSON *flag;
        bool any = false;
        cJSON_ArrayForEach(flag, cJSON_GetObjectItemCaseSensitive(entry, "specifier"))
        {
            if (cJSON_IsTrue(flag) && flag->string != NULL) {
                append(line, sizeof(line), " %s%s", flag->string, "");
                any = true;
            }
        }
        if (!any)
            append(line, sizeof(line), " %s%s", "none", "");
        bool appears = false;
        const cJSON *d;
        cJSON_ArrayForEach(d, cJSON_GetObjectItemCaseSensitive(entry, "diagnosis"))
        {
            const cJSON *error = cJSON_GetObjectItemCaseSensitive(d, "error_type");
            const char *change = text_of(d, "specifier", "");
            append(line, sizeof(line), "; %s %s", text_of(error, "text", text_of(error, "code", "?")),
                   change);
            if (strcmp(change, "disappears") != 0)
                appears = true;
        }
        if (appears || cJSON_GetObjectItemCaseSensitive(entry, "diagnosis") == NULL)
            plugin_logger_warn(&g_logger, "%s", line);
        else
            plugin_logger_info(&g_logger, "%s", line);
    }
    if (dev != NULL)
        snprintf(g_dev[dev->ordinal].last_alarm, sizeof(g_dev[dev->ordinal].last_alarm), "%s",
                 brief);
}

static int poll_alarms(dlink_t *link, uint64_t *next_id, char *err, size_t err_size)
{
    cJSON *reply = NULL;
    if (onl_alarms(link, *next_id, &reply, err, err_size) != 0)
        return -1;
    const cJSON *entry;
    cJSON_ArrayForEach(entry, cJSON_GetObjectItemCaseSensitive(reply, "entries"))
        log_alarm(entry);
    const cJSON *next = cJSON_GetObjectItemCaseSensitive(reply, "next_id");
    if (cJSON_IsNumber(next) && next->valuedouble >= 0)
        *next_id = (uint64_t)next->valuedouble;
    cJSON_Delete(reply);
    return 0;
}

static const char *safe_state_text(const pn_iomap_device_t *dev)
{
    switch (dev->safe_state) {
    case PN_SAFE_FREEZE: return "keep their last values";
    case PN_SAFE_VALUE: return "take their safe values";
    case PN_SAFE_ZERO: break;
    }
    return "go to zero";
}

/* Log what changed in one device's opennet state and remember it. */
static void track_device(const pn_iomap_network_t *net, const pn_iomap_device_t *dev,
                         const cJSON *status)
{
    device_rt_t *rt = &g_dev[dev->ordinal];
    const char *state = text_of(status, "state", "?");
    const char *mac = text_of(status, "mac_address", "");
    const char *error = text_of(status, "last_error", "");
    bool was_running = strcmp(rt->state, "RUNNING") == 0;
    bool is_running = strcmp(state, "RUNNING") == 0;

    if (mac[0] != '\0' && rt->mac[0] != '\0' && strcmp(mac, rt->mac) != 0)
        plugin_logger_info(&g_logger,
                           "PROFINET device '%s' (network '%s') was replaced: MAC %s, was %s",
                           dev->reference, net->name, mac, rt->mac);
    if (mac[0] != '\0')
        snprintf(rt->mac, sizeof(rt->mac), "%s", mac);

    if (is_running && !was_running) {
        plugin_logger_info(&g_logger, "PROFINET device '%s' (network '%s') is running",
                           dev->reference, net->name);
        rt->logged_error[0] = '\0';
    } else if (!is_running && error[0] != '\0' && strcmp(error, rt->logged_error) != 0) {
        const cJSON *pnio = cJSON_GetObjectItemCaseSensitive(status, "pnio_status");
        const char *what = was_running ? "lost" : "not connected";
        char line[512];
        snprintf(line, sizeof(line), "PROFINET device '%s' (network '%s') %s: %s%s%s; its inputs %s",
                 dev->reference, net->name, what, error, pnio ? " " : "",
                 text_of(pnio, "code", ""), safe_state_text(dev));
        if (dev->on_loss == PN_LOSS_IGNORE)
            plugin_logger_info(&g_logger, "%s", line);
        else
            plugin_logger_warn(&g_logger, "%s", line);
        snprintf(rt->logged_error, sizeof(rt->logged_error), "%s", error);
    }
    snprintf(rt->state, sizeof(rt->state), "%s", state);
    const cJSON *losses = cJSON_GetObjectItemCaseSensitive(status, "losses");
    if (cJSON_IsNumber(losses) && losses->valuedouble >= 0)
        rt->losses = (unsigned)losses->valuedouble;
}

static double number_of(const cJSON *obj, const char *field)
{
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(obj, field);
    return cJSON_IsNumber(v) ? v->valuedouble : 0;
}

static int poll_diagnostics(dlink_t *link, char *err, size_t err_size)
{
    cJSON *reply = NULL;
    if (onl_request(link, "diagnostics", NULL, POLL_TIMEOUT_MS, &reply, err, err_size) != 0)
        return -1;
    const cJSON *n;
    cJSON_ArrayForEach(n, cJSON_GetObjectItemCaseSensitive(reply, "networks"))
    {
        const char *name = text_of(n, "name", "");
        for (int ni = 0; ni < g_map.network_count; ni++) {
            const pn_iomap_network_t *net = &g_map.networks[ni];
            if (strcmp(net->name, name) != 0)
                continue;
            g_net[ni].cycle_count = number_of(n, "cycle_count");
            g_net[ni].overruns = number_of(n, "overruns");
            g_net[ni].watchdog_trips = number_of(n, "watchdog_trips");
            g_net[ni].frames_dropped = number_of(n, "frames_dropped");
            const cJSON *d;
            cJSON_ArrayForEach(d, cJSON_GetObjectItemCaseSensitive(n, "devices"))
            {
                const pn_iomap_device_t *dev = find_device(name, text_of(d, "reference", ""));
                if (dev != NULL)
                    track_device(net, dev, d);
            }
        }
    }
    cJSON_Delete(reply);
    return 0;
}

/* One device's statistics object; NULL when memory runs out. */
static cJSON *device_stats(const pn_iomap_device_t *dev, bool known, bool up)
{
    const device_rt_t *rt = &g_dev[dev->ordinal];
    cJSON *jd = cJSON_CreateObject();
    bool ok = jd != NULL && cJSON_AddStringToObject(jd, "reference", dev->reference) != NULL &&
              cJSON_AddStringToObject(jd, "state", known && rt->state[0] ? rt->state : "UNKNOWN") !=
                  NULL &&
              cJSON_AddBoolToObject(jd, "up", up) != NULL &&
              cJSON_AddNumberToObject(jd, "losses", rt->losses) != NULL &&
              cJSON_AddNumberToObject(jd, "missed_frames", atomic_load(&rt->missed)) != NULL &&
              (rt->last_alarm[0] == '\0' ||
               cJSON_AddStringToObject(jd, "last_alarm", rt->last_alarm) != NULL);
    if (!ok) {
        cJSON_Delete(jd);
        return NULL;
    }
    return jd;
}

/* Printed length of @p item, 0 when memory runs out. */
static size_t printed_length(const cJSON *item)
{
    char *text = cJSON_PrintUnformatted(item);
    size_t n = text != NULL ? strlen(text) : 0;
    free(text);
    return n;
}

/*
 * Render the statistics into the STATS slot. Devices that are not up are listed first, and the
 * ones that do not fit are counted in devices_omitted.
 */
static void render_stats(void)
{
    char reason[sizeof(g_relay.down_reason)];
    dlink_relay_down_reason(&g_relay, reason, sizeof(reason));
    bool linked = dlink_relay_linked(&g_relay);
    bool known = linked && atomic_load(&g_poll_ok);

    cJSON *root = cJSON_CreateObject();
    cJSON *networks = root != NULL ? cJSON_AddArrayToObject(root, "networks") : NULL;
    cJSON *lists[PN_IOMAP_MAX_NETWORKS] = { NULL };
    bool ok = networks != NULL;
    bool degraded = !linked;
    for (int ni = 0; ok && ni < g_map.network_count; ni++) {
        const pn_iomap_network_t *net = &g_map.networks[ni];
        cJSON *jn = cJSON_CreateObject();
        if (jn == NULL || !cJSON_AddItemToArray(networks, jn)) {
            cJSON_Delete(jn);
            ok = false;
            break;
        }
        ok = cJSON_AddStringToObject(jn, "name", net->name) != NULL &&
             cJSON_AddNumberToObject(jn, "cycle_count", g_net[ni].cycle_count) != NULL &&
             cJSON_AddNumberToObject(jn, "overruns", g_net[ni].overruns) != NULL &&
             cJSON_AddNumberToObject(jn, "watchdog_trips", g_net[ni].watchdog_trips) != NULL &&
             cJSON_AddNumberToObject(jn, "frames_dropped", g_net[ni].frames_dropped) != NULL &&
             (lists[ni] = cJSON_AddArrayToObject(jn, "devices")) != NULL;
        for (int di = 0; ok && di < net->device_count; di++) {
            const pn_iomap_device_t *dev = &net->devices[di];
            if (!(linked && atomic_load(&g_dev[dev->ordinal].up) == 1) &&
                dev->on_loss == PN_LOSS_DEGRADE)
                degraded = true;
        }
    }
    unsigned failures = atomic_load(&g_relay.send_failures);
    ok = ok && cJSON_AddStringToObject(root, "state", degraded ? "degraded" : "running") != NULL &&
         (linked || reason[0] == '\0' || cJSON_AddStringToObject(root, "reason", reason) != NULL) &&
         (failures == 0 || cJSON_AddNumberToObject(root, "output_send_failures", failures) != NULL);

    size_t used = ok ? printed_length(root) + 32u : 0;
    int omitted = 0;
    for (int pass = 0; ok && pass < 2; pass++) {
        for (int ni = 0; ok && ni < g_map.network_count; ni++) {
            const pn_iomap_network_t *net = &g_map.networks[ni];
            for (int di = 0; ok && di < net->device_count; di++) {
                const pn_iomap_device_t *dev = &net->devices[di];
                bool up = linked && atomic_load(&g_dev[dev->ordinal].up) == 1;
                if (up != (pass == 1))
                    continue;
                cJSON *jd = device_stats(dev, known, up);
                size_t len = jd != NULL ? printed_length(jd) : 0;
                if (len == 0) {
                    cJSON_Delete(jd);
                    ok = false;
                } else if (used + len + 1u < sizeof(g_stats) && cJSON_AddItemToArray(lists[ni], jd)) {
                    used += len + 1u;
                } else {
                    cJSON_Delete(jd);
                    omitted++;
                }
            }
        }
    }
    ok = ok && (omitted == 0 || cJSON_AddNumberToObject(root, "devices_omitted", omitted) != NULL);
    char *text = ok ? cJSON_PrintUnformatted(root) : NULL;
    cJSON_Delete(root);
    if (text != NULL && strlen(text) < sizeof(g_stats)) {
        pthread_mutex_lock(&g_stats_lock);
        snprintf(g_stats, sizeof(g_stats), "%s", text);
        pthread_mutex_unlock(&g_stats_lock);
    }
    free(text);
}

/* Connect when needed, then fetch the alarms and the device states. Returns 0 or -1. */
static int poll_opennet(dlink_t *link, uint64_t *next_alarm, char *err, size_t err_size)
{
    if (link->ctl_fd < 0) {
        dlink_session_t session;
        if (onl_read_session(g_relay.session_file, &session, err, err_size) != 0 ||
            onl_connect(link, &session, err, err_size) != 0)
            return -1;
    }
    if (poll_alarms(link, next_alarm, err, err_size) != 0 ||
        poll_diagnostics(link, err, err_size) != 0) {
        dlink_close(link);
        return -1;
    }
    return 0;
}

static void *poll_thread(void *arg)
{
    (void)arg;
    int name_rc = pthread_setname_np(pthread_self(), "pn-poll");
    if (name_rc != 0)
        plugin_logger_debug(&g_logger, "poll: cannot name the thread: %s", strerror(name_rc));
    dlink_t link;
    onl_init(&link);
    uint64_t next_alarm = 0;
    bool failing = false;

    while (dlink_relay_running(&g_relay)) {
        if (!dlink_relay_linked(&g_relay)) {
            dlink_close(&link);
            atomic_store(&g_poll_ok, false);
            failing = false;
        } else {
            char err[256];
            bool ok = poll_opennet(&link, &next_alarm, err, sizeof(err)) == 0;
            if (!ok && !failing)
                plugin_logger_warn(&g_logger,
                                   "cannot read the alarms and device states from opennet, "
                                   "retrying: %s",
                                   err);
            else if (ok && failing)
                plugin_logger_info(&g_logger, "alarms and device states are read from opennet again");
            failing = !ok;
            atomic_store(&g_poll_ok, ok);
        }
        render_stats();
        dlink_relay_sleep(&g_relay, POLL_INTERVAL_MS);
    }
    dlink_close(&link);
    return NULL;
}

/* --- plugin entry points ------------------------------------------------------------------- */

int init(void *args)
{
    plugin_logger_init(&g_logger, "PROFINET", args);
    if (args == NULL) {
        plugin_logger_error(&g_logger, "init args is NULL");
        return -1;
    }
    memcpy(&g_args, args, sizeof(g_args));
    dlink_relay_init(&g_relay, &RELAY_OPS, &g_logger, &g_args, ONL_SESSION_FILE,
                     "OPENNET_SESSION_FILE");

    const char *path = g_args.plugin_specific_config_file_path;
    if (access(path, R_OK) != 0) {
        plugin_logger_debug(&g_logger, "no I/O mapping at %s", path);
        return 0;
    }
    char err[512];
    if (pn_iomap_load(path, &g_map, err, sizeof(err)) != 0) {
        plugin_logger_error(&g_logger, "%s", err);
        return -1;
    }
    free(g_dev);
    g_dev = calloc(g_map.device_total > 0 ? (size_t)g_map.device_total : 1u, sizeof(*g_dev));
    if (g_dev == NULL) {
        plugin_logger_error(&g_logger, "out of memory for %d devices", g_map.device_total);
        pn_iomap_free(&g_map);
        return -1;
    }
    for (int i = 0; i < g_map.device_total; i++)
        atomic_store(&g_dev[i].up, -1);
    memset(g_net, 0, sizeof(g_net));
    g_have_map = true;
    plugin_logger_info(&g_logger, "I/O mapping loaded: %d network(s), %d device(s)",
                       g_map.network_count, g_map.device_total);
    return 0;
}

int start_loop(void)
{
    if (g_poll_started)
        return 0;
    if (!g_have_map) {
        plugin_logger_error(&g_logger, "no I/O mapping loaded (profinet_iomapping.json)");
        return -1;
    }
    if (dlink_relay_start(&g_relay) != 0)
        return -1;
    int rc = pthread_create(&g_poll, NULL, poll_thread, NULL);
    if (rc != 0) {
        plugin_logger_error(&g_logger, "cannot create poll thread: %s", strerror(rc));
        dlink_relay_stop(&g_relay);
        return -1;
    }
    g_poll_started = true;
    plugin_logger_info(&g_logger, "PROFINET relay running");
    return 0;
}

void stop_loop(void)
{
    if (!g_poll_started)
        return;
    dlink_relay_stop(&g_relay);
    int rc = pthread_join(g_poll, NULL);
    if (rc != 0)
        plugin_logger_warn(&g_logger, "cannot join the poll thread: %s", strerror(rc));
    g_poll_started = false;
    pthread_mutex_lock(&g_stats_lock);
    snprintf(g_stats, sizeof(g_stats), "{\"state\":\"stopped\"}");
    pthread_mutex_unlock(&g_stats_lock);
    plugin_logger_info(&g_logger, "PROFINET relay stopped");
}

void cycle_start(void) {}

void cycle_end(void) {}

void cleanup(void)
{
    stop_loop();
    pn_iomap_unbind(&g_bound);
    pn_iomap_free(&g_map);
    free(g_dev);
    g_dev = NULL;
    g_have_map = false;
}

/** Forward a raw command line to opennet over its own short connection. */
int execute_command(const char *command_json, char *response, size_t response_size)
{
    return onl_forward_command(g_relay.session_file, command_json, response, response_size);
}

/** Copy the statistics the poll thread last rendered; never blocks on opennet. */
int get_stats(char *out, size_t out_size)
{
    pthread_mutex_lock(&g_stats_lock);
    int n = snprintf(out, out_size, "%s", g_stats);
    pthread_mutex_unlock(&g_stats_lock);
    return n > 0 && (size_t)n < out_size ? 0 : -1;
}
