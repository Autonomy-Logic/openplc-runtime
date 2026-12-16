// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Wiring test: loads the s7comm plugin exactly as the project builds and ships it (its own CMake,
// dlopen), starts it with a real config and proves the fix is present in that artifact: the AS-01
// oversized ReadVar gets item return code 0x85 and the server still negotiates a PDU on a new
// connection. Takes the path to libs7comm_plugin.so as argv[1]. Built and run by
// tests/host/s7comm/run.sh.

#include "s7_wire.h"

#include "plugin_types.h"

#include <dlfcn.h>

#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>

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

static const int INT_CELLS = 128;
static IEC_UINT  g_int_cells[INT_CELLS];
static IEC_UINT *g_int_ptrs[INT_CELLS];

static void silent_log(const char *, ...) {}
static void image_noop() {}
static int  journal_noop(int, int, int) { return 0; }

/** Minimal runtime args the loaded plugin needs to start and serve DB1. */
static plugin_runtime_args_t make_args()
{
    for (int i = 0; i < INT_CELLS; i++)
    {
        g_int_cells[i] = static_cast<IEC_UINT>(0x2000 + i);
        g_int_ptrs[i]  = &g_int_cells[i];
    }
    plugin_runtime_args_t a;
    std::memset(&a, 0, sizeof a);
    a.int_memory        = g_int_ptrs;
    a.image_lock        = image_noop;
    a.image_unlock      = image_noop;
    a.journal_write_int = journal_noop;
    a.log_info          = silent_log;
    a.log_debug         = silent_log;
    a.log_warn          = silent_log;
    a.log_error         = silent_log;
    a.buffer_size       = 1024;
    return a;
}

static std::string write_config(uint16_t port)
{
    char tmpl[] = "/tmp/s7comm_wire_XXXXXX";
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

int main(int argc, char **argv)
{
    if (argc < 2)
    {
        std::fprintf(stderr, "usage: %s <path to libs7comm_plugin.so>\n", argv[0]);
        return 2;
    }

    void *h = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (h == nullptr)
    {
        std::fprintf(stderr, "dlopen failed: %s\n", dlerror());
        return 2;
    }

    auto p_init  = reinterpret_cast<int (*)(void *)>(dlsym(h, "init"));
    auto p_start = reinterpret_cast<int (*)(void)>(dlsym(h, "start_loop"));
    auto p_stop  = reinterpret_cast<void (*)(void)>(dlsym(h, "stop_loop"));
    auto p_clean = reinterpret_cast<void (*)(void)>(dlsym(h, "cleanup"));
    CHECK(p_init && p_start && p_stop && p_clean, "plugin exports init/start_loop/stop_loop/cleanup");
    if (!(p_init && p_start && p_stop && p_clean))
    {
        dlclose(h);
        return 1;
    }

    uint16_t    port = s7wire::pick_port();
    std::string cfg  = write_config(port);
    CHECK(!cfg.empty(), "wrote the plugin config");

    plugin_runtime_args_t a = make_args();
    std::snprintf(a.plugin_specific_config_file_path, sizeof a.plugin_specific_config_file_path, "%s",
                  cfg.c_str());
    CHECK(p_init(&a) == 0, "plugin init succeeds");
    CHECK(p_start() == 0, "plugin start_loop succeeds");

    int fd = s7wire::connect_retry(port);
    CHECK(fd >= 0, "client connects to the built plugin");
    if (fd >= 0)
    {
        CHECK(s7wire::cotp_connect(fd), "COTP connection confirmed");
        CHECK(s7wire::s7_negotiate(fd, 480) > 0, "PDU negotiated");
        s7wire::ReadReply rr = s7wire::read_single(fd, 0x83, 0x06, 0xFFFF, 0);
        CHECK(rr.got, "built plugin answered the oversized ReadVar");
        CHECK(rr.item_code == 0x85, "AS-01 request to the built plugin gets item code 0x85");
        close(fd);
    }

    int fd2 = s7wire::connect_retry(port);
    CHECK(fd2 >= 0 && s7wire::cotp_connect(fd2) && s7wire::s7_negotiate(fd2, 480) > 0,
          "built plugin answers a PDU negotiation on a new connection");
    if (fd2 >= 0)
        close(fd2);

    p_stop();
    p_clean();
    if (!cfg.empty())
        unlink(cfg.c_str());
    dlclose(h);

    if (g_failures == 0)
    {
        std::printf("s7comm wiring: all passed\n");
        return 0;
    }
    std::printf("s7comm wiring: %d failed\n", g_failures);
    return 1;
}
