# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import json
import logging

import pytest

from webserver.logger import HumanReadableFormatter, JsonFormatter


@pytest.mark.parametrize("message", ["42", "true", "null", "[1, 2]", '"status"'])
def test_json_values_remain_plain_messages(message: str) -> None:
    record = logging.LogRecord("test", logging.WARNING, "", 0, message, (), None)
    row = json.loads(JsonFormatter().format(record))
    assert row["level"] == "WARNING"
    assert row["message"] == message
    assert HumanReadableFormatter().format(record).endswith(f"[WARNING] {message}")


def test_structured_log_keeps_its_fields() -> None:
    message = '{"message":"ready","level":"INFO","source":"core"}'
    record = logging.LogRecord("test", logging.DEBUG, "", 0, message, (), None)
    assert json.loads(JsonFormatter().format(record))["source"] == "core"
    assert HumanReadableFormatter().format(record).endswith("[INFO] ready")
