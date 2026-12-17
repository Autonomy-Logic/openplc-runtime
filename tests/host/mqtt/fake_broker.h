// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Scripted MQTT 3.1.1 broker for host tests: a TCP server on 127.0.0.1 that
// records every packet it reads, answers as the test scripts it, and can send
// the client any PUBLISH or raw bytes or refuse connections. Test tooling only.

#ifndef MQTT_FAKE_BROKER_H
#define MQTT_FAKE_BROKER_H

#include <arpa/inet.h>
#include <netinet/in.h>
#include <poll.h>
#include <sys/socket.h>
#include <unistd.h>

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdint>
#include <functional>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

namespace fake_mqtt
{

constexpr uint8_t CONNECT = 1;
constexpr uint8_t CONNACK = 2;
constexpr uint8_t PUBLISH = 3;
constexpr uint8_t PUBACK = 4;
constexpr uint8_t SUBSCRIBE = 8;
constexpr uint8_t SUBACK = 9;
constexpr uint8_t UNSUBSCRIBE = 10;
constexpr uint8_t UNSUBACK = 11;
constexpr uint8_t PINGREQ = 12;
constexpr uint8_t PINGRESP = 13;
constexpr uint8_t DISCONNECT = 14;

/** One control packet as read from the wire: type, the low header nibble and the bytes after the remaining length. */
struct Packet
{
    uint8_t type = 0;
    uint8_t flags = 0;
    std::vector<uint8_t> body;
};

/** The fields of a CONNECT packet a test asserts on. */
struct Connect
{
    std::string client_id;
    bool has_username = false;
    std::string username;
    bool has_password = false;
    std::string password;
    bool will = false;
    bool clean_session = false;
    uint16_t keep_alive_s = 0;
};

/** One PUBLISH packet: topic, payload bytes, QoS and packet identifier. */
struct Publish
{
    size_t connection = 0;
    std::string topic;
    std::string payload;
    uint8_t qos = 0;
    uint16_t packet_id = 0;
};

/** One SUBSCRIBE packet: the connection it came on, its identifier, and each filter with its requested QoS. */
struct Subscribe
{
    size_t connection = 0;
    uint16_t packet_id = 0;
    std::vector<std::string> filters;
    std::vector<uint8_t> qos;
};

/** One UNSUBSCRIBE packet: the connection it came on, its identifier and its filters. */
struct Unsubscribe
{
    size_t connection = 0;
    uint16_t packet_id = 0;
    std::vector<std::string> filters;
};

/** Encodes a PUBLISH from the broker; `qos` 0 or 1, `packet_id` used only at QoS 1. */
inline std::vector<uint8_t> encode_publish(const std::string &topic, const std::string &payload, uint8_t qos,
                                           uint16_t packet_id)
{
    std::vector<uint8_t> body;
    body.push_back(static_cast<uint8_t>(topic.size() >> 8));
    body.push_back(static_cast<uint8_t>(topic.size() & 0xFF));
    body.insert(body.end(), topic.begin(), topic.end());
    if (qos > 0)
    {
        body.push_back(static_cast<uint8_t>(packet_id >> 8));
        body.push_back(static_cast<uint8_t>(packet_id & 0xFF));
    }
    body.insert(body.end(), payload.begin(), payload.end());
    std::vector<uint8_t> pkt;
    pkt.push_back(static_cast<uint8_t>(0x30 | (qos << 1)));
    size_t remaining = body.size();
    do
    {
        uint8_t byte = static_cast<uint8_t>(remaining & 0x7F);
        remaining >>= 7;
        if (remaining > 0)
            byte |= 0x80;
        pkt.push_back(byte);
    } while (remaining > 0);
    pkt.insert(pkt.end(), body.begin(), body.end());
    return pkt;
}

/** Scripted broker; every accessor is safe to call from the test thread while it runs. */
class Broker
{
  public:
    Broker()
    {
        listen_fd_ = ::socket(AF_INET, SOCK_STREAM, 0);
        int one = 1;
        ::setsockopt(listen_fd_, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one);
        sockaddr_in addr{};
        addr.sin_family = AF_INET;
        addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        addr.sin_port = 0;
        ::bind(listen_fd_, reinterpret_cast<sockaddr *>(&addr), sizeof addr);
        ::listen(listen_fd_, 32);
        socklen_t len = sizeof addr;
        ::getsockname(listen_fd_, reinterpret_cast<sockaddr *>(&addr), &len);
        port_ = ntohs(addr.sin_port);
        acceptor_ = std::thread([this] { accept_loop(); });
    }

    ~Broker()
    {
        stop_ = true;
        ::shutdown(listen_fd_, SHUT_RDWR);
        ::close(listen_fd_);
        drop_connections();
        acceptor_.join();
        for (auto &t : readers_)
            t.join();
    }

    Broker(const Broker &) = delete;
    Broker &operator=(const Broker &) = delete;

    /** Port the broker listens on. */
    uint16_t port() const { return port_; }

    /** CONNACK return code sent to the next CONNECTs; 0 accepts. */
    void set_connack_code(uint8_t code)
    {
        std::lock_guard<std::mutex> g(mu_);
        connack_code_ = code;
    }

    /** Holds every CONNACK until release_connack(). */
    void hold_connack()
    {
        std::lock_guard<std::mutex> g(mu_);
        hold_connack_ = true;
    }

    /** Sends the held CONNACKs and stops holding. */
    void release_connack()
    {
        std::lock_guard<std::mutex> g(mu_);
        hold_connack_ = false;
        for (int fd : pending_connack_)
            send_connack(fd, connack_code_);
        pending_connack_.clear();
    }

    /** Holds every PUBACK until release_puback(). */
    void hold_puback()
    {
        std::lock_guard<std::mutex> g(mu_);
        hold_puback_ = true;
    }

    /** Sends the held PUBACKs and stops holding. */
    void release_puback()
    {
        std::lock_guard<std::mutex> g(mu_);
        hold_puback_ = false;
        for (auto &p : pending_puback_)
            send_puback(p.first, p.second);
        pending_puback_.clear();
    }

    /** While on, SUBSCRIBEs get no SUBACK, ever; turning it off answers only the SUBSCRIBEs that follow. */
    void withhold_suback(bool on)
    {
        std::lock_guard<std::mutex> g(mu_);
        withhold_suback_ = on;
    }

    /** Return code every SUBACK gives each filter from now on, such as 0x80 for a refusal; -1 grants the requested QoS. */
    void set_suback_code(int code)
    {
        std::lock_guard<std::mutex> g(mu_);
        suback_code_ = code;
    }

    /** While on, UNSUBSCRIBEs get no UNSUBACK, ever; turning it off answers only the UNSUBSCRIBEs that follow. */
    void withhold_unsuback(bool on)
    {
        std::lock_guard<std::mutex> g(mu_);
        withhold_unsuback_ = on;
    }

    /** While on, every new TCP connection is recorded as an attempt and closed at once, as a broker that is down. */
    void refuse_connections(bool on)
    {
        std::lock_guard<std::mutex> g(mu_);
        refuse_ = on;
    }

    /** Clock that stamps each connection attempt; without one, attempts are stamped 0. */
    void set_clock(std::function<uint64_t()> now_ms)
    {
        std::lock_guard<std::mutex> g(mu_);
        clock_ = std::move(now_ms);
    }

    /** The clock reading at each TCP connection attempt, served or refused, in arrival order. */
    std::vector<uint64_t> attempt_times() const
    {
        std::lock_guard<std::mutex> g(mu_);
        return attempts_;
    }

    /** Closes every open connection from the broker side, as a broker crash or a network error does. */
    void drop_connections()
    {
        std::lock_guard<std::mutex> g(mu_);
        for (auto &c : conns_)
        {
            if (c->open)
            {
                ::shutdown(c->fd, SHUT_RDWR);
                c->open = false;
            }
        }
        cv_.notify_all();
    }

    /** Resets every open connection from the broker side with an abortive close (RST), so the client's next send fails. */
    void reset_connections()
    {
        std::lock_guard<std::mutex> g(mu_);
        for (auto &c : conns_)
        {
            if (c->open)
            {
                linger abort_on_close{1, 0};
                ::setsockopt(c->fd, SOL_SOCKET, SO_LINGER, &abort_on_close, sizeof abort_on_close);
                ::shutdown(c->fd, SHUT_RD);
                c->open = false;
            }
        }
        cv_.notify_all();
    }

    /** Sends a PUBLISH to the client on connection `index`. */
    void publish_to(size_t index, const std::string &topic, const std::string &payload, uint8_t qos,
                    uint16_t packet_id = 0)
    {
        send_raw(index, encode_publish(topic, payload, qos, packet_id));
    }

    /** Sends `bytes` unchanged to the client on connection `index`. */
    void send_raw(size_t index, const std::vector<uint8_t> &bytes)
    {
        std::lock_guard<std::mutex> g(mu_);
        if (index < conns_.size() && conns_[index]->open)
            write_all(conns_[index]->fd, bytes.data(), bytes.size());
    }

    /** Ends the broker's sending side of connection `index`; the client reads end of stream after what was sent. */
    void half_close(size_t index)
    {
        std::lock_guard<std::mutex> g(mu_);
        if (index < conns_.size() && conns_[index]->open)
            ::shutdown(conns_[index]->fd, SHUT_WR);
    }

    /** CONNECT packets received, in arrival order. */
    std::vector<Connect> connects() const
    {
        std::lock_guard<std::mutex> g(mu_);
        return connects_;
    }

    /** PUBLISH packets received, in arrival order. */
    std::vector<Publish> publishes() const
    {
        std::lock_guard<std::mutex> g(mu_);
        return publishes_;
    }

    /** SUBSCRIBE packets received, in arrival order. */
    std::vector<Subscribe> subscribes() const
    {
        std::lock_guard<std::mutex> g(mu_);
        return subscribes_;
    }

    /** UNSUBSCRIBE packets received, in arrival order. */
    std::vector<Unsubscribe> unsubscribes() const
    {
        std::lock_guard<std::mutex> g(mu_);
        return unsubscribes_;
    }

    /** Every packet read on connection `index`, in arrival order. */
    std::vector<Packet> packets(size_t index) const
    {
        std::lock_guard<std::mutex> g(mu_);
        return index < conns_.size() ? conns_[index]->packets : std::vector<Packet>{};
    }

    /** True once the client closed connection `index` or the broker dropped it. */
    bool closed(size_t index) const
    {
        std::lock_guard<std::mutex> g(mu_);
        return index < conns_.size() && conns_[index]->eof;
    }

    /** Number of TCP connections served so far; refused attempts are not counted. */
    size_t connection_count() const
    {
        std::lock_guard<std::mutex> g(mu_);
        return conns_.size();
    }

  private:
    struct Conn
    {
        int fd = -1;
        bool open = true;
        bool eof = false;
        std::vector<Packet> packets;
    };

    static void write_all(int fd, const uint8_t *data, size_t len)
    {
        while (len > 0)
        {
            ssize_t n = ::send(fd, data, len, MSG_NOSIGNAL);
            if (n <= 0)
                return;
            data += n;
            len -= static_cast<size_t>(n);
        }
    }

    static void send_connack(int fd, uint8_t code)
    {
        const uint8_t pkt[4] = {0x20, 0x02, 0x00, code};
        write_all(fd, pkt, sizeof pkt);
    }

    static void send_puback(int fd, uint16_t id)
    {
        const uint8_t pkt[4] = {0x40, 0x02, static_cast<uint8_t>(id >> 8), static_cast<uint8_t>(id & 0xFF)};
        write_all(fd, pkt, sizeof pkt);
    }

    static void send_suback(int fd, uint16_t id, const std::vector<uint8_t> &granted)
    {
        std::vector<uint8_t> pkt = {0x90, static_cast<uint8_t>(2 + granted.size()), static_cast<uint8_t>(id >> 8),
                                    static_cast<uint8_t>(id & 0xFF)};
        pkt.insert(pkt.end(), granted.begin(), granted.end());
        write_all(fd, pkt.data(), pkt.size());
    }

    static void send_unsuback(int fd, uint16_t id)
    {
        const uint8_t pkt[4] = {0xB0, 0x02, static_cast<uint8_t>(id >> 8), static_cast<uint8_t>(id & 0xFF)};
        write_all(fd, pkt, sizeof pkt);
    }

    static bool read_exact(int fd, uint8_t *buf, size_t len, const std::atomic<bool> &stop)
    {
        size_t got = 0;
        while (got < len)
        {
            pollfd p{fd, POLLIN, 0};
            int r = ::poll(&p, 1, 50);
            if (stop)
                return false;
            if (r <= 0)
                continue;
            ssize_t n = ::recv(fd, buf + got, len - got, 0);
            if (n <= 0)
                return false;
            got += static_cast<size_t>(n);
        }
        return true;
    }

    static std::string field(const std::vector<uint8_t> &b, size_t &at)
    {
        if (at + 2 > b.size())
            return {};
        size_t n = (static_cast<size_t>(b[at]) << 8) | b[at + 1];
        at += 2;
        if (at + n > b.size())
            n = b.size() - at;
        std::string s(b.begin() + static_cast<long>(at), b.begin() + static_cast<long>(at + n));
        at += n;
        return s;
    }

    static uint16_t packet_id(const std::vector<uint8_t> &b, size_t &at)
    {
        if (at + 2 > b.size())
            return 0;
        uint16_t id = static_cast<uint16_t>((b[at] << 8) | b[at + 1]);
        at += 2;
        return id;
    }

    static Connect parse_connect(const std::vector<uint8_t> &b)
    {
        Connect c;
        size_t at = 0;
        field(b, at);
        if (at + 4 > b.size())
            return c;
        at += 1;
        uint8_t flags = b[at++];
        c.keep_alive_s = static_cast<uint16_t>((b[at] << 8) | b[at + 1]);
        at += 2;
        c.clean_session = (flags & 0x02) != 0;
        c.will = (flags & 0x04) != 0;
        c.client_id = field(b, at);
        if (c.will)
        {
            field(b, at);
            field(b, at);
        }
        c.has_username = (flags & 0x80) != 0;
        if (c.has_username)
            c.username = field(b, at);
        c.has_password = (flags & 0x40) != 0;
        if (c.has_password)
            c.password = field(b, at);
        return c;
    }

    void accept_loop()
    {
        while (!stop_)
        {
            pollfd p{listen_fd_, POLLIN, 0};
            if (::poll(&p, 1, 50) <= 0)
                continue;
            int fd = ::accept(listen_fd_, nullptr, nullptr);
            if (fd < 0)
                continue;
            std::lock_guard<std::mutex> g(mu_);
            attempts_.push_back(clock_ ? clock_() : 0);
            if (refuse_)
            {
                ::shutdown(fd, SHUT_RDWR);
                ::close(fd);
                cv_.notify_all();
                continue;
            }
            auto conn = std::make_shared<Conn>();
            conn->fd = fd;
            conns_.push_back(conn);
            size_t index = conns_.size() - 1;
            readers_.emplace_back([this, conn, index] { read_loop(conn, index); });
            cv_.notify_all();
        }
    }

    void read_loop(std::shared_ptr<Conn> conn, size_t index)
    {
        for (;;)
        {
            uint8_t head = 0;
            if (!read_exact(conn->fd, &head, 1, stop_))
                break;
            size_t remaining = 0;
            size_t shift = 0;
            uint8_t byte = 0;
            bool ok = true;
            do
            {
                if (!read_exact(conn->fd, &byte, 1, stop_))
                {
                    ok = false;
                    break;
                }
                remaining |= static_cast<size_t>(byte & 0x7F) << shift;
                shift += 7;
            } while ((byte & 0x80) != 0 && shift < 28);
            if (!ok)
                break;
            Packet pkt;
            pkt.type = static_cast<uint8_t>(head >> 4);
            pkt.flags = static_cast<uint8_t>(head & 0x0F);
            pkt.body.resize(remaining);
            if (remaining > 0 && !read_exact(conn->fd, pkt.body.data(), remaining, stop_))
                break;
            handle(conn, index, pkt);
        }
        std::lock_guard<std::mutex> g(mu_);
        conn->eof = true;
        if (conn->open)
        {
            ::shutdown(conn->fd, SHUT_RDWR);
            conn->open = false;
        }
        ::close(conn->fd);
        cv_.notify_all();
    }

    void handle(const std::shared_ptr<Conn> &conn, size_t index, const Packet &pkt)
    {
        std::lock_guard<std::mutex> g(mu_);
        conn->packets.push_back(pkt);
        if (pkt.type == CONNECT)
        {
            connects_.push_back(parse_connect(pkt.body));
            if (hold_connack_)
                pending_connack_.push_back(conn->fd);
            else
                send_connack(conn->fd, connack_code_);
        }
        else if (pkt.type == PUBLISH)
        {
            Publish p;
            p.connection = index;
            p.qos = static_cast<uint8_t>((pkt.flags >> 1) & 0x03);
            size_t at = 0;
            p.topic = field(pkt.body, at);
            if (p.qos > 0)
                p.packet_id = packet_id(pkt.body, at);
            p.payload.assign(pkt.body.begin() + static_cast<long>(at), pkt.body.end());
            publishes_.push_back(p);
            if (p.qos == 1)
            {
                if (hold_puback_)
                    pending_puback_.emplace_back(conn->fd, p.packet_id);
                else
                    send_puback(conn->fd, p.packet_id);
            }
        }
        else if (pkt.type == SUBSCRIBE)
        {
            Subscribe s;
            s.connection = index;
            size_t at = 0;
            s.packet_id = packet_id(pkt.body, at);
            while (at + 2 < pkt.body.size())
            {
                s.filters.push_back(field(pkt.body, at));
                s.qos.push_back(at < pkt.body.size() ? pkt.body[at++] : 0);
            }
            subscribes_.push_back(s);
            if (!withhold_suback_)
                send_suback(conn->fd, s.packet_id,
                            suback_code_ < 0 ? s.qos
                                             : std::vector<uint8_t>(s.qos.size(), static_cast<uint8_t>(suback_code_)));
        }
        else if (pkt.type == UNSUBSCRIBE)
        {
            Unsubscribe u;
            u.connection = index;
            size_t at = 0;
            u.packet_id = packet_id(pkt.body, at);
            while (at + 2 <= pkt.body.size())
                u.filters.push_back(field(pkt.body, at));
            unsubscribes_.push_back(u);
            if (!withhold_unsuback_)
                send_unsuback(conn->fd, u.packet_id);
        }
        else if (pkt.type == PINGREQ)
        {
            const uint8_t resp[2] = {0xD0, 0x00};
            write_all(conn->fd, resp, sizeof resp);
        }
        cv_.notify_all();
    }

    int listen_fd_ = -1;
    uint16_t port_ = 0;
    std::atomic<bool> stop_{false};
    std::thread acceptor_;
    std::vector<std::thread> readers_;
    mutable std::mutex mu_;
    std::condition_variable cv_;
    std::vector<std::shared_ptr<Conn>> conns_;
    std::vector<Connect> connects_;
    std::vector<Publish> publishes_;
    std::vector<Subscribe> subscribes_;
    std::vector<Unsubscribe> unsubscribes_;
    std::vector<uint64_t> attempts_;
    std::function<uint64_t()> clock_;
    uint8_t connack_code_ = 0;
    bool hold_connack_ = false;
    bool hold_puback_ = false;
    int suback_code_ = -1;
    bool withhold_suback_ = false;
    bool withhold_unsuback_ = false;
    bool refuse_ = false;
    std::vector<int> pending_connack_;
    std::vector<std::pair<int, uint16_t>> pending_puback_;
};

}  // namespace fake_mqtt

#endif
