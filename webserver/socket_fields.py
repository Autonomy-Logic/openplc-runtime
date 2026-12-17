# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Syntax rules for values that become part of a line on the runtime command socket.

The command socket carries one command per newline and splits ``PLUGIN_CMD`` fields on a colon, so a
value placed in a command must not hold either. Each rule accepts a whole value or nothing.
"""

import re
from typing import Final

# Longest name the runtime stores: MAX_PLUGIN_NAME_LEN - 1 in core/src/drivers/plugin_config.h.
PLUGIN_NAME_RE: Final[re.Pattern[str]] = re.compile(r"[A-Za-z0-9_-][A-Za-z0-9._-]{0,62}")
DEBUG_COMMAND_RE: Final[re.Pattern[str]] = re.compile(r"[0-9A-Fa-f]{2}(?: [0-9A-Fa-f]{2})*")

_DELETE: Final[str] = "\x7f"


def is_plugin_name(value: object) -> bool:
    """Whether ``value`` is a plugin name.

    A name is 1 to 63 ASCII letters, digits, underscores, hyphens or dots, and does not start with
    a dot.
    """
    return isinstance(value, str) and PLUGIN_NAME_RE.fullmatch(value) is not None


def is_debug_command(value: object) -> bool:
    """Whether ``value`` is a debug PDU as two-digit hex bytes separated by single spaces."""
    return isinstance(value, str) and DEBUG_COMMAND_RE.fullmatch(value) is not None


def has_control_character(text: str) -> bool:
    """Whether ``text`` holds a C0 control character (newline and NUL included) or DEL."""
    return any(char < " " or char == _DELETE for char in text)
