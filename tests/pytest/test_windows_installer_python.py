# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""The Windows installer build states the Python version it bundles and stops on another one."""

import re
from pathlib import Path

WORKFLOW = Path(__file__).resolve().parents[2] / ".github" / "workflows" / "windows-installer.yml"
REQUIREMENTS = (
    Path(__file__).resolve().parents[2] / "core/src/drivers/plugins/python/opcua/requirements.txt"
)


LOCK = Path(__file__).resolve().parents[2] / "windows" / "msys2-packages.lock"


def test_the_workflow_installs_a_pinned_msys2_and_checks_its_python():
    text = WORKFLOW.read_text(encoding="utf-8")
    assert re.search(r'^\s*MSYS2_BASE_RELEASE: "\d{4}-\d{2}-\d{2}"\s*$', text, re.MULTILINE)
    assert re.search(r"^\s*MSYS2_BASE_SHA256: [0-9a-f]{64}\s*$", text, re.MULTILINE)
    assert re.search(r'^\s*BUNDLED_PYTHON: "3\.\d+"\s*$', text, re.MULTILINE)
    assert "windows/install-msys2-packages.sh" in text
    assert "$env:BUNDLED_PYTHON" in text
    # Neither a rolling MSYS2 nor a package upgrade may enter the build.
    assert "setup-msys2" not in text
    assert "C:\\msys64" not in text


def test_the_workflow_fails_when_install_sh_changes_the_packages():
    text = WORKFLOW.read_text(encoding="utf-8")
    install = text.index("./install.sh --native")
    assert text.rfind('"pacman -Q"', 0, install) != -1
    assert text.find('"pacman -Q"', install) != -1
    assert "Compare-Object $before $after" in text


def test_the_lock_pins_every_package_with_a_sha256_and_the_checked_python():
    text = WORKFLOW.read_text(encoding="utf-8")
    bundled = re.search(r'BUNDLED_PYTHON: "(3\.\d+)"', text).group(1)
    lines = [
        line
        for line in LOCK.read_text(encoding="utf-8").splitlines()
        if line.strip() and not line.startswith("#")
    ]
    assert lines
    for line in lines:
        assert re.fullmatch(r"[0-9a-f]{64}  [A-Za-z0-9._+-]+\.pkg\.tar\.zst", line), line
    pythons = [line.split("  ")[1] for line in lines if re.search(r"  python-\d", line)]
    assert len(pythons) == 1 and pythons[0].startswith(f"python-{bundled}.")


def test_asyncua_is_pinned_for_python_below_and_from_3_14():
    lines = [
        line.strip()
        for line in REQUIREMENTS.read_text(encoding="utf-8").splitlines()
        if line.startswith("asyncua")
    ]
    assert lines == [
        'asyncua==1.1.8; python_version < "3.14"',
        'asyncua==2.2.0; python_version >= "3.14"',
    ]
