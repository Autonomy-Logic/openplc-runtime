# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import ssl

import pytest
from mqtt_it import PASSWORD, wait_until
from mqtt_tls_it import (
    CLIENT_CONNECT_TIMEOUT_S,
    fragments_in,
    handshake_version,
    mosquitto_tls_lines,
    pem_body,
    probe_public_broker,
)

RT02_PASSWORD = b"Mq-marker-RT02"
REPORT_WAIT_S = 30


def report_topic(variant):
    """Where a TLS fixture program reports `connected` or `err=<ERROR_ID>` of its TLS client."""
    return f"plant/tls/{variant}"


def test_wiring_tc70_tls_default_connects_with_a_ca_from_the_project_list(
    pki, plant_host, runtime, broker, subscriber
):
    """Wiring and TC70 row 2 / AC06 b2: plc_main running tls-plant, TLS left unset and CA
    "plant-ca", connects to Mosquitto's TLS 1.2+ listener at broker.plant.local:8883."""
    broker.start(extra_lines=mosquitto_tls_lines(pki, require_client_cert=False))
    sub = subscriber()
    runtime("tls-plant")

    report = sub.wait_payload(report_topic("tls-plant"), REPORT_WAIT_S)

    assert report == b"connected"
    assert broker.connections_of("tls-plant"), broker.log()[-2000:]


def test_tc70_tls_default_connects_to_a_broker_with_a_public_ca(runtime, broker, subscriber):
    """TC70 row 1 / AC06 b2: with TLS left unset and no CA name, the system CA bundle verifies
    test.mosquitto.org:8886. Skipped, not passed, when that broker gives no verified handshake and
    accepted CONNACK within the client's 10 s connect timeout before the run, or when the client
    reports BROKER_UNREACHABLE (2) and a probe then needs over half that timeout. Codes 4 and 8,
    and a 2 while the broker answers fast, still fail."""
    took, why = probe_public_broker()
    if why is not None:
        pytest.skip(f"test.mosquitto.org:8886 is not usable: {why}, after {took:.1f} s")
    broker.start()
    sub = subscriber()
    runtime("tls-public")

    report = sub.wait_payload(report_topic("tls-public"), 60)

    if report == b"err=2":
        took, why = probe_public_broker()
        if why is not None or took > CLIENT_CONNECT_TIMEOUT_S / 2:
            outcome = why or "CONNACK accepted"
            pytest.skip(
                f"test.mosquitto.org:8886 timed the client out (2); a probe then: {outcome}, "
                f"{took:.1f} s"
            )
    assert report == b"connected"


TC71_ROWS = [
    pytest.param("server-expired", id="expired-2026-01-01"),
    pytest.param("server-other-ip", id="other-plant-local-and-10-0-0-5"),
    pytest.param("server-line-ca", id="ca-not-trusted"),
]


@pytest.mark.parametrize("certificate", TC71_ROWS)
def test_tc71_a_refused_broker_certificate_sends_no_connect(
    certificate, plant_host, tls_recorder, runtime, broker, subscriber
):
    """TC71 rows 1-3 / AC06 b2, b5: a broker certificate that is expired, for another host or from
    a CA not trusted reports CERT_INVALID (4), and the fake broker receives no MQTT CONNECT."""
    broker.start()
    sub = subscriber()
    recorder = tls_recorder(certificate)
    runtime("tls-plant")

    report = sub.wait_payload(report_topic("tls-plant"), REPORT_WAIT_S)

    assert report == b"err=4"
    assert recorder.attempts(), "the client never reached the fake broker"
    assert recorder.application_data() == b""


TC72_ROWS = [
    pytest.param("tls-cert-ec", id="ec-p256"),
    pytest.param("tls-cert-rsa", id="rsa-2048"),
]


@pytest.mark.parametrize("variant", TC72_ROWS)
def test_tc72_client_certificate_login(variant, pki, plant_host, runtime, broker, subscriber):
    """TC72 rows 1-2 / AC06 b3: certificate "plc01-cert" with its matching private key as an input
    connects to a broker that requires client certificates issued by Plant CA 2026."""
    broker.start(extra_lines=mosquitto_tls_lines(pki, require_client_cert=True))
    sub = subscriber()
    runtime(variant)

    report = sub.wait_payload(report_topic(variant), REPORT_WAIT_S)

    assert report == b"connected"


AS_RT_02_ROWS = [
    pytest.param(ssl.TLSVersion.TLSv1, "TLSv1", id="tls-1.0"),
    pytest.param(ssl.TLSVersion.TLSv1_1, "TLSv1.1", id="tls-1.1"),
]


@pytest.mark.parametrize("version,name", AS_RT_02_ROWS)
def test_as_rt_02_a_downgraded_handshake_carries_no_credentials(
    version, name, plant_host, tls_recorder, runtime, broker, subscriber
):
    """AS-RT-02: a server for broker.plant.local, certified by Plant CA, that offers only TLS 1.0
    or 1.1 gets no MQTT packet and no application data; MQTT_CLIENT reports
    TLS_HANDSHAKE_FAILED (8)."""
    broker.start()
    sub = subscriber()
    recorder = tls_recorder("server-ok", version)
    assert handshake_version(version) == name, f"the fake broker does not offer {name}"
    mark = len(recorder.attempts())
    runtime("tls-rt02")

    report = sub.wait_payload(report_topic("tls-rt02"), REPORT_WAIT_S)

    assert report == b"err=8"
    attempts = recorder.attempts(mark)
    assert attempts, "the client never reached the fake broker"
    assert recorder.application_data(mark) == b""
    assert all(RT02_PASSWORD not in bytes(a.raw) for a in attempts)


def test_tc73_no_private_key_or_password_in_the_runtime_log(
    pki, plant_host, tls_recorder, runtime, broker, subscriber
):
    """TC73 key rows / AC06 b6: with password Mq-pass-184 and a private key as inputs, the runtime
    log holds neither the password nor any 20 characters of the key body, when the connection
    succeeds and when an invalid broker certificate refuses it."""
    topic = report_topic("tls-cert-ec")
    broker.start(extra_lines=mosquitto_tls_lines(pki, require_client_cert=True))
    sub = subscriber()
    accepted = runtime("tls-cert-ec")
    assert sub.wait_payload(topic, REPORT_WAIT_S) == b"connected"
    journals = {"succeeds": accepted.journal()}
    accepted.kill()
    broker.stop()
    broker.start()
    tls_recorder("server-expired")
    sub = subscriber()
    refused = runtime("tls-cert-ec")
    assert sub.wait_payload(topic, REPORT_WAIT_S) == b"err=4"
    journals["refused"] = refused.journal()

    body = pem_body(pki / "client-plc01.key")
    for outcome, journal in journals.items():
        assert journal.strip(), f"the runtime log is empty when the connection {outcome}"
        assert PASSWORD not in journal, f"the password is logged when the connection {outcome}"
        leaked = fragments_in(journal, body)
        assert leaked == [], f"key fragments are logged when the connection {outcome}: {leaked[:3]}"


def test_a_missing_system_ca_bundle_fails_closed(
    pki, plant_host, tls_recorder, runtime, broker, subscriber, tmp_path
):
    """Fail closed: with no CA name, a broker certified by the CA that SSL_CERT_FILE holds gets a
    CONNECT; with SSL_CERT_FILE missing and SSL_CERT_DIR empty, MQTT_CLIENT reports CERT_INVALID
    (4) or TLS_HANDSHAKE_FAILED (8) and the same broker receives no MQTT CONNECT."""
    empty_dir = tmp_path / "no-ca-dir"
    empty_dir.mkdir()
    with_plant_ca = {"SSL_CERT_FILE": str(pki / "plant-ca.crt"), "SSL_CERT_DIR": str(empty_dir)}
    no_bundle = {"SSL_CERT_FILE": str(tmp_path / "missing.pem"), "SSL_CERT_DIR": str(empty_dir)}
    broker.start()
    recorder = tls_recorder("server-ok")
    trusted = runtime("tls-sysca", env=with_plant_ca)
    connected = wait_until(lambda: recorder.application_data().startswith(b"\x10"), REPORT_WAIT_S)
    assert connected, "with Plant CA in SSL_CERT_FILE the client never sent CONNECT"
    trusted.kill()
    mark = len(recorder.attempts())
    sub = subscriber()
    runtime("tls-sysca", env=no_bundle)

    report = sub.wait_payload(report_topic("tls-sysca"), REPORT_WAIT_S)

    assert report in (b"err=4", b"err=8"), report
    assert recorder.attempts(mark), "the client never reached the fake broker"
    assert recorder.application_data(mark) == b""
