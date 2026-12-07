# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Reading one ZIP entry with a bound on its decompressed size."""

import io
import zipfile

import pytest

from webserver.zip_entry import EntryTooLargeError, read_entry_bounded, size_label


def _zip(name: str, data: bytes) -> zipfile.ZipFile:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        zf.writestr(name, data)
    buf.seek(0)
    return zipfile.ZipFile(buf)


def _lying_zip(name: str, data: bytes, declared: int) -> zipfile.ZipFile:
    """A deflate entry whose headers declare `declared` bytes while it holds all of `data`."""
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        zf.writestr(name, data)
    raw = bytearray(buf.getvalue())
    local = raw.find(b"PK\x03\x04")
    raw[local + 22 : local + 26] = declared.to_bytes(4, "little")
    central = raw.find(b"PK\x01\x02")
    raw[central + 24 : central + 28] = declared.to_bytes(4, "little")
    return zipfile.ZipFile(io.BytesIO(bytes(raw)))


@pytest.fixture
def read_sizes(monkeypatch: pytest.MonkeyPatch) -> list:
    sizes: list = []
    original = zipfile.ZipExtFile.read

    def spy(self, n=-1):
        sizes.append(n)
        return original(self, n)

    monkeypatch.setattr(zipfile.ZipExtFile, "read", spy)
    return sizes


def test_an_entry_within_the_limit_is_returned_whole() -> None:
    zf = _zip("conf/a.json", b"x" * 1000)
    assert read_entry_bounded(zf, zf.getinfo("conf/a.json"), 1000) == b"x" * 1000


def test_an_entry_past_the_limit_is_refused_with_its_name_and_limit() -> None:
    zf = _zip("conf/a.json", b"x" * 2048)
    with pytest.raises(EntryTooLargeError, match=r"conf/a\.json is over the 1 KB limit"):
        read_entry_bounded(zf, zf.getinfo("conf/a.json"), 1024)


def test_an_entry_that_declares_less_than_it_holds_is_never_read_unbounded(
    read_sizes: list,
) -> None:
    zf = _lying_zip("conf/a.json", b"\0" * (4 * 1024 * 1024), declared=200)
    with pytest.raises(zipfile.BadZipFile, match="Bad CRC-32"):
        read_entry_bounded(zf, zf.getinfo("conf/a.json"), 1024)
    assert read_sizes and all(n is not None and 0 <= n <= 1025 for n in read_sizes)


@pytest.mark.parametrize(
    ("size", "label"),
    [
        (128 * 1024 * 1024, "128 MB"),
        (3 * 1024 * 1024 // 2, "1.5 MB"),
        (16 * 1024, "16 KB"),
        (1536, "1.5 KB"),
        (1000, "1000 bytes"),
    ],
)
def test_size_label(size: int, label: str) -> None:
    assert size_label(size) == label
