// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file opennet_link.c
 * @brief opennet control commands over the shared daemon link.
 */

#include "opennet_link.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CALL_TIMEOUT_MS 5000
/* configure validates a whole file; stop waits for every Release. */
#define SLOW_CALL_TIMEOUT_MS 15000

static const dlink_profile_t OPENNET_PROFILE = {
    .daemon = "opennet",
    .feature = "PROFINET",
    .magic = { 'O', 'N', 'E', 'T' },
    .open_data = "open-data",
    .units_key = "networks",
    .socket_prefix = "profinet-client",
};

int onl_read_session(const char *path, dlink_session_t *out, char *err, size_t err_size)
{
    return dlink_read_session(&OPENNET_PROFILE, path, out, err, err_size);
}

void onl_init(dlink_t *link)
{
    dlink_init(link, &OPENNET_PROFILE);
}

int onl_connect(dlink_t *link, const dlink_session_t *session, char *err, size_t err_size)
{
    char *hello = NULL;
    if (dlink_connect(link, session, &hello, err, err_size) != 0)
        return -1;
    cJSON *root = cJSON_Parse(hello);
    const cJSON *name = cJSON_GetObjectItemCaseSensitive(root, "name");
    const cJSON *protocol = cJSON_GetObjectItemCaseSensitive(root, "protocol");
    bool ok = cJSON_IsString(name) && strcmp(name->valuestring, "opennet") == 0 &&
              cJSON_IsNumber(protocol) && protocol->valueint == ONL_PROTOCOL;
    if (!ok)
        snprintf(err, err_size, "the control endpoint is not opennet protocol %d: %.200s",
                 ONL_PROTOCOL, hello);
    cJSON_Delete(root);
    free(hello);
    if (!ok)
        dlink_close(link);
    return ok ? 0 : -1;
}

int onl_request(dlink_t *link, const char *command, cJSON *params, int timeout_ms, cJSON **reply,
                char *err, size_t err_size)
{
    if (reply != NULL)
        *reply = NULL;
    cJSON *req = cJSON_CreateObject();
    if (req == NULL || cJSON_AddStringToObject(req, "command", command) == NULL) {
        cJSON_Delete(req);
        cJSON_Delete(params);
        snprintf(err, err_size, "out of memory");
        return -1;
    }
    if (params != NULL)
        cJSON_AddItemToObject(req, "params", params);
    char *line = cJSON_PrintUnformatted(req);
    cJSON_Delete(req);
    char *text = NULL;
    int rc = line ? dlink_call(link, line, &text, timeout_ms) : -1;
    free(line);
    if (rc != 0) {
        snprintf(err, err_size, "no reply to %s", command);
        return -1;
    }

    cJSON *root = cJSON_Parse(text);
    const cJSON *error = cJSON_GetObjectItemCaseSensitive(root, "error");
    const cJSON *status = cJSON_GetObjectItemCaseSensitive(root, "status");
    if (cJSON_IsString(error)) {
        snprintf(err, err_size, "%s", error->valuestring);
        rc = ONL_REFUSED;
    } else if (!cJSON_IsString(status) || strcmp(status->valuestring, "success") != 0) {
        snprintf(err, err_size, "unexpected reply to %s: %.200s", command, text);
        rc = -1;
    }
    free(text);
    if (rc == 0 && reply != NULL)
        *reply = root;
    else
        cJSON_Delete(root);
    return rc;
}

/* 1 when any network is started, 0 when none is, negative or ONL_REFUSED as onl_request. */
static int networks_started(dlink_t *link, char *err, size_t err_size)
{
    cJSON *status = NULL;
    int rc = onl_status(link, &status, err, err_size);
    if (rc != 0)
        return rc == ONL_REFUSED ? -1 : rc;
    int started = 0;
    const cJSON *n;
    cJSON_ArrayForEach(n, cJSON_GetObjectItemCaseSensitive(status, "networks"))
    {
        const cJSON *state = cJSON_GetObjectItemCaseSensitive(n, "state");
        if (cJSON_IsString(state) && strcmp(state->valuestring, "STARTED") == 0)
            started = 1;
    }
    cJSON_Delete(status);
    return started;
}

int onl_configure(dlink_t *link, const char *busconfig, char *err, size_t err_size)
{
    int started = networks_started(link, err, err_size);
    if (started < 0)
        return -1;
    if (started && onl_stop(link, err, err_size) != 0)
        return -1;
    cJSON *params = cJSON_CreateObject();
    if (params == NULL || cJSON_AddStringToObject(params, "path", busconfig) == NULL) {
        cJSON_Delete(params);
        snprintf(err, err_size, "out of memory");
        return -1;
    }
    int rc = onl_request(link, "configure", params, SLOW_CALL_TIMEOUT_MS, NULL, err, err_size);
    if (rc != ONL_REFUSED)
        return rc;
    char ignored[128];
    if (networks_started(link, ignored, sizeof(ignored)) == 1) {
        snprintf(err, err_size, "another client started the networks during the configuration");
        return -1;
    }
    return ONL_REFUSED;
}

int onl_start(dlink_t *link, char *err, size_t err_size)
{
    return onl_request(link, "start", NULL, CALL_TIMEOUT_MS, NULL, err, err_size);
}

int onl_stop(dlink_t *link, char *err, size_t err_size)
{
    return onl_request(link, "stop", NULL, SLOW_CALL_TIMEOUT_MS, NULL, err, err_size);
}

int onl_close_data(dlink_t *link, char *err, size_t err_size)
{
    return onl_request(link, "close-data", NULL, CALL_TIMEOUT_MS, NULL, err, err_size);
}

int onl_layout(dlink_t *link, cJSON **layout, char *err, size_t err_size)
{
    return onl_request(link, "layout", NULL, CALL_TIMEOUT_MS, layout, err, err_size);
}

int onl_status(dlink_t *link, cJSON **status, char *err, size_t err_size)
{
    return onl_request(link, "status", NULL, CALL_TIMEOUT_MS, status, err, err_size);
}

int onl_alarms(dlink_t *link, uint64_t min_id, cJSON **alarms, char *err, size_t err_size)
{
    cJSON *params = cJSON_CreateObject();
    if (params == NULL || cJSON_AddNumberToObject(params, "min_id", (double)min_id) == NULL) {
        cJSON_Delete(params);
        snprintf(err, err_size, "out of memory");
        return -1;
    }
    return onl_request(link, "alarms", params, CALL_TIMEOUT_MS, alarms, err, err_size);
}

int onl_forward_command(const char *session_file, const char *command_json, char *response,
                        size_t response_size)
{
    return dlink_forward_command(&OPENNET_PROFILE, session_file, command_json, response,
                                 response_size);
}
