# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Server-side discard of a refused request body is done in bounded reads."""

import io
import socket
import threading
from typing import Iterator

import pytest
from flask import Flask, jsonify, request
from werkzeug.serving import BaseWSGIServer, make_server

from webserver import request_handler
from webserver.request_handler import (
    DISCARD_READ_BYTES,
    BoundedDiscardRequestHandler,
    DiscardBoundedReader,
)

BODY_CAP = 1024
OVER_CAP_BODY = 2 * 1024 * 1024


class _SizeRecorder(io.BytesIO):
    def __init__(self, data: bytes) -> None:
        super().__init__(data)
        self.sizes: list[int] = []

    def read(self, size: int | None = -1) -> bytes:
        self.sizes.append(-1 if size is None else size)
        return super().read(size)


def test_reads_pass_through_unchanged_before_a_response_starts():
    raw = _SizeRecorder(b"x" * (4 * DISCARD_READ_BYTES))
    reader = DiscardBoundedReader(raw, lambda: False)

    data = reader.read(3 * DISCARD_READ_BYTES)

    assert len(data) == 3 * DISCARD_READ_BYTES
    assert raw.sizes == [3 * DISCARD_READ_BYTES]


@pytest.mark.parametrize("asked", [10_000_000, -1, DISCARD_READ_BYTES + 1])
def test_a_large_read_is_capped_while_discarding(asked):
    raw = _SizeRecorder(b"x" * (4 * DISCARD_READ_BYTES))
    reader = DiscardBoundedReader(raw, lambda: True)

    data = reader.read(asked)

    assert len(data) == DISCARD_READ_BYTES
    assert raw.sizes == [DISCARD_READ_BYTES]


def test_a_small_read_keeps_its_size_while_discarding():
    raw = _SizeRecorder(b"x" * 100)
    reader = DiscardBoundedReader(raw, lambda: True)

    assert reader.read(10) == b"x" * 10
    assert raw.sizes == [10]


def test_other_file_methods_reach_the_wrapped_file():
    reader = DiscardBoundedReader(io.BytesIO(b"first\nsecond\n"), lambda: True)

    assert reader.readline() == b"first\n"


@pytest.fixture(name="server")
def _server(monkeypatch) -> Iterator[tuple[BaseWSGIServer, list[int]]]:
    discard_sizes: list[int] = []
    real_read = DiscardBoundedReader.read

    def _recording_read(self: DiscardBoundedReader, size: int = -1) -> bytes:
        data = real_read(self, size)
        if self.discarding:
            discard_sizes.append(len(data))
        return data

    monkeypatch.setattr(request_handler.DiscardBoundedReader, "read", _recording_read)

    app = Flask(__name__)
    app.config["MAX_CONTENT_LENGTH"] = BODY_CAP

    @app.route("/echo", methods=["POST"])
    def _echo():
        return jsonify({"length": len(request.get_data())})

    srv = make_server(
        "127.0.0.1", 0, app, threaded=True, request_handler=BoundedDiscardRequestHandler
    )
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        yield srv, discard_sizes
    finally:
        srv.shutdown()
        thread.join(timeout=5)
        srv.server_close()


def _post(port: int, body: bytes) -> bytes:
    head = (
        "POST /echo HTTP/1.1\r\nHost: 127.0.0.1\r\n"
        f"Content-Length: {len(body)}\r\nConnection: close\r\n\r\n"
    ).encode()
    with socket.create_connection(("127.0.0.1", port), timeout=10) as conn:
        try:
            conn.sendall(head + body)
        except OSError:
            pass
        chunks = []
        try:
            while chunk := conn.recv(65536):
                chunks.append(chunk)
        except OSError:
            pass
    return b"".join(chunks)


def test_a_body_within_the_cap_is_read_whole_by_the_app(server):
    srv, _ = server

    reply = _post(srv.server_port, b"a" * BODY_CAP)

    assert reply.startswith(b"HTTP/1.1 200")
    assert b'{"length":%d}' % BODY_CAP in reply


def test_a_refused_body_is_discarded_in_bounded_reads(server):
    srv, discard_sizes = server

    reply = _post(srv.server_port, b"a" * OVER_CAP_BODY)

    assert reply.startswith(b"HTTP/1.1 413")
    assert discard_sizes
    assert max(discard_sizes) <= DISCARD_READ_BYTES
