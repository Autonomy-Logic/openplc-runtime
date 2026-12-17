# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""SyncUnixClient stays in step with the runtime after a late, doubled or refused reply."""

import os
import shutil
import socket
import tempfile
import threading
import time
from collections.abc import Iterator

import pytest

from webserver.unixclient import (
    INVALID_REPLY,
    MAX_COMMAND_LENGTH,
    TOO_LONG_REPLY,
    SyncUnixClient,
)


class FakeRuntime:
    """Line server: replies `<CMD>:OK`, late for SLOW, twice for DOUBLE."""

    def __init__(self, path: str) -> None:
        self.path = path
        self.received: list[str] = []
        self.connections = 0
        self._server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self._server.bind(path)
        self._server.listen(4)
        self._stop = False
        self._thread = threading.Thread(target=self._accept, daemon=True)
        self._thread.start()

    def _accept(self) -> None:
        while not self._stop:
            try:
                conn, _ = self._server.accept()
            except OSError:
                return
            self.connections += 1
            threading.Thread(target=self._serve, args=(conn,), daemon=True).start()

    def _serve(self, conn: socket.socket) -> None:
        with conn:
            reader = conn.makefile("rb")
            for raw in reader:
                cmd = raw.decode().strip()
                self.received.append(cmd)
                try:
                    if cmd == "SLOW":
                        time.sleep(0.3)
                        conn.sendall(b"SLOW:OK\n")
                    elif cmd == "DOUBLE":
                        conn.sendall(b"DOUBLE:OK\nDOUBLE:EXTRA\n")
                    else:
                        conn.sendall(f"{cmd}:OK\n".encode())
                except OSError:
                    return

    def close(self) -> None:
        self._stop = True
        self._server.close()


@pytest.fixture
def runtime() -> Iterator[FakeRuntime]:
    # Short path: AF_UNIX paths are limited to about 100 bytes.
    tmp = tempfile.mkdtemp(prefix="uxc", dir="/tmp")
    server = FakeRuntime(os.path.join(tmp, "s"))
    yield server
    server.close()
    shutil.rmtree(tmp, ignore_errors=True)


@pytest.fixture
def client(runtime: FakeRuntime) -> Iterator[SyncUnixClient]:
    c = SyncUnixClient(runtime.path)
    c.connect()
    assert c.is_connected()
    yield c
    c.close()


def test_reply_after_timeout_is_not_read_as_next_answer(
    runtime: FakeRuntime, client: SyncUnixClient
) -> None:
    assert client.send_and_receive("SLOW\n", timeout=0.1) is None
    time.sleep(0.4)
    assert client.send_and_receive("PING\n") == "PING:OK"
    assert client.send_and_receive("STATUS\n") == "STATUS:OK"
    assert runtime.connections == 2


def test_extra_reply_reopens_the_connection(runtime: FakeRuntime, client: SyncUnixClient) -> None:
    assert client.send_and_receive("DOUBLE\n") == "DOUBLE:OK"
    assert client.send_and_receive("PING\n") == "PING:OK"
    assert runtime.connections == 2


def test_over_long_command_is_refused_before_sending(
    runtime: FakeRuntime, client: SyncUnixClient
) -> None:
    long_cmd = "DEBUG:" + "A" * MAX_COMMAND_LENGTH + "\n"
    assert client.send_and_receive(long_cmd) == TOO_LONG_REPLY
    assert client.send_and_receive("PING\n") == "PING:OK"
    assert runtime.received == ["PING"]


def test_command_at_the_limit_is_sent(runtime: FakeRuntime, client: SyncUnixClient) -> None:
    cmd = "D" * MAX_COMMAND_LENGTH
    assert client.send_and_receive(cmd + "\n") == f"{cmd}:OK"


def test_reply_left_by_send_message_is_discarded(
    runtime: FakeRuntime, client: SyncUnixClient
) -> None:
    client.send_message("STOP\n")
    time.sleep(0.1)
    assert client.send_and_receive("PING\n") == "PING:OK"
    assert runtime.connections == 1


@pytest.mark.parametrize(
    "message",
    [
        "PLUGIN_CMD:x\nSTOP\n:{}\n",
        "DEBUG:41 00\nSTOP\n",
        "PING\nSTOP",
        "PING\n\n",
        "PING\r\n",
        "PLUGIN_CMD:x\x00y:{}\n",
        "DEBUG:41\t00\n",
        "\n",
    ],
)
def test_a_message_that_is_not_one_line_is_refused_before_sending(
    runtime: FakeRuntime, client: SyncUnixClient, message: str
) -> None:
    assert client.send_and_receive(message) == INVALID_REPLY
    assert client.send_and_receive("PING\n") == "PING:OK"
    assert runtime.received == ["PING"]
    assert runtime.connections == 1


def test_send_message_does_not_send_a_message_that_is_not_one_line(
    runtime: FakeRuntime, client: SyncUnixClient
) -> None:
    client.send_message("STOP\nSTART\n")
    time.sleep(0.1)
    assert client.send_and_receive("PING\n") == "PING:OK"
    assert runtime.received == ["PING"]
