# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Size limits of a program upload and the reasons a refused upload reports (analyze_zip)."""

import io
import os
import zipfile

import pytest

from webserver import plcapp_management
from webserver.plcapp_management import analyze_zip, build_state

MB = 1024 * 1024


def _zip(files: dict[str, bytes]) -> io.BytesIO:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for name, data in files.items():
            zf.writestr(name, data)
    buf.seek(0)
    return buf


@pytest.fixture(autouse=True)
def _fresh_build_state() -> None:
    build_state.clear()


def test_limits_fit_the_debug_files_of_a_large_project() -> None:
    assert (plcapp_management.MAX_FILE_SIZE, plcapp_management.MAX_TOTAL_SIZE) == (
        128 * MB,
        512 * MB,
    )


def test_a_debug_map_over_ten_megabytes_is_accepted() -> None:
    safe, _ = analyze_zip(_zip({"program.cpp": b"", "debug-map.json": os.urandom(12 * MB)}))
    assert (safe, build_state.refusals) == (True, [])


def test_a_file_over_the_limit_is_refused_with_its_name_and_size(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(plcapp_management, "MAX_FILE_SIZE", 1 * MB)
    safe, _ = analyze_zip(_zip({"program.cpp": b"", "debug-map.json": os.urandom(2 * MB)}))
    assert (safe, build_state.refusals) == (
        False,
        ["debug-map.json is 2 MB, over the 1 MB limit per file"],
    )


def test_a_program_over_the_total_limit_is_refused_with_its_size(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(plcapp_management, "MAX_TOTAL_SIZE", 3 * MB)
    files = {f"part{i}.cpp": os.urandom(1 * MB) for i in range(4)}
    safe, _ = analyze_zip(_zip(files))
    assert (safe, build_state.refusals) == (
        False,
        ["the program unpacks to 4 MB, over the 3 MB limit"],
    )


def test_a_disallowed_file_type_is_named() -> None:
    safe, _ = analyze_zip(_zip({"program.cpp": b"", "tools/run.sh": b""}))
    assert (safe, build_state.refusals) == (
        False,
        ["tools/run.sh: file type not allowed in a program"],
    )


def test_clear_forgets_the_refusals() -> None:
    analyze_zip(_zip({"run.sh": b""}))
    build_state.clear()
    assert build_state.refusals == []


def test_extraction_reads_entries_in_bounded_chunks(
    tmp_path: "os.PathLike[str]", monkeypatch: pytest.MonkeyPatch
) -> None:
    payload = os.urandom(5 * plcapp_management.EXTRACT_CHUNK_SIZE + 123)
    upload = _zip({"debug-map.json": payload, "program.cpp": b"int x;"})
    safe, files = analyze_zip(upload)
    assert safe

    requested: list[int] = []
    real_read = zipfile.ZipExtFile.read

    def recording_read(self: zipfile.ZipExtFile, n: int = -1) -> bytes:
        requested.append(n)
        return real_read(self, n)

    monkeypatch.setattr(zipfile.ZipExtFile, "read", recording_read)
    plcapp_management.safe_extract(upload, str(tmp_path), files)

    assert (tmp_path / "debug-map.json").read_bytes() == payload
    assert (tmp_path / "program.cpp").read_bytes() == b"int x;"
    assert requested
    assert all(0 < n <= plcapp_management.EXTRACT_CHUNK_SIZE for n in requested)


@pytest.mark.parametrize(
    ("method", "label"),
    [(zipfile.ZIP_BZIP2, "bzip2"), (zipfile.ZIP_LZMA, "lzma")],
)
def test_an_entry_compressed_other_than_stored_or_deflate_is_refused(
    method: int, label: str
) -> None:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as zf:
        zf.writestr("program.cpp", b"")
        zf.writestr("debug-map.json", b"\0" * 4096, compress_type=method)
    buf.seek(0)
    safe, _ = analyze_zip(buf)
    assert (safe, build_state.refusals) == (
        False,
        [f"debug-map.json: compression method {label} not allowed; use stored or deflate"],
    )


def test_stored_entries_are_accepted() -> None:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_STORED) as zf:
        zf.writestr("program.cpp", b"int x;")
    buf.seek(0)
    safe, _ = analyze_zip(buf)
    assert (safe, build_state.refusals) == (True, [])


def test_a_size_that_is_not_whole_is_given_with_one_decimal(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(plcapp_management, "MAX_FILE_SIZE", 1 * MB)
    safe, _ = analyze_zip(_zip({"program.cpp": b"", "debug-map.json": os.urandom(MB + MB // 2)}))
    assert (safe, build_state.refusals) == (
        False,
        ["debug-map.json is 1.5 MB, over the 1 MB limit per file"],
    )


def test_control_characters_in_an_entry_name_are_escaped_in_the_reason_and_the_log() -> None:
    name = "ok\n[ERROR] Compilation finished.sh"
    safe, _ = analyze_zip(_zip({"program.cpp": b"", name: b""}))
    expected = "ok\\n[ERROR] Compilation finished.sh: file type not allowed in a program"
    assert (safe, build_state.refusals) == (False, [expected])
    assert build_state.logs == [f"[ERROR] {expected}\n"]
