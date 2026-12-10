// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "command_line.h"
#include "unix_socket.h"

#include <cerrno>
#include <csignal>
#include <cstdio>
#include <cstring>
#include <string>
#include <sys/socket.h>
#include <thread>
#include <unistd.h>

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

/* Reading end of a socket pair; a thread writes `bytes` to the other end, then closes it. */
class Feed
{
  public:
    explicit Feed(const std::string &bytes)
    {
        int fds[2];
        if (socketpair(AF_UNIX, SOCK_STREAM, 0, fds) != 0)
        {
            std::perror("socketpair");
            return;
        }
        fd     = fds[0];
        writer = std::thread([bytes, w = fds[1]] {
            size_t off = 0;
            while (off < bytes.size())
            {
                ssize_t n = write(w, bytes.data() + off, bytes.size() - off);
                if (n <= 0)
                    break;
                off += (size_t)n;
            }
            close(w);
        });
    }
    ~Feed()
    {
        if (fd >= 0)
            close(fd);
        if (writer.joinable())
            writer.join();
    }
    int fd = -1;

  private:
    std::thread writer;
};

static void test_lines_in_order()
{
    std::printf("consecutive lines\n");
    Feed feed("PING\nSTATUS\n");
    int fd = feed.fd;
    char buf[64];
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 4 && std::strcmp(buf, "PING") == 0,
          "first line read");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 6 && std::strcmp(buf, "STATUS") == 0,
          "second line read");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 0, "peer close reads as 0");
}

static void test_exact_fit()
{
    std::printf("line of exactly max_length - 1 bytes\n");
    Feed feed("abcdefg\nPING\n");
    int fd = feed.fd;
    char buf[8];
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 7 && std::strcmp(buf, "abcdefg") == 0,
          "the full line fits");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 4 && std::strcmp(buf, "PING") == 0,
          "its newline is consumed, the next line is intact");
}

static void test_too_long_is_discarded()
{
    std::printf("over-long line\n");
    std::string longline = "DEBUG:" + std::string(COMMAND_BUFFER_SIZE * 2, 'A');
    Feed feed(longline + "\nSTATUS\n");
    int fd = feed.fd;
    static char buf[COMMAND_BUFFER_SIZE];
    CHECK(read_command_line(fd, buf, sizeof(buf)) == COMMAND_LINE_TOO_LONG,
          "reported as too long");
    CHECK(std::strlen(buf) == COMMAND_BUFFER_SIZE - 1, "buffer holds the start, NUL-terminated");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 6 && std::strcmp(buf, "STATUS") == 0,
          "the rest is discarded and the next line is read whole");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 0, "nothing else is left");
}

static void test_too_long_then_close()
{
    std::printf("over-long line cut by peer close\n");
    Feed feed(std::string(100, 'x'));
    int fd = feed.fd;
    char buf[16];
    CHECK(read_command_line(fd, buf, sizeof(buf)) == COMMAND_LINE_TOO_LONG,
          "reported as too long");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 0, "then the close");
}

static void test_partial_line_then_close()
{
    std::printf("partial line cut by peer close\n");
    Feed feed("PING\nSTOP");
    int fd = feed.fd;
    char buf[16];
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 4 && std::strcmp(buf, "PING") == 0,
          "the complete line is read");
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 0, "the partial line reads as a close");
    CHECK(buf[0] == '\0', "the partial line is not left in the buffer");
}

static void test_empty_lines_skipped()
{
    std::printf("empty lines\n");
    Feed feed("\n\nPING\n");
    int fd = feed.fd;
    char buf[16];
    CHECK(read_command_line(fd, buf, sizeof(buf)) == 4 && std::strcmp(buf, "PING") == 0,
          "empty lines do not read as a close");
}

static void test_reply_sent_whole()
{
    std::printf("reply larger than the socket buffer\n");
    int fds[2];
    if (socketpair(AF_UNIX, SOCK_STREAM, 0, fds) != 0)
    {
        std::perror("socketpair");
        g_failures++;
        return;
    }
    int small = 4096;
    setsockopt(fds[0], SOL_SOCKET, SO_SNDBUF, &small, sizeof(small));
    setsockopt(fds[1], SOL_SOCKET, SO_RCVBUF, &small, sizeof(small));
    std::string reply(256 * 1024, '\0');
    for (size_t i = 0; i < reply.size(); i++)
        reply[i] = (char)('a' + i % 26);
    std::string received;
    std::thread reader([&received, r = fds[1]] {
        char chunk[1000];
        ssize_t n;
        while ((n = read(r, chunk, sizeof(chunk))) > 0)
        {
            received.append(chunk, (size_t)n);
            usleep(100);
        }
    });
    CHECK(send_command_reply(fds[0], reply.data(), reply.size()) == 0, "reported as sent");
    close(fds[0]);
    reader.join();
    close(fds[1]);
    CHECK(received == reply, "every byte arrives, in order");
}

static void test_reply_to_closed_peer()
{
    std::printf("reply to a peer that went away\n");
    std::signal(SIGPIPE, SIG_DFL);
    int fds[2];
    if (socketpair(AF_UNIX, SOCK_STREAM, 0, fds) != 0)
    {
        std::perror("socketpair");
        g_failures++;
        return;
    }
    close(fds[1]);
    const char reply[] = "PONG\n";
    errno = 0;
    CHECK(send_command_reply(fds[0], reply, sizeof(reply) - 1) == -1, "reported as failed");
    CHECK(errno == EPIPE, "EPIPE, and the process is still running");
    close(fds[0]);
}

static void test_bad_arguments()
{
    std::printf("bad arguments\n");
    CHECK(read_command_line(0, nullptr, 8) == -1, "NULL buffer rejected");
    char buf[1];
    CHECK(read_command_line(0, buf, 0) == -1, "zero length rejected");
    CHECK(send_command_reply(0, nullptr, 4) == -1, "NULL reply rejected");
}

int main()
{
    test_lines_in_order();
    test_exact_fit();
    test_too_long_is_discarded();
    test_too_long_then_close();
    test_partial_line_then_close();
    test_empty_lines_skipped();
    test_reply_sent_whole();
    test_reply_to_closed_peer();
    test_bad_arguments();
    if (g_failures == 0)
        std::printf("test_command_line: all passed\n");
    return g_failures == 0 ? 0 : 1;
}
