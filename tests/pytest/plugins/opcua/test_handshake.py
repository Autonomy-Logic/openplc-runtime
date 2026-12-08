# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""The installed asyncua opens a session on the running Python, and the plugin's DataValue
helpers work with it.

asyncua 1.1.8 cannot decode an OpenSecureChannel request on Python 3.14; the plugin's
requirements select a release that can. asyncua 2 renamed DataValue.StatusCode_ to StatusCode.
"""

import asyncio
import socket
from datetime import datetime, timezone

from asyncua import Client, Server, ua
from opcua_utils import data_value_status, make_data_value


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


async def _read_boolean_over_a_session() -> bool:
    url = f"opc.tcp://127.0.0.1:{_free_port()}/openplc/opcua"
    server = Server()
    await server.init()
    server.set_endpoint(url)
    server.set_security_policy([ua.SecurityPolicyType.NoSecurity])
    index = await server.register_namespace("urn:openplc:test")
    node = await server.nodes.objects.add_variable(index, "Flag", True)
    async with server, Client(url, timeout=10) as client:
        return bool(await client.get_node(node.nodeid).read_value())


def test_an_anonymous_client_opens_a_session_and_reads_a_boolean():
    assert asyncio.run(_read_boolean_over_a_session()) is True


def test_make_data_value_sets_value_status_and_timestamps():
    now = datetime.now(timezone.utc)
    status = ua.StatusCode(ua.StatusCodes.BadNoDataAvailable)
    dv = make_data_value(ua.Variant(7, ua.VariantType.Int16), status, now, now)
    assert dv.Value.Value == 7
    assert data_value_status(dv).value == ua.StatusCodes.BadNoDataAvailable
    assert dv.SourceTimestamp == now and dv.ServerTimestamp == now


def test_make_data_value_without_a_value_keeps_the_status():
    dv = make_data_value(None, ua.StatusCode(ua.StatusCodes.BadInternalError))
    assert data_value_status(dv).value == ua.StatusCodes.BadInternalError
