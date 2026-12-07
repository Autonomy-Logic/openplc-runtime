# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Reading one ZIP entry with a bound on its decompressed size.

``ZipFile.read`` decompresses an entry whole before it applies the size the entry declares, so
a deflate entry that declares a few hundred bytes can expand to hundreds of MB in memory. These
helpers read at most one byte past the limit instead.
"""

from __future__ import annotations

import zipfile

_MB = 1024 * 1024


class EntryTooLargeError(ValueError):
    """An entry decompresses past the limit given for it."""


def size_label(size: int) -> str:
    """A byte count as whole MB or KB when it is one, otherwise in bytes."""
    if size % _MB == 0:
        return f"{size // _MB} MB"
    if size % 1024 == 0:
        return f"{size // 1024} KB"
    return f"{size} bytes"


def read_entry_bounded(zf: zipfile.ZipFile, info: zipfile.ZipInfo, limit: int) -> bytes:
    """The entry's content, decompressing at most ``limit + 1`` bytes.

    Raises ``EntryTooLargeError`` naming the entry and the limit when it declares or holds more.
    """
    if info.file_size > limit:
        raise EntryTooLargeError(f"{info.filename} is over the {size_label(limit)} limit")
    with zf.open(info) as entry:
        data = entry.read(limit + 1)
    if len(data) > limit:
        raise EntryTooLargeError(f"{info.filename} is over the {size_label(limit)} limit")
    return data
