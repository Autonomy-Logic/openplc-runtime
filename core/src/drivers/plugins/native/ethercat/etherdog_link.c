// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file etherdog_link.c
 * @brief EtherDOG instance of the shared daemon link.
 */

#include "etherdog_link.h"

static const dlink_profile_t ETHERDOG_PROFILE = {
    .daemon = "EtherDOG",
    .feature = "EtherCAT",
    .magic = { 'E', 'D', 'O', 'G' },
    .open_data = "open_data",
    .units_key = "masters",
    .socket_prefix = "ethercat-client",
};

int edl_read_session(const char *path, edl_session_t *out, char *err, size_t err_size)
{
    return dlink_read_session(&ETHERDOG_PROFILE, path, out, err, err_size);
}

void edl_init(edl_link_t *link)
{
    dlink_init(link, &ETHERDOG_PROFILE);
}

int edl_connect(edl_link_t *link, const edl_session_t *session, char *err, size_t err_size)
{
    return dlink_connect(link, session, NULL, err, err_size);
}

int edl_call(edl_link_t *link, const char *request, char **response, int timeout_ms)
{
    return dlink_call(link, request, response, timeout_ms);
}

int edl_open_data(edl_link_t *link, const edl_session_t *session, const char *local_dir,
                  char *err, size_t err_size)
{
    return dlink_open_data(link, session, local_dir, err, err_size);
}

int edl_recv_inputs(edl_link_t *link, uint8_t *buf, size_t buf_size, int timeout_ms,
                    int *master_out, uint8_t *flags_out, const uint8_t **payload_out,
                    size_t *len_out)
{
    dlink_frame_t frame;
    int rc = dlink_recv_inputs(link, buf, buf_size, timeout_ms, &frame);
    if (rc != 1)
        return rc;
    *master_out = frame.unit;
    *flags_out = frame.flags;
    *payload_out = frame.payload;
    *len_out = frame.len;
    return 1;
}

int edl_reserve_outputs(edl_link_t *link, size_t max_payload)
{
    return dlink_reserve_outputs(link, max_payload);
}

int edl_send_outputs(edl_link_t *link, int master, const uint8_t *payload, size_t len, bool valid)
{
    return dlink_send_outputs(link, master, payload, len, valid);
}

void edl_close(edl_link_t *link)
{
    dlink_close(link);
}

int edl_forward_command(const char *session_file, const char *command_json, char *response,
                        size_t response_size)
{
    return dlink_forward_command(&ETHERDOG_PROFILE, session_file, command_json, response,
                                 response_size);
}
