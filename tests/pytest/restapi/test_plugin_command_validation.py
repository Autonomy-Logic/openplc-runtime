# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""POST /api/plugin-command refuses a plugin name that would change the command socket line."""

from typing import Optional

import pytest
from conftest import auth

from webserver import restapi
from webserver.runtimemanager import RuntimeManager

_OK_REPLY = b'PLUGIN_CMD:OK:{"status": "ok"}\n'

INJECTION_NAMES = [
    "x\nSTOP\n",
    "x\nPLUGIN_CMD:mqtt",
    'mqtt:{"command":"status"}',
    "x\nDEBUG:1:2:3\ny",
    "x\nSTATS\ny",
    "x\nPING\ny",
    "ethercat\n",
    "ethercat\r\nSTART",
    "ether\x00cat",
    "ethercat:",
    ":ethercat",
    "x" * 64,
    "ether cat",
]


class _RecordingSocket:
    """Stands in for the connected runtime socket: answers one line, records what it was sent."""

    def __init__(self, reply: bytes) -> None:
        self.reply = reply
        self.sent = b""
        self.blocking = True

    def sendall(self, data: bytes) -> None:
        self.sent += data

    def setblocking(self, flag: bool) -> None:
        self.blocking = flag

    def settimeout(self, timeout: Optional[float]) -> None:
        self.blocking = True

    def recv(self, size: int) -> bytes:
        if not self.blocking or not self.sent:
            raise BlockingIOError
        reply, self.reply = self.reply, b""
        return reply

    def close(self) -> None:
        pass


@pytest.fixture()
def runtime_socket(monkeypatch) -> _RecordingSocket:
    """The real POST dispatcher and plugin-command handler over a recording runtime socket."""
    from webserver import app as app_module

    manager = RuntimeManager(
        runtime_path="/bin/true",
        plc_socket="/nonexistent/plc.sock",
        log_socket="/nonexistent/log.sock",
    )
    fake = _RecordingSocket(_OK_REPLY)
    manager.runtime_socket.sock = fake
    monkeypatch.setattr(app_module, "runtime_manager", manager)
    monkeypatch.setattr(restapi, "_handler_callback_post", app_module.restapi_callback_post)
    return fake


def _post(client, token: str, body: dict):
    return client.post("/api/plugin-command", json=body, headers=auth(token))


@pytest.mark.parametrize("name", INJECTION_NAMES)
def test_an_injecting_plugin_name_is_refused_and_nothing_is_sent(
    client, admin_token, runtime_socket, name: str
) -> None:
    resp = _post(client, admin_token, {"plugin": name, "command": "status", "params": {}})

    assert resp.status_code == 400
    assert resp.get_json() == {"error": "Invalid plugin name"}
    assert runtime_socket.sent == b""


@pytest.mark.parametrize("name", [7, 1.5, True, ["ethercat"], {"name": "ethercat"}])
def test_a_plugin_name_that_is_not_a_string_is_refused(
    client, admin_token, runtime_socket, name: object
) -> None:
    resp = _post(client, admin_token, {"plugin": name, "command": "status"})

    assert resp.status_code == 400
    assert resp.get_json() == {"error": "Invalid plugin name"}
    assert runtime_socket.sent == b""


@pytest.mark.parametrize("name", ["ethercat", "modbus_slave", "A-b_9", "x" * 63])
def test_a_valid_plugin_name_reaches_the_socket_as_one_line(
    client, admin_token, runtime_socket, name: str
) -> None:
    resp = _post(client, admin_token, {"plugin": name, "command": "status", "params": {"a": 1}})

    assert resp.status_code == 200
    assert resp.get_json() == {"status": "ok"}
    expected = f'PLUGIN_CMD:{name}:{{"command": "status", "params": {{"a": 1}}}}\n'
    assert runtime_socket.sent == expected.encode()


def test_a_newline_in_the_command_or_params_stays_inside_the_json_payload(
    client, admin_token, runtime_socket
) -> None:
    body = {"plugin": "ethercat", "command": "scan\nSTOP", "params": {"k\nSTOP": "v\nSTOP\x00"}}

    resp = _post(client, admin_token, body)

    assert resp.status_code == 200
    assert runtime_socket.sent.count(b"\n") == 1
    assert runtime_socket.sent.endswith(b"\n")
    assert b"\x00" not in runtime_socket.sent


def test_a_missing_plugin_or_command_keeps_its_answer(client, admin_token, runtime_socket) -> None:
    resp = _post(client, admin_token, {"command": "status"})

    assert resp.status_code == 200
    assert resp.get_json() == {"error": "Missing 'plugin' or 'command'"}
    assert runtime_socket.sent == b""


@pytest.mark.parametrize("name", INJECTION_NAMES + [None, 7, ["ethercat"]])
def test_the_command_builder_refuses_an_invalid_name_by_itself(
    runtime_socket, name: object
) -> None:
    from webserver import app as app_module

    result = app_module.runtime_manager.send_plugin_command(name, '{"command": "status"}')

    assert result == {"error": "Invalid plugin name"}
    assert runtime_socket.sent == b""
