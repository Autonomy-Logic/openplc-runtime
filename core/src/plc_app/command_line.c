// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "command_line.h"

#include <errno.h>
#include <unistd.h>

/* Read up to and including the next '\n'. Returns 1 when found, 0 on EOF, -1 on error. */
static int discard_to_newline(int fd)
{
    char ch;
    for (;;)
    {
        ssize_t n = read(fd, &ch, 1);
        if (n < 0 && errno == EINTR)
            continue;
        if (n <= 0)
            return (int)n;
        if (ch == '\n')
            return 1;
    }
}

ssize_t read_command_line(int fd, char *buffer, size_t max_length)
{
    if (buffer == NULL || max_length == 0)
    {
        errno = EINVAL;
        return -1;
    }

    size_t total = 0;
    buffer[0]    = '\0';
    for (;;)
    {
        char ch;
        ssize_t n = read(fd, &ch, 1);
        if (n < 0 && errno == EINTR)
            continue;
        if (n < 0)
            return -1;
        if (n == 0)
        {
            buffer[total] = '\0';
            return (ssize_t)total;
        }
        if (ch == '\n')
        {
            if (total == 0)
                continue;
            buffer[total] = '\0';
            return (ssize_t)total;
        }
        if (total >= max_length - 1)
        {
            buffer[total] = '\0';
            int rc        = discard_to_newline(fd);
            return rc < 0 ? -1 : COMMAND_LINE_TOO_LONG;
        }
        buffer[total++] = ch;
    }
}
