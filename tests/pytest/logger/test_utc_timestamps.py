# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import json
import logging

import pytest

from webserver.logger import BufferHandler, HumanReadableFormatter


@pytest.mark.parametrize("timestamp", [0, "0"])
def test_console_preserves_epoch_zero(timestamp: int | str) -> None:
    message = json.dumps({"timestamp": timestamp, "message": "ready"})
    record = logging.LogRecord("test", logging.INFO, "", 0, message, (), None)
    assert HumanReadableFormatter().format(record) == "[1970-01-01 00:00:00] [INFO] ready"


@pytest.mark.parametrize(
    "timestamp", [0, "0", "1970-01-01T00:00:00.123Z", "1970-01-01T00:00:00+00:00"]
)
def test_buffer_preserves_utc_timestamps(timestamp: int | str) -> None:
    entry = {"timestamp": timestamp, "message": "ready", "level": "INFO"}
    row = BufferHandler().normalize_logs([entry])[0]
    assert row["timestamp"] == "1970-01-01T00:00:00+0000"
    assert row["message"] == "ready"
