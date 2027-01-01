# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import os
import shutil
import subprocess
from pathlib import Path


def test_pytest_script_uses_its_checkout(tmp_path: Path) -> None:
    root = tmp_path / "runtime checkout"
    script = root / "scripts/run-pytest.sh"
    script.parent.mkdir(parents=True)
    shutil.copyfile(Path(__file__).resolve().parents[2] / "scripts" / script.name, script)
    tools = root / "venvs/test-env/bin"
    tools.mkdir(parents=True)
    (tools / "activate").write_text(
        'pip() { :; }\npytest() { printf "%s\\n" "$PWD" >> "$TRACE"; }\n'
    )
    trace = tmp_path / "trace"
    subprocess.run(
        ["bash", str(script)],
        cwd=tmp_path,
        env={**os.environ, "TRACE": str(trace)},
        check=True,
        timeout=10,
    )
    assert trace.read_text().splitlines() == [str(root), str(root)]
    assert (root / "pytest.ini").exists()
    assert not (tmp_path / "pytest.ini").exists()
