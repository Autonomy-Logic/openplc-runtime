// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host test: MQTT sessions on the network service, driven through the C1 calls
// the blocks make against a scripted broker on 127.0.0.1, with the log
// captured. Needs OPENPLC_MQTT_TEST_HOOKS for the service's test hooks.

#include "mqtt_harness.h"
#include "task_policy.h"

#include <algorithm>
#include <atomic>
#include <chrono>
#include <csetjmp>
#include <csignal>
#include <cstdio>
#include <cstdlib>
#include <functional>
#include <future>
#include <memory>
#include <set>
#include <string>
#include <thread>
#include <vector>

/** Bound on the wait for a client to connect again after the broker dropped it: the 1 s retry plus margin. */
static const int RECONNECT_DEADLINE_MS = 5000;

/** Longest a block call may take while the service holds its slot. */
static const auto HELD_CALL_BOUND = std::chrono::milliseconds(5);

static const char *const PASSWORD = "Mq-pass-184";

static openplc_mqtt_err publish(const BlockClient &c, const std::string &topic, const std::string &payload,
                                uint8_t qos, uint16_t *job)
{
    return openplc_mqtt_publish_start(c.slot, topic.data(), topic.size(),
                                      reinterpret_cast<const uint8_t *>(payload.data()), payload.size(), qos, false,
                                      job);
}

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

enum class OverLimit
{
    Payload,
    Topic
};

/** TC57 rows 4 and 5 / AC15 b3: a 1,025-byte payload or a 255-byte topic is refused with TOO_LONG at once and never sent; a publish at the limit then arrives whole. */
static void over_long_publish_is_refused_never_cut(OverLimit over)
{
    const bool payload_row = over == OverLimit::Payload;
    std::printf("TC57: a publish with a %s is refused with TOO_LONG; one at the limit arrives whole\n",
                payload_row ? "1,025-byte payload" : "255-byte topic");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");

    const std::string refused_topic = payload_row ? "plant/line1/state" : "plant/" + std::string(249, 't');
    const std::string refused_payload = payload_row ? std::string(1025, 'x') : "p1";
    const std::string limit_topic = payload_row ? "plant/line1/state" : "plant/" + std::string(248, 't');
    const std::string limit_payload = payload_row ? std::string(1024, 'y') : "p1";

    uint16_t job = 0;
    CHECK(publish(c, refused_topic, refused_payload, 1, &job) == OPENPLC_MQTT_ERR_TOO_LONG,
          "publish_start answers TOO_LONG (11) over the limit");
    CHECK(publish(c, limit_topic, limit_payload, 1, &job) == OPENPLC_MQTT_ERR_OK,
          "publish_start accepts the publish at the limit");
    scan_until({&c}, [&] { return !broker.publishes().empty(); }, SERVICE_DEADLINE_MS);

    auto pubs = broker.publishes();
    CHECK(pubs.size() == 1, "the broker received one PUBLISH only: the refused one was never sent");
    CHECK(!pubs.empty() && pubs[0].topic == limit_topic && pubs[0].payload == limit_payload,
          "the PUBLISH at the limit arrives whole, topic and payload uncut");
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

/** Jobs a connection holds on Runtime v4: publishes and unsubscribes in flight or finished. */
static const int JOBS_PER_CONNECTION = 32;

/** With every job of a connection in use, a new publish recycles a finished job whose end was read, so a finished job nobody read yet still answers DONE. QoS 1: A ends on its PUBACK, which the broker sends before every later one. */
static void unread_finished_job_outlives_read_ones()
{
    std::printf("jobs: a new publish recycles a read job before a finished job nobody read\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");

    uint16_t unread = 0;
    CHECK(publish(c, "plant/line1/a", "a", 1, &unread) == OPENPLC_MQTT_ERR_OK, "publish A answers OK");
    CHECK(scan_until({&c}, [&] { return broker.publishes().size() >= 1; }, SERVICE_DEADLINE_MS),
          "the broker received A, whose job is never polled");

    bool all_read = true;
    for (int i = 1; i < JOBS_PER_CONNECTION && all_read; ++i)
    {
        uint16_t job = 0;
        openplc_mqtt_job_status js{};
        all_read = publish(c, "plant/line1/b", "b", 1, &job) == OPENPLC_MQTT_ERR_OK &&
                   scan_until(
                       {&c},
                       [&]
                       {
                           openplc_mqtt_job_poll(c.slot, job, &js);
                           return js.done;
                       },
                       SERVICE_DEADLINE_MS);
    }
    CHECK(all_read, "31 more publishes end DONE, each read by job_poll");

    uint16_t next = 0;
    CHECK(publish(c, "plant/line1/c", "c", 1, &next) == OPENPLC_MQTT_ERR_OK,
          "one more publish recycles a finished job");

    openplc_mqtt_job_status js{};
    openplc_mqtt_job_poll(c.slot, unread, &js);
    if (!js.done || js.error)
    {
        std::printf("  FAIL  job_poll(A) answers DONE, got done=%d error=%d error_code=%d\n", js.done ? 1 : 0,
                    js.error ? 1 : 0, static_cast<int>(js.error_code));
        g_failures++;
    }
    release(c);
}

/** Block-lock hook: makes the service stop at `slot` before it next reads the slot's state. */
static void hold_service_at_locked_slot(uint8_t slot)
{
    mqtt_service_test_hold_slot(slot, true);
}

/** Claims with `c` until it holds slot number `slot`, disabling it again on any other slot; true when it does. */
static bool claim_slot_number(BlockClient &c, uint8_t slot)
{
    return scan_until(
        {&c},
        [&]
        {
            if (c.slot != 0 && c.slot != slot)
            {
                c.enable = false;
                c.scan();
                c.enable = true;
            }
            return c.slot == slot;
        },
        SERVICE_DEADLINE_MS);
}

/** A slot whose last connection was reset while its DISCONNECT was still unsent gives a new connection QoS 0 publishes that end DONE. */
static void qos0_publish_ends_done_after_unsent_bytes_dropped()
{
    std::printf("jobs: a QoS 0 publish ends DONE on a slot whose last connection dropped unsent bytes\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    const uint8_t slot = c.slot;

    c.enable = false;
    mqtt_service_test_on_block_lock(hold_service_at_locked_slot);
    bool disabled = scan_until({&c}, [&] { return c.slot == 0; }, SERVICE_DEADLINE_MS);
    mqtt_service_test_on_block_lock(nullptr);
    CHECK(disabled, "the program disables the client while the service is held before the close");

    broker.reset_connections();
    CHECK(scan_until({&c}, [&] { return broker.closed(0); }, SERVICE_DEADLINE_MS),
          "the broker resets the connection before the service closes it");
    mqtt_service_test_hold_slot(slot, false);

    BlockClient next(broker.port());
    next.client_id = "line1-plc-next";
    CHECK(claim_slot_number(next, slot), "a new client takes the slot of the reset connection");
    CHECK(connect(next), "the new client connects");

    uint16_t job = 0;
    CHECK(publish(next, "plant/line1/q", "q", 0, &job) == OPENPLC_MQTT_ERR_OK, "the QoS 0 publish answers OK");
    openplc_mqtt_job_status js{};
    bool done = scan_until(
        {&next},
        [&]
        {
            openplc_mqtt_job_poll(next.slot, job, &js);
            return js.done;
        },
        SERVICE_DEADLINE_MS);
    if (!done)
    {
        std::printf("  FAIL  the QoS 0 publish ends DONE within %d ms, got done=%d busy=%d error=%d error_code=%d\n",
                    SERVICE_DEADLINE_MS, js.done ? 1 : 0, js.busy ? 1 : 0, js.error ? 1 : 0,
                    static_cast<int>(js.error_code));
        g_failures++;
    }
    release(next);
}

/** Longest mqtt_service_close_all may take after an aborted block call. */
static const int CLOSE_ALL_BOUND_MS = 2000;

/** Recovery point of the thread standing in for a PLC task. */
static thread_local sigjmp_buf t_abort_point;

/** Set while the stand-in task runs its body, as PlcTaskCtx::in_body is. */
static thread_local volatile sig_atomic_t t_in_body = 0;

/** Set on the stand-in task until the block-lock hook has raised the abort once. */
static thread_local bool t_abort_on_lock = false;

/** Abort signals the block-lock hook raised. */
static std::atomic<int> g_lock_aborts{0};

/** Jumps out of the stand-in task's body to its recovery point, as plc_abort_handler does. */
static void abort_handler(int)
{
    if (t_in_body)
        siglongjmp(t_abort_point, 1);
}

/** Block-lock hook: raises the watchdog abort on the stand-in task, once, while it holds the slot lock. */
static void abort_on_block_lock(uint8_t)
{
    if (!t_abort_on_lock)
        return;
    t_abort_on_lock = false;
    g_lock_aborts.fetch_add(1);
    raise(PLC_TASK_ABORT_SIGNAL);
}

/** Stand-in PLC task: runs `call` every 1 ms until the abort jumps out of it; the thread then exits. */
static void aborted_task_body(const std::function<void()> *call, std::atomic<bool> *jumped)
{
    t_abort_on_lock = true;
    if (sigsetjmp(t_abort_point, 1) != 0)
    {
        t_in_body = 0;
        jumped->store(true);
        return;
    }
    t_in_body = 1;
    auto end = std::chrono::steady_clock::now() + std::chrono::milliseconds(SERVICE_DEADLINE_MS);
    while (std::chrono::steady_clock::now() < end)
    {
        (*call)();
        std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
    t_in_body = 0;
}

/** Runs `call` on a new stand-in PLC task until the abort jumps out of it; true when it jumped. */
static bool run_aborted_task(const std::function<void()> &call)
{
    std::atomic<bool> jumped{false};
    std::thread task(aborted_task_body, &call, &jumped);
    task.join();
    return jumped.load();
}

/** Runs mqtt_service_close_all on its own thread; true when it returned within `ms`. A call that never returns is left behind. */
static bool close_all_returns_within(int ms)
{
    auto returned = std::make_shared<std::promise<void>>();
    std::future<void> done = returned->get_future();
    std::thread(
        [returned]
        {
            mqtt_service_close_all();
            returned->set_value();
        })
        .detach();
    return done.wait_for(std::chrono::milliseconds(ms)) == std::future_status::ready;
}

enum class LockWindow
{
    ClaimSlot,
    ClientPoll,
    ReceivePop
};

/** A watchdog abort delivered while a block call holds a slot lock leaves no lock behind: the stop path returns and a new client connects. */
static void aborted_task_never_keeps_a_slot_lock(LockWindow window)
{
    const char *name = window == LockWindow::ClaimSlot    ? "claim_slot (rising edge of ENABLE)"
                       : window == LockWindow::ClientPoll ? "client_poll on a connected client"
                                                          : "receive_pop on an active subscription";
    std::printf("abort: a task aborted inside %s keeps no slot lock\n", name);
    struct sigaction sa{};
    sa.sa_handler = abort_handler;
    sigemptyset(&sa.sa_mask);
    sigaction(PLC_TASK_ABORT_SIGNAL, &sa, nullptr);

    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    uint8_t sub = 0;
    if (window != LockWindow::ClaimSlot)
        CHECK(connect(c), "the client connects");
    if (window == LockWindow::ReceivePop)
        CHECK(subscribe_active(c, "plant/+/cmd", 0, &sub), "the subscription is active");

    const int aborts_before = g_lock_aborts.load();
    mqtt_service_test_on_block_lock(abort_on_block_lock);
    bool jumped = run_aborted_task(
        [&]
        {
            if (window == LockWindow::ReceivePop)
                pop(c.slot, sub, nullptr);
            else
                c.scan();
        });
    mqtt_service_test_on_block_lock(nullptr);
    CHECK(g_lock_aborts.load() == aborts_before + 1, "the hook raised the abort while the block call held the lock");
    CHECK(jumped, "the abort jumped out of the stand-in task");

    if (!close_all_returns_within(CLOSE_ALL_BOUND_MS))
    {
        std::printf("  FAIL  mqtt_service_close_all did not return within %d ms: the aborted task kept a slot lock\n",
                    CLOSE_ALL_BOUND_MS);
        std::fflush(stdout);
        std::_Exit(1);
    }

    BlockClient next(broker.port());
    next.client_id = "line1-plc-next";
    CHECK(connect(next), "a new client claims a slot and connects after the stop");
    release(next);
}

int main()
{
    return run_cases(
        []
        {
            publish_arrives_once_unchanged();
            over_long_publish_is_refused_never_cut(OverLimit::Payload);
            over_long_publish_is_refused_never_cut(OverLimit::Topic);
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
            unread_finished_job_outlives_read_ones();
            qos0_publish_ends_done_after_unsent_bytes_dropped();
            aborted_task_never_keeps_a_slot_lock(LockWindow::ClaimSlot);
            aborted_task_never_keeps_a_slot_lock(LockWindow::ClientPoll);
            aborted_task_never_keeps_a_slot_lock(LockWindow::ReceivePop);
        });
}
