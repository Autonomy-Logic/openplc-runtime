# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Runtime v4 MQTT subscriptions end to end: plc_main loading the subscribe fixtures against Mosquitto 2.0.

The `subscribe` program reports each message it receives on plant/sub/report as
`rx=<topic>=<payload>`, and `flood-sub` reports its LOST_COUNT on plant/flood/report
(tests/fixtures/mqtt/README.md). External messages are published on Mosquitto's second port.
"""

import time

from mqtt_it import Flooder, publish_external, report_fields, status

SUB_REPORT = "plant/sub/report"
FLOOD_REPORT = "plant/flood/report"
OVERRUN = "scan overrun"
TC66_OUTAGE_S = 5
RX_QUIET_S = 3
FLOOD_PUBLISHERS = 4
FLOOD_RATE = 1000
FLOOD_S = 60
FLOOD_PAYLOAD = b"0123456789abcdef" * 64


def received(sub, topic, payload, limit):
    """Publishes `payload` to `topic` once a second until the program reports it read it; False after `limit` seconds."""
    expected = f"rx={topic}={payload}".encode()
    end = time.monotonic() + limit
    while time.monotonic() < end:
        publish_external(topic, payload)
        if sub.wait_payload(SUB_REPORT, 1.0, lambda p: p == expected) is not None:
            return True
    return False


def lost_count(payload):
    """LOST_COUNT from a `lostcount=<n>` report, or -1 for another payload."""
    key, _, value = payload.decode(errors="replace").partition("=")
    return int(value) if key == "lostcount" and value.isdigit() else -1


def test_wiring_subscribed_fixture_reads_a_wildcard_message(runtime, broker, subscriber):
    """Wiring and TC56 / AC15 b2: the subscribe fixture loaded by plc_main reads "start" from plant/line2/cmd through plant/+/cmd, with its actual topic."""
    broker.start()
    sub = subscriber()
    runtime("subscribe")
    assert broker.wait_connected("sub-plc", 15), broker.log()[-2000:]

    assert received(sub, "plant/line2/cmd", "start", 20), sub.payloads(SUB_REPORT)


def test_twenty_rising_edges_hold_one_subscription(runtime, broker, subscriber):
    """F2 / AC17 b1: 20 rising edges of EXECUTE on one MQTT_SUBSCRIBE leave it subscribed with no error, and one message on plant/line1/cmd is read once."""
    broker.start()
    sub = subscriber()
    runtime("resubscribe")
    assert broker.wait_connected("resub-plc", 15), broker.log()[-2000:]

    state = sub.wait_payload(SUB_REPORT, 20, lambda p: p.startswith(b"sub="))
    assert state is not None, "the program never reported its state after the 20 edges"
    assert report_fields(state) == {"sub": "1", "err": "0"}, state

    publish_external("plant/line1/cmd", "once")
    expected = b"rx=plant/line1/cmd=once"
    assert sub.wait_payload(SUB_REPORT, 10, lambda p: p == expected) is not None, sub.payloads(SUB_REPORT)
    time.sleep(RX_QUIET_S)
    assert [p for p in sub.payloads(SUB_REPORT) if p.startswith(b"rx=")] == [expected]


def test_tc66_after_a_broker_outage_the_subscription_receives_again(runtime, broker, subscriber):
    """TC66 / AC17 b2: Mosquitto down for 5 s; the client reconnects at its 7 s attempt, reports the loss, and plant/+/cmd reads "stop" with no program action."""
    broker.start()
    sub = subscriber()
    runtime("subscribe")
    assert broker.wait_connected("sub-plc", 15), broker.log()[-2000:]
    assert received(sub, "plant/line2/cmd", "start", 20), "the subscription never received before the outage"
    sub.stop()

    mark = len(broker.log())
    broker.stop()
    lost_at = time.monotonic()
    time.sleep(TC66_OUTAGE_S)
    broker.start()
    sub = subscriber()
    assert broker.wait_connected("sub-plc", 20, since=mark), "the client never connected again"
    reconnected_s = time.monotonic() - lost_at

    assert received(sub, "plant/line2/cmd", "stop", 20), sub.payloads(SUB_REPORT)
    lost = sub.wait_payload(SUB_REPORT, 10, lambda p: p.startswith(b"lost="))
    assert lost is not None, "the program never reported the loss"
    assert report_fields(lost).get("lostcode") not in (None, "0"), lost
    assert 6.0 <= reconnected_s <= 8.5, f"reconnected {reconnected_s:.1f} s after the loss; the 7 s attempt was expected"
    assert status() == "STATUS:RUNNING"


def test_as_rt_03_a_message_flood_does_not_stall_the_scan(runtime, broker, subscriber):
    """AS-RT-03 / SEC04: 4 publishers send 1,000 QoS 0 messages of 1,024 bytes per second to plant/line1/x for 60 s; no scan overrun, LOST_COUNT above 0."""
    broker.start()
    sub = subscriber(topic="plant/flood/#", probe_topic="plant/flood/probe")
    rt = runtime("flood-sub")
    assert broker.wait_connected("flood-sub", 15), broker.log()[-2000:]
    assert sub.wait_payload(FLOOD_REPORT, 15) is not None, "the program never reported, so it never subscribed"
    mark = len(rt.journal())

    flooders = [
        Flooder(f"flood-pub-{n}", "plant/line1/x", FLOOD_PAYLOAD, FLOOD_RATE, FLOOD_S) for n in range(FLOOD_PUBLISHERS)
    ]
    for f in flooders:
        f.start()
    for f in flooders:
        f.join(FLOOD_S + 30)
    during = rt.journal()[mark:]

    assert all(f.sent >= FLOOD_RATE * FLOOD_S * 0.9 for f in flooders), [f.sent for f in flooders]
    assert [line for line in during.splitlines() if OVERRUN in line] == []
    assert status() == "STATUS:RUNNING"
    lost = sub.wait_payload(FLOOD_REPORT, 15, lambda p: lost_count(p) > 0)
    assert lost is not None, sub.payloads(FLOOD_REPORT)[-5:]
