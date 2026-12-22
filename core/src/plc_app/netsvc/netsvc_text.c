// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include "netsvc_text.h"

size_t netsvc_escape(char *out, size_t cap, const char *in, size_t len)
{
    static const char hex[] = "0123456789abcdef";
    size_t used             = 0;
    if (cap == 0)
        return 0;
    for (size_t i = 0; i < len; ++i)
    {
        unsigned char c = (unsigned char)in[i];
        if (c >= 0x20 && c < 0x7f && c != '\\')
        {
            if (used + 1 >= cap)
                break;
            out[used++] = (char)c;
        }
        else
        {
            if (used + 4 >= cap)
                break;
            out[used++] = '\\';
            out[used++] = 'x';
            out[used++] = hex[c >> 4];
            out[used++] = hex[c & 0x0f];
        }
    }
    out[used] = '\0';
    return used;
}

void netsvc_secure_zero(void *buf, size_t len)
{
    volatile unsigned char *p = (volatile unsigned char *)buf;
    while (len-- > 0)
        *p++ = 0;
}
