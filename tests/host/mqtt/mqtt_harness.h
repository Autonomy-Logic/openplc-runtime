// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Shared harness of the MQTT host tests: the CHECK counter, the captured log,
// one MQTT_CLIENT as a program holds it, the scan loop, the subscription calls
// and the service start and stop around the cases. Each test executable is one
// translation unit, so the log functions defined here link once. Test tooling
// only; it has no tests of its own.

#ifndef MQTT_HARNESS_H
#define MQTT_HARNESS_H

#include "fake_broker.h"
#include "include/openplc_mqtt.h"
#include "include/openplc_mqtt_bind.h"
#include "mqtt/mqtt_service.h"
#include "utils/log.h"

#include <chrono>
#include <cstdarg>
#include <cstdint>
#include <cstdio>
#include <functional>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

inline int g_failures = 0;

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
inline const int SERVICE_DEADLINE_MS = 5000;

inline std::mutex g_log_mu;
inline std::vector<std::string> g_log;

inline void capture(const char *fmt, va_list ap)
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

inline std::vector<std::string> log_lines()
{
    std::lock_guard<std::mutex> g(g_log_mu);
    return g_log;
}

inline void clear_log()
{
    std::lock_guard<std::mutex> g(g_log_mu);
    g_log.clear();
}

/** One MQTT_CLIENT instance as a program holds it: its inputs, its slot and its last status. */
struct BlockClient
{
    explicit BlockClient(uint16_t port) : port(port) {}

    std::string broker = "127.0.0.1";
    uint16_t port;
    std::string client_id = "line1-plc";
    std::string username;
    std::string password;
    bool tls = false;
    std::string ca_cert;
    std::string client_cert;
    std::string client_key;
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
        cfg.tls = tls;
        cfg.ca_cert_name = ca_cert.empty() ? nullptr : ca_cert.data();
        cfg.ca_cert_name_len = ca_cert.size();
        cfg.client_cert_name = client_cert.empty() ? nullptr : client_cert.data();
        cfg.client_cert_name_len = client_cert.size();
        cfg.client_key = client_key.empty() ? nullptr : client_key.data();
        cfg.client_key_len = client_key.size();
        cfg.keep_alive_ms = 30000;
        cfg.connect_timeout_ms = 10000;
        openplc_mqtt_client_poll(&slot, &cfg, enable, &status);
    }
};

/** Runs 1 ms scans of every client until `done` holds or `deadline_ms` passes; true when it held. */
inline bool scan_until(std::vector<BlockClient *> clients, const std::function<bool()> &done, int deadline_ms)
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
inline void release(BlockClient &c)
{
    c.enable = false;
    scan_until({&c}, [&] { return c.slot == 0; }, SERVICE_DEADLINE_MS);
}

inline bool connect(BlockClient &c)
{
    return scan_until({&c}, [&] { return c.status.connected; }, SERVICE_DEADLINE_MS);
}

/** One message handed over by receive_pop. */
struct Message
{
    std::string topic;
    std::string payload;
};

inline openplc_mqtt_err subscribe(const BlockClient &c, const std::string &filter, uint8_t qos, uint8_t *sub)
{
    return openplc_mqtt_subscribe_start(c.slot, filter.data(), filter.size(), qos, sub);
}

inline openplc_mqtt_err unsubscribe(const BlockClient &c, const std::string &filter, uint16_t *job)
{
    return openplc_mqtt_unsubscribe_start(c.slot, filter.data(), filter.size(), job);
}

/** The subscription's status, with the call's return code in `rc` when given. */
inline openplc_mqtt_subscription_status sub_status(uint8_t slot, uint8_t sub, openplc_mqtt_err *rc = nullptr)
{
    openplc_mqtt_subscription_status st{};
    openplc_mqtt_err r = openplc_mqtt_subscription_poll(slot, sub, &st);
    if (rc)
        *rc = r;
    return st;
}

/** Subscribes and scans until the broker's SUBACK made the subscription active; true when it did. */
inline bool subscribe_active(BlockClient &c, const std::string &filter, uint8_t qos, uint8_t *sub)
{
    if (subscribe(c, filter, qos, sub) != OPENPLC_MQTT_ERR_OK)
        return false;
    return scan_until({&c}, [&] { return sub_status(c.slot, *sub).subscribed; }, SERVICE_DEADLINE_MS);
}

/** Pops one message with room for a 1,024-byte payload; returns receive_pop's result. */
inline int pop(uint8_t slot, uint8_t sub, Message *out)
{
    char topic[256];
    uint8_t payload[1024];
    size_t topic_len = 0;
    size_t payload_len = 0;
    int r = openplc_mqtt_receive_pop(slot, sub, topic, sizeof topic, &topic_len, payload, sizeof payload,
                                     &payload_len);
    if (r == 1 && out)
    {
        out->topic.assign(topic, topic_len);
        out->payload.assign(reinterpret_cast<const char *>(payload), payload_len);
    }
    return r;
}

/** Real time a check that expects no further message keeps popping, since receive_pop also answers 0 while the service holds the slot. */
inline const int QUIET_MS = 200;

/** Pops `sub` while scanning `c` for `ms` of real time; returns every message handed over, oldest first. */
inline std::vector<Message> collect_for(BlockClient &c, uint8_t sub, int ms)
{
    std::vector<Message> got;
    scan_until(
        {&c},
        [&]
        {
            Message m;
            while (pop(c.slot, sub, &m) == 1)
                got.push_back(m);
            return false;
        },
        ms);
    return got;
}

/** True when any SUBSCRIBE the broker read on connection `conn` carried `filter`. */
inline bool subscribed_on(const fake_mqtt::Broker &broker, size_t conn, const std::string &filter)
{
    for (const auto &s : broker.subscribes())
        if (s.connection == conn)
            for (const auto &f : s.filters)
                if (f == filter)
                    return true;
    return false;
}

/** Starts the service, binds the bridge to it, runs `cases`, unbinds, stops it; returns the exit code. */
inline int run_cases(const std::function<void()> &cases)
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

    cases();

    openplc_mqtt_bind(nullptr, OPENPLC_MQTT_API_VERSION);
    mqtt_service_stop();

    if (g_failures == 0)
        std::printf("all cases passed\n");
    return g_failures == 0 ? 0 : 1;
}

#endif
