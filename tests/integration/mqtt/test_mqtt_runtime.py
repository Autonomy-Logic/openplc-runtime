# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Runtime v4 MQTT client end to end: plc_main loading a fixture program against Mosquitto 2.0.

Each fixture program drives its own inputs (tests/fixtures/mqtt/README.md). The program
reports what its blocks saw by publishing on plant/.../report, which the test's own
subscriber reads on Mosquitto's second port.
"""

import time

import pytest

from mqtt_it import (
    Runtime,
    BROKER_HOST,
    PASSWORD,
    PLC_PORT,
    block_broker_port,
    cmd,
    nft_counter,
    report_fields,
    status,
    unblock_broker_port,
    wait_until,
)

STATE_TOPIC = "plant/line1/state"
REPORT_TOPIC = "plant/line1/report"
TC55_PAYLOAD = b'{"temp":21.5,"run":true}'
OVERRUN = "scan overrun"
NO_ATTEMPT_WINDOW_S = 60
TC63_DURATION_S = 120


def test_wiring_fixture_so_loaded_by_plc_main_connects(runtime, broker):
    """Wiring: the fixture .so loaded by plc_main binds the bridge and its MQTT_CLIENT reaches the broker."""
    broker.start()
    runtime("publish")

    assert broker.wait_connected("line1-plc", 15), broker.log()[-2000:]


def test_tc55_one_message_per_rising_edge_payload_unchanged(runtime, broker, subscriber):
    """TC55 / AC15 b1: EXECUTE held TRUE for 20 scans sends exactly one byte-identical message; BUSY then DONE."""
    broker.start()
    sub = subscriber()
    runtime("publish")

    report = sub.wait_payload(REPORT_TOPIC, 30)
    assert report is not None, "the program never reported its publish"
    time.sleep(2)

    assert sub.payloads(STATE_TOPIC) == [TC55_PAYLOAD]
    fields = report_fields(report)
    assert fields.get("busy") == "1", report
    assert fields.get("done") == "1", report


@pytest.mark.parametrize(
    "variant",
    [
        pytest.param("publish", id="broker-stopped-client-wired"),
        pytest.param("publish-unbound", id="client-connected-client-unbound"),
    ],
)
def test_tc59_publish_while_not_connected_is_never_sent_later(variant, runtime, broker, subscriber):
    """TC59 / AC15 b4: "p1" published while the broker is down, or with CLIENT left unbound while client1 is
    connected, reports NOT_CONNECTED (10) and never reaches a subscriber."""
    if variant == "publish":
        rt = runtime(variant)
        assert wait_until(lambda: nft_counter("syn_5") > 0, 10), "the client never tried the stopped broker"
        time.sleep(2)
        block_broker_port()
        broker.start()
        sub = subscriber()
        unblock_broker_port()
    else:
        broker.start()
        sub = subscriber()
        rt = runtime(variant)
    assert broker.wait_connected("line1-plc", 30), broker.log()[-2000:]
    connected_at = time.monotonic()

    report = sub.wait_payload(REPORT_TOPIC, 30)
    assert report is not None, "the program never reported"
    assert report_fields(report).get("p1") == "10", report
    time.sleep(max(0.0, NO_ATTEMPT_WINDOW_S - (time.monotonic() - connected_at)))

    assert b"p1" not in sub.payloads(STATE_TOPIC)
    assert rt.alive()


TC63_CONDITIONS = [
    pytest.param("tc63-ok", id="answers-normally"),
    pytest.param("tc63-drop", id="drops-every-packet"),
    pytest.param("tc63-silent", id="never-answers-connect"),
    pytest.param("tc63-dns", id="dns-never-answers"),
]


@pytest.mark.parametrize("variant", TC63_CONDITIONS)
def test_tc63_no_mqtt_call_waits_on_the_network_inside_the_scan(variant, runtime, broker, request):
    """TC63 / AC16 b5: for 120 s of each broker condition, the 10 ms task logs no scan overrun."""
    if variant == "tc63-ok":
        broker.start()
    if variant == "tc63-dns":
        request.getfixturevalue("silent_dns")
    exercised = {
        "tc63-ok": lambda: broker.connections_of("tc63-ok"),
        "tc63-drop": lambda: nft_counter("to_99") > 0,
        "tc63-silent": lambda: nft_counter("syn_6") > 0,
        "tc63-dns": lambda: nft_counter("dns_53") > 0,
    }[variant]
    rt = runtime(variant)

    assert wait_until(exercised, 30), f"the {variant} condition was never reached"
    time.sleep(TC63_DURATION_S)

    assert status() == "STATUS:RUNNING"
    overruns = [line for line in rt.journal().splitlines() if OVERRUN in line]
    assert overruns == []


@pytest.mark.parametrize("state", ["connected", "retrying"])
def test_tc67_disabling_the_client_closes_it_and_stops_the_retries(state, runtime, broker):
    """TC67 / AC17 b3: after the program sets ENABLE FALSE, no connection attempt reaches 10.0.0.5:1883 for 60 s."""
    if state == "connected":
        broker.start()
        runtime("publish")
        assert broker.wait_connected("line1-plc", 15), broker.log()[-2000:]
        disconnected = wait_until(lambda: "Client line1-plc disconnected" in broker.log(), 90)
        assert disconnected, "the broker never logged line1-plc as disconnected"
    else:
        rt = runtime("publish")
        assert wait_until(lambda: nft_counter("syn_5") >= 3, 10), "the client is not retrying"
        time.sleep(max(0.0, 20 - (time.monotonic() - rt.started_at)))

    attempts = nft_counter("syn_5")
    time.sleep(NO_ATTEMPT_WINDOW_S)

    assert nft_counter("syn_5") == attempts


TC68_ROWS = [
    pytest.param("reachable", "stop", id="reachable-stop"),
    pytest.param("reachable", "replace", id="reachable-replace"),
    pytest.param("unreachable", "stop", id="unreachable-stop"),
]


@pytest.mark.parametrize("reach,action", TC68_ROWS)
def test_tc68_stop_and_replacement_leave_no_connection_of_the_old_program(reach, action, runtime, broker):
    """TC68 / AC05 b2: the action completes, plc_main holds no socket to the broker, and the broker keeps no client of program A."""
    broker.start()
    rt = runtime("two-clients")
    assert broker.wait_connected("prog-a-1", 15) and broker.wait_connected("prog-a-2", 15), broker.log()[-2000:]
    if reach == "unreachable":
        block_broker_port()
    mark = len(broker.log())

    if action == "stop":
        final, _ = rt.stop()
        assert final == "STATUS:STOPPED"
    else:
        final, _ = rt.replace("program-b")
        assert final == "STATUS:RUNNING"
    held = rt.sockets_to(BROKER_HOST, PLC_PORT)
    if reach == "unreachable":
        unblock_broker_port()

    assert held == []
    assert wait_until(lambda: broker.gone("prog-a-1", mark) and broker.gone("prog-a-2", mark), 60), broker.log()[mark:]
    time.sleep(3)
    assert broker.connections_of("prog-a-1", mark) == [] and broker.connections_of("prog-a-2", mark) == []


@pytest.fixture(scope="module")
def no_mqtt_baseline(built, log_server, tmp_path_factory):
    """Seconds a STOP and a replacement take for program-b, which has no MQTT connection."""
    rt = Runtime(built, "program-b", tmp_path_factory.mktemp("baseline") / "plc_main.log")
    try:
        _, replace_s = rt.replace("program-b")
        _, stop_s = rt.stop()
    finally:
        rt.kill()
    return {"stop": stop_s, "replace": replace_s}


AS_RT_04_ROWS = [
    pytest.param("trickle", "stop", id="one-byte-every-5s-stop"),
    pytest.param("stop-reading", "stop", id="stops-reading-stop"),
    pytest.param("stop-reading", "replace", id="stops-reading-replace"),
]


@pytest.mark.parametrize("stall,action", AS_RT_04_ROWS)
def test_as_rt_04_a_stalling_broker_cannot_hold_a_stop_or_a_replacement(
    stall, action, runtime, stall_server, no_mqtt_baseline
):
    """AS-RT-04: the action ends within 1 s of the no-MQTT baseline, no socket to the broker host remains, plc_main keeps running."""
    server = stall_server(stall)
    rt = runtime("flood")
    assert server.accepted.wait(20), "program A never connected to the stalling broker"
    time.sleep(6 if stall == "trickle" else 3)

    if action == "stop":
        final, took = rt.stop()
        assert final == "STATUS:STOPPED"
    else:
        old = str(rt.so_path)
        final, took = rt.replace("program-b")
        assert final == "STATUS:RUNNING"
        maps = rt.maps()
        assert str(rt.so_path) in maps and old not in maps

    assert took <= no_mqtt_baseline[action] + 1.0, f"{took:.2f}s against {no_mqtt_baseline[action]:.2f}s"
    assert rt.sockets_to(BROKER_HOST, PLC_PORT) == []
    assert rt.alive() and cmd("PING") == "PING:OK"


TC69_ROWS = [
    pytest.param("login-anon", None, b"connected", id="anonymous"),
    pytest.param("login-ok", PASSWORD, b"connected", id="password"),
    pytest.param("login-wrong", PASSWORD, b"err=3", id="wrong-password"),
]


@pytest.mark.parametrize("variant,broker_password,expected", TC69_ROWS)
def test_tc69_anonymous_and_password_login(variant, broker_password, expected, runtime, broker, subscriber):
    """TC69 / AC06 b1: MQTT_CLIENT reports connected, or AUTH_REFUSED (3) for a wrong password."""
    broker.start(password_for_plc01=broker_password)
    sub = subscriber(password=broker_password)
    runtime(variant)

    reported = sub.wait_payload(f"plant/login/{variant}", 30)

    assert reported == expected


@pytest.mark.parametrize("outcome", ["succeeds", "refused", "lost-and-retried"])
def test_tc73_no_password_in_the_runtime_log(outcome, runtime, broker, subscriber):
    """TC73 / AC06 b6: with password Mq-pass-184 as input, the runtime log never shows it, whatever the connection does."""
    broker.start(password_for_plc01=PASSWORD if outcome != "refused" else "other-184")
    rt = runtime("login-ok")

    if outcome == "refused":
        assert wait_until(lambda: "not authori" in broker.log(), 15), broker.log()[-2000:]
        time.sleep(3)
    else:
        assert broker.wait_connected("login-ok", 15), broker.log()[-2000:]
    if outcome == "lost-and-retried":
        broker.stop()
        time.sleep(3)
        mark = len(broker.log())
        broker.start(password_for_plc01=PASSWORD)
        assert broker.wait_connected("login-ok", 30, since=mark), "the client never connected again"

    journal = rt.journal()
    assert journal.strip(), "the runtime log is empty"
    assert PASSWORD not in journal


def test_ac05_broker_loss_keeps_the_plc_running_and_is_reported(runtime, broker, subscriber):
    """AC05 b1: with the broker gone, the PLC stays RUNNING with no scan overrun, and MQTT_CLIENT reports the loss."""
    broker.start()
    sub = subscriber()
    rt = runtime("publish")
    first = sub.wait_payload(REPORT_TOPIC, 30)
    assert first is not None and report_fields(first).get("lost") == "0", first
    sub.stop()

    broker.stop()
    states = []
    end = time.monotonic() + 10
    while time.monotonic() < end:
        states.append(status())
        time.sleep(0.5)
    block_broker_port()
    broker.start()
    sub = subscriber()
    unblock_broker_port()
    again = sub.wait_payload(REPORT_TOPIC, 30, lambda p: report_fields(p).get("lost", "0") != "0")

    assert set(states) == {"STATUS:RUNNING"}
    assert [line for line in rt.journal().splitlines() if OVERRUN in line] == []
    assert again is not None, "the program never reported the loss"
    assert report_fields(again).get("lostcode") not in (None, "0"), again
