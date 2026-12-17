# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""The syntax rules for values placed in a runtime command socket line."""

import pytest

from webserver.socket_fields import has_control_character, is_debug_command, is_plugin_name


@pytest.mark.parametrize(
    "name",
    ["ethercat", "modbus_slave", "modbus_master", "opcua", "s7comm", "a", "A-b_9", "x" * 63],
)
def test_plugin_names_in_the_rule_are_accepted(name: str) -> None:
    assert is_plugin_name(name)


@pytest.mark.parametrize(
    "name",
    [
        "",
        "x" * 64,
        "x\nSTOP\n",
        "x\nPLUGIN_CMD:mqtt",
        'mqtt:{"command":"status"}',
        "ethercat\n",
        "\nethercat",
        "ether cat",
        "ether\x00cat",
        "ether\rcat",
        "ether\tcat",
        "ether:cat",
        "ether.cat",
        "ether/cat",
        "éthercat",
        "ether cat",
    ],
)
def test_plugin_names_outside_the_rule_are_refused(name: str) -> None:
    assert not is_plugin_name(name)


@pytest.mark.parametrize("value", [None, 7, 1.5, True, ["ethercat"], {"plugin": "ethercat"}, b"x"])
def test_a_plugin_name_must_be_a_string(value: object) -> None:
    assert not is_plugin_name(value)


@pytest.mark.parametrize("command", ["41", "41 00 00", "45 DE AD 00 00", "41 de ad", "aB Cd"])
def test_debug_commands_in_the_rule_are_accepted(command: str) -> None:
    assert is_debug_command(command)


@pytest.mark.parametrize(
    "command",
    [
        "",
        "4",
        "410000",
        "41  00",
        " 41 00",
        "41 00 ",
        "41 0",
        "41 000",
        "41 zz",
        "0x41",
        "41\t00",
        "41 00\n",
        "41 00\nSTOP",
        "41 00\nPLUGIN_CMD:ethercat:{}",
        "41\x0000",
        "41:00",
        "４１",
    ],
)
def test_debug_commands_outside_the_rule_are_refused(command: str) -> None:
    assert not is_debug_command(command)


@pytest.mark.parametrize("value", [None, 41, ["41"], {"command": "41"}, b"41"])
def test_a_debug_command_must_be_a_string(value: object) -> None:
    assert not is_debug_command(value)


@pytest.mark.parametrize("text", ["a\nb", "a\rb", "a\x00b", "a\tb", "a\x1bb", "a\x7fb", "\n"])
def test_control_characters_are_found(text: str) -> None:
    assert has_control_character(text)


@pytest.mark.parametrize("text", ["", "STATUS", 'PLUGIN_CMD:ethercat:{"command": "scan"}', "é ü"])
def test_text_without_control_characters_passes(text: str) -> None:
    assert not has_control_character(text)
