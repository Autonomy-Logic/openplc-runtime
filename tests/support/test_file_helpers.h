// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef TESTS_SUPPORT_TEST_FILE_HELPERS_H
#define TESTS_SUPPORT_TEST_FILE_HELPERS_H

#include <stddef.h>

/* Reads at most size - 1 bytes of the file at path into buf and NUL-terminates it.
 * Returns the number of bytes read, or -1 when the file cannot be opened or read. */
long read_test_file(const char *path, char *buf, size_t size);

#endif // TESTS_SUPPORT_TEST_FILE_HELPERS_H
