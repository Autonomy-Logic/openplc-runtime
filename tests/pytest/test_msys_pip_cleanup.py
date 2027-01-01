# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import os
import shutil
import subprocess
from pathlib import Path

import pytest


@pytest.mark.parametrize("status", [0, 7])
def test_msys_pip_cleanup(tmp_path: Path, status: int) -> None:
    scripts = tmp_path / "scripts"
    scripts.mkdir()
    script = scripts / "manage_plugin_venvs.sh"
    shutil.copyfile(Path(__file__).resolve().parents[2] / "scripts" / script.name, script)
    plugin = tmp_path / "core/src/drivers/plugins/python/demo"
    plugin.mkdir(parents=True)
    (plugin / "requirements.txt").touch()
    tools = tmp_path / "venvs/demo/bin"
    tools.mkdir(parents=True)
    for name, command in {
        "uname": "echo MSYS_NT",
        "python": "echo 42.0",
        "pip": 'test -s "$3" || exit 8; echo "$3" > "$TRACE"; exit "$STATUS"',
    }.items():
        tool = tools / name
        tool.write_text("#!/bin/sh\n" + command + "\n")
        tool.chmod(0o755)
    trace = tmp_path / "trace"
    result = subprocess.run(
        ["bash", str(script), "install", "demo"],
        env={
            **os.environ,
            "PATH": f"{tools}:{os.environ['PATH']}",
            "TMPDIR": str(tmp_path),
            "TRACE": str(trace),
            "STATUS": str(status),
        },
        check=False,
        timeout=10,
    )
    assert result.returncode == status
    assert not Path(trace.read_text().strip()).exists()
