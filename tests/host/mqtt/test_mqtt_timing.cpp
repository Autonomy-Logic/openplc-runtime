// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host test: what the network service does over time, on fake time. The test
// installs a fake clock through the netsvc_test_set_clock seam and advances it
// in steps of 100 ms, giving the service up to 20 ms of real time after each
// step; the service loop wakes at least every 10 ms. No case sleeps through a
// real backoff or timeout. Needs OPENPLC_MQTT_TEST_HOOKS.

#include "fake_clock.h"
#include "mqtt_harness.h"

#include <chrono>
#include <cstdio>
#include <functional>
#include <string>
#include <thread>
#include <vector>

/** One step of the fake clock. */
static const uint64_t STEP_MS = 100;

/** Real time the service gets after each step. */
static const auto STEP_WAIT = std::chrono::milliseconds(20);

/** Acknowledgement timeout of a subscribe or an unsubscribe (TD25). */
static const uint64_t ACK_TIMEOUT_MS = 10000;

/** Scans the clients for up to 20 ms of real time with the fake clock still; ends early once `woke` holds. */
static bool settle(std::vector<BlockClient *> clients, const std::function<bool()> &woke)
{
    auto end = std::chrono::steady_clock::now() + STEP_WAIT;
    while (std::chrono::steady_clock::now() < end)
    {
        for (BlockClient *c : clients)
            c->scan();
        if (woke && woke())
            return true;
        std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
    return woke && woke();
}

/** Advances the fake clock by one step, then settles. */
static bool step(std::vector<BlockClient *> clients, const std::function<bool()> &woke)
{
    fake_clock::advance(STEP_MS);
    return settle(clients, woke);
}

/** Steps the fake clock until the client connects again, for at most `limit_ms` of fake time; true when it did. */
static bool reconnect(BlockClient &c, uint64_t limit_ms)
{
    const uint64_t end = fake_clock::now_ms() + limit_ms;
    while (!c.status.connected && fake_clock::now_ms() < end)
        step({&c}, [&] { return c.status.connected; });
    return scan_until({&c}, [&] { return c.status.connected; }, SERVICE_DEADLINE_MS);
}

/** True when any UNSUBSCRIBE the broker read on connection `conn` carried `filter`. */
static bool unsubscribed_on(const fake_mqtt::Broker &broker, size_t conn, const std::string &filter)
{
    for (const auto &u : broker.unsubscribes())
        if (u.connection == conn)
            for (const auto &f : u.filters)
                if (f == filter)
                    return true;
    return false;
}

/** TC66 / AC17 b2 (BR55): after a loss the client retries 1, 2, 4, 8 and 16 s, then every 30 s, each counted from the previous failure, and restores its subscription with no program action. */
static void reconnects_on_the_backoff_schedule_and_restores_subscriptions()
{
    std::printf("TC66: attempts at +1, +3, +7, +15, +31, +61 and +91 s, then plant/+/cmd receives again\n");
    fake_mqtt::Broker broker;
    broker.set_clock(&fake_clock::now_ms);
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/+/cmd", 1, &sub), "the subscription on plant/+/cmd becomes active");

    broker.refuse_connections(true);
    const uint64_t lost_at = fake_clock::now_ms();
    broker.drop_connections();
    CHECK(scan_until({&c}, [&] { return !c.status.connected && c.status.error; }, SERVICE_DEADLINE_MS),
          "MQTT_CLIENT reports the loss");
    CHECK(c.status.error_code == OPENPLC_MQTT_ERR_CONNECTION_LOST, "the loss is reported as CONNECTION_LOST (19)");

    const uint64_t back_at = lost_at + 90000;
    const uint64_t give_up_at = lost_at + 93000;
    bool reported_while_down = true;
    while (!c.status.connected && fake_clock::now_ms() < give_up_at)
    {
        if (fake_clock::now_ms() >= back_at)
            broker.refuse_connections(false);
        const size_t before = broker.attempt_times().size();
        if (step({&c}, [&] { return broker.attempt_times().size() > before; }))
            settle({&c}, [&] { return c.status.connected; });
        if (!c.status.connected && !(c.status.error && c.status.error_code != OPENPLC_MQTT_ERR_OK))
            reported_while_down = false;
    }
    CHECK(scan_until({&c}, [&] { return c.status.connected; }, SERVICE_DEADLINE_MS),
          "the client connects at the first attempt after the broker is back");

    const uint64_t expected[] = {1000, 3000, 7000, 15000, 31000, 61000, 91000};
    const size_t want = sizeof expected / sizeof expected[0];
    std::vector<uint64_t> times = broker.attempt_times();
    std::printf("  attempts after the loss, ms:");
    for (size_t i = 1; i < times.size(); ++i)
        std::printf(" %llu", static_cast<unsigned long long>(times[i] - lost_at));
    std::printf("\n");
    CHECK(times.size() == want + 1, "seven attempts follow the loss");
    bool on_schedule = times.size() == want + 1;
    for (size_t i = 0; on_schedule && i < want; ++i)
    {
        const long long off = static_cast<long long>(times[i + 1] - lost_at);
        const long long exp = static_cast<long long>(expected[i]);
        on_schedule = off >= exp - static_cast<long long>(STEP_MS) && off <= exp + static_cast<long long>(STEP_MS);
    }
    CHECK(on_schedule, "each attempt comes within 100 ms of 1, 3, 7, 15, 31, 61 and 91 s after the loss");
    CHECK(reported_while_down, "MQTT_CLIENT reports an error code on every scan until it connects");

    CHECK(scan_until({&c}, [&] { return subscribed_on(broker, 1, "plant/+/cmd"); }, SERVICE_DEADLINE_MS),
          "plant/+/cmd is subscribed again on the new connection, with no new subscribe_start");
    CHECK(scan_until({&c}, [&] { return sub_status(c.slot, sub).subscribed; }, SERVICE_DEADLINE_MS),
          "the same subscription reports SUBSCRIBED again");
    broker.publish_to(1, "plant/line2/cmd", "stop", 1, 1);
    Message m;
    bool read = scan_until({&c}, [&] { return pop(c.slot, sub, &m) == 1; }, SERVICE_DEADLINE_MS);
    CHECK(read && m.topic == "plant/line2/cmd" && m.payload == "stop",
          "\"stop\" on plant/line2/cmd is read through the original subscription");
    release(c);
}

enum class Ack
{
    Suback,
    Unsuback
};

/** TD25: a SUBACK or an UNSUBACK not received by 10 s of fake time ends the request with ACK_TIMEOUT (15); a timed-out subscribe is not restored. */
static void missing_ack_ends_with_ack_timeout(Ack ack)
{
    const bool sub_case = ack == Ack::Suback;
    std::printf("TD25: no %s within 10 s ends with ACK_TIMEOUT\n", sub_case ? "SUBACK" : "UNSUBACK");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t active = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", 1, &active), "plant/line1/cmd becomes active");

    uint8_t sub = 0;
    uint16_t job = 0;
    if (sub_case)
    {
        broker.withhold_suback(true);
        CHECK(subscribe(c, "plant/line2/cmd", 1, &sub) == OPENPLC_MQTT_ERR_OK, "subscribe_start answers OK");
        CHECK(scan_until({&c}, [&] { return subscribed_on(broker, 0, "plant/line2/cmd"); }, SERVICE_DEADLINE_MS),
              "the SUBSCRIBE reached the broker, which never answers it");
    }
    else
    {
        broker.withhold_unsuback(true);
        CHECK(unsubscribe(c, "plant/line1/cmd", &job) == OPENPLC_MQTT_ERR_OK, "unsubscribe_start answers OK");
        CHECK(scan_until({&c}, [&] { return unsubscribed_on(broker, 0, "plant/line1/cmd"); }, SERVICE_DEADLINE_MS),
              "the UNSUBSCRIBE reached the broker, which never answers it");
    }
    const uint64_t sent_at = fake_clock::now_ms();

    openplc_mqtt_err code = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_subscription_status sst{};
    openplc_mqtt_job_status js{};
    auto ended = [&]
    {
        if (sub_case)
        {
            sst = sub_status(c.slot, sub, &code);
            return code != OPENPLC_MQTT_ERR_OK || sst.subscribed;
        }
        openplc_mqtt_job_poll(c.slot, job, &js);
        code = js.error_code;
        return !js.busy;
    };
    bool early = false;
    while (fake_clock::now_ms() + STEP_MS < sent_at + ACK_TIMEOUT_MS)
    {
        step({&c}, nullptr);
        early = early || ended();
    }
    CHECK(!early, "the request is still pending 9.9 s after it was sent");
    bool timed_out = step({&c}, ended) || step({&c}, ended);

    CHECK(timed_out, "the request ends once 10 s pass with no acknowledgement");
    if (sub_case)
    {
        CHECK(code == OPENPLC_MQTT_ERR_ACK_TIMEOUT && sst.last_error_code == OPENPLC_MQTT_ERR_ACK_TIMEOUT,
              "MQTT_SUBSCRIBE reports ACK_TIMEOUT (15)");
        CHECK(!sst.subscribed, "the timed-out subscription is not active");

        broker.withhold_suback(false);
        broker.drop_connections();
        scan_until({&c}, [&] { return !c.status.connected; }, SERVICE_DEADLINE_MS);
        CHECK(reconnect(c, 2000), "the client connects again after the drop");
        CHECK(scan_until({&c}, [&] { return subscribed_on(broker, 1, "plant/line1/cmd"); }, SERVICE_DEADLINE_MS),
              "the active subscription is restored on the new connection");
        CHECK(!subscribed_on(broker, 1, "plant/line2/cmd"), "the timed-out subscribe is not restored");
    }
    else
    {
        CHECK(js.error && !js.done && js.error_code == OPENPLC_MQTT_ERR_ACK_TIMEOUT,
              "MQTT_UNSUBSCRIBE ends in error with ACK_TIMEOUT (15)");
    }
    release(c);
}

enum class LossCause
{
    BrokerDrops,
    ProgramDisables
};

/** TD25: a subscribe and an unsubscribe in flight when the connection drops or MQTT_CLIENT is disabled end with CONNECTION_LOST (19) and are not resent; after a drop the active subscription is restored. */
static void in_flight_requests_end_with_connection_lost(LossCause cause)
{
    const bool drop = cause == LossCause::BrokerDrops;
    std::printf("TD25: subscribe and unsubscribe in flight when %s end with CONNECTION_LOST\n",
                drop ? "the broker drops the connection" : "the program disables MQTT_CLIENT");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t active = 0;
    uint8_t leaving = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", 1, &active), "plant/line1/cmd becomes active");
    CHECK(subscribe_active(c, "plant/line3/cmd", 1, &leaving), "plant/line3/cmd becomes active");

    broker.withhold_suback(true);
    broker.withhold_unsuback(true);
    uint8_t pending = 0;
    uint16_t job = 0;
    CHECK(subscribe(c, "plant/line2/cmd", 1, &pending) == OPENPLC_MQTT_ERR_OK, "subscribe_start answers OK");
    CHECK(unsubscribe(c, "plant/line3/cmd", &job) == OPENPLC_MQTT_ERR_OK, "unsubscribe_start answers OK");
    CHECK(scan_until(
              {&c},
              [&]
              {
                  return subscribed_on(broker, 0, "plant/line2/cmd") && unsubscribed_on(broker, 0, "plant/line3/cmd");
              },
              SERVICE_DEADLINE_MS),
          "the SUBSCRIBE and the UNSUBSCRIBE reached the broker, which never answers them");

    const uint8_t slot = c.slot;
    if (drop)
        broker.drop_connections();
    else
        c.enable = false;

    openplc_mqtt_err sub_code = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_subscription_status sst{};
    openplc_mqtt_job_status js{};
    bool ended = scan_until(
        {&c},
        [&]
        {
            sst = sub_status(slot, pending, &sub_code);
            openplc_mqtt_job_poll(slot, job, &js);
            return sub_code != OPENPLC_MQTT_ERR_OK && !js.busy;
        },
        SERVICE_DEADLINE_MS);

    CHECK(ended, "both requests end with the fake clock still, long before the 10 s timeout");
    CHECK(sub_code == OPENPLC_MQTT_ERR_CONNECTION_LOST && sst.last_error_code == OPENPLC_MQTT_ERR_CONNECTION_LOST,
          "MQTT_SUBSCRIBE reports CONNECTION_LOST (19)");
    CHECK(!sst.subscribed, "the in-flight subscription is not active");
    CHECK(js.error && !js.done && js.error_code == OPENPLC_MQTT_ERR_CONNECTION_LOST,
          "MQTT_UNSUBSCRIBE ends in error with CONNECTION_LOST (19)");

    if (drop)
    {
        broker.withhold_suback(false);
        broker.withhold_unsuback(false);
        CHECK(reconnect(c, 2000), "the client connects again after the drop");
        CHECK(scan_until({&c}, [&] { return subscribed_on(broker, 1, "plant/line1/cmd"); }, SERVICE_DEADLINE_MS),
              "the active subscription is restored on the new connection");
        CHECK(scan_until({&c}, [&] { return sub_status(c.slot, active).subscribed; }, SERVICE_DEADLINE_MS),
              "the active subscription reports SUBSCRIBED again");
        CHECK(!subscribed_on(broker, 1, "plant/line2/cmd"), "the in-flight subscribe is not sent again");
        CHECK(!unsubscribed_on(broker, 1, "plant/line3/cmd"), "the in-flight unsubscribe is not sent again");
    }
    release(c);
}

int main()
{
    fake_clock::install();
    return run_cases(
        []
        {
            reconnects_on_the_backoff_schedule_and_restores_subscriptions();
            missing_ack_ends_with_ack_timeout(Ack::Suback);
            missing_ack_ends_with_ack_timeout(Ack::Unsuback);
            in_flight_requests_end_with_connection_lost(LossCause::BrokerDrops);
            in_flight_requests_end_with_connection_lost(LossCause::ProgramDisables);
        });
}
