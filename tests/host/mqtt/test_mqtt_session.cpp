// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host test: MQTT sessions on the network service, driven through the C1 calls
// the blocks make (bridge bound to the service's ops table) against a scripted
// broker on 127.0.0.1. Logging is captured here so no secret reaches it.
// Needs OPENPLC_MQTT_TEST_HOOKS for mqtt_service_test_hold_slot.

#include "fake_broker.h"
#include "include/openplc_mqtt.h"
#include "include/openplc_mqtt_bind.h"
#include "mqtt/mqtt_service.h"
#include "utils/log.h"

#include <algorithm>
#include <chrono>
#include <cstdarg>
#include <cstdio>
#include <functional>
#include <mutex>
#include <set>
#include <string>
#include <thread>
#include <vector>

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

/** Bound on any wait for the service to act; well under the 10 s acknowledgement timeout. */
static const int SERVICE_DEADLINE_MS = 5000;

/** Bound on the wait for a client to connect again after the broker dropped it: the 1 s retry plus margin. */
static const int RECONNECT_DEADLINE_MS = 5000;

/** Longest a block call may take while the service holds its slot. */
static const auto HELD_CALL_BOUND = std::chrono::milliseconds(5);

static const char *const PASSWORD = "Mq-pass-184";

/* ---- captured log ------------------------------------------------------- */

static std::mutex g_log_mu;
static std::vector<std::string> g_log;

static void capture(const char *fmt, va_list ap)
{
    char line[1024];
    std::vsnprintf(line, sizeof line, fmt, ap);
    std::lock_guard<std::mutex> g(g_log_mu);
    g_log.emplace_back(line);
}

extern "C" int log_init(char *)
{
    return 0;
}

extern "C" void log_set_level(LogLevel)
{
}

extern "C" void log_info(const char *fmt, ...)
{
    va_list ap;
    va_start(ap, fmt);
    capture(fmt, ap);
    va_end(ap);
}

extern "C" void log_debug(const char *fmt, ...)
{
    va_list ap;
    va_start(ap, fmt);
    capture(fmt, ap);
    va_end(ap);
}

extern "C" void log_warn(const char *fmt, ...)
{
    va_list ap;
    va_start(ap, fmt);
    capture(fmt, ap);
    va_end(ap);
}

extern "C" void log_error(const char *fmt, ...)
{
    va_list ap;
    va_start(ap, fmt);
    capture(fmt, ap);
    va_end(ap);
}

extern "C" void log_emergency(const char *msg)
{
    std::lock_guard<std::mutex> g(g_log_mu);
    g_log.emplace_back(msg);
}

static std::vector<std::string> log_lines()
{
    std::lock_guard<std::mutex> g(g_log_mu);
    return g_log;
}

static void clear_log()
{
    std::lock_guard<std::mutex> g(g_log_mu);
    g_log.clear();
}

/* ---- the block side: one MQTT_CLIENT and its scans ---------------------- */

/** One MQTT_CLIENT instance as a program holds it: its inputs, its slot and its last status. */
struct BlockClient
{
    explicit BlockClient(uint16_t port) : port(port) {}

    std::string broker = "127.0.0.1";
    uint16_t port;
    std::string client_id = "line1-plc";
    std::string username;
    std::string password;
    bool enable = true;
    uint8_t slot = 0;
    openplc_mqtt_client_status status{};

    void scan()
    {
        openplc_mqtt_client_config cfg{};
        cfg.broker = broker.data();
        cfg.broker_len = broker.size();
        cfg.port = port;
        cfg.client_id = client_id.empty() ? nullptr : client_id.data();
        cfg.client_id_len = client_id.size();
        cfg.username = username.empty() ? nullptr : username.data();
        cfg.username_len = username.size();
        cfg.password = password.empty() ? nullptr : password.data();
        cfg.password_len = password.size();
        cfg.tls = false;
        cfg.keep_alive_ms = 30000;
        cfg.connect_timeout_ms = 10000;
        openplc_mqtt_client_poll(&slot, &cfg, enable, &status);
    }
};

/** Runs 1 ms scans of every client until `done` holds or `deadline_ms` passes; true when it held. */
static bool scan_until(std::vector<BlockClient *> clients, const std::function<bool()> &done, int deadline_ms)
{
    auto end = std::chrono::steady_clock::now() + std::chrono::milliseconds(deadline_ms);
    while (std::chrono::steady_clock::now() < end)
    {
        for (BlockClient *c : clients)
            c->scan();
        if (done())
            return true;
        std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
    return done();
}

/** Disables a client and scans until its slot is released, so the next case starts with every slot free. */
static void release(BlockClient &c)
{
    c.enable = false;
    scan_until({&c}, [&] { return c.slot == 0; }, SERVICE_DEADLINE_MS);
}

static bool connect(BlockClient &c)
{
    return scan_until({&c}, [&] { return c.status.connected; }, SERVICE_DEADLINE_MS);
}

static openplc_mqtt_err publish(const BlockClient &c, const std::string &topic, const std::string &payload,
                                uint8_t qos, uint16_t *job)
{
    return openplc_mqtt_publish_start(c.slot, topic.data(), topic.size(),
                                      reinterpret_cast<const uint8_t *>(payload.data()), payload.size(), qos, false,
                                      job);
}

/* ---- cases -------------------------------------------------------------- */

/** TC55 / AC15 b1: one QoS 1 publish reaches the broker once, byte-identical, and its job goes BUSY then DONE. */
static void publish_arrives_once_unchanged()
{
    std::printf("publish: one QoS 1 message, payload unchanged, BUSY then DONE\n");
    fake_mqtt::Broker broker;
    broker.hold_puback();
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");

    const std::string payload = "{\"temp\":21.5,\"run\":true}";
    uint16_t job = 0;
    CHECK(publish(c, "plant/line1/state", payload, 1, &job) == OPENPLC_MQTT_ERR_OK, "publish_start answers OK");
    openplc_mqtt_job_status js{};
    openplc_mqtt_job_poll(c.slot, job, &js);
    CHECK(js.busy && !js.done, "the job is BUSY while the PUBACK is held");

    scan_until({&c}, [&] { return broker.publishes().size() >= 1; }, SERVICE_DEADLINE_MS);
    broker.release_puback();
    scan_until(
        {&c},
        [&]
        {
            openplc_mqtt_job_poll(c.slot, job, &js);
            return !js.busy;
        },
        SERVICE_DEADLINE_MS);

    CHECK(js.done && !js.error, "the job ends DONE once the broker acknowledges");
    auto pubs = broker.publishes();
    CHECK(pubs.size() == 1, "the broker received exactly one PUBLISH");
    CHECK(!pubs.empty() && pubs[0].topic == "plant/line1/state", "the PUBLISH carries the topic");
    CHECK(!pubs.empty() && pubs[0].payload == payload, "the PUBLISH payload is byte-identical");
    CHECK(!pubs.empty() && pubs[0].qos == 1, "the PUBLISH is QoS 1");
    release(c);
}

/** TC59 / AC15 b4: a publish before the client is connected answers NOT_CONNECTED at once and is never sent later. */
static void publish_while_not_connected_is_never_sent()
{
    std::printf("publish: NOT_CONNECTED before the CONNACK, and never sent after it\n");
    fake_mqtt::Broker broker;
    broker.hold_connack();
    BlockClient c(broker.port());
    scan_until({&c}, [&] { return !broker.connects().empty(); }, SERVICE_DEADLINE_MS);
    CHECK(!c.status.connected, "the client is not connected while the CONNACK is held");

    uint16_t job = 0;
    CHECK(publish(c, "plant/line1/state", "p1", 1, &job) == OPENPLC_MQTT_ERR_NOT_CONNECTED,
          "publish_start answers NOT_CONNECTED");

    broker.release_connack();
    CHECK(connect(c), "the client connects once the CONNACK is sent");
    CHECK(publish(c, "plant/line1/state", "p2", 0, &job) == OPENPLC_MQTT_ERR_OK, "a publish after connecting is accepted");
    scan_until({&c}, [&] { return !broker.publishes().empty(); }, SERVICE_DEADLINE_MS);

    auto pubs = broker.publishes();
    CHECK(pubs.size() == 1, "the broker received one PUBLISH only");
    CHECK(!pubs.empty() && pubs[0].payload == "p2", "the refused payload \"p1\" was never sent");
    release(c);
}

enum class LossCause
{
    BrokerDrops,
    ProgramDisables
};

/** TD25: a QoS 1 publish in flight when the connection drops or the program disables the client ends with CONNECTION_LOST. */
static void in_flight_publish_ends_connection_lost(LossCause cause)
{
    const char *name = cause == LossCause::BrokerDrops ? "the broker drops the connection" : "the program disables MQTT_CLIENT";
    std::printf("TD25: in-flight QoS 1 publish when %s ends with CONNECTION_LOST\n", name);
    fake_mqtt::Broker broker;
    broker.hold_puback();
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");

    uint16_t job = 0;
    CHECK(publish(c, "plant/line1/state", "in-flight", 1, &job) == OPENPLC_MQTT_ERR_OK, "publish_start answers OK");
    CHECK(scan_until({&c}, [&] { return !broker.publishes().empty(); }, SERVICE_DEADLINE_MS),
          "the PUBLISH reached the broker and its PUBACK is held");

    const uint8_t job_slot = c.slot;
    if (cause == LossCause::BrokerDrops)
        broker.drop_connections();
    else
        c.enable = false;

    openplc_mqtt_job_status js{};
    bool ended = scan_until(
        {&c},
        [&]
        {
            openplc_mqtt_job_poll(job_slot, job, &js);
            return !js.busy;
        },
        SERVICE_DEADLINE_MS);

    CHECK(ended, "the job ends well before the 10 s acknowledgement timeout");
    CHECK(js.error && !js.done, "the job ends in error");
    CHECK(js.error_code == OPENPLC_MQTT_ERR_CONNECTION_LOST, "the job's error code is CONNECTION_LOST (19)");
    CHECK(broker.publishes().size() == 1, "the job was not sent again");
    release(c);
}

/** TC67 / AC17 b3: disabling a connected client sends DISCONNECT and closes the connection. */
static void disable_sends_disconnect()
{
    std::printf("disable: a connected client sends DISCONNECT and closes\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");

    c.enable = false;
    bool closed = scan_until({&c}, [&] { return broker.closed(0); }, SERVICE_DEADLINE_MS);

    CHECK(closed, "the connection is closed");
    auto pkts = broker.packets(0);
    CHECK(!pkts.empty() && pkts.back().type == fake_mqtt::DISCONNECT, "the last packet before the close is DISCONNECT");
    CHECK(!c.status.connected, "MQTT_CLIENT reports disconnected");
    release(c);
}

/** TC69 / C9: a CONNACK refusal maps to the client's error code: 1 to 3 give CONNECT_REFUSED, 4 and 5 AUTH_REFUSED. */
static void connack_refusal_maps_to_code(uint8_t connack, openplc_mqtt_err want)
{
    std::printf("connect: CONNACK %u reports error code %d\n", connack, static_cast<int>(want));
    fake_mqtt::Broker broker;
    broker.set_connack_code(connack);
    BlockClient c(broker.port());
    c.username = "plc01";
    c.password = "wrong-184";

    bool reported = scan_until({&c}, [&] { return c.status.error; }, SERVICE_DEADLINE_MS);

    CHECK(reported, "MQTT_CLIENT reports an error");
    CHECK(!c.status.connected, "MQTT_CLIENT is not connected");
    CHECK(c.status.error_code == want, "the error code matches the CONNACK return code");
    release(c);
}

/** TC69 / AC06 b1: CONNECT carries a username and a password only when the block gives them. */
static void connect_carries_given_credentials(bool with_credentials)
{
    std::printf("connect: %s login\n", with_credentials ? "username/password" : "anonymous");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    if (with_credentials)
    {
        c.username = "plc01";
        c.password = PASSWORD;
    }

    CHECK(connect(c), "the client connects");
    auto connects = broker.connects();
    CHECK(connects.size() == 1, "one CONNECT reached the broker");
    if (!connects.empty())
    {
        const fake_mqtt::Connect &k = connects[0];
        CHECK(k.clean_session, "CONNECT asks for a clean session");
        CHECK(k.has_username == with_credentials, "the username flag follows the input");
        CHECK(k.has_password == with_credentials, "the password flag follows the input");
        if (with_credentials)
        {
            CHECK(k.username == "plc01", "CONNECT carries the username");
            CHECK(k.password == PASSWORD, "CONNECT carries the password");
        }
    }
    release(c);
}

enum class LoginOutcome
{
    Accepted,
    Refused,
    LostAndRetried
};

/** TC73 / AC06 b6: whatever the connection does, no log line carries the password. */
static void password_never_logged(LoginOutcome outcome)
{
    const char *name = outcome == LoginOutcome::Accepted ? "succeeds"
                       : outcome == LoginOutcome::Refused ? "is refused for wrong credentials"
                                                          : "is lost and retried";
    std::printf("logs: no password when the connection %s\n", name);
    clear_log();
    fake_mqtt::Broker broker;
    if (outcome == LoginOutcome::Refused)
        broker.set_connack_code(5);
    BlockClient c(broker.port());
    c.username = "plc01";
    c.password = PASSWORD;

    if (outcome == LoginOutcome::Refused)
    {
        CHECK(scan_until({&c}, [&] { return c.status.error; }, SERVICE_DEADLINE_MS), "the refusal is reported");
    }
    else
    {
        CHECK(connect(c), "the client connects");
    }
    if (outcome == LoginOutcome::LostAndRetried)
    {
        broker.drop_connections();
        CHECK(scan_until({&c}, [&] { return !c.status.connected; }, SERVICE_DEADLINE_MS), "the loss is reported");
        CHECK(scan_until({&c}, [&] { return broker.connects().size() >= 2 && c.status.connected; },
                         RECONNECT_DEADLINE_MS),
              "the client connects again with the same password");
    }
    release(c);

    auto lines = log_lines();
    CHECK(!lines.empty(), "the connection's state changes were logged");
    for (const std::string &line : lines)
    {
        if (line.find(PASSWORD) != std::string::npos)
        {
            std::printf("  FAIL  log line carries the password: %s\n", line.c_str());
            g_failures++;
        }
    }
}

static bool is_generated_id(const std::string &id)
{
    if (id.empty() || id.size() > 23)
        return false;
    for (char ch : id)
    {
        bool alnum = (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z');
        if (!alnum)
            return false;
    }
    return true;
}

/** Client ID rule: an empty CLIENT_ID becomes at most 23 of [0-9A-Za-z], unique per instance, stable across a reconnection. */
static void empty_client_id_is_generated()
{
    std::printf("client ID: generated, unique per instance and stable for the slot\n");
    fake_mqtt::Broker broker;
    BlockClient a(broker.port());
    BlockClient b(broker.port());
    a.client_id.clear();
    b.client_id.clear();

    CHECK(scan_until({&a, &b}, [&] { return a.status.connected && b.status.connected; }, SERVICE_DEADLINE_MS),
          "both clients connect");
    auto first = broker.connects();
    CHECK(first.size() == 2, "two CONNECTs reached the broker");
    if (first.size() == 2)
    {
        CHECK(is_generated_id(first[0].client_id) && is_generated_id(first[1].client_id),
              "each generated ID is 1 to 23 characters of [0-9A-Za-z]");
        CHECK(first[0].client_id != first[1].client_id, "the two instances get different IDs");
    }

    broker.drop_connections();
    bool again = scan_until(
        {&a, &b}, [&] { return broker.connects().size() >= 4 && a.status.connected && b.status.connected; },
        RECONNECT_DEADLINE_MS);
    CHECK(again, "both clients connect again");
    auto all = broker.connects();
    if (first.size() == 2 && all.size() >= 4)
    {
        std::set<std::string> before = {first[0].client_id, first[1].client_id};
        std::set<std::string> after = {all[2].client_id, all[3].client_id};
        CHECK(before == after, "each instance reconnects with the ID it had");
    }
    release(a);
    release(b);
}

/** Runs `call` 20 times and returns the longest single run. */
static std::chrono::steady_clock::duration slowest(const std::function<void()> &call)
{
    std::chrono::steady_clock::duration worst{0};
    for (int i = 0; i < 20; ++i)
    {
        auto t0 = std::chrono::steady_clock::now();
        call();
        auto took = std::chrono::steady_clock::now() - t0;
        if (took > worst)
            worst = took;
    }
    return worst;
}

static bool is_publish_start_code(openplc_mqtt_err code)
{
    return code == OPENPLC_MQTT_ERR_OK || code == OPENPLC_MQTT_ERR_NOT_CONNECTED || code == OPENPLC_MQTT_ERR_TOO_LONG ||
           code == OPENPLC_MQTT_ERR_INVALID_INPUT;
}

/** Try-lock: while the service holds a slot, every block call on it returns within 5 ms and MQTT_CLIENT stays BUSY. */
static void held_slot_never_blocks_a_block_call()
{
    std::printf("try-lock: block calls on a slot the service holds return at once\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    const uint8_t slot = c.slot;

    mqtt_service_test_hold_slot(slot, true);
    bool held = scan_until({&c}, [&] { return c.status.busy; }, SERVICE_DEADLINE_MS);
    CHECK(held, "client_poll reports BUSY while the service holds the slot");
    CHECK(c.status.connected, "client_poll keeps reporting the previous state, connected");

    const std::string payload = "held";
    uint16_t job = 0;
    openplc_mqtt_err started = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_client_status cst{};
    openplc_mqtt_job_status jst{};
    openplc_mqtt_subscription_status sst{};
    uint8_t sub = 0;
    uint16_t unsub_job = 0;
    char topic[8];
    uint8_t body[8];
    size_t topic_len = 0;
    size_t body_len = 0;
    uint8_t poll_slot = slot;
    openplc_mqtt_client_config cfg{};

    auto worst = std::max({
        slowest([&] { openplc_mqtt_client_poll(&poll_slot, &cfg, true, &cst); }),
        slowest([&] { started = publish(c, "plant/line1/state", payload, 1, &job); }),
        slowest([&] { openplc_mqtt_subscribe_start(slot, "t", 1, 0, &sub); }),
        slowest([&] { openplc_mqtt_unsubscribe_start(slot, "t", 1, &unsub_job); }),
        slowest([&] { openplc_mqtt_job_poll(slot, job, &jst); }),
        slowest([&] { openplc_mqtt_subscription_poll(slot, 1, &sst); }),
        slowest([&] { openplc_mqtt_receive_pop(slot, 1, topic, sizeof topic, &topic_len, body, sizeof body, &body_len); }),
    });
    mqtt_service_test_hold_slot(slot, false);

    long worst_us = static_cast<long>(std::chrono::duration_cast<std::chrono::microseconds>(worst).count());
    if (worst > HELD_CALL_BOUND)
    {
        std::printf("  FAIL  the slowest call on the held slot took %ld us, bound 5000 us\n", worst_us);
        g_failures++;
    }
    CHECK(cst.busy, "client_poll on the held slot reports BUSY");
    CHECK(is_publish_start_code(started), "publish_start on the held slot answers one of its listed codes");
    release(c);
}

int main()
{
    if (mqtt_service_start() != 0)
    {
        std::printf("  FAIL  the network service did not start\n");
        return 1;
    }
    if (openplc_mqtt_bind(mqtt_service_ops(), OPENPLC_MQTT_API_VERSION) != 0)
    {
        std::printf("  FAIL  the bridge refused the service's ops table\n");
        mqtt_service_stop();
        return 1;
    }

    publish_arrives_once_unchanged();
    publish_while_not_connected_is_never_sent();
    in_flight_publish_ends_connection_lost(LossCause::BrokerDrops);
    in_flight_publish_ends_connection_lost(LossCause::ProgramDisables);
    disable_sends_disconnect();
    connack_refusal_maps_to_code(1, OPENPLC_MQTT_ERR_CONNECT_REFUSED);
    connack_refusal_maps_to_code(4, OPENPLC_MQTT_ERR_AUTH_REFUSED);
    connack_refusal_maps_to_code(5, OPENPLC_MQTT_ERR_AUTH_REFUSED);
    connect_carries_given_credentials(false);
    connect_carries_given_credentials(true);
    password_never_logged(LoginOutcome::Accepted);
    password_never_logged(LoginOutcome::Refused);
    password_never_logged(LoginOutcome::LostAndRetried);
    empty_client_id_is_generated();
    held_slot_never_blocks_a_block_call();

    openplc_mqtt_bind(nullptr, OPENPLC_MQTT_API_VERSION);
    mqtt_service_stop();

    if (g_failures == 0)
        std::printf("all cases passed\n");
    return g_failures == 0 ? 0 : 1;
}
