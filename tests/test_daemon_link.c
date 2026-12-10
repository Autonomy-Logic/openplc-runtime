// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file test_daemon_link.c
 * @brief Unit tests for the shared daemon link: what a profile changes on the wire.
 */

#include "daemon_link.h"
#include "unity.h"

#include <pthread.h>
#include <sys/stat.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

TEST_SOURCE_FILE("core/src/drivers/plugins/native/cjson/cJSON.c")

static const dlink_profile_t DASH = {
    .daemon = "opennet",
    .feature = "PROFINET",
    .magic = { 'O', 'N', 'E', 'T' },
    .open_data = "open-data",
    .units_key = "networks",
    .socket_prefix = "dlink-test",
};

static const char *SESSION = "test_daemon_link_session.json";
static dlink_t lk;
static int peer = -1;
static char seen_request[512];
static const char *canned_reply;

void setUp(void)
{
    dlink_init(&lk, &DASH);
    peer = -1;
    seen_request[0] = '\0';
}

void tearDown(void)
{
    dlink_close(&lk);
    if (peer >= 0)
        close(peer);
    remove(SESSION);
}

static void put_le(uint8_t *p, uint64_t v, int n)
{
    for (int i = 0; i < n; i++)
        p[i] = (uint8_t)(v >> (8 * i));
}

static size_t make_input_frame(uint8_t *buf, const char *magic, uint64_t session)
{
    memcpy(buf, magic, 4);
    buf[4] = 1;
    buf[5] = 2;
    buf[6] = 0;
    buf[7] = DLINK_FLAG_VALID;
    put_le(buf + 8, session, 8);
    put_le(buf + 16, 77, 4);
    put_le(buf + 20, 2, 2);
    put_le(buf + 22, 5, 2);
    buf[DLINK_FRAME_HEADER] = 0x11;
    buf[DLINK_FRAME_HEADER + 1] = 0x22;
    return DLINK_FRAME_HEADER + 2;
}

static void data_pair(uint64_t session)
{
    int sv[2];
    TEST_ASSERT_EQUAL_INT(0, socketpair(AF_UNIX, SOCK_DGRAM, 0, sv));
    lk.data_fd = sv[0];
    peer = sv[1];
    lk.open[0] = true;
    lk.session[0] = session;
}

/* Reads one request line into seen_request and answers with canned_reply. */
static void *one_reply_server(void *arg)
{
    int fd = *(int *)arg;
    ssize_t n = recv(fd, seen_request, sizeof(seen_request) - 1, 0);
    if (n <= 0)
        return NULL;
    seen_request[n] = '\0';
    send(fd, canned_reply, strlen(canned_reply), 0);
    send(fd, "\n", 1, 0);
    return NULL;
}

static pthread_t control_pair(const char *reply)
{
    int sv[2];
    TEST_ASSERT_EQUAL_INT(0, socketpair(AF_UNIX, SOCK_STREAM, 0, sv));
    lk.ctl_fd = sv[0];
    peer = sv[1];
    canned_reply = reply;
    pthread_t t;
    TEST_ASSERT_EQUAL_INT(0, pthread_create(&t, NULL, one_reply_server, &peer));
    return t;
}

void test_session_errors_name_the_profile(void)
{
    FILE *fp = fopen(SESSION, "w");
    TEST_ASSERT_NOT_NULL(fp);
    fputs("{\"disabled\":\"no interface\"}", fp);
    fclose(fp);
    dlink_session_t s;
    char err[256];
    TEST_ASSERT_EQUAL_INT(DLINK_DISABLED, dlink_read_session(&DASH, SESSION, &s, err, sizeof(err)));
    TEST_ASSERT_EQUAL_STRING("PROFINET is disabled: no interface", err);

    TEST_ASSERT_EQUAL_INT(-1, dlink_read_session(&DASH, "/nonexistent/x.json", &s, err, sizeof(err)));
    TEST_ASSERT_NOT_NULL(strstr(err, "opennet session file"));
}

void test_recv_accepts_only_the_profile_magic(void)
{
    data_pair(9);
    uint8_t buf[DLINK_FRAME_HEADER + 2];
    uint8_t rx[DLINK_FRAME_HEADER + 16];
    dlink_frame_t f;

    size_t n = make_input_frame(buf, "EDOG", 9);
    send(peer, buf, n, 0);
    TEST_ASSERT_EQUAL_INT(0, dlink_recv_inputs(&lk, rx, sizeof(rx), 100, &f));

    n = make_input_frame(buf, "ONET", 9);
    send(peer, buf, n, 0);
    TEST_ASSERT_EQUAL_INT(1, dlink_recv_inputs(&lk, rx, sizeof(rx), 100, &f));
    TEST_ASSERT_EQUAL_INT(0, f.unit);
    TEST_ASSERT_EQUAL_HEX8(DLINK_FLAG_VALID, f.flags);
    TEST_ASSERT_EQUAL_UINT32(77, f.sequence);
    TEST_ASSERT_EQUAL_UINT16(5, f.count);
    TEST_ASSERT_EQUAL_size_t(2, f.len);
    TEST_ASSERT_EQUAL_HEX8(0x22, f.payload[1]);
}

void test_send_outputs_carries_the_profile_magic(void)
{
    data_pair(0x0102);
    const uint8_t out[2] = { 7, 8 };
    TEST_ASSERT_EQUAL_INT(0, dlink_reserve_outputs(&lk, sizeof(out)));
    TEST_ASSERT_EQUAL_INT(0, dlink_send_outputs(&lk, 0, out, sizeof(out), false));
    uint8_t buf[64];
    TEST_ASSERT_EQUAL_INT(DLINK_FRAME_HEADER + 2, (int)recv(peer, buf, sizeof(buf), 0));
    TEST_ASSERT_EQUAL_MEMORY("ONET", buf, 4);
    TEST_ASSERT_EQUAL_HEX8(0, buf[7]); /* not valid: safe state request */
    TEST_ASSERT_EQUAL_HEX8(0x02, buf[8]);
    TEST_ASSERT_EQUAL_MEMORY(out, buf + DLINK_FRAME_HEADER, 2);
}

void test_open_data_uses_the_profile_command_and_reply_key(void)
{
    pthread_t t = control_pair("{\"status\":\"success\",\"networks\":[{\"index\":1,"
                               "\"endpoint\":\"unix:/tmp/dlink-test-peer.sock\","
                               "\"session\":\"00000000000000ab\"}]}");
    dlink_session_t s;
    memset(&s, 0, sizeof(s));
    char err[256] = "";
    int rc = dlink_open_data(&lk, &s, ".", err, sizeof(err));
    pthread_join(t, NULL);
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, rc, err);
    TEST_ASSERT_NOT_NULL(strstr(seen_request, "\"command\":\"open-data\""));
    TEST_ASSERT_NOT_NULL(strstr(seen_request, "/dlink-test-"));
    TEST_ASSERT_FALSE(lk.open[0]);
    TEST_ASSERT_TRUE(lk.open[1]);
    TEST_ASSERT_EQUAL_UINT64(0xABull, lk.session[1]);
}

void test_open_data_refuses_a_reply_without_the_profile_key(void)
{
    pthread_t t = control_pair("{\"status\":\"success\",\"masters\":[]}");
    dlink_session_t s;
    memset(&s, 0, sizeof(s));
    char err[256] = "";
    int rc = dlink_open_data(&lk, &s, ".", err, sizeof(err));
    pthread_join(t, NULL);
    TEST_ASSERT_EQUAL_INT(-1, rc);
    TEST_ASSERT_NOT_NULL(strstr(err, "open-data refused"));
}

void test_a_call_without_a_reply_closes_the_control_connection(void)
{
    int sv[2];
    TEST_ASSERT_EQUAL_INT(0, socketpair(AF_UNIX, SOCK_STREAM, 0, sv));
    lk.ctl_fd = sv[0];
    peer = sv[1];
    char *reply = NULL;
    TEST_ASSERT_EQUAL_INT(-1, dlink_call(&lk, "{\"command\":\"status\"}", &reply, 50));
    TEST_ASSERT_NULL(reply);
    TEST_ASSERT_EQUAL_INT(-1, lk.ctl_fd);
    TEST_ASSERT_EQUAL_INT(-1, dlink_call(&lk, "{\"command\":\"status\"}", &reply, 50));
}

void test_a_session_field_that_does_not_fit_is_named(void)
{
    FILE *fp = fopen(SESSION, "w");
    TEST_ASSERT_NOT_NULL(fp);
    fputs("{\"control\":\"unix:/run/x.sock\",\"busconfig\":\"", fp);
    for (int i = 0; i < 600; i++)
        fputc('b', fp);
    fputs("\"}", fp);
    fclose(fp);
    dlink_session_t s;
    char err[256];
    TEST_ASSERT_EQUAL_INT(-1, dlink_read_session(&DASH, SESSION, &s, err, sizeof(err)));
    TEST_ASSERT_NOT_NULL_MESSAGE(strstr(err, "'busconfig' is longer than 511 characters"), err);
}

void test_the_data_socket_is_created_for_its_owner_only(void)
{
    pthread_t t = control_pair("{\"status\":\"success\",\"networks\":[]}");
    dlink_session_t s;
    memset(&s, 0, sizeof(s));
    char err[256] = "";
    int rc = dlink_open_data(&lk, &s, "/tmp", err, sizeof(err));
    pthread_join(t, NULL);
    TEST_ASSERT_EQUAL_INT_MESSAGE(0, rc, err);
    struct stat st;
    TEST_ASSERT_EQUAL_INT(0, stat(lk.data_path, &st));
    TEST_ASSERT_EQUAL_HEX(0600, st.st_mode & 0777);
}
