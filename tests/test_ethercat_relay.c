// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

/**
 * @file test_ethercat_relay.c
 * @brief EtherCAT plugin against a fake EtherDOG: start, inputs, reconnect, stop.
 */

#include "etherdog_link.h"
#include "fake_daemon.h"
#include "plugin_types.h"
#include "unity.h"

#include <pthread.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>

TEST_SOURCE_FILE("core/src/drivers/plugins/native/cjson/cJSON.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/daemon_link.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/iec_io.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/daemon_link/dlink_relay.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/plugin_image_sizes.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/plugin_logger.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/ethercat/etherdog_link.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/ethercat/ethercat_iomap.c")
TEST_SOURCE_FILE("core/src/drivers/plugins/native/ethercat/ethercat_plugin.c")

int init(void *args);
int start_loop(void);
void stop_loop(void);

#define SESSION_ID 0xABull

static const char *LAYOUT =
    "{\"status\":\"success\",\"masters\":[{\"index\":0,\"name\":\"m0\",\"state\":\"OPERATIONAL\","
    "\"ready\":true,\"output_bytes\":1,\"input_bytes\":1,\"entries\":["
    "{\"slave\":1,\"pdo\":\"0x1a00\",\"index\":\"0x6000\",\"subindex\":1,\"direction\":\"input\","
    "\"bit_offset\":0,\"bit_length\":1,\"data_type\":\"BOOL\",\"name\":\"In1\"}]}]}";

/* m0 mapped, m1 running in EtherDOG but absent from the mapping. */
static const char *LAYOUT_TWO =
    "{\"status\":\"success\",\"masters\":["
    "{\"index\":0,\"name\":\"m0\",\"state\":\"OPERATIONAL\",\"ready\":true,\"output_bytes\":1,"
    "\"input_bytes\":1,\"entries\":[{\"slave\":1,\"pdo\":\"0x1a00\",\"index\":\"0x6000\","
    "\"subindex\":1,\"direction\":\"input\",\"bit_offset\":0,\"bit_length\":1,\"data_type\":\"BOOL\","
    "\"name\":\"In1\"}]},"
    "{\"index\":1,\"name\":\"m1\",\"state\":\"OPERATIONAL\",\"ready\":true,\"output_bytes\":1,"
    "\"input_bytes\":1,\"entries\":[]}]}";

static char ctl_path[108], data_path[108], session_path[128], mapping_path[128];

/* Fake EtherDOG knobs, reset in setUp. */
static const char *layout_reply;
static atomic_int configure_priority; /* task_priority in the configure reply */

/* --- fake EtherDOG ----------------------------------------------------------------------- */

static atomic_int n_configure, n_start, n_stop;

static const char *etherdog_reply(const char *line, char *buf, size_t buf_size)
{
    if (strstr(line, "\"hello\""))
        return "{\"status\":\"success\",\"name\":\"EtherDOG\"}";
    if (strstr(line, "\"configure\"")) {
        atomic_fetch_add(&n_configure, 1);
        snprintf(buf, buf_size,
                 "{\"status\":\"success\",\"masters\":[{\"index\":0,\"name\":\"m0\","
                 "\"task_priority\":%d}]}",
                 atomic_load(&configure_priority));
        return buf;
    }
    if (strstr(line, "\"start\"")) {
        atomic_fetch_add(&n_start, 1);
        return "{\"status\":\"success\",\"started\":1,\"total\":1}";
    }
    if (strstr(line, "\"layout\""))
        return layout_reply;
    if (strstr(line, "\"stop\"")) {
        atomic_fetch_add(&n_stop, 1);
        atomic_store(&fake_daemon_feeding, false);
        return "{\"status\":\"success\"}";
    }
    return NULL;
}

static const fake_daemon_config_t ETHERDOG = {
    .magic = "EDOG",
    .open_command = "open_data",
    .close_command = "close_data",
    .units_key = "masters",
    .units = 2,
    .session = SESSION_ID,
    .reply = etherdog_reply,
};

/* --- fake runtime ------------------------------------------------------------------------ */

#define BUF 8
static IEC_BOOL bool_vals[BUF][8];
static IEC_BOOL *bool_ptrs[BUF][8];
static plugin_runtime_args_t args;
static atomic_int input_bit_writes;
static atomic_int n_plc_stop;
static char plc_stop_reason[600];

static void fake_request_plc_stop(const char *reason)
{
    snprintf(plc_stop_reason, sizeof(plc_stop_reason), "%s", reason);
    atomic_fetch_add(&n_plc_stop, 1);
}
static char warnings[4096];
static pthread_mutex_t warn_lock = PTHREAD_MUTEX_INITIALIZER;

static void noop_lock(void) {}
static int fake_bool(int type, int index, int bit, int value)
{
    (void)type;
    if (index == 0 && bit == 0 && value == 1)
        atomic_fetch_add(&input_bit_writes, 1);
    return 0;
}
static int fake_byte(int t, int i, int v) { (void)t; (void)i; (void)v; return 0; }
static int fake_int(int t, int i, int v) { (void)t; (void)i; (void)v; return 0; }
static int fake_dint(int t, int i, unsigned int v) { (void)t; (void)i; (void)v; return 0; }
static int fake_lint(int t, int i, unsigned long long v) { (void)t; (void)i; (void)v; return 0; }
static void log_quiet(const char *fmt, ...) { (void)fmt; }
static void log_warn(const char *fmt, ...)
{
    char line[512];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(line, sizeof(line), fmt, ap);
    va_end(ap);
    pthread_mutex_lock(&warn_lock);
    strncat(warnings, line, sizeof(warnings) - strlen(warnings) - 2);
    strcat(warnings, "\n");
    pthread_mutex_unlock(&warn_lock);
}

static bool wait_for(atomic_int *counter, int at_least, int timeout_ms)
{
    for (int t = 0; t < timeout_ms; t += 10) {
        if (atomic_load(counter) >= at_least)
            return true;
        usleep(10000);
    }
    return false;
}

static double now_s(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec + ts.tv_nsec / 1e9;
}

void setUp(void)
{
    long pid = (long)getpid();
    snprintf(ctl_path, sizeof(ctl_path), "/tmp/edog-relay-ctl-%ld.sock", pid);
    snprintf(data_path, sizeof(data_path), "/tmp/edog-relay-data-%ld.sock", pid);
    snprintf(session_path, sizeof(session_path), "/tmp/edog-relay-session-%ld.json", pid);
    snprintf(mapping_path, sizeof(mapping_path), "/tmp/edog-relay-map-%ld.json", pid);

    FILE *fp = fopen(session_path, "w");
    fprintf(fp, "{\"control\":\"unix:%s\",\"data\":\"unix\",\"busconfig\":\"/tmp/bus.json\"}", ctl_path);
    fclose(fp);
    fp = fopen(mapping_path, "w");
    fprintf(fp, "{\"version\":1,\"masters\":[{\"name\":\"m0\",\"entries\":[{\"slave\":1,"
                "\"index\":\"0x6000\",\"subindex\":1,\"iec_location\":\"%%IX0.0\"}]}]}");
    fclose(fp);
    setenv("ETHERDOG_SESSION_FILE", session_path, 1);

    atomic_store(&n_configure, 0);
    atomic_store(&n_start, 0);
    atomic_store(&n_stop, 0);
    atomic_store(&input_bit_writes, 0);
    atomic_store(&n_plc_stop, 0);
    plc_stop_reason[0] = '\0';
    layout_reply = LAYOUT;
    atomic_store(&configure_priority, 50);
    warnings[0] = '\0';
    TEST_ASSERT_EQUAL_INT(0, fake_daemon_start(&ETHERDOG, ctl_path, data_path));
    atomic_store(&fake_daemon_frame_flags, EDL_FLAG_VALID | EDL_FLAG_WKC_OK);

    memset(&args, 0, sizeof(args));
    for (int i = 0; i < BUF; i++)
        for (int b = 0; b < 8; b++)
            bool_ptrs[i][b] = &bool_vals[i][b];
    args.bool_input = bool_ptrs;
    args.bool_output = bool_ptrs;
    args.buffer_size = BUF;
    args.image_lock = noop_lock;
    args.image_unlock = noop_lock;
    args.journal_write_bool = fake_bool;
    args.journal_write_byte = fake_byte;
    args.journal_write_int = fake_int;
    args.journal_write_dint = fake_dint;
    args.journal_write_lint = fake_lint;
    args.log_info = log_quiet;
    args.log_debug = log_quiet;
    args.log_warn = log_warn;
    args.log_error = log_warn;
    args.request_plc_stop = fake_request_plc_stop;
    snprintf(args.plugin_specific_config_file_path, sizeof(args.plugin_specific_config_file_path),
             "%s", mapping_path);
}

void tearDown(void)
{
    fake_daemon_stop();
    unlink(session_path);
    unlink(mapping_path);
}

void test_start_configures_starts_and_publishes_inputs(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, 3, 2000));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_configure));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start));

    double t0 = now_s();
    stop_loop();
    TEST_ASSERT_TRUE(now_s() - t0 < 1.0);
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_stop));
}

void test_relay_reconnects_and_warns_when_etherdog_goes_quiet(void)
{
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, 1, 2000));

    atomic_store(&fake_daemon_feeding, false); /* EtherDOG stops sending: the relay must notice */
    TEST_ASSERT_TRUE(wait_for(&n_start, 2, 4000));
    TEST_ASSERT_EQUAL_INT(2, atomic_load(&n_configure));
    int before = atomic_load(&input_bit_writes);
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, before + 3, 2000));

    stop_loop();
    pthread_mutex_lock(&warn_lock);
    TEST_ASSERT_NOT_NULL(strstr(warnings, "master '0' sent no data for 1 s"));
    pthread_mutex_unlock(&warn_lock);
}

void test_start_before_etherdog_is_ready_retries_until_it_is(void)
{
    /* No control socket yet: EtherDOG is still starting */
    fake_daemon_close_control();

    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    usleep(300 * 1000);
    TEST_ASSERT_EQUAL_INT(0, atomic_load(&n_configure));
    pthread_mutex_lock(&warn_lock);
    TEST_ASSERT_NOT_NULL(strstr(warnings, "link down, retrying"));
    pthread_mutex_unlock(&warn_lock);

    TEST_ASSERT_EQUAL_INT(0, fake_daemon_open_control());

    TEST_ASSERT_TRUE(wait_for(&n_start, 1, 3000));
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, 3, 2000));
    stop_loop();
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_stop));
}

static void write_mapping_entry(const char *index)
{
    FILE *fp = fopen(mapping_path, "w");
    fprintf(fp, "{\"version\":1,\"masters\":[{\"name\":\"m0\",\"entries\":[{\"slave\":1,"
                "\"index\":\"%s\",\"subindex\":1,\"iec_location\":\"%%IX0.0\"}]}]}",
            index);
    fclose(fp);
}

void test_a_mapping_that_cannot_bind_stops_the_bus_and_the_plc_once(void)
{
    write_mapping_entry("0x6999"); /* not in the layout */
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_for(&n_plc_stop, 1, 3000));
    TEST_ASSERT_NOT_NULL(strstr(plc_stop_reason, "0x6999"));
    TEST_ASSERT_TRUE(wait_for(&n_stop, 1, 2000));

    usleep(2500 * 1000); /* longer than the reconnect backoff: no retry may follow */
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_plc_stop));
    stop_loop();
}

void test_malformed_datagrams_do_not_count_as_silence(void)
{
    atomic_store(&fake_daemon_feed_interval_us, 200 * 1000);
    atomic_store(&fake_daemon_junk_per_frame, 20);
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, 1, 2000));

    usleep(2000 * 1000);
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&n_start));
    stop_loop();
    pthread_mutex_lock(&warn_lock);
    TEST_ASSERT_NULL(strstr(warnings, "no data for 1 s"));
    pthread_mutex_unlock(&warn_lock);
}

void test_an_unmapped_master_does_not_hide_a_silent_mapped_one(void)
{
    layout_reply = LAYOUT_TWO;
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, 1, 2000));

    atomic_store(&fake_daemon_feed_unit, 1); /* only the unmapped master keeps sending */
    TEST_ASSERT_TRUE(wait_for(&n_start, 2, 4000));
    stop_loop();
    pthread_mutex_lock(&warn_lock);
    TEST_ASSERT_NOT_NULL(strstr(warnings, "master '0' sent no data for 1 s"));
    pthread_mutex_unlock(&warn_lock);
}

static atomic_int fifo_attempts;
static atomic_int fifo_priority_seen;

static void log_watch(const char *fmt, ...)
{
    char line[512];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(line, sizeof(line), fmt, ap);
    va_end(ap);
    const char *p = strstr(line, "SCHED_FIFO(");
    if (p != NULL) {
        atomic_fetch_add(&fifo_attempts, 1);
        atomic_store(&fifo_priority_seen, atoi(p + strlen("SCHED_FIFO(")));
    }
    pthread_mutex_lock(&warn_lock);
    strncat(warnings, line, sizeof(warnings) - strlen(warnings) - 2);
    strcat(warnings, "\n");
    pthread_mutex_unlock(&warn_lock);
}

void test_relay_priority_is_capped_below_the_dispatcher(void)
{
    /* Unprivileged, SCHED_FIFO is refused and the warning names the priority it asked for. */
    atomic_store(&configure_priority, 99);
    atomic_store(&fifo_attempts, 0);
    atomic_store(&fifo_priority_seen, 0);
    args.log_warn = log_watch;
    TEST_ASSERT_EQUAL_INT(0, init(&args));
    TEST_ASSERT_EQUAL_INT(0, start_loop());
    TEST_ASSERT_TRUE(wait_for(&input_bit_writes, 1, 2000));
    stop_loop();
    if (atomic_load(&fifo_attempts) == 0)
        TEST_IGNORE_MESSAGE("SCHED_FIFO was granted; the requested priority is not observable");
    TEST_ASSERT_EQUAL_INT(97, atomic_load(&fifo_priority_seen));
    TEST_ASSERT_EQUAL_INT(1, atomic_load(&fifo_attempts)); /* only after the link is up */
}
