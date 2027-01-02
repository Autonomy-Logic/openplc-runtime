# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import pytest

from webserver import version


@pytest.fixture()
def version_file(tmp_path, monkeypatch):
    monkeypatch.setattr(version, "__file__", str(tmp_path / "webserver" / "version.py"))
    monkeypatch.setenv("RUNTIME_VERSION", "dev")
    return tmp_path / "VERSION"


@pytest.mark.parametrize("prefix", [b"", b"\xef\xbb\xbf"])
def test_local_version_has_no_bom_or_trailing_whitespace(version_file, prefix):
    version_file.write_bytes(prefix + b"v4.1.3\r\n")
    assert version._resolve_runtime_version() == "v4.1.3"


def test_unreadable_version_falls_back_to_dev(version_file):
    version_file.write_bytes(b"\xff\xfev\x00")
    assert version._resolve_runtime_version() == "dev"


def test_explicit_version_takes_precedence(version_file, monkeypatch):
    version_file.write_text("v4.1.3", encoding="utf-8")
    monkeypatch.setenv("RUNTIME_VERSION", "v4.2.0")
    assert version._resolve_runtime_version() == "v4.2.0"
