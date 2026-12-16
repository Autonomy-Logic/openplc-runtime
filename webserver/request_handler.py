# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Request handler of the served app that bounds the memory used to discard a request body.

Once a response has started, the Werkzeug server discards whatever the client is still
sending, 10 MB per read. With many connections at once those reads add up. This handler
makes each of them at most `DISCARD_READ_BYTES`.
"""

from typing import BinaryIO, Callable, Final

from werkzeug.serving import WSGIRequestHandler

DISCARD_READ_BYTES: Final[int] = 64 * 1024


class DiscardBoundedReader:
    """Read file of one connection whose reads are capped while a body is being discarded."""

    def __init__(self, raw: BinaryIO, discarding: Callable[[], bool]) -> None:
        self._raw = raw
        self._discarding = discarding

    @property
    def discarding(self) -> bool:
        """Whether a response has started, so what is read now is thrown away."""
        return self._discarding()

    def read(self, size: int = -1) -> bytes:
        """Read like the wrapped file, at most `DISCARD_READ_BYTES` at a time when discarding."""
        if self.discarding and (size < 0 or size > DISCARD_READ_BYTES):
            size = DISCARD_READ_BYTES
        return self._raw.read(size)

    def __getattr__(self, name: str) -> object:
        return getattr(self._raw, name)


class BoundedDiscardRequestHandler(WSGIRequestHandler):
    """Werkzeug request handler that discards an unread request body in small reads."""

    _response_started: bool = False

    def setup(self) -> None:
        super().setup()
        self._response_started = False
        self.rfile = DiscardBoundedReader(self.rfile, lambda: self._response_started)

    def send_response(self, code: int, message: str | None = None) -> None:
        self._response_started = True
        super().send_response(code, message)
