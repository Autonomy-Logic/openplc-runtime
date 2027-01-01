# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import socket
import threading
from pathlib import Path
from unittest.mock import Mock

from webserver import unixserver


def test_stop_releases_an_idle_log_reader(tmp_path: Path, monkeypatch) -> None:
    server = unixserver.UnixLogServer(str(tmp_path / "logs.sock"))
    server.running = True
    client, peer = socket.socketpair()
    server.clients.append(client)
    received = threading.Event()
    parser = Mock()
    parser.parse_and_log.side_effect = lambda _: received.set()
    monkeypatch.setattr(unixserver, "parser", parser)
    reader = threading.Thread(target=server._handle_client, args=(client,))
    reader.start()
    try:
        peer.settimeout(2)
        peer.sendall(b"ready\n")
        assert received.wait(2)
        server.stop()
        reader.join(timeout=2)
        assert not reader.is_alive()
        assert not server.clients
        assert peer.recv(1) == b""
    finally:
        peer.close()
        reader.join(timeout=2)
