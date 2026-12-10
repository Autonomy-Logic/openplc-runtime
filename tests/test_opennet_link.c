// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file test_opennet_link.c
 * @brief opennet link against the fake daemon: session file, hello, commands and data frames.
 */

#include "fake_daemon.h"
#include "opennet_link.h"
#include "unity.h"

#include <stdio.h>
#include <string.h>
#include <unistd.h>

TEST_SOURCE_FILE("core/src/drivers/plugins/native/cjson/cJSON.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/daemon_link.c")

#define SESSION_ID 0x5EEDull

static char ctl_path[108], data_path[108], session_path[128];
static dlink_t lk;
static dlink_session_t session;
static char err[256];

/* Fake opennet state. */
static const char *hello_reply;
static bool started;
static char commands[256]; /* commands received after hello, in order */
static bool start_on_configure; /* another client starts the networks just before configure */

static void note(const char *command)
{
    strncat(commands, command, sizeof(commands) - strlen(commands) - 2);
    strcat(commands, " ");
}

static const char *opennet_reply(const char *line, char *buf, size_t buf_size)
{
    (void)buf;
    (void)buf_size;
    if (strstr(line, "\"hello\""))
        return hello_reply;
    if (strstr(line, "\"status\"")) {
        note("status");
        return started ? "{\"status\":\"success\",\"config_state\":\"LOADED\",\"networks\":["
                         "{\"index\":0,\"name\":\"pn0\",\"state\":\"STARTED\",\"devices\":[]}]}"
                       : "{\"status\":\"success\",\"config_state\":\"NONE\",\"networks\":[]}";
    }
    if (strstr(line, "\"configure\"")) {
        note("configure");
        if (start_on_configure)
            started = true;
        if (started)
            return "{\"error\":\"the networks are started; stop them first\"}";
        if (strstr(line, "bad.json"))
            return "{\"error\":\"pn0: device 'io-1': cycle_time_us 3000 is not valid\"}";
        return "{\"status\":\"success\",\"networks\":[]}";
    }
    if (strstr(line, "\"stop\"")) {
        note("stop");
        started = false;
        return "{\"status\":\"success\",\"released\":1,\"failed\":0}";
    }
    if (strstr(line, "\"layout\""))
        return "{\"status\":\"success\",\"networks\":[{\"index\":0,\"name\":\"pn0\","
               "\"ready\":true,\"input_bytes\":2,\"output_bytes\":1,\"entries\":[]}]}";
    return NULL;
}

static const fake_daemon_config_t OPENNET = {
    .magic = "ONET",
    .open_command = "open-data",
    .close_command = "close-data",
    .units_key = "networks",
    .units = 1,
    .session = SESSION_ID,
    .reply = opennet_reply,
};

static void write_session(const char *json)
{
    FILE *fp = fopen(session_path, "w");
    TEST_ASSERT_NOT_NULL(fp);
    fputs(json, fp);
    fclose(fp);
}

void setUp(void)
{
    long pid = (long)getpid();
    snprintf(ctl_path, sizeof(ctl_path), "/tmp/onet-link-ctl-%ld.sock", pid);
    snprintf(data_path, sizeof(data_path), "/tmp/onet-link-data-%ld.sock", pid);
    snprintf(session_path, sizeof(session_path), "/tmp/onet-link-session-%ld.json", pid);
    hello_reply = "{\"status\":\"success\",\"name\":\"opennet\",\"version\":\"0.0.1\",\"protocol\":1}";
    started = false;
    start_on_configure = false;
    commands[0] = '\0';
    err[0] = '\0';
    TEST_ASSERT_EQUAL_INT(0, fake_daemon_start(&OPENNET, ctl_path, data_path));

    char json[256];
    snprintf(json, sizeof(json), "{\"control\":\"unix:%s\",\"data\":\"unix\"}", ctl_path);
    write_session(json);
    onl_init(&lk);
}

void tearDown(void)
{
    dlink_close(&lk);
    fake_daemon_stop();
    unlink(session_path);
}

static void connect_link(void)
{
    TEST_ASSERT_EQUAL_INT(0, onl_read_session(session_path, &session, err, sizeof(err)));
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, onl_connect(&lk, &session, err, sizeof(err)), err);
}

void test_session_file_disabled_or_missing(void)
{
    write_session("{\"disabled\":\"no PROFINET configuration\"}");
    TEST_ASSERT_EQUAL_INT(DLINK_DISABLED, onl_read_session(session_path, &session, err, sizeof(err)));
    TEST_ASSERT_EQUAL_STRING("PROFINET is disabled: no PROFINET configuration", err);

    unlink(session_path);
    TEST_ASSERT_EQUAL_INT(-1, onl_read_session(session_path, &session, err, sizeof(err)));
    TEST_ASSERT_NOT_NULL(strstr(err, "opennet session file"));
}

void test_connect_refuses_a_peer_that_is_not_opennet_protocol_1(void)
{
    TEST_ASSERT_EQUAL_INT(0, onl_read_session(session_path, &session, err, sizeof(err)));
    hello_reply = "{\"status\":\"success\",\"name\":\"EtherDOG\"}";
    TEST_ASSERT_EQUAL_INT(-1, onl_connect(&lk, &session, err, sizeof(err)));
    TEST_ASSERT_NOT_NULL(strstr(err, "is not opennet protocol 1"));

    hello_reply = "{\"status\":\"success\",\"name\":\"opennet\",\"protocol\":2}";
    TEST_ASSERT_EQUAL_INT(-1, onl_connect(&lk, &session, err, sizeof(err)));
    TEST_ASSERT_EQUAL_INT(-1, lk.ctl_fd);
}

void test_layout_reply_is_parsed_and_an_error_reply_is_a_refusal(void)
{
    connect_link();
    cJSON *layout = NULL;
    TEST_ASSERT_EQUAL_INT(0, onl_layout(&lk, &layout, err, sizeof(err)));
    const cJSON *net = cJSON_GetArrayItem(cJSON_GetObjectItemCaseSensitive(layout, "networks"), 0);
    TEST_ASSERT_EQUAL_INT(2, cJSON_GetObjectItemCaseSensitive(net, "input_bytes")->valueint);
    cJSON_Delete(layout);

    TEST_ASSERT_EQUAL_INT(ONL_REFUSED, onl_configure(&lk, "/tmp/bad.json", err, sizeof(err)));
    TEST_ASSERT_NOT_NULL(strstr(err, "cycle_time_us 3000"));
}

void test_configure_stops_started_networks_first(void)
{
    connect_link();
    started = true;
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, onl_configure(&lk, "/tmp/bus.json", err, sizeof(err)), err);
    TEST_ASSERT_EQUAL_STRING("status stop configure ", commands);

    commands[0] = '\0';
    TEST_ASSERT_EQUAL_INT(0, onl_configure(&lk, "/tmp/bus.json", err, sizeof(err)));
    TEST_ASSERT_EQUAL_STRING("status configure ", commands);
}

void test_open_data_receives_frames_and_drops_a_wrong_session(void)
{
    connect_link();
    const uint8_t in[2] = { ONL_DEVICE_RUNNING | ONL_DEVICE_DATA_VALID, 0x5A };
    fake_daemon_set_inputs(in, sizeof(in));
    atomic_store(&fake_daemon_frame_count, 1);
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, dlink_open_data(&lk, &session, "/tmp", err, sizeof(err)), err);
    TEST_ASSERT_TRUE(lk.open[0]);
    TEST_ASSERT_EQUAL_UINT64(SESSION_ID, lk.session[0]);

    uint8_t rx[DLINK_FRAME_HEADER + 16];
    dlink_frame_t f;
    TEST_ASSERT_EQUAL_INT(1, dlink_recv_inputs(&lk, rx, sizeof(rx), 500, &f));
    TEST_ASSERT_EQUAL_size_t(2, f.len);
    TEST_ASSERT_EQUAL_HEX8(0x5A, f.payload[1]);
    TEST_ASSERT_EQUAL_UINT16(1, f.count);

    atomic_store(&fake_daemon_feed_session, SESSION_ID + 1);
    usleep(50 * 1000);
    while (dlink_recv_inputs(&lk, rx, sizeof(rx), 0, &f) == 1) {
    }
    TEST_ASSERT_EQUAL_INT(0, dlink_recv_inputs(&lk, rx, sizeof(rx), 100, &f));

    TEST_ASSERT_EQUAL_INT(0, onl_close_data(&lk, err, sizeof(err)));
    TEST_ASSERT_FALSE(atomic_load(&fake_daemon_feeding));
}

void test_only_a_refused_file_is_a_configure_refusal(void)
{
    char e[256];
    dlink_session_t session;
    TEST_ASSERT_EQUAL_INT(0, onl_read_session(session_path, &session, e, sizeof(e)));
    TEST_ASSERT_EQUAL_INT(0, onl_connect(&lk, &session, e, sizeof(e)));
    TEST_ASSERT_EQUAL_INT(ONL_REFUSED, onl_configure(&lk, "/tmp/bad.json", e, sizeof(e)));
    TEST_ASSERT_NOT_NULL(strstr(e, "cycle_time_us 3000 is not valid"));

    /* Started by someone else between the status and the configure: not the file's fault. */
    start_on_configure = true;
    TEST_ASSERT_EQUAL_INT(-1, onl_configure(&lk, "/tmp/good.json", e, sizeof(e)));
    TEST_ASSERT_NOT_NULL(strstr(e, "another client started the networks"));
}
