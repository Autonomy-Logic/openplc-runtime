// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#ifndef NETSVC_TEXT_H
#define NETSVC_TEXT_H

#include <stddef.h>

#ifdef __cplusplus
extern "C"
{
#endif

    /**
     * Copies `len` bytes of untrusted text into `out` for a log line: printable
     * ASCII is kept, a backslash and every other byte become \xNN. Never writes
     * past `cap` and always terminates `out` when `cap` is not 0; text that does not
     * fit is cut at a whole escape.
     *
     * @return The length written, terminator excluded.
     */
    size_t netsvc_escape(char *out, size_t cap, const char *in, size_t len);

    /** Overwrites `len` bytes with zeros in a way the compiler cannot drop, for secrets. */
    void netsvc_secure_zero(void *buf, size_t len);

#ifdef __cplusplus
}
#endif

#endif
