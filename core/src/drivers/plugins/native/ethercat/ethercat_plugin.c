// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file ethercat_plugin.c
 * @brief EtherCAT client plugin: relays process data between EtherDOG and the image tables.
 *
 * The EtherCAT master is EtherDOG, supervised by the webserver:
 *   start_loop: connect, load the bus configuration, start the bus, read the layout, bind it
 *               to ethercat_iomapping.json, open the data session, spawn the relay thread
 *   relay:      per input frame, publish %I through the journal, then read %Q under
 *               image_lock and answer with an output frame
 *   stop_loop:  stop the relay, close the session and stop the bus
 * If EtherDOG goes quiet (restart, crash) the relay reconnects on its own; plc_main keeps
 * running with the last inputs meanwhile and EtherDOG drives the outputs to the safe state.
 */

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include <errno.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "../plugin_image_sizes.h"
#include "cJSON.h"
#include "daemon_link/dlink_relay.h"
#include "etherdog_link.h"
#include "ethercat_iomap.h"
#include "plugin_logger.h"
#include "plugin_types.h"

#define START_TIMEOUT_MS 60000

static plugin_logger_t g_logger;
static plugin_runtime_args_t g_args;
static dlink_relay_t g_relay = DLINK_RELAY_INITIALIZER;
static ecat_iomap_t g_map;
static ecat_bound_map_t g_bound;
static bool g_have_map = false;

/* Last input flags per master, to log bus state changes once. -1: none seen yet. */
static int g_last_flags[EDL_MAX_MASTERS];

/* ----------------------------------------------------------------------------------------- */

/* Returns 0 with *resp heap-allocated (caller frees), or -1. */
static int call_json(edl_link_t *link, const char *command, char **resp, int timeout)
{
    char req[64];
    snprintf(req, sizeof(req), "{\"command\":\"%s\"}", command);
    return edl_call(link, req, resp, timeout);
}

/* Load the bus configuration; the bus starts only with the program, so both always match. */
static int configure_bus(dlink_relay_t *relay, const edl_session_t *session, char *err,
                         size_t err_size)
{
    cJSON *req = cJSON_CreateObject();
    cJSON_AddStringToObject(req, "command", "configure");
    if (session->busconfig[0] != '\0')
        cJSON_AddStringToObject(cJSON_AddObjectToObject(req, "params"), "path", session->busconfig);
    char *line = cJSON_PrintUnformatted(req);
    cJSON_Delete(req);
    char *resp = NULL;
    int rc = line ? edl_call(&relay->link, line, &resp, 15000) : -1;
    free(line);
    if (rc != 0) {
        snprintf(err, err_size, "no reply from EtherDOG to 'configure'");
        return -1;
    }

    cJSON *root = cJSON_Parse(resp);
    const cJSON *e = root ? cJSON_GetObjectItemCaseSensitive(root, "error") : NULL;
    const cJSON *masters = root ? cJSON_GetObjectItemCaseSensitive(root, "masters") : NULL;
    rc = 0;
    if (cJSON_IsString(e)) {
        /* Still running from before a reconnect: it already holds this program's configuration */
        if (strstr(e->valuestring, "running") == NULL) {
            snprintf(err, err_size, "EtherDOG rejected the bus configuration: %.300s",
                     e->valuestring);
            rc = DLINK_RELAY_CONFIG_ERROR;
        }
    } else if (cJSON_IsArray(masters)) {
        int priority = 0;
        const cJSON *m;
        cJSON_ArrayForEach(m, masters)
        {
            const cJSON *p = cJSON_GetObjectItemCaseSensitive(m, "task_priority");
            if (cJSON_IsNumber(p) && p->valueint > priority)
                priority = p->valueint;
        }
        relay->priority = dlink_relay_priority(priority);
    }
    cJSON_Delete(root);
    free(resp);
    return rc;
}

/* Masters EtherDOG runs that the mapping does not mention: their data is ignored. */
static void warn_unmapped_masters(const cJSON *layout)
{
    const cJSON *masters = cJSON_GetObjectItemCaseSensitive(layout, "masters");
    const cJSON *m;
    cJSON_ArrayForEach(m, masters)
    {
        const cJSON *idx = cJSON_GetObjectItemCaseSensitive(m, "index");
        const cJSON *name = cJSON_GetObjectItemCaseSensitive(m, "name");
        if (cJSON_IsNumber(idx) && idx->valueint >= 0 && idx->valueint < ECAT_IOMAP_MAX_MASTERS &&
            !g_bound.masters[idx->valueint].active)
            plugin_logger_warn(&g_logger,
                               "EtherCAT master '%s' has no I/O mapping; its data is ignored",
                               cJSON_IsString(name) ? name->valuestring : "?");
    }
}

/* Configure and start the bus and bind the mapping to its layout. */
static int relay_setup(dlink_relay_t *relay, const edl_session_t *session, char *err,
                       size_t err_size)
{
    char *resp = NULL;
    cJSON *layout = NULL;
    int rc = configure_bus(relay, session, err, err_size);
    if (rc != 0)
        return rc;
    rc = -1;
    if (call_json(&relay->link, "start", &resp, START_TIMEOUT_MS) != 0) {
        snprintf(err, err_size, "no reply from EtherDOG to 'start'");
        goto done;
    }
    if (strstr(resp, "\"error\"") != NULL) {
        snprintf(err, err_size, "EtherDOG could not start the bus: %.300s", resp);
        goto done;
    }
    free(resp);
    resp = NULL;
    if (call_json(&relay->link, "layout", &resp, 5000) != 0) {
        snprintf(err, err_size, "no reply from EtherDOG to 'layout'");
        goto done;
    }
    layout = cJSON_Parse(resp);
    if (layout == NULL) {
        snprintf(err, err_size, "EtherDOG layout reply is not JSON");
        goto done;
    }
    int bind_rc = ecat_iomap_bind(&g_map, layout, &g_args, &g_bound, err, err_size);
    if (bind_rc != 0) {
        rc = bind_rc == ECAT_IOMAP_CONFIG_ERROR ? DLINK_RELAY_CONFIG_ERROR : -1;
        goto done;
    }
    warn_unmapped_masters(layout);
    for (int i = 0; i < g_bound.not_ready_count; i++)
        plugin_logger_warn(&g_logger,
                           "EtherCAT master '%s' is not operational; its I/O stays off until the "
                           "bus restarts",
                           g_bound.not_ready[i]);
    for (int i = 0; i < ECAT_IOMAP_MAX_MASTERS; i++) {
        const ecat_bound_master_t *m = &g_bound.masters[i];
        dlink_relay_unit_t *u = &relay->units[i];
        u->active = m->active;
        u->input_bytes = m->input_bytes;
        u->output_bytes = m->output_bytes;
        snprintf(u->name, sizeof(u->name), "%d", i);
    }
    rc = 0;

done:
    cJSON_Delete(layout);
    free(resp);
    return rc;
}

static void relay_linked(dlink_relay_t *relay)
{
    for (int i = 0; i < ECAT_IOMAP_MAX_MASTERS; i++) {
        const ecat_bound_master_t *m = &g_bound.masters[i];
        if (relay->units[i].active)
            plugin_logger_info(&g_logger,
                               "Master %d: %d input(s), %d output(s) bound (image %u/%u bytes)", i,
                               m->input_count, m->output_count, m->input_bytes, m->output_bytes);
    }
    for (int i = 0; i < EDL_MAX_MASTERS; i++)
        g_last_flags[i] = -1;
}

static int relay_teardown(edl_link_t *link, bool stop_bus)
{
    char *resp = NULL;
    int rc = call_json(link, "close_data", &resp, 2000);
    free(resp);
    resp = NULL;
    if (rc == 0 && stop_bus)
        rc = call_json(link, "stop", &resp, 10000);
    free(resp);
    return rc;
}

/* Logs a master's bus state change; the program keeps running on the last inputs. */
static void track_bus_state(int master, uint8_t flags)
{
    int state = flags & (EDL_FLAG_VALID | EDL_FLAG_WKC_OK);
    int last = g_last_flags[master];
    g_last_flags[master] = state;
    if (last == state)
        return;
    if (!(state & EDL_FLAG_VALID)) {
        plugin_logger_warn(&g_logger,
                           "EtherCAT master %d: bus not operational; inputs keep their last values",
                           master);
    } else if (!(state & EDL_FLAG_WKC_OK)) {
        plugin_logger_warn(&g_logger, "EtherCAT master %d: working counter mismatch", master);
    } else if (last != -1) {
        plugin_logger_info(&g_logger, "EtherCAT master %d: bus operational again", master);
    }
}

static void relay_inputs(dlink_relay_t *relay, const dlink_frame_t *frame)
{
    (void)relay;
    track_bus_state(frame->unit, frame->flags);
    if (frame->flags & EDL_FLAG_VALID)
        ecat_iomap_publish_inputs(&g_bound.masters[frame->unit], frame->payload, frame->len,
                                  &g_args);
}

static void relay_outputs(dlink_relay_t *relay, int unit, uint8_t *payload, size_t len)
{
    (void)relay;
    ecat_iomap_collect_outputs(&g_bound.masters[unit], payload, len);
}

static const dlink_relay_ops_t RELAY_OPS = {
    .bus = "EtherCAT",
    .daemon = "EtherDOG",
    .unit_word = "master",
    .thread_name = "ecat-relay",
    .inputs_note = "inputs keep their last values",
    .exact_input_len = false,
    .init_link = edl_init,
    .connect = edl_connect,
    .setup = relay_setup,
    .linked = relay_linked,
    .teardown = relay_teardown,
    .inputs = relay_inputs,
    .outputs = relay_outputs,
};

/* --- plugin entry points ------------------------------------------------------------------- */

int init(void *args)
{
    plugin_logger_init(&g_logger, "ETHERCAT", args);
    if (args == NULL) {
        plugin_logger_error(&g_logger, "init args is NULL");
        return -1;
    }
    memcpy(&g_args, args, sizeof(g_args));

    dlink_relay_init(&g_relay, &RELAY_OPS, &g_logger, &g_args, EDL_SESSION_FILE,
                     "ETHERDOG_SESSION_FILE");

    /* What this plugin was told, not the single figure: on a per-table run
     * buffer_size is the SMALLEST of the fourteen and says nothing about the
     * areas this bus reaches. */
    if (!plugin_image_sizes_known())
        plugin_logger_info(&g_logger, "Image sizes: not delivered (square run)");
    else
        plugin_logger_info(&g_logger, "Image sizes: bits in %u/%u, words in %u/%u",
                           plugin_image_table_capacity(IMAGE_TABLE_BOOL_INPUT),
                           plugin_image_table_capacity(IMAGE_TABLE_BOOL_OUTPUT),
                           plugin_image_table_capacity(IMAGE_TABLE_INT_INPUT),
                           plugin_image_table_capacity(IMAGE_TABLE_INT_OUTPUT));

    /* Initialized even when disabled (for command forwarding): no mapping file is not an error. */
    const char *path = g_args.plugin_specific_config_file_path;
    if (access(path, R_OK) != 0) {
        plugin_logger_debug(&g_logger, "no I/O mapping at %s", path);
        return 0;
    }

    char err[512];
    if (ecat_iomap_load(path, &g_map, err, sizeof(err)) != 0) {
        plugin_logger_error(&g_logger, "%s", err);
        return -1;
    }
    g_have_map = true;
    int total = 0;
    for (int i = 0; i < g_map.master_count; i++)
        total += g_map.masters[i].entry_count;
    plugin_logger_info(&g_logger, "I/O mapping loaded: %d master(s), %d entries", g_map.master_count,
                       total);
    return 0;
}

int start_loop(void)
{
    if (g_relay.started)
        return 0;
    if (!g_have_map) {
        plugin_logger_error(&g_logger, "no I/O mapping loaded (ethercat_iomapping.json)");
        return -1;
    }
    if (dlink_relay_start(&g_relay) != 0)
        return -1;
    plugin_logger_info(&g_logger, "EtherCAT relay running");
    return 0;
}

void stop_loop(void)
{
    if (!g_relay.started)
        return;
    dlink_relay_stop(&g_relay);
    plugin_logger_info(&g_logger, "EtherCAT relay stopped");
}

void cleanup(void)
{
    stop_loop();
    ecat_iomap_unbind(&g_bound);
    ecat_iomap_free(&g_map);
    g_have_map = false;
}

/**
 * Forward a command (scan, test, status, diagnostics, list-interfaces) to EtherDOG over its
 * own short connection, so callers that still route EtherCAT commands through plc_main work.
 */
int execute_command(const char *command_json, char *response, size_t response_size)
{
    return edl_forward_command(g_relay.session_file, command_json, response, response_size);
}
