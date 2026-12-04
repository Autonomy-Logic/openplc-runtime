// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "test_file_helpers.h"

#include <stdio.h>

long read_test_file(const char *path, char *buf, size_t size)
{
    if (!path || !buf || size == 0)
    {
        return -1;
    }
    FILE *file = fopen(path, "rb");
    if (!file)
    {
        return -1;
    }
    size_t count = fread(buf, 1, size - 1, file);
    int failed   = ferror(file);
    fclose(file);
    if (failed)
    {
        return -1;
    }
    buf[count] = '\0';
    return (long)count;
}
