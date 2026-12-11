// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host test: subscriptions on the network service, driven through the C1 calls
// MQTT_SUBSCRIBE and MQTT_UNSUBSCRIBE make, against a scripted broker on
// 127.0.0.1 that sends the client well-formed and malformed packets. Run it
// under the sanitizers with tests/host/run.sh --sanitize.

#include "mqtt_harness.h"

#include <cstdio>
#include <memory>
#include <string>
#include <vector>

/** Receive queue depth of one subscription on Runtime v4. */
static const int QUEUE_DEPTH = 16;

/** Largest payload Runtime v4 accepts, in bytes. */
static const size_t MAX_PAYLOAD = 1024;

/** Largest topic filter Runtime v4 accepts, in bytes. */
static const size_t MAX_FILTER = 254;

/** Connections and subscriptions per connection Runtime v4 holds. */
static const int MAX_CONNECTIONS = 16;
static const int MAX_SUBSCRIPTIONS = 16;

/** Scans for `ms` of real time with nothing to wait for, so the service can act on what it was sent. */
static void scan_for(std::vector<BlockClient *> clients, int ms)
{
    scan_until(clients, [] { return false; }, ms);
}

/** Pops `sub` while scanning until `count` messages arrived or the deadline passed; returns them oldest first. */
static std::vector<Message> receive(BlockClient &c, uint8_t sub, size_t count)
{
    std::vector<Message> got;
    scan_until(
        {&c},
        [&]
        {
            Message m;
            while (got.size() < count && pop(c.slot, sub, &m) == 1)
                got.push_back(m);
            return got.size() >= count;
        },
        SERVICE_DEADLINE_MS);
    return got;
}

/** TC56 / AC15 b2: a message on plant/line2/cmd reaches the plant/+/cmd subscription once, with its actual topic. */
static void wildcard_subscription_reads_payload_and_actual_topic()
{
    std::printf("TC56: plant/+/cmd hands over \"start\" from plant/line2/cmd once\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/+/cmd", 1, &sub), "the subscription on plant/+/cmd becomes active");
    auto subs = broker.subscribes();
    CHECK(subs.size() == 1 && subs[0].filters == std::vector<std::string>{"plant/+/cmd"} &&
              subs[0].qos == std::vector<uint8_t>{1},
          "one SUBSCRIBE carries plant/+/cmd at QoS 1");

    broker.publish_to(0, "plant/line2/cmd", "start", 1, 7);
    auto got = receive(c, sub, 1);

    CHECK(got.size() == 1, "one message is handed over");
    CHECK(!got.empty() && got[0].topic == "plant/line2/cmd", "TOPIC is the actual topic, not the filter");
    CHECK(!got.empty() && got[0].payload == "start", "PAYLOAD is \"start\"");
    CHECK(collect_for(c, sub, QUIET_MS).empty(), "the message is handed over for one call only");
    release(c);
}

/** BR52: + matches one level and # the rest; a topic no active subscription matches reaches no queue. */
static void only_matching_subscriptions_receive()
{
    std::printf("matching: + is one level, # is the rest, unmatched topics reach no queue\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t plus = 0;
    uint8_t hash = 0;
    CHECK(subscribe_active(c, "plant/+/cmd", 0, &plus), "plant/+/cmd becomes active");
    CHECK(subscribe_active(c, "plant/line1/#", 0, &hash), "plant/line1/# becomes active");

    broker.publish_to(0, "plant/line2/cmd", "a", 0);
    broker.publish_to(0, "plant/line1/x/y", "b", 0);
    broker.publish_to(0, "plant/a/b/cmd", "c", 0);
    broker.publish_to(0, "factory/line1/cmd", "d", 0);
    broker.publish_to(0, "plant/line3/cmd", "e", 0);
    auto on_plus = receive(c, plus, 2);
    auto on_hash = receive(c, hash, 1);
    auto more_plus = collect_for(c, plus, QUIET_MS);
    auto more_hash = collect_for(c, hash, QUIET_MS);

    CHECK(on_plus.size() == 2 && on_plus[0].topic == "plant/line2/cmd" && on_plus[0].payload == "a" &&
              on_plus[1].topic == "plant/line3/cmd" && on_plus[1].payload == "e",
          "plant/+/cmd receives plant/line2/cmd and plant/line3/cmd only");
    CHECK(on_hash.size() == 1 && on_hash[0].topic == "plant/line1/x/y" && on_hash[0].payload == "b",
          "plant/line1/# receives plant/line1/x/y only");
    CHECK(more_plus.empty() && more_hash.empty(), "plant/a/b/cmd and factory/line1/cmd reached no queue");
    release(c);
}

/** SUBACK failure: a SUBACK return code 0x80 ends the subscribe with SUBSCRIPTION_REFUSED (14) and leaves it inactive. */
static void suback_failure_reports_subscription_refused()
{
    std::printf("subscribe: SUBACK 0x80 reports SUBSCRIPTION_REFUSED\n");
    fake_mqtt::Broker broker;
    broker.set_suback_code(0x80);
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe(c, "plant/line1/cmd", 1, &sub) == OPENPLC_MQTT_ERR_OK, "subscribe_start answers OK");

    openplc_mqtt_err rc = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_subscription_status st{};
    bool ended = scan_until(
        {&c},
        [&]
        {
            st = sub_status(c.slot, sub, &rc);
            return rc != OPENPLC_MQTT_ERR_OK || st.subscribed;
        },
        SERVICE_DEADLINE_MS);

    CHECK(ended && rc == OPENPLC_MQTT_ERR_SUBSCRIPTION_REFUSED, "MQTT_SUBSCRIBE reports SUBSCRIPTION_REFUSED (14)");
    CHECK(st.last_error_code == OPENPLC_MQTT_ERR_SUBSCRIPTION_REFUSED,
          "the subscription's last error code is SUBSCRIPTION_REFUSED");
    CHECK(!st.subscribed, "the refused subscription is not active");
    release(c);
}

enum class ShortBuffer
{
    Topic,
    Payload
};

/** SEC03 receive_pop: a message larger than the caller's topic or payload buffer is dropped with -TOO_LONG, and nothing is written past either capacity. */
static void receive_pop_never_writes_past_the_capacities(ShortBuffer which)
{
    const bool short_topic = which == ShortBuffer::Topic;
    std::printf("receive_pop: a %s buffer too small drops the message with TOO_LONG and writes nothing past it\n",
                short_topic ? "topic" : "payload");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/line2/cmd", 0, &sub), "the subscription on plant/line2/cmd becomes active");
    broker.publish_to(0, "plant/line2/cmd", "start-the-line", 0);

    const size_t topic_cap = short_topic ? 8 : 64;
    const size_t payload_cap = short_topic ? 64 : 4;
    const size_t guard = 16;
    const uint8_t fill = 0xA5;
    std::vector<char> topic(topic_cap + guard, static_cast<char>(fill));
    std::vector<uint8_t> payload(payload_cap + guard, fill);
    size_t topic_len = 0;
    size_t payload_len = 0;
    int r = 0;
    scan_until(
        {&c},
        [&]
        {
            r = openplc_mqtt_receive_pop(c.slot, sub, topic.data(), topic_cap, &topic_len, payload.data(), payload_cap,
                                         &payload_len);
            return r != 0;
        },
        SERVICE_DEADLINE_MS);

    CHECK(r == -static_cast<int>(OPENPLC_MQTT_ERR_TOO_LONG), "receive_pop returns -TOO_LONG (-11)");
    bool untouched = true;
    for (size_t i = topic_cap; i < topic.size(); ++i)
        untouched = untouched && static_cast<uint8_t>(topic[i]) == fill;
    for (size_t i = payload_cap; i < payload.size(); ++i)
        untouched = untouched && payload[i] == fill;
    CHECK(untouched, "no byte past either capacity was written");
    broker.publish_to(0, "plant/line2/cmd", "next", 0);
    auto got = receive(c, sub, 1);
    CHECK(got.size() == 1 && got[0].payload == "next", "the message that did not fit was dropped, the next one follows");
    release(c);
}

/** TC57 row 1 / AC15 b3 (also AS-RT-01's 1,025-byte row): a 1,025-byte payload is refused with TOO_LONG, never stored, and the connection stays open. */
static void over_long_message_is_refused_never_cut()
{
    std::printf("TC57: a 1,025-byte message is refused with TOO_LONG; 1,024 bytes still arrive whole\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", 1, &sub), "the subscription on plant/line1/cmd becomes active");

    broker.publish_to(0, "plant/line1/cmd", std::string(MAX_PAYLOAD + 1, 'x'), 1, 1);
    openplc_mqtt_err rc = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_subscription_status st{};
    bool refused = scan_until(
        {&c},
        [&]
        {
            st = sub_status(c.slot, sub, &rc);
            return rc != OPENPLC_MQTT_ERR_OK;
        },
        SERVICE_DEADLINE_MS);

    CHECK(refused && rc == OPENPLC_MQTT_ERR_TOO_LONG, "MQTT_SUBSCRIBE reports TOO_LONG (11)");
    CHECK(st.last_error_code == OPENPLC_MQTT_ERR_TOO_LONG, "the subscription's last error code is TOO_LONG");
    CHECK(collect_for(c, sub, QUIET_MS).empty(),
          "the program reads no message: nothing was stored, not even a cut part");

    broker.publish_to(0, "plant/line1/cmd", std::string(MAX_PAYLOAD, 'y'), 1, 2);
    auto got = receive(c, sub, 1);
    CHECK(got.size() == 1 && got[0].payload == std::string(MAX_PAYLOAD, 'y'),
          "a 1,024-byte message on the same connection arrives whole");
    CHECK(c.status.connected && !broker.closed(0) && broker.connection_count() == 1, "the connection stayed open");
    release(c);
}

/** AC15 b3 (BR46): two 1,025-byte messages in one hold are each reported by one poll (11, OK, 11, OK); a 1,024-byte message then arrives whole. */
static void every_over_long_message_of_a_hold_is_reported_once()
{
    std::printf("TC57: two 1,025-byte messages in one hold give TOO_LONG, OK, TOO_LONG, OK; 1,024 bytes then arrive\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", 1, &sub), "the subscription on plant/line1/cmd becomes active");
    auto first_report = [&](openplc_mqtt_err *rc)
    {
        return scan_until(
            {&c},
            [&]
            {
                sub_status(c.slot, sub, rc);
                return *rc != OPENPLC_MQTT_ERR_OK;
            },
            SERVICE_DEADLINE_MS);
    };

    broker.publish_to(0, "plant/line1/cmd", std::string(MAX_PAYLOAD + 1, 'x'), 1, 1);
    openplc_mqtt_err first = OPENPLC_MQTT_ERR_OK;
    CHECK(first_report(&first) && first == OPENPLC_MQTT_ERR_TOO_LONG, "the first over-long message is reported: 11");
    openplc_mqtt_err after_first = OPENPLC_MQTT_ERR_INVALID_INPUT;
    auto st = sub_status(c.slot, sub, &after_first);
    std::printf("  the poll after the first report returned %d\n", static_cast<int>(after_first));
    CHECK(after_first == OPENPLC_MQTT_ERR_OK && st.last_error_code == OPENPLC_MQTT_ERR_OK && st.subscribed,
          "the next poll answers OK with SUBSCRIBED TRUE: TOO_LONG is reported once, not latched");

    broker.publish_to(0, "plant/line1/cmd", std::string(MAX_PAYLOAD + 1, 'z'), 1, 2);
    openplc_mqtt_err second = OPENPLC_MQTT_ERR_OK;
    CHECK(first_report(&second) && second == OPENPLC_MQTT_ERR_TOO_LONG,
          "the second over-long message of the same hold is reported: 11");
    openplc_mqtt_err after_second = OPENPLC_MQTT_ERR_INVALID_INPUT;
    st = sub_status(c.slot, sub, &after_second);
    CHECK(after_second == OPENPLC_MQTT_ERR_OK && st.subscribed, "the poll after the second report answers OK");

    broker.publish_to(0, "plant/line1/cmd", std::string(MAX_PAYLOAD, 'y'), 1, 3);
    auto got = receive(c, sub, 1);
    CHECK(got.size() == 1 && got[0].payload == std::string(MAX_PAYLOAD, 'y'),
          "a 1,024-byte message then arrives whole");
    release(c);
}

/** F-P14-1 / AC15 b3 (BR46): a 1,025-byte message then 17 short ones before any poll give 11 with LOST_COUNT 1, then OK; m1..m16 are read whole: the overflow does not replace the pending TOO_LONG. */
static void overflow_keeps_a_pending_too_long()
{
    std::printf("TC57+TC58: a 1,025-byte message then 17 short ones give TOO_LONG with LOST_COUNT 1, then OK\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    uint8_t barrier = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", 1, &sub), "the subscription on plant/line1/cmd becomes active");
    CHECK(subscribe_active(c, "plant/line2/cmd", 0, &barrier), "the barrier subscription becomes active");

    broker.publish_to(0, "plant/line1/cmd", std::string(MAX_PAYLOAD + 1, 'x'), 1, 1);
    const int shorts = QUEUE_DEPTH + 1;
    for (int i = 1; i <= shorts; ++i)
        broker.publish_to(0, "plant/line1/cmd", "m" + std::to_string(i), 1, static_cast<uint16_t>(i + 1));
    broker.publish_to(0, "plant/line2/cmd", "barrier", 0);
    auto handled = receive(c, barrier, 1);
    CHECK(handled.size() == 1 && handled[0].payload == "barrier",
          "the barrier after the burst arrives, so the service handled the burst before the first poll");

    openplc_mqtt_err first = OPENPLC_MQTT_ERR_INVALID_INPUT;
    auto st = sub_status(c.slot, sub, &first);
    std::printf("  the first poll returned %d with LOST_COUNT %u\n", static_cast<int>(first),
                static_cast<unsigned>(st.lost_count));
    CHECK(first == OPENPLC_MQTT_ERR_TOO_LONG && st.lost_count == 1,
          "the first poll answers TOO_LONG (11) with LOST_COUNT 1: the overflow did not replace the pending 11");
    openplc_mqtt_err second = OPENPLC_MQTT_ERR_INVALID_INPUT;
    st = sub_status(c.slot, sub, &second);
    std::printf("  the next poll returned %d\n", static_cast<int>(second));
    CHECK(second == OPENPLC_MQTT_ERR_OK && st.lost_count == 1 && st.subscribed,
          "the next poll answers OK, LOST_COUNT stays 1 and SUBSCRIBED stays TRUE");

    auto got = receive(c, sub, static_cast<size_t>(QUEUE_DEPTH));
    for (const Message &m : collect_for(c, sub, QUIET_MS))
        got.push_back(m);
    bool in_order = got.size() == static_cast<size_t>(QUEUE_DEPTH);
    for (size_t i = 0; in_order && i < got.size(); ++i)
        in_order = got[i].topic == "plant/line1/cmd" && got[i].payload == "m" + std::to_string(i + 1);
    CHECK(in_order, "the program reads m1 to m16 whole, in order, and nothing more");
    release(c);
}

enum class LongTopic
{
    FitsTheBuffer,
    OverTheBuffer
};

/** AC15 b3 (BR46): a topic over 254 bytes is refused with TOO_LONG, never stored, still acknowledged at QoS 1, and the connection stays open; it reaches the matching subscriptions when it fits the 2,048-byte incoming buffer, every wildcard subscription when it does not, never an exact filter. */
static void over_long_topic_is_refused_never_dropped_silently(LongTopic size)
{
    const bool fits = size == LongTopic::FitsTheBuffer;
    const std::string topic = "plant/" + std::string(fits ? 290 : 2990, 'a') + "/cmd";
    std::printf("too long: a %zu-byte topic, %s the incoming buffer, is refused with TOO_LONG\n", topic.size(),
                fits ? "within" : "over");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t matching = 0;
    uint8_t other_wildcard = 0;
    uint8_t exact = 0;
    const std::string other_filter = fits ? "plant/+/state" : "other/#";
    CHECK(subscribe_active(c, "plant/+/cmd", 1, &matching), "plant/+/cmd becomes active");
    CHECK(subscribe_active(c, other_filter, 1, &other_wildcard), "the other wildcard subscription becomes active");
    CHECK(subscribe_active(c, "factory/line1/cmd", 1, &exact), "factory/line1/cmd becomes active");

    broker.publish_to(0, topic, "x", 1, 5);
    broker.publish_to(0, "factory/line1/cmd", "barrier", 0);
    auto barrier = receive(c, exact, 1);
    CHECK(barrier.size() == 1 && barrier[0].payload == "barrier", "the message after it is still delivered");

    openplc_mqtt_err matching_rc = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_err other_rc = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_err exact_rc = OPENPLC_MQTT_ERR_OK;
    auto matching_st = sub_status(c.slot, matching, &matching_rc);
    sub_status(c.slot, other_wildcard, &other_rc);
    sub_status(c.slot, exact, &exact_rc);
    CHECK(matching_rc == OPENPLC_MQTT_ERR_TOO_LONG && matching_st.last_error_code == OPENPLC_MQTT_ERR_TOO_LONG,
          "plant/+/cmd, which matches the topic, reports TOO_LONG (11)");
    if (fits)
        CHECK(other_rc != OPENPLC_MQTT_ERR_TOO_LONG, "plant/+/state, which does not match, reports nothing");
    else
        CHECK(other_rc == OPENPLC_MQTT_ERR_TOO_LONG, "other/#, a wildcard filter, reports TOO_LONG (11)");
    CHECK(exact_rc != OPENPLC_MQTT_ERR_TOO_LONG, "the exact filter factory/line1/cmd never reports it");
    CHECK(collect_for(c, matching, QUIET_MS).empty() && collect_for(c, other_wildcard, QUIET_MS).empty(),
          "the message was never stored");
    auto acked = [&]
    {
        for (const auto &p : broker.packets(0))
            if (p.type == fake_mqtt::PUBACK && p.body.size() == 2 && p.body[0] == 0 && p.body[1] == 5)
                return true;
        return false;
    };
    CHECK(scan_until({&c}, acked, SERVICE_DEADLINE_MS), "the QoS 1 message got its PUBACK");
    CHECK(c.status.connected && !broker.closed(0) && broker.connection_count() == 1, "the connection stayed open");
    release(c);
}

/** TC58 / AC15 b3 (BR46): with no reads, D + 4 messages leave m1..mD queued, 4 lost and QUEUE_OVERFLOW; at QoS 1 each is still acknowledged. */
static void full_queue_refuses_and_counts(uint8_t qos)
{
    std::printf("TC58: 20 messages at QoS %u into a queue of 16 leave m1..m16, LOST_COUNT 4, QUEUE_OVERFLOW\n", qos);
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", qos, &sub), "the subscription on plant/line1/cmd becomes active");

    const int sent = QUEUE_DEPTH + 4;
    for (int i = 1; i <= sent; ++i)
        broker.publish_to(0, "plant/line1/cmd", "m" + std::to_string(i), qos, static_cast<uint16_t>(i));
    openplc_mqtt_err rc = OPENPLC_MQTT_ERR_OK;
    openplc_mqtt_subscription_status st{};
    scan_until(
        {&c},
        [&]
        {
            st = sub_status(c.slot, sub, &rc);
            return st.lost_count >= 4;
        },
        SERVICE_DEADLINE_MS);

    CHECK(st.lost_count == 4, "LOST_COUNT is 4");
    CHECK(rc == OPENPLC_MQTT_ERR_QUEUE_OVERFLOW && st.last_error_code == OPENPLC_MQTT_ERR_QUEUE_OVERFLOW,
          "MQTT_SUBSCRIBE reports QUEUE_OVERFLOW (12)");
    auto got = receive(c, sub, static_cast<size_t>(QUEUE_DEPTH));
    for (const Message &m : collect_for(c, sub, QUIET_MS))
        got.push_back(m);
    bool in_order = got.size() == static_cast<size_t>(QUEUE_DEPTH);
    for (size_t i = 0; in_order && i < got.size(); ++i)
        in_order = got[i].payload == "m" + std::to_string(i + 1);
    CHECK(in_order, "the program reads m1 to m16, in order, and nothing more");
    if (qos == 1)
    {
        auto acked = [&]
        {
            size_t n = 0;
            for (const auto &p : broker.packets(0))
                if (p.type == fake_mqtt::PUBACK)
                    n++;
            return n;
        };
        CHECK(scan_until({&c}, [&] { return acked() >= static_cast<size_t>(sent); }, SERVICE_DEADLINE_MS),
              "every message, the 4 refused ones included, got its PUBACK");
    }
    release(c);
}

/** TC65 row 1 / AC17 b1 (BR50): with 16 connections active, the 17th MQTT_CLIENT ends with LIMIT_REACHED and the 16 stay connected. */
static void seventeenth_connection_gets_the_limit_code()
{
    std::printf("TC65: the 17th connection reports LIMIT_REACHED, the other 16 stay connected\n");
    fake_mqtt::Broker broker;
    std::vector<std::unique_ptr<BlockClient>> held;
    std::vector<BlockClient *> clients;
    for (int i = 1; i <= MAX_CONNECTIONS; ++i)
    {
        held.push_back(std::make_unique<BlockClient>(broker.port()));
        held.back()->client_id = "limit-" + std::to_string(i);
        clients.push_back(held.back().get());
    }
    auto all_connected = [&]
    {
        for (BlockClient *c : clients)
            if (!c->status.connected)
                return false;
        return true;
    };
    CHECK(scan_until(clients, all_connected, SERVICE_DEADLINE_MS), "16 clients connect");

    BlockClient extra(broker.port());
    extra.client_id = "limit-17";
    bool refused = scan_until({&extra}, [&] { return extra.status.error; }, SERVICE_DEADLINE_MS);
    clients.push_back(&extra);
    scan_for(clients, 200);
    clients.pop_back();

    CHECK(refused && extra.status.error_code == OPENPLC_MQTT_ERR_LIMIT_REACHED,
          "the 17th MQTT_CLIENT reports LIMIT_REACHED (13)");
    CHECK(extra.slot == 0 && !extra.status.connected, "the 17th holds no slot and is not connected");
    CHECK(all_connected(), "the 16 others stay connected");
    CHECK(broker.connects().size() == static_cast<size_t>(MAX_CONNECTIONS), "the 17th never reached the broker");
    release(extra);
    for (BlockClient *c : clients)
        release(*c);
}

/** TC65 row 2 / AC17 b1 (BR50): with 16 subscriptions active on one connection, the 17th ends with LIMIT_REACHED and the 16 stay subscribed. */
static void seventeenth_subscription_gets_the_limit_code()
{
    std::printf("TC65: the 17th subscription on one connection reports LIMIT_REACHED, the other 16 stay active\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    std::vector<uint8_t> subs(MAX_SUBSCRIPTIONS, 0);
    bool all_active = true;
    for (int i = 0; i < MAX_SUBSCRIPTIONS; ++i)
        all_active = subscribe_active(c, "plant/s" + std::to_string(i + 1) + "/cmd", 0, &subs[i]) && all_active;
    CHECK(all_active, "16 subscriptions become active");

    uint8_t extra = 0;
    openplc_mqtt_err rc = subscribe(c, "plant/s17/cmd", 0, &extra);
    scan_for({&c}, 200);

    CHECK(rc == OPENPLC_MQTT_ERR_LIMIT_REACHED, "the 17th subscribe_start answers LIMIT_REACHED (13)");
    bool still = true;
    for (uint8_t s : subs)
        still = still && sub_status(c.slot, s).subscribed;
    CHECK(still, "the 16 others stay subscribed");
    CHECK(!subscribed_on(broker, 0, "plant/s17/cmd"), "the 17th filter never reached the broker");
    release(c);
}

/** Unsubscribe: the job sends UNSUBSCRIBE, ends DONE on the UNSUBACK, and the dropped filter's messages reach no queue. */
static void unsubscribe_drops_the_subscription()
{
    std::printf("unsubscribe: UNSUBSCRIBE, DONE, SUBSCRIBED FALSE and no more messages\n");
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t dropped = 0;
    uint8_t kept = 0;
    CHECK(subscribe_active(c, "plant/line1/cmd", 1, &dropped), "plant/line1/cmd becomes active");
    CHECK(subscribe_active(c, "plant/line2/cmd", 0, &kept), "plant/line2/cmd becomes active");

    uint16_t job = 0;
    CHECK(unsubscribe(c, "plant/line1/cmd", &job) == OPENPLC_MQTT_ERR_OK, "unsubscribe_start answers OK");
    openplc_mqtt_job_status js{};
    scan_until(
        {&c},
        [&]
        {
            openplc_mqtt_job_poll(c.slot, job, &js);
            return !js.busy;
        },
        SERVICE_DEADLINE_MS);

    CHECK(js.done && !js.error, "the job ends DONE on the UNSUBACK");
    auto unsubs = broker.unsubscribes();
    CHECK(unsubs.size() == 1 && unsubs[0].filters == std::vector<std::string>{"plant/line1/cmd"},
          "one UNSUBSCRIBE carries plant/line1/cmd");
    CHECK(!sub_status(c.slot, dropped).subscribed, "the dropped subscription reports SUBSCRIBED FALSE");
    broker.publish_to(0, "plant/line1/cmd", "after", 0);
    broker.publish_to(0, "plant/line2/cmd", "barrier", 0);
    CHECK(receive(c, kept, 1).size() == 1, "the kept subscription still receives");
    CHECK(collect_for(c, dropped, QUIET_MS).empty(), "no message reaches the dropped subscription");
    release(c);
}

/** Scans `c` until client_poll answered BUSY on 20 scans in a row, so the service thread is held inside its slot. */
static bool held_by_service(BlockClient &c)
{
    int in_a_row = 0;
    return scan_until(
        {&c},
        [&]
        {
            in_a_row = c.status.busy ? in_a_row + 1 : 0;
            return in_a_row >= 20;
        },
        SERVICE_DEADLINE_MS);
}

/** F-P12-2 / AC17 b1: after an unsubscribe ended the subscription, a one-scan disable whose re-enable lands on another slot ends it with CONNECTION_LOST (19) on its old handle, and the same filter subscribes again on the new slot. */
static void disable_after_unsubscribe_ends_the_old_handle_with_connection_lost()
{
    std::printf("unsubscribe then disable: the old handle answers CONNECTION_LOST once its slot closes, even on "
                "another slot\n");
    const std::string filter = "plant/line1/cmd";
    fake_mqtt::Broker broker;
    BlockClient holder(broker.port());
    holder.client_id = "hold-plc";
    BlockClient c(broker.port());
    CHECK(connect(holder), "the holding client connects");
    CHECK(connect(c), "the client connects");
    const uint8_t s1 = c.slot;
    uint8_t sub = 0;
    CHECK(subscribe_active(c, filter, 1, &sub), "plant/line1/cmd becomes active on s1");

    uint16_t job = 0;
    CHECK(unsubscribe(c, filter, &job) == OPENPLC_MQTT_ERR_OK, "unsubscribe_start answers OK");
    openplc_mqtt_job_status js{};
    scan_until(
        {&c},
        [&]
        {
            openplc_mqtt_job_poll(c.slot, job, &js);
            return !js.busy;
        },
        SERVICE_DEADLINE_MS);
    CHECK(js.done && !js.error, "the job ends DONE on the UNSUBACK");
    openplc_mqtt_err before_rc = OPENPLC_MQTT_ERR_INVALID_INPUT;
    auto before = sub_status(s1, sub, &before_rc);
    CHECK(before_rc == OPENPLC_MQTT_ERR_OK && !before.subscribed,
          "after the UNSUBACK the old handle answers OK with SUBSCRIBED FALSE");

    mqtt_service_test_hold_slot(holder.slot, true);
    CHECK(held_by_service(holder), "the service thread is held inside the holding client's slot");
    c.enable = false;
    c.scan();
    c.enable = true;
    c.scan();
    const uint8_t s2 = c.slot;
    mqtt_service_test_hold_slot(holder.slot, false);
    CHECK(s2 != 0 && s2 != s1, "the re-enable on the next scan lands on another slot");

    openplc_mqtt_err old_rc = OPENPLC_MQTT_ERR_OK;
    scan_until(
        {&c},
        [&]
        {
            sub_status(s1, sub, &old_rc);
            return old_rc != OPENPLC_MQTT_ERR_OK;
        },
        SERVICE_DEADLINE_MS);
    std::printf("  subscription_poll(s1, old handle) returned %d after s1 closed\n", static_cast<int>(old_rc));
    CHECK(old_rc == OPENPLC_MQTT_ERR_CONNECTION_LOST,
          "once s1 closed, subscription_poll(s1, old handle) answers CONNECTION_LOST (19)");

    CHECK(connect(c), "the client connects on s2");
    uint8_t again = 0;
    CHECK(subscribe_active(c, filter, 1, &again), "subscribe_start of the same filter on s2 becomes active");
    CHECK(subscribed_on(broker, 2, filter), "the SUBSCRIBE went out on the new connection");
    release(c);
    release(holder);
}

enum class FilterCall
{
    Subscribe,
    Unsubscribe
};

/** A well-formed filter plant/aaa...a of `length` bytes. */
static std::string filter_of(size_t length)
{
    return "plant/" + std::string(length - 6, 'a');
}

/** True when any UNSUBSCRIBE the broker read carried `filter`. */
static bool unsubscribed_on(const fake_mqtt::Broker &broker, const std::string &filter)
{
    for (const auto &u : broker.unsubscribes())
        for (const auto &f : u.filters)
            if (f == filter)
                return true;
    return false;
}

/** AC15 b3 / AC14 b3 (BR46): a 255-byte TOPIC_FILTER is refused with TOO_LONG (11) at once and never sent; a 254-byte one is accepted and sent whole. */
static void over_long_filter_is_refused_never_sent(FilterCall call)
{
    const bool sub_call = call == FilterCall::Subscribe;
    const char *name = sub_call ? "subscribe_start" : "unsubscribe_start";
    std::printf("too long: %s with a 255-byte filter answers TOO_LONG and sends nothing; 254 bytes are accepted\n",
                name);
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    const std::string over = filter_of(MAX_FILTER + 1);
    const std::string at_limit = filter_of(MAX_FILTER);
    uint8_t sub = 0;
    uint16_t job = 0;

    openplc_mqtt_err over_rc = sub_call ? subscribe(c, over, 1, &sub) : unsubscribe(c, over, &job);
    std::printf("  %s with %zu bytes returned %d\n", name, over.size(), static_cast<int>(over_rc));
    CHECK(over_rc == OPENPLC_MQTT_ERR_TOO_LONG, "the 255-byte filter answers TOO_LONG (11) at once");

    openplc_mqtt_err limit_rc = sub_call ? subscribe(c, at_limit, 1, &sub) : unsubscribe(c, at_limit, &job);
    CHECK(limit_rc == OPENPLC_MQTT_ERR_OK, "the 254-byte filter answers OK");
    bool sent = scan_until(
        {&c}, [&] { return sub_call ? subscribed_on(broker, 0, at_limit) : unsubscribed_on(broker, at_limit); },
        SERVICE_DEADLINE_MS);
    CHECK(sent, "the 254-byte filter reaches the broker whole");
    size_t packets = sub_call ? broker.subscribes().size() : broker.unsubscribes().size();
    CHECK(packets == 1, "the broker received only the 254-byte filter: the refused one was never sent");
    release(c);
}

enum class Malformed
{
    LengthPastData,
    TopicPastEnd,
    FiveByteLength,
    WildcardTopic,
    SecondConnack,
    WrongTypeForState,
    InvalidQos
};

/** The bytes the attacker's broker sends for each malformed case, and its name. */
static std::vector<uint8_t> malformed_bytes(Malformed kind, const char **name)
{
    const std::string topic = "plant/line1/cmd";
    std::vector<uint8_t> topic_field = {0x00, static_cast<uint8_t>(topic.size())};
    topic_field.insert(topic_field.end(), topic.begin(), topic.end());
    switch (kind)
    {
    case Malformed::LengthPastData:
    {
        *name = "a PUBLISH whose remaining length is 10 bytes more than the bytes that follow";
        std::vector<uint8_t> pkt = {0x30, static_cast<uint8_t>(topic_field.size() + 3 + 10)};
        pkt.insert(pkt.end(), topic_field.begin(), topic_field.end());
        pkt.insert(pkt.end(), {'a', 'b', 'c'});
        return pkt;
    }
    case Malformed::TopicPastEnd:
    {
        *name = "a PUBLISH whose topic length field runs 1 byte past the end of the packet";
        std::vector<uint8_t> pkt = {0x30, static_cast<uint8_t>(topic_field.size() - 1)};
        pkt.insert(pkt.end(), topic_field.begin(), topic_field.end() - 1);
        return pkt;
    }
    case Malformed::FiveByteLength:
        *name = "a PUBLISH whose remaining-length field is encoded in 5 bytes";
        return {0x30, 0x80, 0x80, 0x80, 0x80, 0x01, 0x00, 0x01, 'x'};
    case Malformed::WildcardTopic:
        *name = "a PUBLISH on the topic plant/#/cmd, which contains a wildcard";
        return fake_mqtt::encode_publish("plant/#/cmd", "x", 0, 0);
    case Malformed::SecondConnack:
        *name = "a second CONNACK after the connection was accepted";
        return {0x20, 0x02, 0x00, 0x00};
    case Malformed::WrongTypeForState:
        *name = "a PINGREQ, a packet only a client sends";
        return {0xC0, 0x00};
    case Malformed::InvalidQos:
    {
        *name = "a PUBLISH with QoS 3";
        std::vector<uint8_t> pkt = {0x36, static_cast<uint8_t>(topic_field.size() + 2 + 1)};
        pkt.insert(pkt.end(), topic_field.begin(), topic_field.end());
        pkt.insert(pkt.end(), {0x00, 0x01, 'x'});
        return pkt;
    }
    }
    return {};
}

/** AS-RT-01 / SEC03: each malformed packet from the broker closes the connection with PROTOCOL_VIOLATION and queues nothing; the sanitizer run reports no error. Row 1 is a PUBLISH 10 bytes short followed by the broker's half-close (FIN mid-packet). */
static void malformed_packet_closes_with_protocol_violation(Malformed kind)
{
    const char *name = "";
    std::vector<uint8_t> bytes = malformed_bytes(kind, &name);
    std::printf("AS-RT-01: %s\n", name);
    fake_mqtt::Broker broker;
    BlockClient c(broker.port());
    CHECK(connect(c), "the client connects");
    uint8_t sub = 0;
    CHECK(subscribe_active(c, "plant/+/cmd", 1, &sub), "the subscription on plant/+/cmd becomes active");

    broker.send_raw(0, bytes);
    if (kind == Malformed::LengthPastData)
        broker.half_close(0);
    bool violated = scan_until(
        {&c}, [&] { return c.status.error && c.status.error_code == OPENPLC_MQTT_ERR_PROTOCOL_VIOLATION; },
        SERVICE_DEADLINE_MS);

    CHECK(violated, "MQTT_CLIENT reports PROTOCOL_VIOLATION (16)");
    CHECK(scan_until({&c}, [&] { return broker.closed(0); }, SERVICE_DEADLINE_MS), "the connection is closed");
    CHECK(collect_for(c, sub, QUIET_MS).empty(), "no subscription queue gained a message");
    release(c);
}

int main()
{
    return run_cases(
        []
        {
            wildcard_subscription_reads_payload_and_actual_topic();
            only_matching_subscriptions_receive();
            over_long_message_is_refused_never_cut();
            every_over_long_message_of_a_hold_is_reported_once();
            overflow_keeps_a_pending_too_long();
            over_long_topic_is_refused_never_dropped_silently(LongTopic::FitsTheBuffer);
            over_long_topic_is_refused_never_dropped_silently(LongTopic::OverTheBuffer);
            full_queue_refuses_and_counts(0);
            full_queue_refuses_and_counts(1);
            seventeenth_connection_gets_the_limit_code();
            seventeenth_subscription_gets_the_limit_code();
            unsubscribe_drops_the_subscription();
            disable_after_unsubscribe_ends_the_old_handle_with_connection_lost();
            over_long_filter_is_refused_never_sent(FilterCall::Subscribe);
            over_long_filter_is_refused_never_sent(FilterCall::Unsubscribe);
            suback_failure_reports_subscription_refused();
            receive_pop_never_writes_past_the_capacities(ShortBuffer::Topic);
            receive_pop_never_writes_past_the_capacities(ShortBuffer::Payload);
            malformed_packet_closes_with_protocol_violation(Malformed::LengthPastData);
            malformed_packet_closes_with_protocol_violation(Malformed::TopicPastEnd);
            malformed_packet_closes_with_protocol_violation(Malformed::FiveByteLength);
            malformed_packet_closes_with_protocol_violation(Malformed::WildcardTopic);
            malformed_packet_closes_with_protocol_violation(Malformed::SecondConnack);
            malformed_packet_closes_with_protocol_violation(Malformed::WrongTypeForState);
            malformed_packet_closes_with_protocol_violation(Malformed::InvalidQos);
        });
}
