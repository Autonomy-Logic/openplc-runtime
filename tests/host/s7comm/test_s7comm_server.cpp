// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Host integration tests of the vendored Snap7 S7 server as the S7comm plugin runs it. Each
// scenario is selected by argv[1] and runs in its own process so a sanitizer abort in one does
// not hide the others:
//   as-01  ReadVar item larger than the negotiated PDU (M1), plugin-started server, PDU 480.
//   as-02  ReadVar whose reply with item headers exceeds the PDU (M2), Snap7 server API, PDU 4096.
//   as-03  COTP connection and disconnect requests with an oversized declared length (M3).
//   ac3    a normal read and write still work through the plugin (guards unchanged behaviour).
// Built and run by tests/host/s7comm/run.sh under ASan/UBSan.

#include "s7_wire.h"

#include "snap7_libmain.h"
#include "s7_server.h"
#include "s7_types.h"

#include "plugin_types.h"

#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

extern "C" {
int  init(void *args);
int  start_loop(void);
void stop_loop(void);
void cleanup(void);
}

static int g_failures = 0;

#define CHECK(cond, what)                                                                          \
    do                                                                                             \
    {                                                                                              \
        if (!(cond))                                                                               \
        {                                                                                          \
            std::printf("  FAIL  %s (line %d)\n", what, __LINE__);                                 \
            g_failures++;                                                                          \
        }                                                                                          \
        else                                                                                       \
        {                                                                                          \
            std::printf("  ok    %s\n", what);                                                     \
        }                                                                                          \
    } while (0)

static const int   INT_CELLS = 128;
static IEC_UINT    g_int_cells[INT_CELLS];
static IEC_UINT   *g_int_ptrs[INT_CELLS];

struct JournalEntry
{
    int type;
    int index;
    unsigned int value;
};
static std::vector<JournalEntry> g_journal;

static void silent_log(const char *, ...) {}

static void image_noop() {}

static int record_int(int type, int index, int value)
{
    g_journal.push_back({type, index, static_cast<unsigned int>(value)});
    return 0;
}

/** A plugin_runtime_args_t wired to a 128-word int_memory table of known values, a journal that
 *  records int writes and silent logging, as the plugin receives from the runtime. */
static plugin_runtime_args_t make_args()
{
    for (int i = 0; i < INT_CELLS; i++)
    {
        g_int_cells[i] = static_cast<IEC_UINT>(0x1000 + i);
        g_int_ptrs[i]  = &g_int_cells[i];
    }
    plugin_runtime_args_t a;
    std::memset(&a, 0, sizeof a);
    a.int_memory        = g_int_ptrs;
    a.image_lock        = image_noop;
    a.image_unlock      = image_noop;
    a.journal_write_int = record_int;
    a.log_info          = silent_log;
    a.log_debug         = silent_log;
    a.log_warn          = silent_log;
    a.log_error         = silent_log;
    a.buffer_size       = 1024;
    return a;
}

/** Write a plugin JSON config mapping DB1 (256 bytes) to int_memory and return its path. */
static std::string write_plugin_config(uint16_t port)
{
    char tmpl[] = "/tmp/s7comm_cfg_XXXXXX";
    int  fd     = mkstemp(tmpl);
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
    return std::string(tmpl);
}

/** Start the plugin server on the chosen port; returns false if init/start fails. */
static bool start_plugin(uint16_t port, std::string &cfg_path)
{
    cfg_path = write_plugin_config(port);
    if (cfg_path.empty())
        return false;
    plugin_runtime_args_t a = make_args();
    std::snprintf(a.plugin_specific_config_file_path, sizeof a.plugin_specific_config_file_path,
                  "%s", cfg_path.c_str());
    if (init(&a) != 0)
        return false;
    return start_loop() == 0;
}

static void stop_plugin(const std::string &cfg_path)
{
    stop_loop();
    cleanup();
    if (!cfg_path.empty())
        unlink(cfg_path.c_str());
}

/** AS-01: one ReadVar item on the M area, DWORD, element count 0xFFFF, far past the 480-byte PDU.
 *  Unfixed, ReadArea zeroes ~262 KB into the stack reply (ASan report) and the item is not 0x85. */
static void run_as01()
{
    uint16_t    port = s7wire::pick_port();
    std::string cfg;
    if (!start_plugin(port, cfg))
    {
        std::printf("  FAIL  AS-01 could not start the plugin server\n");
        g_failures++;
        return;
    }

    int fd = s7wire::connect_retry(port);
    CHECK(fd >= 0, "AS-01 client connects to the plugin server");
    if (fd >= 0)
    {
        CHECK(s7wire::cotp_connect(fd), "AS-01 COTP connection confirmed");
        CHECK(s7wire::s7_negotiate(fd, 480) > 0, "AS-01 PDU negotiated");
        s7wire::ReadReply rr = s7wire::read_single(fd, 0x83, 0x06, 0xFFFF, 0);
        CHECK(rr.got, "AS-01 server answered the oversized ReadVar");
        CHECK(rr.item_code == 0x85, "AS-01 item return code is 0x85 (size over PDU)");
        CHECK(rr.transport == 0x00, "AS-01 item transport size is 0x00");
        CHECK(rr.tpkt_len == 25, "AS-01 reply ends after the 4-byte item header");
        close(fd);
    }

    int fd2 = s7wire::connect_retry(port);
    CHECK(fd2 >= 0 && s7wire::cotp_connect(fd2) && s7wire::s7_negotiate(fd2, 480) > 0,
          "AS-01 server answers a PDU negotiation on a new connection");
    if (fd2 >= 0)
        close(fd2);

    stop_plugin(cfg);
}

static int g_db_fill_cb(void *usr, int Sender, int Operation, PS7Tag PTag, void *pUsrData);

/** AS-02: 20 items of 201 bytes from DB1 over a 4096-byte PDU. Unfixed, every item gets data and
 *  the reply runs ~37 bytes past the 4096-byte answer buffer (ASan report). */
static void run_as02()
{
    uint16_t port = s7wire::pick_port();
    S7Object srv  = Srv_Create();
    CHECK(srv != 0, "AS-02 Snap7 server created");
    if (srv == 0)
        return;

    int force_pdu = 4096;
    Srv_SetParam(srv, p_u16_LocalPort, &port);
    Srv_SetParam(srv, p_i32_PDURequest, &force_pdu);
    Srv_SetRWAreaCallback(srv, g_db_fill_cb, nullptr);
    int sr = Srv_StartTo(srv, "127.0.0.1");
    CHECK(sr == 0, "AS-02 server started on loopback");
    if (sr != 0)
    {
        Srv_Destroy(srv);
        return;
    }

    int fd = s7wire::connect_retry(port);
    CHECK(fd >= 0, "AS-02 client connects");
    if (fd >= 0)
    {
        CHECK(s7wire::cotp_connect(fd), "AS-02 COTP connection confirmed");
        int pdu = s7wire::s7_negotiate(fd, 4096);
        CHECK(pdu == 4096, "AS-02 negotiated a 4096-byte PDU");

        const int items = 20;
        std::vector<uint8_t> req;
        uint16_t parlen = static_cast<uint16_t>(2 + items * 12);
        uint16_t total  = static_cast<uint16_t>(4 + 3 + 10 + parlen);
        req.push_back(0x03);
        req.push_back(0x00);
        req.push_back(static_cast<uint8_t>(total >> 8));
        req.push_back(static_cast<uint8_t>(total & 0xff));
        req.push_back(0x02);
        req.push_back(0xf0);
        req.push_back(0x80);
        req.push_back(0x32);
        req.push_back(0x01);
        req.push_back(0x00);
        req.push_back(0x00);
        req.push_back(0x00);
        req.push_back(0x00);
        req.push_back(static_cast<uint8_t>(parlen >> 8));
        req.push_back(static_cast<uint8_t>(parlen & 0xff));
        req.push_back(0x00);
        req.push_back(0x00);
        req.push_back(0x04);
        req.push_back(static_cast<uint8_t>(items));
        for (int i = 0; i < items; i++)
        {
            const uint8_t item[12] = {0x12, 0x0a, 0x10, 0x02, 0x00, 0xC9,
                                      0x00, 0x01, 0x84, 0x00, 0x00, 0x00};
            req.insert(req.end(), item, item + 12);
        }
        CHECK(s7wire::send_all(fd, req.data(), req.size()), "AS-02 20-item ReadVar sent");

        uint8_t resp[8192];
        int     r = s7wire::recv_tpkt(fd, resp, sizeof resp);
        CHECK(r > 0, "AS-02 server answered");
        CHECK(r <= 4096, "AS-02 reply is no longer than 4096 bytes");

        int off          = 7 + 12 + 2;
        int ok_items     = 0;
        int last_code    = -1;
        bool data_ok     = true;
        for (int c = 0; c < items && off + 4 <= r; c++)
        {
            int code   = resp[off];
            int tsize  = resp[off + 1];
            int dbits  = (resp[off + 2] << 8) | resp[off + 3];
            if (code == 0xFF)
            {
                int dbytes = dbits / 8;
                if (c < items - 1)
                {
                    for (int b = 0; b < dbytes && off + 4 + b < r; b++)
                        if (resp[off + 4 + b] != static_cast<uint8_t>(b + 1))
                            data_ok = false;
                    if (dbytes != 201)
                        data_ok = false;
                    ok_items++;
                    off += 4 + dbytes + (dbytes % 2);
                }
            }
            else
            {
                last_code = code;
                (void)tsize;
                off += 4;
            }
        }
        CHECK(ok_items == 19, "AS-02 items 1 to 19 carry DB1 data");
        CHECK(data_ok, "AS-02 items 1 to 19 carry DB1 bytes 0 to 200");
        CHECK(last_code == 0x85, "AS-02 item 20 return code is 0x85 (size over PDU)");
        close(fd);
    }

    Srv_Stop(srv);
    Srv_Destroy(srv);
}

/** Serves DB1 as 256 bytes of a known changing pattern and refuses any other area. */
static int g_db_fill_cb(void *usr, int Sender, int Operation, PS7Tag PTag, void *pUsrData)
{
    (void)usr;
    (void)Sender;
    if (PTag == nullptr || pUsrData == nullptr)
        return 1;
    if (Operation != OperationRead || PTag->Area != S7AreaDB || PTag->DBNumber != 1)
        return 1;
    if (PTag->Start < 0 || PTag->Size < 0 || PTag->Start + PTag->Size > 256)
        return 1;
    uint8_t *dst = static_cast<uint8_t *>(pUsrData);
    for (int i = 0; i < PTag->Size; i++)
        dst[i] = static_cast<uint8_t>(PTag->Start + i + 1);
    return 0;
}

/** Drive one AS-03 row: send the 7 oversized COTP bytes, require no reply and a close within the
 *  socket's 2 s timeout, then prove a fresh connection still negotiates a PDU. */
static void run_as03_row(uint16_t port, const uint8_t bytes[7], const char *label)
{
    int fd = s7wire::connect_retry(port);
    char what[96];
    std::snprintf(what, sizeof what, "AS-03 %s connects", label);
    CHECK(fd >= 0, what);
    if (fd >= 0)
    {
        s7wire::send_all(fd, bytes, 7);
        uint8_t buf[256];
        ssize_t n = recv(fd, buf, sizeof buf, 0);
        std::snprintf(what, sizeof what, "AS-03 %s gets no server bytes and the connection closes",
                      label);
        CHECK(n <= 0, what);
        close(fd);
    }

    int fd2 = s7wire::connect_retry(port);
    std::snprintf(what, sizeof what, "AS-03 %s: server answers a PDU negotiation on a new connection",
                  label);
    CHECK(fd2 >= 0 && s7wire::cotp_connect(fd2) && s7wire::s7_negotiate(fd2, 480) > 0, what);
    if (fd2 >= 0)
        close(fd2);
}

static void run_as03()
{
    uint16_t    port = s7wire::pick_port();
    std::string cfg;
    if (!start_plugin(port, cfg))
    {
        std::printf("  FAIL  AS-03 could not start the plugin server\n");
        g_failures++;
        return;
    }
    const uint8_t conn_req[7] = {0x03, 0x00, 0xff, 0xff, 0x11, 0xe0, 0x00};
    const uint8_t disc_req[7] = {0x03, 0x00, 0xff, 0xff, 0x11, 0x80, 0x00};
    run_as03_row(port, conn_req, "connection request");
    run_as03_row(port, disc_req, "disconnect request");
    stop_plugin(cfg);
}

/** AC3: a normal read returns the known int_memory values and a normal write reaches the journal.
 *  This guards unchanged behaviour; it passes before and after the fix. */
static void run_ac3()
{
    uint16_t    port = s7wire::pick_port();
    std::string cfg;
    if (!start_plugin(port, cfg))
    {
        std::printf("  FAIL  AC3 could not start the plugin server\n");
        g_failures++;
        return;
    }

    S7Object cli = Cli_Create();
    CHECK(cli != 0, "AC3 Snap7 client created");
    if (cli != 0)
    {
        Cli_SetParam(cli, p_u16_RemotePort, &port);
        int cr = Cli_ConnectTo(cli, "127.0.0.1", 0, 1);
        CHECK(cr == 0, "AC3 client connects and negotiates");

        uint8_t rbuf[16];
        std::memset(rbuf, 0, sizeof rbuf);
        int rd = Cli_DBRead(cli, 1, 0, 16, rbuf);
        CHECK(rd == 0, "AC3 DB1 read succeeds");
        bool read_ok = true;
        for (int i = 0; i < 8; i++)
        {
            uint16_t expect = static_cast<uint16_t>(0x1000 + i);
            uint16_t got    = static_cast<uint16_t>((rbuf[i * 2] << 8) | rbuf[i * 2 + 1]);
            if (got != expect)
                read_ok = false;
        }
        CHECK(read_ok, "AC3 read returns the known int_memory values");

        g_journal.clear();
        uint8_t wbuf[4] = {0xAB, 0xCD, 0x12, 0x34};
        int     wr      = Cli_DBWrite(cli, 1, 0, 4, wbuf);
        CHECK(wr == 0, "AC3 DB1 write succeeds");
        CHECK(g_journal.size() == 2, "AC3 write reaches the journal as two int writes");
        if (g_journal.size() == 2)
        {
            CHECK(g_journal[0].type == 7 && g_journal[0].index == 0 && g_journal[0].value == 0xABCD,
                  "AC3 first journal write is int_memory[0] = 0xABCD");
            CHECK(g_journal[1].type == 7 && g_journal[1].index == 1 && g_journal[1].value == 0x1234,
                  "AC3 second journal write is int_memory[1] = 0x1234");
        }
        Cli_Disconnect(cli);
        Cli_Destroy(cli);
    }

    stop_plugin(cfg);
}

int main(int argc, char **argv)
{
    if (argc < 2)
    {
        std::fprintf(stderr, "usage: %s <as-01|as-02|as-03|ac3>\n", argv[0]);
        return 2;
    }
    const std::string sel = argv[1];
    if (sel == "as-01")
        run_as01();
    else if (sel == "as-02")
        run_as02();
    else if (sel == "as-03")
        run_as03();
    else if (sel == "ac3")
        run_ac3();
    else
    {
        std::fprintf(stderr, "unknown scenario: %s\n", sel.c_str());
        return 2;
    }

    if (g_failures == 0)
    {
        std::printf("s7comm server [%s]: all passed\n", sel.c_str());
        return 0;
    }
    std::printf("s7comm server [%s]: %d failed\n", sel.c_str(), g_failures);
    return 1;
}
