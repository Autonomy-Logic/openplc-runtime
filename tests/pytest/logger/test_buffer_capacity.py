# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import logging

import pytest

from webserver.logger import BufferHandler, JsonFormatter


@pytest.mark.parametrize("capacity", [0, 2])
def test_records_follow_fifo_eviction(capacity: int) -> None:
    handler = BufferHandler(capacity)
    handler.setFormatter(JsonFormatter())
    for message in ("one", "two", "three"):
        handler.handle(logging.LogRecord("test", logging.INFO, "", 0, message, (), None))

    assert len(handler.records) == capacity
    assert [row["message"] for row in handler.get_logs()] == (["two", "three"] if capacity else [])
    handler.clear()
    assert not handler.records
    assert not handler.get_logs()
