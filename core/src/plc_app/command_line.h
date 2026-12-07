// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef COMMAND_LINE_H
#define COMMAND_LINE_H

#include <stddef.h>
#include <sys/types.h>

#ifdef __cplusplus
extern "C"
{
#endif

/** Returned by read_command_line when the line did not fit; the rest of it was discarded. */
#define COMMAND_LINE_TOO_LONG ((ssize_t) - 2)

    /**
     * @brief Read one '\n'-terminated line from a stream socket.
     *
     * A line that does not fit in max_length - 1 bytes is read and discarded up to its '\n', so the
     * next call starts on the next line. The buffer then holds the start of the line. Empty lines
     * are skipped. Bytes the peer sent before closing without a '\n' are dropped, never returned.
     *
     * @param fd         connected stream socket
     * @param buffer     destination, always NUL-terminated when max_length > 0
     * @param max_length size of buffer
     * @return length of the line without '\n'; 0 when the peer closed before a complete line; -1 on
     * a read error (errno set); COMMAND_LINE_TOO_LONG for an over-long line
     */
    ssize_t read_command_line(int fd, char *buffer, size_t max_length);

    /**
     * @brief Send a whole reply on a stream socket.
     *
     * Repeats send() until every byte is written, retrying on EINTR. Sends with MSG_NOSIGNAL where
     * available, so a peer that went away yields EPIPE instead of SIGPIPE.
     *
     * @param fd     connected stream socket
     * @param reply  bytes to send
     * @param len    number of bytes
     * @return 0 when all len bytes were sent; -1 on error (errno set)
     */
    int send_command_reply(int fd, const char *reply, size_t len);

#ifdef __cplusplus
}
#endif

#endif // COMMAND_LINE_H
