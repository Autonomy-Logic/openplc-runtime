// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file test_profinet_relay.c
 * @brief PROFINET plugin against a fake opennet: I/O, safe state, degraded mode, alarms, stats.
 */

#include "fake_daemon.h"
#include "opennet_link.h"
#include "plugin_types.h"
#include "unity.h"

#include <pthread.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

TEST_SOURCE_FILE("core/src/drivers/plugins/native/cjson/cJSON.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/plugin_image_sizes.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/plugin_logger.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/daemon_link.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/iec_io.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/dlink_relay.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/profinet/profinet_iomap.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/profinet/profinet_plugin.c")

int init(void *args);
int start_loop(void);
void stop_loop(void);
void cleanup(void);
int get_stats(char *out, size_t out_size);
int execute_command(const char *command_json, char *response, size_t response_size);

#define SESSION_ID 0xC0FFEEull
#define SAFE_WORD 0x1234
#define DEVICE_OK (ONL_DEVICE_RUNNING | ONL_DEVICE_PROVIDER_RUN | ONL_DEVICE_DATA_VALID)

/* io-1: status at input byte 0, input word at bytes 1-2, its IOPS at byte 3; one output word. */
static const char *LAYOUT =
    "{\"status\":\"success\",\"networks\":[{\"index\":0,\"name\":\"pn0\",\"state\":\"STARTED\","
    "\"ready\":true,\"input_bytes\":4,\"output_bytes\":2,\"entries\":["
    "{\"device\":\"io-1\",\"kind\":\"device_status\",\"direction\":\"input\",\"bit_offset\":0,"
    "\"bit_length\":8},"
    "{\"device\":\"io-1\",\"slot\":1,\"subslot\":1,\"kind\":\"data\",\"direction\":\"input\","
    "\"bit_offset\":8,\"bit_length\":16},"
    "{\"device\":\"io-1\",\"slot\":1,\"subslot\":1,\"kind\":\"iops\",\"direction\":\"input\","
    "\"bit_offset\":24,\"bit_length\":8},"
    "{\"device\":\"io-1\",\"slot\":3,\"subslot\":1,\"kind\":\"data\",\"direction\":\"output\","
    "\"bit_offset\":0,\"bit_length\":16}]}]}";

static const char *ALARM =
    "{\"status\":\"success\",\"next_id\":17,\"entries\":[{\"id\":16,\"network\":\"pn0\","
    "\"device\":\"io-1\",\"kind\":\"alarm\",\"priority\":\"low\","
    "\"type\":{\"code\":\"0x0001\",\"text\":\"Diagnosis\"},\"slot\":5,\"subslot\":\"0x0001\","
    "\"specifier\":{\"channel_diagnosis\":true,\"manufacturer_specific_diagnosis\":false,"
    "\"submodule_diagnosis_state\":true,\"ar_diagnosis_state\":true},"
    "\"diagnosis\":[{\"channel\":2,\"specifier\":\"appears\","
    "\"error_type\":{\"code\":\"0x0006\",\"text\":\"Line break\"}}]}]}";

static char ctl_path[108], data_path[108], session_path[128], mapping_path[128];

/* --- fake opennet ------------------------------------------------------------------------ */

static atomic_int n_configure, n_start, n_stop;
static atomic_bool started, alarm_pending, refuse_configure;

static const char *opennet_reply(const char *line, char *buf, size_t buf_size)
{
    (void)buf;
    (void)buf_size;
    if (strstr(line, "\"hello\""))
        return "{\"status\":\"success\",\"name\":\"opennet\",\"version\":\"0.0.1\",\"protocol\":1}";
    if (strstr(line, "\"configure\"")) {
        atomic_fetch_add(&n_configure, 1);
        if (atomic_load(&refuse_configure))
            return "{\"error\":\"pn0: no device\"}";
        return "{\"status\":\"success\",\"networks\":[]}";
    }
    if (strstr(line, "\"start\"")) {
        atomic_fetch_add(&n_start, 1);
        atomic_store(&started, true);
        return "{\"status\":\"success\",\"started\":1,\"total\":1}";
    }
    if (strstr(line, "\"stop\"")) {
        atomic_fetch_add(&n_stop, 1);
        atomic_store(&started, false);
        atomic_store(&fake_daemon_feeding, false);
        return "{\"status\":\"success\",\"released\":1,\"failed\":0}";
    }
    if (strstr(line, "\"layout\""))
        return LAYOUT;
    if (strstr(line, "\"alarms\""))
        return atomic_exchange(&alarm_pending, false)
                   ? ALARM
                   : "{\"status\":\"success\",\"next_id\":17,\"entries\":[]}";
    if (strstr(line, "\"status\"") || strstr(line, "\"diagnostics\""))
        return atomic_load(&started)
                   ? "{\"status\":\"success\",\"config_state\":\"LOADED\",\"networks\":[{\"index\":0,"
                     "\"name\":\"pn0\",\"state\":\"STARTED\",\"cycle_count\":2500,\"overruns\":1,"
                     "\"watchdog_trips\":2,\"frames_dropped\":3,\"devices\":[{\"reference\":\"io-1\","
                     "\"state\":\"RUNNING\",\"mac_address\":\"30:b8:51:43:1c:b8\",\"losses\":4}]}]}"
                   : "{\"status\":\"success\",\"config_state\":\"NONE\",\"networks\":[]}";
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

/* --- fake runtime ------------------------------------------------------------------------ */

#define BUF 8
static IEC_UINT int_vals[BUF];
static IEC_UINT *int_ptrs[BUF];
static plugin_runtime_args_t args;
static atomic_int last_word; /* last value journaled to %IW2 */
static atomic_int n_plc_stop;
static char logs[8192];
static pthread_mutex_t log_lock = PTHREAD_MUTEX_INITIALIZER;

static void fake_request_plc_stop(const char *reason)
{
    (void)reason;
    atomic_fetch_add(&n_plc_stop, 1);
}
static void noop_lock(void) {}
static int fake_int(int type, int index, int v)
{
    (void)type;
    if (index == 2)
        atomic_store(&last_word, v & 0xFFFF);
    return 0;
}
static int fake_bool(int t, int i, int b, int v) { (void)t; (void)i; (void)b; (void)v; return 0; }
static int fake_byte(int t, int i, int v) { (void)t; (void)i; (void)v; return 0; }
static int fake_dint(int t, int i, unsigned int v) { (void)t; (void)i; (void)v; return 0; }
static int fake_lint(int t, int i, unsigned long long v) { (void)t; (void)i; (void)v; return 0; }
static void log_keep(const char *fmt, ...)
{
    char line[600];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(line, sizeof(line), fmt, ap);
    va_end(ap);
    pthread_mutex_lock(&log_lock);
    strncat(logs, line, sizeof(logs) - strlen(logs) - 2);
    strcat(logs, "\n");
    pthread_mutex_unlock(&log_lock);
}

static bool logged(const char *text)
{
    pthread_mutex_lock(&log_lock);
    bool found = strstr(logs, text) != NULL;
    pthread_mutex_unlock(&log_lock);
    return found;
}

static bool wait_logged(const char *text, int timeout_ms)
{
    for (int t = 0; t < timeout_ms; t += 10) {
        if (logged(text))
            return true;
        usleep(10000);
    }
    return false;
}

static bool wait_word(int value, int timeout_ms)
{
    for (int t = 0; t < timeout_ms; t += 10) {
        if (atomic_load(&last_word) == value)
            return true;
        usleep(10000);
    }
    return false;
}

static bool wait_stats(const char *text, int timeout_ms)
{
    char stats[1024];
    for (int t = 0; t < timeout_ms; t += 20) {
        if (get_stats(stats, sizeof(stats)) == 0 && strstr(stats, text) != NULL)
            return true;
        usleep(20000);
    }
    return false;
}

static void feed_iops(uint8_t status, uint16_t word, uint8_t iops)
{
    const uint8_t in[4] = { status, (uint8_t)(word >> 8), (uint8_t)word, iops };
    fake_daemon_set_inputs(in, sizeof(in));
}

static void feed(uint8_t status, uint16_t word)
{
    feed_iops(status, word, 0x80);
}

static int count_logged(const char *text)
{
    int n = 0;
    pthread_mutex_lock(&log_lock);
    for (const char *p = logs; (p = strstr(p, text)) != NULL; p += strlen(text))
        n++;
    pthread_mutex_unlock(&log_lock);
    return n;
}

static void write_mapping(int devices)
{
    FILE *fp = fopen(mapping_path, "w");
    fprintf(fp, "{\"version\":1,\"networks\":[{\"name\":\"pn0\",\"devices\":[{\"reference\":\"io-1\","
                "\"input_safe_state\":\"value\",\"entries\":["
                "{\"slot\":1,\"subslot\":1,\"direction\":\"input\",\"byte\":0,\"bit_length\":16,"
                "\"iec_location\":\"%%IW2\",\"safe_value\":%d},"
                "{\"slot\":3,\"subslot\":1,\"direction\":\"output\",\"byte\":0,\"bit_length\":16,"
                "\"iec_location\":\"%%QW4\"}]}",
            SAFE_WORD);
    for (int i = 1; i < devices; i++)
        fprintf(fp, ",{\"reference\":\"a-device-with-a-rather-long-reference-%03d\",\"entries\":[]}", i);
    fprintf(fp, "]}]}");
    fclose(fp);
}

void setUp(void)
{
    long pid = (long)getpid();
    snprintf(ctl_path, sizeof(ctl_path), "/tmp/onet-relay-ctl-%ld.sock", pid);
    snprintf(data_path, sizeof(data_path), "/tmp/onet-relay-data-%ld.sock", pid);
    snprintf(session_path, sizeof(session_path), "/tmp/onet-relay-session-%ld.json", pid);
    snprintf(mapping_path, sizeof(mapping_path), "/tmp/onet-relay-map-%ld.json", pid);

    FILE *fp = fopen(session_path, "w");
    fprintf(fp, "{\"control\":\"unix:%s\",\"data\":\"unix\",\"busconfig\":\"/tmp/pn-bus.json\"}",
            ctl_path);
    fclose(fp);
    write_mapping(1);
    setenv("OPENNET_SESSION_FILE", session_path, 1);

    atomic_store(&n_configure, 0);
    atomic_store(&n_start, 0);
    atomic_store(&n_stop, 0);
    atomic_store(&started, false);
    atomic_store(&alarm_pending, false);
    atomic_store(&refuse_configure, false);
    atomic_store(&last_word, -1);
    atomic_store(&n_plc_stop, 0);
    logs[0] = '\0';
    TEST_ASSERT_EQUAL_INT(0, fake_daemon_start(&OPENNET, ctl_path, data_path));
    feed(DEVICE_OK, 0xABCD);

    memset(&args, 0, sizeof(args));
    memset(int_vals, 0, sizeof(int_vals));
    for (int i = 0; i < BUF; i++)
        int_ptrs[i] = &int_vals[i];
    args.int_input = int_ptrs;
    args.int_output = int_ptrs;
    args.buffer_size = BUF;
    args.image_lock = noop_lock;
    args.image_unlock = noop_lock;
    args.journal_write_bool = fake_bool;
    args.journal_write_byte = fake_byte;
    args.journal_write_int = fake_int;
    args.journal_write_dint = fake_dint;
    args.journal_write_lint = fake_lint;
    args.log_info = log_keep;
    args.log_debug = log_keep;
    args.log_warn = log_keep;
    args.log_error = log_keep;
    args.request_plc_stop = fake_request_plc_stop;
    snprintf(args.plugin_specific_config_file_path, sizeof(args.plugin_specific_config_file_path),
             "%s", mapping_path);
}

void tearDown(void)
{
    cleanup();
    fake_daemon_stop();
    unlink(session_path);
    unlink(mapping_path);
}

void test_inputs_reach_the_image_and_outputs_reach_opennet(void)
{
    int_vals[4] = 0xBEEF;
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_word(0xABCD, 2000));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_configure));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start));

    for (int t = 0; t < 2000 && atomic_load(&fake_daemon_outputs_seen) < 3; t += 10)
        usleep(10000);
    uint8_t out[8];
    uint8_t flags = 0;
    TEST_ASSERT_EQUAL_INT(2, fake_daemon_last_output(out, sizeof(out), &flags));
    TEST_ASSERT_EQUAL_HEX8(DLINK_FLAG_VALID, flags);
    TEST_ASSERT_EQUAL_HEX8(0xBE, out[0]);
    TEST_ASSERT_EQUAL_HEX8(0xEF, out[1]);

    TEST_ASSERT_TRUE(wait_stats("\"state\":\"running\"", 2000));
    TEST_ASSERT_TRUE(wait_stats("\"cycle_count\":2500", 2000));
    TEST_ASSERT_TRUE(wait_logged("PROFINET device 'io-1' (network 'pn0') is running", 2000));
    stop_loop();
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_stop));
    TEST_ASSERT_EQUAL_INT(0, atomic_load(&n_plc_stop));
}

void test_a_device_that_is_not_running_gets_its_input_safe_state(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_word(0xABCD, 2000));

    feed(0x00, 0x0000); /* opennet zeroes a lost device's octets */
    TEST_ASSERT_TRUE(wait_word(SAFE_WORD, 2000));
    TEST_ASSERT_TRUE(wait_stats("\"state\":\"degraded\"", 2000));
    TEST_ASSERT_TRUE(wait_stats("\"up\":false", 2000));

    feed(DEVICE_OK, 0x0042);
    TEST_ASSERT_TRUE(wait_word(0x0042, 2000));
    TEST_ASSERT_TRUE(wait_stats("\"state\":\"running\"", 2000));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start)); /* the link itself never dropped */
}

void test_losing_opennet_degrades_the_plugin_and_does_not_stop_the_plc(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_word(0xABCD, 2000));

    fake_daemon_close_control();
    atomic_store(&fake_daemon_feeding, false);
    TEST_ASSERT_TRUE(wait_word(SAFE_WORD, 3000));
    TEST_ASSERT_TRUE(wait_logged("opennet link lost (network 'pn0' sent no data for 1 s)", 1000));
    TEST_ASSERT_TRUE(wait_stats("\"state\":\"degraded\"", 2000));
    TEST_ASSERT_TRUE(wait_logged("opennet link down, retrying", 3000));
    TEST_ASSERT_EQUAL_INT(0, atomic_load(&n_plc_stop));

    TEST_ASSERT_EQUAL_INT(0, fake_daemon_open_control());
    TEST_ASSERT_TRUE(wait_word(0xABCD, 4000));
    TEST_ASSERT_TRUE(wait_logged("opennet link restored", 1000));
}

void test_an_alarm_is_logged_with_device_slot_subslot_and_specifier(void)
{
    atomic_store(&alarm_pending, true);
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_logged("PROFINET alarm: device 'io-1' (network 'pn0') slot 5 subslot "
                                 "0x0001: Diagnosis (0x0001), specifier channel_diagnosis "
                                 "submodule_diagnosis_state ar_diagnosis_state; Line break appears",
                                 3000));
    TEST_ASSERT_TRUE(wait_stats("\"last_alarm\":\"Diagnosis slot 5 subslot 0x0001\"", 2000));
}

void test_an_unbindable_mapping_stops_the_networks_and_the_plc(void)
{
    write_mapping(2); /* one device the bus configuration does not have */
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    for (int t = 0; t < 3000 && atomic_load(&n_plc_stop) == 0; t += 10)
        usleep(10000);
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_plc_stop));
    TEST_ASSERT_TRUE(logged("is mapped but is not in the bus configuration"));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_stop));
}

void test_stats_fit_the_slot_and_count_the_devices_left_out(void)
{
    write_mapping(40);
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_stats("\"devices_omitted\":", 3000));
    char stats[1024];
    TEST_ASSERT_EQUAL_INT(0, get_stats(stats, sizeof(stats)));
    TEST_ASSERT_EQUAL_CHAR('{', stats[0]);
    TEST_ASSERT_EQUAL_CHAR('}', stats[strlen(stats) - 1]);
    TEST_ASSERT_NOT_NULL(strstr(stats, "\"state\":\"degraded\""));
    int listed = 0;
    for (const char *p = stats; (p = strstr(p, "\"reference\"")) != NULL; p++)
        listed++;
    int omitted = atoi(strstr(stats, "\"devices_omitted\":") + strlen("\"devices_omitted\":"));
    TEST_ASSERT_GREATER_THAN_INT(3, listed);
    TEST_ASSERT_EQUAL_INT(40, listed + omitted);
}

void test_a_refused_bus_configuration_stops_the_plc_with_the_reason(void)
{
    atomic_store(&refuse_configure, true);
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    for (int t = 0; t < 3000 && atomic_load(&n_plc_stop) == 0; t += 10)
        usleep(10000);
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_plc_stop));
    TEST_ASSERT_TRUE(logged("opennet rejected the bus configuration: pn0: no device"));
    TEST_ASSERT_EQUAL_INT(0, atomic_load(&n_start));
}

void test_the_alarm_poll_recovers_when_opennet_drops_its_connection(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_logged("PROFINET device 'io-1' (network 'pn0') is running", 3000));

    atomic_store(&fake_daemon_drop_clients, true);
    usleep(200000);
    atomic_store(&alarm_pending, true);
    TEST_ASSERT_TRUE(wait_logged("Line break appears", 4000));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start)); /* the data kept flowing: no restart */
}

void test_a_network_without_a_data_session_is_reported_once_and_not_restarted(void)
{
    atomic_store(&fake_daemon_open_units, 0);
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_logged("PROFINET network 'pn0' has no data session in opennet", 3000));
    usleep(2500000);
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start));
    TEST_ASSERT_EQUAL_INT(0, count_logged("opennet link lost"));
    TEST_ASSERT_TRUE(wait_stats("\"state\":\"degraded\"", 1000));
    TEST_ASSERT_EQUAL_INT(0, atomic_load(&n_plc_stop));
}

void test_a_link_that_keeps_going_silent_is_logged_once_and_retried_slower(void)
{
    atomic_store(&fake_daemon_feed_unit, 1); /* frames for a network that is not open */
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    usleep(5500000);
    TEST_ASSERT_EQUAL_INT(1, count_logged("opennet link lost"));
    TEST_ASSERT_LESS_OR_EQUAL_INT(3, atomic_load(&n_start));
    TEST_ASSERT_GREATER_OR_EQUAL_INT(2, atomic_load(&n_start));
    TEST_ASSERT_EQUAL_INT(0, atomic_load(&n_plc_stop));
}

void test_stop_returns_promptly_while_opennet_is_unreachable(void)
{
    fake_daemon_close_control();
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_logged("opennet link down, retrying", 2000));
    uint64_t t0 = dlink_now_ms();
    stop_loop();
    TEST_ASSERT_LESS_THAN_UINT64(500, dlink_now_ms() - t0);
}

void test_a_submodule_with_bad_provider_status_gets_the_safe_value(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_word(0xABCD, 2000));
    feed_iops(DEVICE_OK, 0x7777, 0x00);
    TEST_ASSERT_TRUE(wait_word(SAFE_WORD, 2000));
    feed_iops(DEVICE_OK, 0x7777, 0x80);
    TEST_ASSERT_TRUE(wait_word(0x7777, 2000));
}

void test_execute_command_forwards_a_line_to_opennet(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    char reply[256];
    TEST_ASSERT_EQUAL_INT(0, execute_command("{\"command\":\"hello\"}", reply, sizeof(reply)));
    TEST_ASSERT_NOT_NULL(strstr(reply, "\"name\":\"opennet\""));
    TEST_ASSERT_EQUAL_INT(-1, execute_command("{\"command\":\"nope\"}", reply, sizeof(reply)));
    TEST_ASSERT_NOT_NULL(strstr(reply, "\"error\""));
}
