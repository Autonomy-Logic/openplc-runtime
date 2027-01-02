# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import os
import subprocess
import sys
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parents[3] / "scripts" / "resolve-python-deps.sh"


@pytest.mark.skipif(os.name != "posix", reason="requires Bash and executable shell scripts")
@pytest.mark.parametrize("command", ["./my tools/python", "my-python", "absolute"])
def test_interpreter_is_resolved_from_the_calling_directory(tmp_path, command):
    src = tmp_path / "source"
    src.mkdir()
    (src / "requirements.txt").write_text("demo\n", encoding="utf-8")
    tools = tmp_path / "my tools"
    tools.mkdir()
    interpreter = tools / "python"
    # Stand in for venv and pip so this exercises the resolver without a package index.
    interpreter.write_text(
        r"""#!/usr/bin/env bash
set -eu
[[ "$1" == -m && "$2" == venv ]]
mkdir -p "$3/bin"
ln -s "$TEST_PYTHON" "$3/bin/python"
cat > "$3/bin/pip" <<'PIP'
#!/usr/bin/env bash
while (( $# )); do
    if [[ "$1" == --report ]]; then
        echo '{"install":[{"metadata":{"name":"demo","version":"1.2"}}]}' > "$2"
        break
    fi
    shift
done
PIP
chmod +x "$3/bin/pip"
""",
        encoding="utf-8",
    )
    interpreter.chmod(0o755)
    (tools / "my-python").symlink_to(interpreter)
    env = dict(
        os.environ,
        PATH=f"{tools}:{os.environ['PATH']}",
        PYTHON=str(interpreter) if command == "absolute" else command,
        TEST_PYTHON=sys.executable,
    )
    subprocess.run(["bash", SCRIPT, "source", "out"], cwd=tmp_path, env=env, check=True)
    assert (tmp_path / "out" / "requirements.txt").read_text(encoding="utf-8") == "demo==1.2\n"
