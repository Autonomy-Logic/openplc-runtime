# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""EtherDOG supervision helpers: legacy upload detection, command transport, route shaping."""

import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

import pytest

from webserver import etherdog_manager
from webserver.discovery.discovery_routes import _with_plugin_state
from webserver.etherdog_manager import (
    EtherDogManager,
    EtherDogUnavailable,
    legacy_ethercat_config_in_use,
)
from webserver.plugin_config_model import PluginsConfiguration


def test_legacy_config_detected_only_with_masters(tmp_path: Path) -> None:
    assert not legacy_ethercat_config_in_use(tmp_path)

    legacy = tmp_path / "ethercat.json"
    legacy.write_text("")
    assert not legacy_ethercat_config_in_use(tmp_path)

    legacy.write_text("[]")
    assert not legacy_ethercat_config_in_use(tmp_path)

    legacy.write_text(json.dumps([{"name": "m", "protocol": "ETHERCAT", "config": {}}]))
    assert legacy_ethercat_config_in_use(tmp_path)


def test_plugin_state_added_next_to_state() -> None:
    result = _with_plugin_state({"masters": [{"name": "m", "state": "OPERATIONAL"}]})
    assert result["masters"][0]["plugin_state"] == "OPERATIONAL"
    assert _with_plugin_state({"error": "x"}) == {"error": "x"}


def test_ethercat_plugin_reads_iomapping_file(tmp_path: Path) -> None:
    conf_dir = tmp_path / "conf"
    conf_dir.mkdir()
    (conf_dir / "ethercat_iomapping.json").write_text('{"version": 1, "masters": []}')
    (conf_dir / "ethercat_busconfig.json").write_text("[]")
    plugins = tmp_path / "plugins.conf"
    plugins.write_text("ethercat,./build/plugins/libethercat_plugin.so,0,1,,\n")

    config = PluginsConfiguration.from_file(str(plugins))
    config.update_plugins_from_config_dir(str(conf_dir))
    ethercat = next(p for p in config.plugins if p.name == "ethercat")
    assert ethercat.enabled
    assert ethercat.config_path.endswith("ethercat_iomapping.json")


class FakeEtherDog:
    """Unix-socket server that records each command and echoes it back.

    ``hello_reply``, when set, overrides the reply sent to the ``hello`` command so
    tests can simulate a features array or an older EtherDOG's bare success.
    """

    def __init__(self, path: str, hello_reply: dict | list | None = None) -> None:
        self.path = path
        self.received: list[str] = []
        self.hello_reply = hello_reply
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.bind(path)
        self.sock.listen(4)
        self.thread = threading.Thread(target=self._serve, daemon=True)
        self.thread.start()

    def _serve(self) -> None:
        while True:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                return
            with conn, conn.makefile("rw", encoding="utf-8") as f:
                for line in f:
                    command = json.loads(line)["command"]
                    self.received.append(command)
                    if command == "hello" and self.hello_reply is not None:
                        f.write(json.dumps(self.hello_reply) + "\n")
                    else:
                        f.write(json.dumps({"status": "success", "echo": command}) + "\n")
                    f.flush()

    def close(self) -> None:
        self.sock.close()


@pytest.fixture
def run_dir():
    with tempfile.TemporaryDirectory(prefix="edog", dir="/tmp") as d:
        yield Path(d)


def _manager(run_dir: Path) -> EtherDogManager:
    binary = run_dir / "etherdog-bin"
    binary.write_text("")
    return EtherDogManager(binary=str(binary), run_dir=run_dir, busconfig=run_dir / "bus.json")


def test_non_object_hello_returns_an_error_without_sending_command(run_dir: Path) -> None:
    server = FakeEtherDog(str(run_dir / "etherdog.socket"), hello_reply=[])
    try:
        reply = _manager(run_dir).plugin_style_command({"command": "status"}, timeout=1.0)
        assert reply == {"error": etherdog_manager.DEFAULT_PUBLIC_MESSAGE}
        assert server.received == ["hello"]
    finally:
        server.close()


def test_command_says_hello_and_returns_reply(run_dir: Path) -> None:
    server = FakeEtherDog(str(run_dir / "etherdog.socket"))
    try:
        reply = _manager(run_dir).command({"command": "status"})
        assert reply == {"status": "success", "echo": "status"}
        assert server.received == ["hello", "status"]
    finally:
        server.close()


def test_session_file_names_endpoint_transport_and_busconfig(run_dir: Path) -> None:
    manager = _manager(run_dir)
    manager._write_session()
    session = json.loads(manager.paths.session_file.read_text())
    assert session["control"] == f"unix:{run_dir / 'etherdog.socket'}"
    assert session["data"] in ("unix", "udp")
    assert session["busconfig"] == str((run_dir / "bus.json").resolve())
    assert "token" not in session
    assert os.stat(manager.paths.session_file).st_mode & 0o077 == 0


def test_session_file_is_not_written_through_a_symlink(run_dir: Path) -> None:
    manager = _manager(run_dir)
    target = run_dir / "elsewhere"
    target.write_text("keep")
    manager.paths.session_file.symlink_to(target)
    with pytest.raises(OSError):
        manager._write_session()
    assert target.read_text() == "keep"


def test_upload_stops_the_bus_and_only_stages_the_config(run_dir: Path) -> None:
    server = FakeEtherDog(str(run_dir / "etherdog.socket"))
    manager = _manager(run_dir)
    manager._running = True
    manager._process = subprocess.Popen(["sleep", "30"])
    source = run_dir / "upload.json"
    source.write_text("[]")
    try:
        manager.apply_busconfig(source)
        assert (run_dir / "bus.json").read_text() == "[]"
        assert server.received == ["hello", "stop"]  # the plugin configures and starts it

        manager.apply_busconfig(None)
        assert not (run_dir / "bus.json").exists()
    finally:
        manager._process.kill()
        manager._process.wait()
        server.close()


def test_leftover_etherdog_is_killed(run_dir: Path) -> None:
    """Kills a copy of the interpreter, not of "sleep": a coreutils built as a
    multi-call binary dispatches on argv[0] and exits at once under another name.
    PYTHONHOME is the base prefix because a venv carries no standard library."""
    binary = run_dir / "etherdog-bin"
    shutil.copy(sys.executable, binary)
    leftover = subprocess.Popen(
        [str(binary), "-c", "import time; time.sleep(30)"],
        env={**os.environ, "PYTHONHOME": sys.base_prefix},
    )
    try:
        deadline = time.monotonic() + 10
        while leftover.poll() is None and time.monotonic() < deadline:
            if etherdog_manager._processes_running(str(binary)):
                break
            time.sleep(0.05)
        assert leftover.poll() is None, (
            f"the leftover died before the probe, returncode={leftover.returncode}"
        )

        manager = EtherDogManager(binary=str(binary), run_dir=run_dir)
        found = etherdog_manager._processes_running(str(binary))
        try:
            exe = os.readlink(f"/proc/{leftover.pid}/exe")
        except OSError as error:
            exe = repr(error)
        assert found == [leftover.pid], (
            f"exe={exe!r} binary={os.path.realpath(binary)!r} alive={leftover.poll() is None}"
        )
        manager._kill_leftovers()
        assert leftover.wait(timeout=5) != 0
    finally:
        if leftover.poll() is None:
            leftover.kill()


def test_startup_errors_on_stderr_are_logged_as_errors(run_dir: Path, monkeypatch, caplog) -> None:
    monkeypatch.setattr(etherdog_manager, "READY_TIMEOUT_S", 0.3)
    manager = _fake_binary(
        run_dir, "echo '[2026-01-01 00:00:00] [ERROR] [BUS] bad config'; sleep 30"
    )
    try:
        with caplog.at_level("ERROR"):
            manager._spawn()
            assert _wait_for(lambda: any("bad config" in r.message for r in caplog.records))
        record = next(r for r in caplog.records if "bad config" in r.message)
        assert record.levelname == "ERROR"
        assert record.message == "[BUS] bad config"
    finally:
        manager._process.kill()
        manager._process.wait()


def test_stop_reaps_a_process_it_had_to_kill(run_dir: Path, monkeypatch) -> None:
    manager = _fake_binary(run_dir, "trap '' TERM INT; sleep 30")
    manager._process = subprocess.Popen([manager.paths.binary])
    manager._running = True
    monkeypatch.setattr(manager, "command", lambda *a, **k: {})
    real_wait = manager._process.wait

    def short_wait(timeout=None):
        return real_wait(timeout=0.2 if timeout == 10 else timeout)

    monkeypatch.setattr(manager._process, "wait", short_wait)
    manager.stop()
    assert manager._process.returncode is not None


def _fake_binary(run_dir: Path, body: str) -> EtherDogManager:
    """An executable that counts its launches in <run_dir>/launches, then runs @body."""
    binary = run_dir / "etherdog-bin"
    binary.write_text(f'#!/bin/sh\necho x >> "{run_dir}/launches"\n{body}\n')
    binary.chmod(0o755)
    return EtherDogManager(binary=str(binary), run_dir=run_dir)


def _launches(run_dir: Path) -> int:
    path = run_dir / "launches"
    return len(path.read_text().splitlines()) if path.exists() else 0


def _wait_for(predicate, timeout: float = 5.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(0.05)
    return False


def _session(manager: EtherDogManager) -> dict:
    return json.loads(manager.paths.session_file.read_text())


def test_missing_binary_disables_without_raising(run_dir: Path) -> None:
    manager = EtherDogManager(binary=str(run_dir / "absent"), run_dir=run_dir)
    manager.start()
    assert "not installed" in manager.disabled_reason
    assert "not installed" in _session(manager)["disabled"]
    assert "not installed" in manager.plugin_style_command({"command": "status"}, 1.0)["error"]


def test_missing_npcap_disables_after_one_exit(run_dir: Path, monkeypatch) -> None:
    monkeypatch.setattr(etherdog_manager, "IS_WINDOWS", True)
    manager = _fake_binary(
        run_dir,
        "echo 'etherdog.exe: error while loading shared libraries: wpcap.dll: "
        "cannot open shared object file' >&2; exit 127",
    )
    manager.start()
    assert _wait_for(lambda: manager.disabled_reason is not None)
    assert manager.disabled_reason == etherdog_manager.NPCAP_REASON
    assert _session(manager)["disabled"] == etherdog_manager.NPCAP_REASON
    time.sleep(0.5)
    assert _launches(run_dir) == 1


def test_missing_library_on_linux_is_fatal(run_dir: Path, monkeypatch) -> None:
    monkeypatch.setattr(etherdog_manager, "IS_WINDOWS", False)
    manager = _fake_binary(
        run_dir, "echo 'libfoo.so: cannot open shared object file' >&2; exit 127"
    )
    manager.start()
    assert _wait_for(lambda: manager.disabled_reason is not None)
    assert "libfoo.so" in manager.disabled_reason
    assert _launches(run_dir) == 1


def test_rapid_exits_disable_after_limit(run_dir: Path) -> None:
    manager = _fake_binary(run_dir, "exit 1")
    manager.start()
    assert _wait_for(lambda: manager.disabled_reason is not None)
    assert f"{etherdog_manager.MAX_RAPID_EXITS} times" in manager.disabled_reason
    assert _launches(run_dir) == etherdog_manager.MAX_RAPID_EXITS


def test_restart_is_immediate(run_dir: Path, monkeypatch) -> None:
    monkeypatch.setattr(etherdog_manager, "READY_TIMEOUT_S", 0.2)
    # First launch exits, the second stays up
    manager = _fake_binary(
        run_dir, f'[ "$(wc -l < "{run_dir}/launches")" -gt 1 ] && exec sleep 30\nexit 1'
    )
    started = time.monotonic()
    manager.start()
    try:
        assert _wait_for(lambda: _launches(run_dir) == 2, timeout=3.0)
        assert time.monotonic() - started < 2.0
        assert manager.disabled_reason is None
    finally:
        manager._running = False
        if manager._process is not None:
            manager._process.kill()


def test_new_program_retries_disabled_etherdog(run_dir: Path) -> None:
    manager = _fake_binary(run_dir, "exit 1")
    manager.start()
    assert _wait_for(lambda: manager.disabled_reason is not None)
    manager.apply_busconfig(None)
    assert _wait_for(lambda: _launches(run_dir) > etherdog_manager.MAX_RAPID_EXITS)
    assert _wait_for(lambda: manager.disabled_reason is not None)


def test_clean_exit_is_not_restarted(run_dir: Path) -> None:
    manager = _fake_binary(run_dir, "exit 0")
    manager.start()
    assert _wait_for(lambda: not manager._running)
    time.sleep(0.5)
    assert _launches(run_dir) == 1
    assert manager.disabled_reason is None


def test_interface_names_accept_linux_and_npcap_devices() -> None:
    from webserver.discovery.ethercat_discovery import _validate_interface_name

    assert _validate_interface_name("eth0")[0]
    assert _validate_interface_name(r"\Device\NPF_{4815A5BB-BD8C-401C-8C2F-A81AFDD6EC0D}")[0]
    assert _validate_interface_name(r"\Device\NPF_Loopback")[0]
    assert not _validate_interface_name(r"\Device\NPF_{x}; rm -rf /")[0]
    assert not _validate_interface_name("a" * 16)[0]
    assert not _validate_interface_name("eth0;reboot")[0]


# --- errors returned to API clients carry no internal detail -------------------------------


def test_missing_binary_error_hides_the_path(run_dir: Path) -> None:
    manager = EtherDogManager(binary=str(run_dir / "secret" / "etherdog"), run_dir=run_dir)
    manager.start()
    error = manager.plugin_style_command({"command": "status"}, 1.0)["error"]
    assert (
        error == etherdog_manager.PUBLIC_MESSAGES[etherdog_manager.EtherDogErrorKind.NOT_INSTALLED]
    )
    assert "secret" not in error
    assert "secret" in manager.disabled_reason  # the detail stays for the log


def test_unstartable_binary_error_hides_the_os_error(run_dir: Path) -> None:
    binary = run_dir / "etherdog-bin"
    binary.write_text("")  # present but not executable
    manager = EtherDogManager(binary=str(binary), run_dir=run_dir)
    manager.start()
    assert _wait_for(lambda: manager.disabled_reason is not None)
    error = manager.plugin_style_command({"command": "status"}, 1.0)["error"]
    assert error == "EtherDOG cannot be started"
    assert "Errno" not in error and str(run_dir) not in error


def test_unreachable_error_hides_the_socket_error(run_dir: Path) -> None:
    manager = _manager(run_dir)  # installed, nothing listening
    error = manager.plugin_style_command({"command": "status"}, 1.0)["error"]
    assert error == "EtherDOG is not reachable"


def test_unknown_failure_gets_the_default_message() -> None:
    assert (
        EtherDogUnavailable("anything internal").public_message
        == etherdog_manager.DEFAULT_PUBLIC_MESSAGE
    )


def test_npcap_reason_is_shown_as_is(run_dir: Path, monkeypatch) -> None:
    monkeypatch.setattr(etherdog_manager, "IS_WINDOWS", True)
    manager = _fake_binary(
        run_dir, "echo 'wpcap.dll: cannot open shared object file' >&2; exit 127"
    )
    manager.start()
    assert _wait_for(lambda: manager.disabled_reason is not None)
    error = manager.plugin_style_command({"command": "status"}, 1.0)["error"]
    assert error == etherdog_manager.NPCAP_REASON


# --- supervisor lifecycle -------------------------------------------------------------------


def test_second_start_does_not_start_a_second_supervisor(run_dir: Path, monkeypatch) -> None:
    monkeypatch.setattr(etherdog_manager, "READY_TIMEOUT_S", 0.2)
    manager = _fake_binary(run_dir, "exec sleep 30")
    manager.start()
    try:
        assert _wait_for(lambda: _launches(run_dir) == 1)
        first = manager._monitor
        manager.start()
        assert manager._monitor is first
        time.sleep(0.5)
        assert _launches(run_dir) == 1
    finally:
        manager._running = False
        if manager._process is not None:
            manager._process.kill()


def test_command_captures_hello_features_and_version(run_dir: Path) -> None:
    hello = {
        "status": "success",
        "name": "EtherDOG",
        "version": "0.5.0",
        "protocol": 1,
        "features": [
            "ethercat.dynamic_alloc",
            "ethercat.sdo_byte_string",
            "ethercat.sdo_complete_access",
            "ethercat.scan_modules",
        ],
    }
    server = FakeEtherDog(str(run_dir / "etherdog.socket"), hello_reply=hello)
    try:
        manager = _manager(run_dir)
        assert manager.get_last_hello() == (None, None)
        manager.command({"command": "status"})
        features, version = manager.get_last_hello()
        assert features == [
            "ethercat.dynamic_alloc",
            "ethercat.sdo_byte_string",
            "ethercat.sdo_complete_access",
            "ethercat.scan_modules",
        ]
        assert version == "0.5.0"
    finally:
        server.close()


def test_each_hello_replaces_the_cached_features(run_dir: Path) -> None:
    """A hello without features or version (an older EtherDOG) clears the cache: the
    capability gate must not see features of a process that is no longer there."""
    older = {"status": "success"}
    newer = {
        "status": "success",
        "name": "EtherDOG",
        "version": "1.0.0",
        "features": ["ethercat.dynamic_alloc"],
    }
    server = FakeEtherDog(str(run_dir / "etherdog.socket"), hello_reply=newer)
    try:
        manager = _manager(run_dir)
        manager.command({"command": "status"})
        assert manager.get_last_hello() == (["ethercat.dynamic_alloc"], "1.0.0")
        server.hello_reply = older
        manager.command({"command": "status"})
        assert manager.get_last_hello() == (None, None)
    finally:
        server.close()


def test_stop_and_disable_clear_the_cached_hello(run_dir: Path) -> None:
    hello = {"status": "success", "version": "1.0.0", "features": ["ethercat.scan_modules"]}
    server = FakeEtherDog(str(run_dir / "etherdog.socket"), hello_reply=hello)
    try:
        manager = _manager(run_dir)
        manager.command({"command": "status"})
        assert manager.get_last_hello()[1] == "1.0.0"
        manager.stop()
        assert manager.get_last_hello() == (None, None)
        manager.command({"command": "status"})
        assert manager.get_last_hello()[1] == "1.0.0"
        manager._disable("test")
        assert manager.get_last_hello() == (None, None)
    finally:
        server.close()


def test_stop_during_leftover_cleanup_spawns_nothing(run_dir: Path, monkeypatch) -> None:
    cleanup_started = threading.Event()
    release_cleanup = threading.Event()

    def slow_cleanup(self: EtherDogManager) -> None:
        cleanup_started.set()
        release_cleanup.wait(5)

    monkeypatch.setattr(EtherDogManager, "_kill_leftovers", slow_cleanup)
    manager = _fake_binary(run_dir, "exec sleep 30")
    manager.start()
    assert cleanup_started.wait(5)
    stopper = threading.Thread(target=manager.stop)
    stopper.start()
    time.sleep(0.2)
    release_cleanup.set()
    stopper.join(10)
    assert not stopper.is_alive()
    time.sleep(0.5)
    assert _launches(run_dir) == 0
    assert manager._process is None
