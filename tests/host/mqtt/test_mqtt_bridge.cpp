// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host test: the program-side bridge (mqtt_bridge.c) forwards the C1 calls to the
// ops table plc_main binds with openplc_mqtt_bind, refuses a table of another API
// version, and drops the table on unbind. Links the real bridge; the ops table is
// a recording fake.

#include "include/openplc_mqtt.h"
#include "include/openplc_mqtt_bind.h"

#include <cstdio>

static int g_failures = 0;

#define CHECK(cond, what)                                                                          \
    do                                                                                             \
    {                                                                                              \
        if (!(cond))                                                                               \
        {                                                                                          \
            std::printf("  FAIL  %s\n", what);                                                     \
            g_failures++;                                                                          \
        }                                                                                          \
    } while (0)

/** Calls that reached the fake ops table. */
static int g_calls = 0;

/** A code no bridge would invent, so a forwarded answer is told apart from the bridge's own. */
static const openplc_mqtt_err FAKE_CODE = OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION;

static openplc_mqtt_err fake_client_poll(uint8_t *, const openplc_mqtt_client_config *, bool,
                                         openplc_mqtt_client_status *status_out)
{
    g_calls++;
    status_out->error = true;
    status_out->error_code = FAKE_CODE;
    return FAKE_CODE;
}

static openplc_mqtt_err fake_publish_start(uint8_t, const char *, size_t, const uint8_t *, size_t, uint8_t, bool,
                                           uint16_t *)
{
    g_calls++;
    return FAKE_CODE;
}

static openplc_mqtt_err fake_subscribe_start(uint8_t, const char *, size_t, uint8_t, uint8_t *)
{
    g_calls++;
    return FAKE_CODE;
}

static openplc_mqtt_err fake_unsubscribe_start(uint8_t, const char *, size_t, uint16_t *)
{
    g_calls++;
    return FAKE_CODE;
}

static openplc_mqtt_err fake_job_poll(uint8_t, uint16_t, openplc_mqtt_job_status *)
{
    g_calls++;
    return FAKE_CODE;
}

static openplc_mqtt_err fake_subscription_poll(uint8_t, uint8_t, openplc_mqtt_subscription_status *)
{
    g_calls++;
    return FAKE_CODE;
}

static int fake_receive_pop(uint8_t, uint8_t, char *, size_t, size_t *, uint8_t *, size_t, size_t *)
{
    g_calls++;
    return -static_cast<int>(FAKE_CODE);
}

static openplc_mqtt_ops make_fake_ops()
{
    openplc_mqtt_ops ops{};
    ops.client_poll = fake_client_poll;
    ops.publish_start = fake_publish_start;
    ops.subscribe_start = fake_subscribe_start;
    ops.unsubscribe_start = fake_unsubscribe_start;
    ops.job_poll = fake_job_poll;
    ops.subscription_poll = fake_subscription_poll;
    ops.receive_pop = fake_receive_pop;
    return ops;
}

/** What each of the seven C1 calls answered, as codes (receive_pop negated back). */
struct Answers
{
    openplc_mqtt_err code[7];
    openplc_mqtt_err client_status_code;
};

static Answers call_every_c1()
{
    Answers a{};
    uint8_t slot = 1;
    openplc_mqtt_client_config cfg{};
    openplc_mqtt_client_status cst{};
    openplc_mqtt_job_status jst{};
    openplc_mqtt_subscription_status sst{};
    uint16_t job = 0;
    uint8_t sub = 0;
    char topic[8];
    uint8_t payload[8];
    size_t topic_len = 0;
    size_t payload_len = 0;
    const uint8_t body[1] = {'x'};

    a.code[0] = openplc_mqtt_client_poll(&slot, &cfg, true, &cst);
    a.client_status_code = cst.error_code;
    a.code[1] = openplc_mqtt_publish_start(1, "t", 1, body, 1, 0, false, &job);
    a.code[2] = openplc_mqtt_subscribe_start(1, "t", 1, 0, &sub);
    a.code[3] = openplc_mqtt_unsubscribe_start(1, "t", 1, &job);
    a.code[4] = openplc_mqtt_job_poll(1, 1, &jst);
    a.code[5] = openplc_mqtt_subscription_poll(1, 1, &sst);
    int popped = openplc_mqtt_receive_pop(1, 1, topic, sizeof topic, &topic_len, payload, sizeof payload, &payload_len);
    a.code[6] = static_cast<openplc_mqtt_err>(-popped);
    return a;
}

static bool all_answer(const Answers &a, openplc_mqtt_err want)
{
    for (openplc_mqtt_err code : a.code)
    {
        if (code != want)
            return false;
    }
    return a.client_status_code == want;
}

/** C2: a table bound with OPENPLC_MQTT_API_VERSION receives every C1 call and its answers come back unchanged. */
static void bound_table_receives_every_call()
{
    std::printf("bridge: a bound ops table receives every C1 call\n");
    openplc_mqtt_ops ops = make_fake_ops();
    g_calls = 0;
    int bound = openplc_mqtt_bind(&ops, OPENPLC_MQTT_API_VERSION);

    Answers a = call_every_c1();

    CHECK(bound == 0, "openplc_mqtt_bind answers 0");
    CHECK(g_calls == 7, "all seven C1 calls reach the bound table");
    CHECK(all_answer(a, FAKE_CODE), "every call returns the bound table's answer");
    openplc_mqtt_bind(nullptr, OPENPLC_MQTT_API_VERSION);
}

/** C2: a table of another API version is refused; every C1 call then answers NOT_SUPPORTED_ON_TARGET. */
static void other_version_is_refused()
{
    std::printf("bridge: a table of another API version is refused\n");
    openplc_mqtt_ops ops = make_fake_ops();
    g_calls = 0;
    int refused = openplc_mqtt_bind(&ops, OPENPLC_MQTT_API_VERSION + 1);

    Answers a = call_every_c1();

    CHECK(refused == -1, "openplc_mqtt_bind answers -1");
    CHECK(g_calls == 0, "no C1 call reaches a table of another version");
    CHECK(all_answer(a, OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET), "every call answers NOT_SUPPORTED_ON_TARGET");
    openplc_mqtt_bind(nullptr, OPENPLC_MQTT_API_VERSION);
}

/** C2: binding NULL drops the table; every C1 call then answers NOT_SUPPORTED_ON_TARGET and never reaches it. */
static void null_unbinds()
{
    std::printf("bridge: binding NULL unbinds the table\n");
    openplc_mqtt_ops ops = make_fake_ops();
    openplc_mqtt_bind(&ops, OPENPLC_MQTT_API_VERSION);
    int unbound = openplc_mqtt_bind(nullptr, OPENPLC_MQTT_API_VERSION);
    g_calls = 0;

    Answers a = call_every_c1();

    CHECK(unbound == 0, "openplc_mqtt_bind(NULL) answers 0");
    CHECK(g_calls == 0, "no C1 call reaches the unbound table");
    CHECK(all_answer(a, OPENPLC_MQTT_ERR_NOT_SUPPORTED_ON_TARGET), "every call answers NOT_SUPPORTED_ON_TARGET");
}

int main()
{
    bound_table_receives_every_call();
    other_version_is_refused();
    null_unbinds();

    if (g_failures == 0)
        std::printf("all cases passed\n");
    return g_failures == 0 ? 0 : 1;
}
