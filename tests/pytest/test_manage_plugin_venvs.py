# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import shutil
import subprocess
from pathlib import Path

import pytest


@pytest.mark.parametrize("count", [0, 1, 2])
def test_list_plugin_venvs(tmp_path: Path, count: int) -> None:
    scripts = tmp_path / "scripts"
    scripts.mkdir()
    source = Path(__file__).resolve().parents[2] / "scripts" / "manage_plugin_venvs.sh"
    script = shutil.copy(source, scripts)
    for index in range(count):
        bin_dir = tmp_path / "venvs" / f"plugin_{index}" / "bin"
        bin_dir.mkdir(parents=True)
        for command in ("python", "pip"):
            tool = bin_dir / command
            tool.write_text("#!/bin/sh\necho 'Python 3.11'\n", encoding="utf-8")
            tool.chmod(0o755)

    result = subprocess.run(
        ["bash", script, "list"], capture_output=True, text=True, check=True
    )
    for index in range(count):
        assert f"plugin_{index}" in result.stdout
    if count:
        assert f"Found {count} virtual environment(s)" in result.stdout
    else:
        assert "No virtual environments directory found" in result.stdout
