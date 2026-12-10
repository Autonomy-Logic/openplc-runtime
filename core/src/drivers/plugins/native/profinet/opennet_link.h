// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file opennet_link.h
 * @brief opennet instance of the shared daemon link, and its control commands.
 *
 * Data frames, raw calls and teardown go through the dlink_* functions on the same link.
 */

#ifndef OPENNET_LINK_H
#define OPENNET_LINK_H

#include "cJSON.h"
#include "daemon_link/daemon_link.h"

/** Default location of the session file that tells the plugin where opennet is. */
#define ONL_SESSION_FILE "/run/runtime/opennet.json"
/** Protocol version of opennet's control and data channels this client speaks. */
#define ONL_PROTOCOL 1

/** onl_request: opennet answered with an error; the error text holds its reason. */
#define ONL_REFUSED 1

/** device_status octet of an input frame. */
#define ONL_DEVICE_RUNNING 0x01
#define ONL_DEVICE_PROVIDER_RUN 0x02
#define ONL_DEVICE_DATA_VALID 0x04
#define ONL_DEVICE_STATION_OK 0x08

/** Read the session file. Returns 0, DLINK_DISABLED or -1, with @p err filled. */
int onl_read_session(const char *path, dlink_session_t *out, char *err, size_t err_size);

void onl_init(dlink_t *link);

/** Connect and check that the peer is opennet speaking ONL_PROTOCOL. */
int onl_connect(dlink_t *link, const dlink_session_t *session, char *err, size_t err_size);

/**
 * @brief Send one command and parse its reply.
 * @param params request parameters or NULL; owned by this call
 * @param reply when not NULL, set to the parsed reply on success; the caller deletes it
 * @return 0, ONL_REFUSED with opennet's reason in @p err, or -1 on I/O failure or a bad reply
 */
int onl_request(dlink_t *link, const char *command, cJSON *params, int timeout_ms, cJSON **reply,
                char *err, size_t err_size);

/**
 * Load @p busconfig, stopping the networks first when they are started. Returns ONL_REFUSED only
 * when opennet refused the file itself; a failed stop or a start by another client is -1.
 */
int onl_configure(dlink_t *link, const char *busconfig, char *err, size_t err_size);

int onl_start(dlink_t *link, char *err, size_t err_size);
int onl_stop(dlink_t *link, char *err, size_t err_size);
int onl_close_data(dlink_t *link, char *err, size_t err_size);

/** Fetch the layout of the exchanged regions; the caller deletes @p layout. */
int onl_layout(dlink_t *link, cJSON **layout, char *err, size_t err_size);

/** Fetch the state of every network and device; the caller deletes @p status. */
int onl_status(dlink_t *link, cJSON **status, char *err, size_t err_size);

/** Fetch the alarm ring entries from @p min_id on; the caller deletes @p alarms. */
int onl_alarms(dlink_t *link, uint64_t min_id, cJSON **alarms, char *err, size_t err_size);

/** Forward one raw command line to opennet over a short connection of its own. */
int onl_forward_command(const char *session_file, const char *command_json, char *response,
                        size_t response_size);

#endif /* OPENNET_LINK_H */
