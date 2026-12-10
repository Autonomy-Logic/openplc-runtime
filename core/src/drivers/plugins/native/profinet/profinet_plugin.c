// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file profinet_plugin.c
 * @brief PROFINET client plugin: relays process data between opennet and the image tables.
 *
 * The IO-Controller is opennet, a separate process:
 *   start_loop: spawn the relay and the poll thread
 *   relay:      bring the link up (connect, configure, start, bind the layout to
 *               profinet_iomapping.json, open the data sessions); then per input frame publish
 *               %I through the journal, read %Q under image_lock and answer with an output frame
 *   poll:       fetch opennet's alarms and device states, log them, render the statistics
 *   stop_loop:  stop both threads, close the sessions and stop the networks
 * While opennet is unreachable or a device is not exchanging valid data, the mapped inputs go
 * to their safe state and the plugin reports itself degraded; the PLC keeps running.
 */

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include <libgen.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "cJSON.h"
#include "opennet_link.h"
#include "plugin_logger.h"
#include "plugin_types.h"
#include "profinet_iomap.h"

/* link_up result: the configuration cannot run on this bus, so retrying cannot help. */
#define LINK_CONFIG_ERROR (-3)

#define RECV_TIMEOUT_MS 100
#define SILENCE_RECONNECT_MS 1000
#define RECONNECT_BACKOFF_MS 1000
#define READY_TIMEOUT_MS 5000
#define POLL_INTERVAL_MS 500
#define POLL_SLICE_MS 50
/* Size of the slot the runtime gives each plugin in the STATS reply. */
#define STATS_SIZE 1024

/** Run-time state of one mapped device, indexed by its ordinal in the mapping. */
typedef struct {
    atomic_int up;       /* relay: 1 exchanging valid data, 0 not, -1 no frame seen yet */
    atomic_uint missed;  /* relay: input frames in which the device had no valid data */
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
static char g_session_file[256] = ONL_SESSION_FILE;
static pn_iomap_t g_map;
static pn_bound_map_t g_bound;
static bool g_have_map = false;
static device_rt_t *g_dev; /* g_map.device_total elements */
static network_rt_t g_net[PN_IOMAP_MAX_NETWORKS];

static dlink_t g_link; /* relay thread */
static atomic_bool g_linked = false;
static int g_relay_priority = DLINK_DEFAULT_RELAY_PRIORITY;
static uint8_t *g_rx_frame;
static size_t g_rx_frame_size;
static uint8_t *g_out_payload;

static pthread_t g_relay, g_poll;
static atomic_bool g_running = false;
static bool g_threads_started = false;

static pthread_mutex_t g_stats_lock = PTHREAD_MUTEX_INITIALIZER;
static char g_stats[STATS_SIZE] = "{\"state\":\"stopped\"}";
static char g_down_reason[200]; /* why the link is down; under g_stats_lock */

/* --- link ---------------------------------------------------------------------------------- */

static void set_down_reason(const char *reason)
{
    pthread_mutex_lock(&g_stats_lock);
    snprintf(g_down_reason, sizeof(g_down_reason), "%s", reason);
    pthread_mutex_unlock(&g_stats_lock);
}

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

static void free_relay_buffers(void)
{
    free(g_rx_frame);
    free(g_out_payload);
    g_rx_frame = NULL;
    g_out_payload = NULL;
    g_rx_frame_size = 0;
}

/* Allocate the relay's frame and output buffers for the largest bound region each way. */
static int size_relay_buffers(char *err, size_t err_size)
{
    size_t max_in = 0;
    size_t max_out = 0;
    for (int i = 0; i < PN_IOMAP_MAX_NETWORKS; i++) {
        const pn_bound_network_t *n = &g_bound.networks[i];
        if (!n->active)
            continue;
        if (n->input_bytes > max_in)
            max_in = n->input_bytes;
        if (n->output_bytes > max_out)
            max_out = n->output_bytes;
    }
    free_relay_buffers();
    g_rx_frame_size = DLINK_FRAME_HEADER + max_in;
    g_rx_frame = malloc(g_rx_frame_size);
    g_out_payload = malloc(max_out > 0 ? max_out : 1u);
    if (g_rx_frame == NULL || g_out_payload == NULL ||
        dlink_reserve_outputs(&g_link, max_out) != 0) {
        free_relay_buffers();
        snprintf(err, err_size, "out of memory for the relay buffers (%zu input, %zu output bytes)",
                 max_in, max_out);
        return -1;
    }
    return 0;
}

/* Fetch the layout and bind it, waiting for networks that are still starting. */
static int bind_layout(char *err, size_t err_size)
{
    for (int waited = 0;; waited += 100) {
        cJSON *layout = NULL;
        if (onl_layout(&g_link, &layout, err, err_size) != 0)
            return -1;
        int rc = pn_iomap_bind(&g_map, layout, &g_args, &g_bound, err, err_size);
        cJSON_Delete(layout);
        if (rc == 0)
            return 0;
        if (rc == PN_IOMAP_CONFIG_ERROR)
            return LINK_CONFIG_ERROR;
        if (waited >= READY_TIMEOUT_MS || !atomic_load(&g_running))
            return -1;
        dlink_sleep_ms(100);
    }
}

/* Connect, load the bus configuration, start the networks, bind and open the data sessions. */
static int link_up(char *err, size_t err_size)
{
    dlink_session_t session;
    int rc = onl_read_session(g_session_file, &session, err, err_size);
    if (rc != 0)
        return rc;
    if (session.busconfig[0] == '\0') {
        snprintf(err, err_size, "the session file %s names no bus configuration", g_session_file);
        return -1;
    }
    if (onl_connect(&g_link, &session, err, err_size) != 0)
        return -1;

    bool started = false;
    rc = onl_configure(&g_link, session.busconfig, err, err_size);
    if (rc == ONL_REFUSED) {
        char reason[300];
        snprintf(reason, sizeof(reason), "%s", err);
        snprintf(err, err_size, "opennet rejected the bus configuration: %s", reason);
        rc = LINK_CONFIG_ERROR;
    }
    if (rc != 0)
        goto fail;
    g_relay_priority = dlink_relay_priority(busconfig_priority(session.busconfig));

    rc = onl_start(&g_link, err, err_size);
    if (rc != 0) {
        if (rc == ONL_REFUSED) {
            char reason[300];
            snprintf(reason, sizeof(reason), "%s", err);
            snprintf(err, err_size, "opennet could not start the networks: %s", reason);
        }
        rc = -1;
        goto fail;
    }
    started = true;
    rc = bind_layout(err, err_size);
    if (rc != 0)
        goto fail;

    char dir_buf[256];
    snprintf(dir_buf, sizeof(dir_buf), "%s", g_session_file);
    rc = -1;
    if (dlink_open_data(&g_link, &session, dirname(dir_buf), err, err_size) != 0)
        goto fail;
    if (size_relay_buffers(err, err_size) != 0) {
        rc = LINK_CONFIG_ERROR;
        goto fail;
    }
    for (int i = 0; i < PN_IOMAP_MAX_NETWORKS; i++) {
        const pn_bound_network_t *n = &g_bound.networks[i];
        if (n->active)
            plugin_logger_info(&g_logger,
                               "Network '%s': %d device(s), %d output(s) bound (regions %u/%u bytes)",
                               n->name, n->device_count, n->output_count, n->input_bytes,
                               n->output_bytes);
    }
    atomic_store(&g_linked, true);
    return 0;

fail:
    /* Networks started for a configuration that cannot run: stop them before giving up. */
    if (rc == LINK_CONFIG_ERROR && started) {
        char ignored[128];
        onl_stop(&g_link, ignored, sizeof(ignored));
    }
    dlink_close(&g_link);
    free_relay_buffers();
    return rc;
}

static void link_down(bool stop_networks)
{
    atomic_store(&g_linked, false);
    if (g_link.ctl_fd >= 0) {
        char ignored[128];
        onl_close_data(&g_link, ignored, sizeof(ignored));
        if (stop_networks)
            onl_stop(&g_link, ignored, sizeof(ignored));
    }
    dlink_close(&g_link);
    free_relay_buffers();
}

/* --- relay thread ---------------------------------------------------------------------------- */

/* Every mapped device stops exchanging: its inputs go to their safe state. */
static void degrade_all_devices(void)
{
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
static void publish_frame(const pn_bound_network_t *net, const dlink_frame_t *frame)
{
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

/* The first bound network that has sent no frame for SILENCE_RECONNECT_MS, or -1. */
static int silent_network(const uint64_t *last_rx, uint64_t now)
{
    for (int i = 0; i < PN_IOMAP_MAX_NETWORKS; i++)
        if (g_bound.networks[i].active && now - last_rx[i] >= SILENCE_RECONNECT_MS)
            return i;
    return -1;
}

/* A configuration that cannot bind will not bind on retry: stop the PLC with the reason. */
static void fail_configuration(const char *err)
{
    plugin_logger_error(&g_logger, "PROFINET configuration error: %s", err);
    if (g_args.request_plc_stop) {
        char reason[600];
        snprintf(reason, sizeof(reason), "PROFINET configuration error: %s", err);
        g_args.request_plc_stop(reason);
    }
}

/* Set the thread's scheduling for the link state; link setup runs at normal scheduling. */
static void set_relay_scheduling(bool realtime)
{
    int rc = realtime ? dlink_thread_realtime(g_relay_priority) : dlink_thread_normal();
    if (rc == 0)
        return;
    if (realtime)
        plugin_logger_warn(&g_logger, "relay: SCHED_FIFO(%d) unavailable: %s", g_relay_priority,
                           strerror(rc));
    else
        plugin_logger_warn(&g_logger, "relay: cannot return to SCHED_OTHER: %s", strerror(rc));
}

static void *relay_thread(void *arg)
{
    (void)arg;
    pthread_setname_np(pthread_self(), "pn-relay");
    uint64_t last_rx[PN_IOMAP_MAX_NETWORKS] = { 0 };
    char err[512];
    char last_err[512] = "";
    bool reported = false;

    while (atomic_load(&g_running)) {
        if (!atomic_load(&g_linked)) {
            int rc = link_up(err, sizeof(err));
            if (rc == LINK_CONFIG_ERROR) {
                set_down_reason(err);
                fail_configuration(err);
                break;
            }
            if (rc != 0) {
                degrade_all_devices();
                if (strcmp(err, last_err) != 0) {
                    if (rc == DLINK_DISABLED)
                        plugin_logger_warn(&g_logger, "%s", err);
                    else
                        plugin_logger_warn(&g_logger,
                                           "opennet link down, retrying; the PLC keeps running "
                                           "with the inputs in their safe state: %s",
                                           err);
                    snprintf(last_err, sizeof(last_err), "%s", err);
                    set_down_reason(err);
                }
                reported = true;
                dlink_sleep_ms(RECONNECT_BACKOFF_MS);
                continue;
            }
            last_err[0] = '\0';
            set_down_reason("");
            plugin_logger_info(&g_logger, "opennet link %s", reported ? "restored" : "up");
            reported = false;
            uint64_t now = dlink_now_ms();
            for (int i = 0; i < PN_IOMAP_MAX_NETWORKS; i++)
                last_rx[i] = now;
            set_relay_scheduling(true);
        }

        dlink_frame_t frame;
        int rc = dlink_recv_inputs(&g_link, g_rx_frame, g_rx_frame_size, RECV_TIMEOUT_MS, &frame);
        const pn_bound_network_t *net = rc > 0 ? &g_bound.networks[frame.unit] : NULL;
        if (net != NULL && (!net->active || frame.len != net->input_bytes))
            net = NULL;
        if (net != NULL)
            last_rx[frame.unit] = dlink_now_ms();

        int silent = rc < 0 ? -1 : silent_network(last_rx, dlink_now_ms());
        if (rc < 0 || silent >= 0) {
            set_relay_scheduling(false);
            if (rc < 0)
                snprintf(err, sizeof(err), "the data socket failed");
            else
                snprintf(err, sizeof(err), "network '%s' sent no data for 1 s",
                         g_bound.networks[silent].name);
            plugin_logger_warn(&g_logger,
                               "opennet link lost (%s); the inputs go to their safe state, "
                               "reconnecting",
                               err);
            set_down_reason(err);
            link_down(false);
            degrade_all_devices();
            reported = true;
            continue;
        }
        if (net == NULL)
            continue;

        publish_frame(net, &frame);
        g_args.image_lock();
        pn_iomap_collect_outputs(net, g_out_payload, net->output_bytes);
        g_args.image_unlock();
        dlink_send_outputs(&g_link, frame.unit, g_out_payload, net->output_bytes, true);
    }
    set_relay_scheduling(false);
    return NULL;
}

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

/* Log one entry of opennet's alarm ring and keep its short text as the device's last alarm. */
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
        /* opennet's text ends with the status code. */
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
            if (cJSON_IsTrue(flag)) {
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
        /* An alarm whose diagnoses all disappear reports a fault that is gone. */
        if (appears || cJSON_GetObjectItemCaseSensitive(entry, "diagnosis") == NULL)
            plugin_logger_warn(&g_logger, "%s", line);
        else
            plugin_logger_info(&g_logger, "%s", line);
    }
    if (dev != NULL)
        snprintf(g_dev[dev->ordinal].last_alarm, sizeof(g_dev[dev->ordinal].last_alarm), "%s",
                 brief);
}

static void poll_alarms(dlink_t *link, uint64_t *next_id)
{
    cJSON *reply = NULL;
    char err[256];
    if (onl_alarms(link, *next_id, &reply, err, sizeof(err)) != 0)
        return;
    const cJSON *entry;
    cJSON_ArrayForEach(entry, cJSON_GetObjectItemCaseSensitive(reply, "entries"))
        log_alarm(entry);
    const cJSON *next = cJSON_GetObjectItemCaseSensitive(reply, "next_id");
    if (cJSON_IsNumber(next) && next->valuedouble >= 0)
        *next_id = (uint64_t)next->valuedouble;
    cJSON_Delete(reply);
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

static void poll_diagnostics(dlink_t *link)
{
    cJSON *reply = NULL;
    char err[256];
    if (onl_request(link, "diagnostics", NULL, 5000, &reply, err, sizeof(err)) != 0)
        return;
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
}

/* Build the statistics object; devices are left out of the JSON from index @p device_limit on. */
static char *print_stats(bool linked, const char *reason, int device_limit)
{
    cJSON *root = cJSON_CreateObject();
    cJSON *networks = cJSON_AddArrayToObject(root, "networks");
    bool degraded = !linked;
    int listed = 0;
    for (int ni = 0; ni < g_map.network_count; ni++) {
        const pn_iomap_network_t *net = &g_map.networks[ni];
        cJSON *jn = cJSON_CreateObject();
        cJSON_AddItemToArray(networks, jn);
        cJSON_AddStringToObject(jn, "name", net->name);
        cJSON_AddNumberToObject(jn, "cycle_count", g_net[ni].cycle_count);
        cJSON_AddNumberToObject(jn, "overruns", g_net[ni].overruns);
        cJSON_AddNumberToObject(jn, "watchdog_trips", g_net[ni].watchdog_trips);
        cJSON_AddNumberToObject(jn, "frames_dropped", g_net[ni].frames_dropped);
        cJSON *devices = cJSON_AddArrayToObject(jn, "devices");
        for (int di = 0; di < net->device_count; di++) {
            const pn_iomap_device_t *dev = &net->devices[di];
            const device_rt_t *rt = &g_dev[dev->ordinal];
            bool up = linked && atomic_load(&rt->up) == 1;
            if (!up && dev->on_loss == PN_LOSS_DEGRADE)
                degraded = true;
            if (listed++ >= device_limit)
                continue;
            cJSON *jd = cJSON_CreateObject();
            cJSON_AddItemToArray(devices, jd);
            cJSON_AddStringToObject(jd, "reference", dev->reference);
            cJSON_AddStringToObject(jd, "state", linked && rt->state[0] ? rt->state : "UNKNOWN");
            cJSON_AddBoolToObject(jd, "up", up);
            cJSON_AddNumberToObject(jd, "losses", rt->losses);
            cJSON_AddNumberToObject(jd, "missed_frames", atomic_load(&rt->missed));
            if (rt->last_alarm[0] != '\0')
                cJSON_AddStringToObject(jd, "last_alarm", rt->last_alarm);
        }
    }
    cJSON_AddStringToObject(root, "state", degraded ? "degraded" : "running");
    if (!linked && reason[0] != '\0')
        cJSON_AddStringToObject(root, "reason", reason);
    if (device_limit < g_map.device_total)
        cJSON_AddNumberToObject(root, "devices_omitted", g_map.device_total - device_limit);
    char *text = cJSON_PrintUnformatted(root);
    cJSON_Delete(root);
    return text;
}

/* Render the statistics, dropping devices from the end until they fit the STATS slot. */
static void render_stats(void)
{
    char reason[sizeof(g_down_reason)];
    pthread_mutex_lock(&g_stats_lock);
    snprintf(reason, sizeof(reason), "%s", g_down_reason);
    pthread_mutex_unlock(&g_stats_lock);
    bool linked = atomic_load(&g_linked);

    for (int limit = g_map.device_total; limit >= 0; limit--) {
        char *text = print_stats(linked, reason, limit);
        if (text == NULL)
            return;
        bool fits = strlen(text) < STATS_SIZE;
        if (fits) {
            pthread_mutex_lock(&g_stats_lock);
            snprintf(g_stats, sizeof(g_stats), "%s", text);
            pthread_mutex_unlock(&g_stats_lock);
        }
        free(text);
        if (fits)
            return;
    }
}

static void *poll_thread(void *arg)
{
    (void)arg;
    pthread_setname_np(pthread_self(), "pn-poll");
    dlink_t link;
    onl_init(&link);
    uint64_t next_alarm = 0;

    while (atomic_load(&g_running)) {
        if (!atomic_load(&g_linked)) {
            dlink_close(&link);
        } else {
            dlink_session_t session;
            char err[256];
            if (link.ctl_fd < 0 &&
                (onl_read_session(g_session_file, &session, err, sizeof(err)) != 0 ||
                 onl_connect(&link, &session, err, sizeof(err)) != 0))
                dlink_close(&link);
            if (link.ctl_fd >= 0) {
                poll_alarms(&link, &next_alarm);
                poll_diagnostics(&link);
            }
        }
        render_stats();
        for (int t = 0; t < POLL_INTERVAL_MS && atomic_load(&g_running); t += POLL_SLICE_MS)
            dlink_sleep_ms(POLL_SLICE_MS);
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

    const char *override = getenv("OPENNET_SESSION_FILE");
    if (override != NULL && override[0] != '\0')
        snprintf(g_session_file, sizeof(g_session_file), "%s", override);
    onl_init(&g_link);

    /* Initialized even without a mapping, for command forwarding: no file is not an error. */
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
    if (g_threads_started)
        return 0;
    if (!g_have_map) {
        plugin_logger_error(&g_logger, "no I/O mapping loaded (profinet_iomapping.json)");
        return -1;
    }
    if (!g_args.image_lock || !g_args.image_unlock || !g_args.journal_write_bool ||
        !g_args.journal_write_byte || !g_args.journal_write_int || !g_args.journal_write_dint ||
        !g_args.journal_write_lint) {
        plugin_logger_error(&g_logger, "runtime did not provide the image/journal entry points");
        return -1;
    }

    atomic_store(&g_running, true);
    int rc = pthread_create(&g_relay, NULL, relay_thread, NULL);
    if (rc != 0) {
        plugin_logger_error(&g_logger, "cannot create relay thread: %s", strerror(rc));
        atomic_store(&g_running, false);
        return -1;
    }
    rc = pthread_create(&g_poll, NULL, poll_thread, NULL);
    if (rc != 0) {
        plugin_logger_error(&g_logger, "cannot create poll thread: %s", strerror(rc));
        atomic_store(&g_running, false);
        pthread_join(g_relay, NULL);
        return -1;
    }
    g_threads_started = true;
    plugin_logger_info(&g_logger, "PROFINET relay running");
    return 0;
}

void stop_loop(void)
{
    if (!g_threads_started)
        return;
    atomic_store(&g_running, false);
    pthread_join(g_relay, NULL);
    pthread_join(g_poll, NULL);
    g_threads_started = false;

    /* The relay's link may be down; stop the networks over a fresh connection if so. */
    if (g_link.ctl_fd < 0) {
        dlink_session_t session;
        char err[256];
        if (onl_read_session(g_session_file, &session, err, sizeof(err)) != 0 ||
            onl_connect(&g_link, &session, err, sizeof(err)) != 0)
            dlink_close(&g_link);
    }
    link_down(true);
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
    return onl_forward_command(g_session_file, command_json, response, response_size);
}

/** Copy the statistics the poll thread last rendered; never blocks on opennet. */
int get_stats(char *out, size_t out_size)
{
    pthread_mutex_lock(&g_stats_lock);
    int n = snprintf(out, out_size, "%s", g_stats);
    pthread_mutex_unlock(&g_stats_lock);
    return n > 0 && (size_t)n < out_size ? 0 : -1;
}
