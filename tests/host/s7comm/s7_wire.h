// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Raw S7comm (TPKT / COTP / S7) client helpers over a plain TCP socket and the plugin JSON
// config writer, shared by test_s7comm_server.cpp and test_s7comm_wiring.cpp. The abuse requests
// of the scenarios are hand-built here so the exact bytes reach the vendored Snap7 server, which
// is why the Snap7 client (Cli_*) is not used for them. Functions have internal linkage so the
// header can be included by more than one test translation unit.

#ifndef S7_WIRE_H
#define S7_WIRE_H

#include <arpa/inet.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <sys/socket.h>
#include <unistd.h>

#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <string>

namespace s7wire
{

/** Bind a loopback TCP socket to an ephemeral port, read it back and release it. */
static uint16_t pick_port()
{
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    if (fd < 0)
        return 0;
    sockaddr_in addr;
    std::memset(&addr, 0, sizeof addr);
    addr.sin_family      = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    addr.sin_port        = 0;
    uint16_t port        = 0;
    if (bind(fd, reinterpret_cast<sockaddr *>(&addr), sizeof addr) == 0)
    {
        socklen_t len = sizeof addr;
        if (getsockname(fd, reinterpret_cast<sockaddr *>(&addr), &len) == 0)
            port = ntohs(addr.sin_port);
    }
    close(fd);
    return port;
}

/** Write a plugin JSON config (server enabled on 127.0.0.1:port, PDU 480, DB1 of 256 bytes mapped
 *  to int_memory from 0) to /tmp/<prefix>_XXXXXX; returns its path, or an empty string on failure. */
static std::string write_plugin_config(uint16_t port, const char *prefix)
{
    std::string path = std::string("/tmp/") + prefix + "_XXXXXX";
    int         fd   = mkstemp(&path[0]);
    if (fd < 0)
        return std::string();
    std::string json = "{\n"
                       "  \"server\": { \"enabled\": true, \"bind_address\": \"127.0.0.1\", "
                       "\"port\": " +
                       std::to_string(port) +
                       ", \"pdu_size\": 480 },\n"
                       "  \"data_blocks\": [ { \"db_number\": 1, \"size_bytes\": 256, "
                       "\"mapping\": { \"type\": \"int_memory\", \"start_buffer\": 0 } } ]\n"
                       "}\n";
    ssize_t w = write(fd, json.data(), json.size());
    close(fd);
    if (w != static_cast<ssize_t>(json.size()))
        return std::string();
    return path;
}

/** Connect to 127.0.0.1:port, retrying while the server's listener comes up; -1 on failure. */
static int connect_retry(uint16_t port, int attempts = 400)
{
    for (int i = 0; i < attempts; i++)
    {
        int fd = socket(AF_INET, SOCK_STREAM, 0);
        if (fd < 0)
            return -1;
        sockaddr_in addr;
        std::memset(&addr, 0, sizeof addr);
        addr.sin_family      = AF_INET;
        addr.sin_port        = htons(port);
        addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        if (connect(fd, reinterpret_cast<sockaddr *>(&addr), sizeof addr) == 0)
        {
            int one = 1;
            setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one);
            timeval tv;
            tv.tv_sec  = 2;
            tv.tv_usec = 0;
            setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);
            return fd;
        }
        close(fd);
        timespec ts;
        ts.tv_sec  = 0;
        ts.tv_nsec = 5 * 1000 * 1000;
        nanosleep(&ts, nullptr);
    }
    return -1;
}

/** Write the whole buffer; false on a short write or error. */
static bool send_all(int fd, const uint8_t *buf, size_t n)
{
    size_t sent = 0;
    while (sent < n)
    {
        ssize_t r = send(fd, buf + sent, n - sent, 0);
        if (r <= 0)
            return false;
        sent += static_cast<size_t>(r);
    }
    return true;
}

/** Read one whole TPKT telegram (its 4-byte header carries the total length) into out.
 *  Returns the byte count, 0 on an orderly close, or a negative value on timeout/error. */
static int recv_tpkt(int fd, uint8_t *out, size_t cap)
{
    int got = 0;
    while (got < 4)
    {
        ssize_t r = recv(fd, out + got, static_cast<size_t>(4 - got), 0);
        if (r <= 0)
            return static_cast<int>(r);
        got += static_cast<int>(r);
    }
    int len = (out[2] << 8) | out[3];
    if (len < 4 || static_cast<size_t>(len) > cap)
        return -2;
    int tot = 4;
    while (tot < len)
    {
        ssize_t r = recv(fd, out + tot, static_cast<size_t>(len - tot), 0);
        if (r <= 0)
            return static_cast<int>(r);
        tot += static_cast<int>(r);
    }
    return tot;
}

/** Send a standard 22-byte COTP connection request and confirm a connection-confirm (0xD0). */
static bool cotp_connect(int fd)
{
    static const uint8_t cr[22] = {0x03, 0x00, 0x00, 0x16, 0x11, 0xe0, 0x00, 0x00,
                                   0x00, 0x01, 0x00, 0xc0, 0x01, 0x0a, 0xc1, 0x02,
                                   0x01, 0x00, 0xc2, 0x02, 0x01, 0x02};
    if (!send_all(fd, cr, sizeof cr))
        return false;
    uint8_t resp[512];
    int r = recv_tpkt(fd, resp, sizeof resp);
    return r >= 6 && resp[5] == 0xd0;
}

/** Negotiate the S7 PDU; returns the PDU length the server grants, or 0 on failure. */
static int s7_negotiate(int fd, uint16_t req_pdu)
{
    uint8_t msg[25] = {0x03, 0x00, 0x00, 0x19, 0x02, 0xf0, 0x80, 0x32, 0x01,
                       0x00, 0x00, 0xff, 0xff, 0x00, 0x08, 0x00, 0x00, 0xf0,
                       0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00};
    msg[23] = static_cast<uint8_t>(req_pdu >> 8);
    msg[24] = static_cast<uint8_t>(req_pdu & 0xff);
    if (!send_all(fd, msg, sizeof msg))
        return 0;
    uint8_t resp[512];
    int r = recv_tpkt(fd, resp, sizeof resp);
    if (r < 27)
        return 0;
    return (resp[r - 2] << 8) | resp[r - 1];
}

/** The parsed first item of a ReadVar reply. */
struct ReadReply
{
    bool got;
    int  item_code;
    int  transport;
    int  tpkt_len;
};

/** Send a single-item ReadVar and parse the first response item. elements is the raw element
 *  count the attacker declares; transport is an S7 word-length code; area is an S7 area code. */
static ReadReply read_single(int fd, uint8_t area, uint8_t transport, uint16_t elements,
                             uint16_t db)
{
    ReadReply out = {false, 0, 0, 0};
    uint8_t   item[12] = {0x12,
                          0x0a,
                          0x10,
                          transport,
                          static_cast<uint8_t>(elements >> 8),
                          static_cast<uint8_t>(elements & 0xff),
                          static_cast<uint8_t>(db >> 8),
                          static_cast<uint8_t>(db & 0xff),
                          area,
                          0x00,
                          0x00,
                          0x00};
    uint8_t   req[4 + 3 + 10 + 14];
    uint16_t  total  = sizeof req;
    uint16_t  parlen = 14;
    uint8_t   hdr[]  = {0x03,
                        0x00,
                        static_cast<uint8_t>(total >> 8),
                        static_cast<uint8_t>(total & 0xff),
                        0x02,
                        0xf0,
                        0x80,
                        0x32,
                        0x01,
                        0x00,
                        0x00,
                        0x00,
                        0x00,
                        static_cast<uint8_t>(parlen >> 8),
                        static_cast<uint8_t>(parlen & 0xff),
                        0x00,
                        0x00,
                        0x04,
                        0x01};
    std::memcpy(req, hdr, sizeof hdr);
    std::memcpy(req + sizeof hdr, item, sizeof item);
    if (!send_all(fd, req, sizeof req))
        return out;
    uint8_t resp[1024];
    int     r = recv_tpkt(fd, resp, sizeof resp);
    if (r < 25)
        return out;
    out.got       = true;
    out.item_code = resp[21];
    out.transport = resp[22];
    out.tpkt_len  = r;
    return out;
}

} // namespace s7wire

#endif /* S7_WIRE_H */
