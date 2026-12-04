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
     * are skipped.
     *
     * @param fd         connected stream socket
     * @param buffer     destination, always NUL-terminated when max_length > 0
     * @param max_length size of buffer
     * @return length of the line without '\n'; 0 when the peer closed before any byte; -1 on a read
     *         error (errno set); COMMAND_LINE_TOO_LONG for an over-long line
     */
    ssize_t read_command_line(int fd, char *buffer, size_t max_length);

#ifdef __cplusplus
}
#endif

#endif // COMMAND_LINE_H
