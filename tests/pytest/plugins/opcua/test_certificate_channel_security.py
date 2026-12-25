# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""
Regression tests: OPC UA certificate identity is gated on the channel security mode.

A client certificate must be accepted as a user identity only on a signed
(Sign or SignAndEncrypt) secure channel. On a None channel the presented
certificate is unauthenticated, so certificate sign-in must be refused and the
session must not receive the certificate user's role.

- Unit: get_user maps a trusted certificate to its role only when the recorded
  channel mode is signed; on a None or unrecorded mode it returns None.
- End to end: against a running OpcuaServerManager, a client presenting the
  trusted certificate over a None channel is denied an engineer-only write,
  while the same certificate over a SignAndEncrypt channel is allowed.
"""

import asyncio
import datetime
import json
import socket
from pathlib import Path

import pytest
from asyncua import Client, ua
from asyncua.crypto import security_policies as sp
from asyncua.crypto import uacrypto
from asyncua.ua.uaerrors import BadUserAccessDenied
from cryptography import x509
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

import server as srv
from config import load_config
from user_manager import OpenPLCUserManager, channel_is_signed, set_channel_security_mode

CLIENT_URI = "urn:openplc:test:rtop584:client"
LEAF_SIZE = 4  # matches conftest.StubRuntimeArgs.LEAF_SIZE (the single DINT leaf at (0, 0))


def _make_cert(directory: Path, name: str, uri: str) -> tuple[Path, Path]:
    """Write a self-signed client certificate and its PEM key; return (cert, key)."""
    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, name)])
    now = datetime.datetime.now(datetime.timezone.utc)
    cert = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - datetime.timedelta(days=1))
        .not_valid_after(now + datetime.timedelta(days=30))
        .add_extension(x509.SubjectAlternativeName([x509.UniformResourceIdentifier(uri)]), False)
        .add_extension(
            x509.KeyUsage(True, False, True, False, False, False, False, False, False), True
        )
        .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.CLIENT_AUTH]), False)
        .sign(key, hashes.SHA256())
    )
    cert_path = directory / f"{name}.pem"
    key_path = directory / f"{name}_key.pem"
    cert_path.write_bytes(cert.public_bytes(serialization.Encoding.PEM))
    key_path.write_bytes(
        key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        )
    )
    return cert_path, key_path


def _write_config(path: Path, endpoint: str, trusted_pem: str) -> None:
    """opcua.json with a None[Anonymous] and a SignAndEncrypt[Certificate] profile,
    a trusted certificate user (engineer) and one engineer-writable DINT."""
    config = [
        {
            "name": "rtop584",
            "protocol": "OPC-UA",
            "config": {
                "format_version": 2,
                "server": {
                    "name": "OpenPLC OPC-UA RTOP-584 Test Server",
                    "application_uri": "urn:openplc:test:rtop584:server",
                    "product_uri": "urn:openplc:runtime:test",
                    "endpoint_url": endpoint,
                    "security_profiles": [
                        {
                            "name": "insecure",
                            "enabled": True,
                            "security_policy": "None",
                            "security_mode": "None",
                            "auth_methods": ["Anonymous", "Certificate"],
                            "anonymous_role": "viewer",
                        },
                        {
                            "name": "secure",
                            "enabled": True,
                            "security_policy": "Basic256Sha256",
                            "security_mode": "SignAndEncrypt",
                            "auth_methods": ["Certificate"],
                        },
                    ],
                },
                "security": {
                    "server_certificate_strategy": "auto_self_signed",
                    "server_certificate_custom": None,
                    "server_private_key_custom": None,
                    "trusted_client_certificates": [{"id": "eng", "pem": trusted_pem}],
                },
                "users": [{"type": "certificate", "certificate_id": "eng", "role": "engineer"}],
                "cycle_time_ms": 100,
                "address_space": {
                    "namespace_uri": "urn:openplc:test:rtop584",
                    "variables": [
                        {
                            "node_id": "setpoint",
                            "browse_name": "setpoint",
                            "display_name": "setpoint",
                            "datatype": "DINT",
                            "description": "engineer-writable setpoint",
                            "arr": 0,
                            "elem": 0,
                            "size": LEAF_SIZE,
                            "permissions": {"viewer": "r", "operator": "r", "engineer": "rw"},
                        }
                    ],
                    "structures": [],
                    "arrays": [],
                },
            },
        }
    ]
    path.write_text(json.dumps(config))


# ---------------------------------------------------------------------------
# Unit: get_user gates certificate identity on the recorded channel mode
# ---------------------------------------------------------------------------


@pytest.fixture
def cert_manager(tmp_path):
    """An OpenPLCUserManager with one trusted certificate user (engineer), and the
    DER of that trusted certificate to present at get_user."""
    cert_path, _ = _make_cert(tmp_path, "eng", CLIENT_URI)
    pem = cert_path.read_text()
    config_path = tmp_path / "opcua.json"
    _write_config(config_path, "opc.tcp://127.0.0.1:4840/openplc/opcua", pem)
    manager = OpenPLCUserManager(load_config(str(config_path)))
    der = x509.load_pem_x509_certificate(cert_path.read_bytes()).public_bytes(
        serialization.Encoding.DER
    )
    yield manager, der
    set_channel_security_mode(None)


def test_certificate_identity_refused_on_none_channel(cert_manager):
    manager, der = cert_manager
    set_channel_security_mode(ua.MessageSecurityMode.None_)
    assert manager.get_user(None, certificate=der) is None


def test_certificate_identity_refused_when_channel_mode_unrecorded(cert_manager):
    manager, der = cert_manager
    set_channel_security_mode(None)
    assert channel_is_signed() is False
    assert manager.get_user(None, certificate=der) is None


@pytest.mark.parametrize(
    "mode", [ua.MessageSecurityMode.Sign, ua.MessageSecurityMode.SignAndEncrypt]
)
def test_certificate_identity_accepted_on_signed_channel(cert_manager, mode):
    manager, der = cert_manager
    set_channel_security_mode(mode)
    user = manager.get_user(None, certificate=der)
    assert user is not None
    assert user.openplc_role == "engineer"


def test_none_channel_refusal_does_not_lock_out_certificate_identity(cert_manager):
    """A None-channel attacker holding only the public certificate must not be able
    to lock the real key holder out: channel-mode refusals are not counted toward
    the certificate identity's rate limit."""
    manager, der = cert_manager
    identifier = manager._get_rate_limit_identifier(None, der)

    set_channel_security_mode(ua.MessageSecurityMode.None_)
    for _ in range(manager.rate_limiter.config.max_attempts + 1):
        assert manager.get_user(None, certificate=der) is None

    assert manager.rate_limiter.is_locked_out(identifier) is False

    set_channel_security_mode(ua.MessageSecurityMode.SignAndEncrypt)
    user = manager.get_user(None, certificate=der)
    assert user is not None
    assert user.openplc_role == "engineer"


# ---------------------------------------------------------------------------
# Channel-mode recording guard: the wrap must fail loud, not silently, if the
# asyncua internals it depends on change
# ---------------------------------------------------------------------------


def test_record_channel_mode_returns_false_for_incomplete_factory():
    class _NoMode:
        def create(self, peer):
            return peer

    factory = _NoMode()
    assert srv._record_channel_mode_on_create(factory) is False
    assert "create" not in factory.__dict__


def test_record_channel_mode_wraps_valid_factory():
    class _Factory:
        mode = ua.MessageSecurityMode.SignAndEncrypt

        def create(self, peer):
            return ("orig", peer)

    factory = _Factory()
    set_channel_security_mode(None)
    assert srv._record_channel_mode_on_create(factory) is True
    result = factory.create(None)
    assert result == ("orig", None)
    assert channel_is_signed() is True
    set_channel_security_mode(None)


def test_channel_mode_server_warns_when_no_factory_wrapped(monkeypatch):
    async def _noop(self):
        return None

    warnings: list[str] = []
    monkeypatch.setattr(srv.Server, "_setup_server_nodes", _noop, raising=False)
    monkeypatch.setattr(srv, "log_warn", warnings.append)

    server = srv._ChannelModeServer.__new__(srv._ChannelModeServer)
    server._policies = []
    asyncio.run(server._setup_server_nodes())

    assert warnings
    assert "fail-closed" in warnings[0]


def test_channel_mode_server_wraps_present_factory_without_warning(monkeypatch):
    async def _noop(self):
        return None

    class _Factory:
        mode = ua.MessageSecurityMode.SignAndEncrypt

        def create(self, peer):
            return peer

    warnings: list[str] = []
    monkeypatch.setattr(srv.Server, "_setup_server_nodes", _noop, raising=False)
    monkeypatch.setattr(srv, "log_warn", warnings.append)

    factory = _Factory()
    server = srv._ChannelModeServer.__new__(srv._ChannelModeServer)
    server._policies = [factory]
    set_channel_security_mode(None)
    asyncio.run(server._setup_server_nodes())

    assert warnings == []
    factory.create(None)
    assert channel_is_signed() is True
    set_channel_security_mode(None)


# ---------------------------------------------------------------------------
# End to end: a running server denies the None-channel certificate write and
# allows the same certificate over a SignAndEncrypt channel
# ---------------------------------------------------------------------------


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


class _RunningServer:
    """Starts OpcuaServerManager.run() on the current loop and stops it on exit."""

    def __init__(self, config_path: str, plugin_dir: Path, runtime_args, accessor_cls):
        self._manager = srv.OpcuaServerManager(
            load_config(config_path),
            accessor_cls(config_path, runtime_args=runtime_args),
            str(plugin_dir),
        )
        self.runtime_args = runtime_args
        self._task = None

    async def __aenter__(self) -> "_RunningServer":
        self._task = asyncio.ensure_future(self._manager.run())
        for _ in range(300):
            if self._manager.running:
                return self
            await asyncio.sleep(0.05)
        raise AssertionError("OPC-UA server did not start")

    async def __aexit__(self, *exc) -> None:
        await self._manager.stop()
        await self._task


async def _find_setpoint(client: Client):
    for node in await client.nodes.objects.get_children():
        if (await node.read_browse_name()).Name == "setpoint":
            return node
    raise AssertionError("setpoint node not found")


async def _none_channel_cert_write_is_denied(url: str, cert: Path, key: Path) -> None:
    client = Client(url, timeout=10)
    client.application_uri = CLIENT_URI
    client.user_certificate = x509.load_pem_x509_certificate(cert.read_bytes())
    client.user_private_key = await uacrypto.load_private_key(str(key), extension="pem")
    with pytest.raises(BadUserAccessDenied):
        # Certificate identity over the None channel: login (or the write) must fail.
        await client.connect()
        node = await _find_setpoint(client)
        await node.write_value(ua.DataValue(ua.Variant(4242, ua.VariantType.Int32)))
    try:
        await client.disconnect()
    except Exception:
        pass


async def _signed_channel_cert_write_succeeds(
    url: str, cert: Path, key: Path, runtime_args
) -> None:
    client = Client(url, timeout=10)
    client.application_uri = CLIENT_URI
    await client.set_security(
        sp.SecurityPolicyBasic256Sha256,
        str(cert),
        str(key),
        mode=ua.MessageSecurityMode.SignAndEncrypt,
    )
    client.user_certificate = x509.load_pem_x509_certificate(cert.read_bytes())
    client.user_private_key = await uacrypto.load_private_key(str(key), extension="pem")
    await client.connect()
    try:
        node = await _find_setpoint(client)
        await node.write_value(ua.DataValue(ua.Variant(4242, ua.VariantType.Int32)))
        await asyncio.sleep(0.4)
        assert int.from_bytes(runtime_args._leaf, "little") == 4242
    finally:
        await client.disconnect()


def test_end_to_end_certificate_channel_security(
    tmp_path, stub_runtime_args, mock_buffer_access_empty
):
    accessor_cls = type(mock_buffer_access_empty)
    plugin_dir = tmp_path / "plugin"
    plugin_dir.mkdir()
    cert, key = _make_cert(tmp_path, "eng", CLIENT_URI)
    port = _free_port()
    url = f"opc.tcp://127.0.0.1:{port}/openplc/opcua"
    config_path = tmp_path / "opcua.json"
    _write_config(config_path, url, cert.read_text())

    async def scenario() -> None:
        async with _RunningServer(
            str(config_path), plugin_dir, stub_runtime_args, accessor_cls
        ) as server:
            await _none_channel_cert_write_is_denied(url, cert, key)
            assert int.from_bytes(server.runtime_args._leaf, "little") == 0
            await _signed_channel_cert_write_succeeds(url, cert, key, server.runtime_args)

    asyncio.run(scenario())
