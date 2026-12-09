# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Writes the MQTT fixture projects, one editor project per input set, from template/main.st.in.

Each variant gets project.json, devices/configuration.json, devices/pin-mapping.json and
pous/programs/main.st. The generated C++ (<variant>/src) comes from the editor CLI; see README.md.
"""

import json
import pathlib
import sys

HERE = pathlib.Path(__file__).resolve().parent

FLOOD_PAYLOAD = ("0123456789abcdef" * 64)[:1024]

COMMON = {
    "BROKER": "10.0.0.5",
    "USERNAME": "",
    "PASSWORD": "",
    "SECOND_ENABLE": "FALSE",
    "SECOND_ID": "",
    "SECOND_USER": "",
    "SECOND_PASS": "",
    "TOPIC": "plant/line1/state",
    "REPORT_TOPIC": "plant/line1/report",
    "REPORT_ON": "client",
    "FLOOD_PAYLOAD": "",
    "SUB_FILTER": "plant/+/cmd",
    "SUB_QOS": "1",
}

VARIANTS = {
    "publish": {"MODE": "1", "CLIENT_ID": "line1-plc"},
    "tc63-ok": {"MODE": "2", "CLIENT_ID": "tc63-ok", "TOPIC": "plant/tc63/tick"},
    "tc63-drop": {"MODE": "2", "CLIENT_ID": "tc63-drop", "BROKER": "10.0.0.99", "TOPIC": "plant/tc63/tick"},
    "tc63-silent": {"MODE": "2", "CLIENT_ID": "tc63-silent", "BROKER": "10.0.0.6", "TOPIC": "plant/tc63/tick"},
    "tc63-dns": {"MODE": "2", "CLIENT_ID": "tc63-dns", "BROKER": "broker.plant.local", "TOPIC": "plant/tc63/tick"},
    "login-anon": {"MODE": "4", "CLIENT_ID": "login-anon", "REPORT_TOPIC": "plant/login/login-anon"},
    "login-ok": {
        "MODE": "4",
        "CLIENT_ID": "login-ok",
        "USERNAME": "plc01",
        "PASSWORD": "Mq-pass-184",
        "REPORT_TOPIC": "plant/login/login-ok",
    },
    "login-wrong": {
        "MODE": "4",
        "CLIENT_ID": "login-wrong",
        "USERNAME": "plc01",
        "PASSWORD": "wrong-184",
        "SECOND_ENABLE": "TRUE",
        "SECOND_ID": "login-report",
        "SECOND_USER": "plc01",
        "SECOND_PASS": "Mq-pass-184",
        "REPORT_ON": "client2",
        "REPORT_TOPIC": "plant/login/login-wrong",
    },
    "two-clients": {"MODE": "5", "CLIENT_ID": "prog-a-1", "SECOND_ENABLE": "TRUE", "SECOND_ID": "prog-a-2"},
    "flood": {"MODE": "3", "CLIENT_ID": "flood-a", "TOPIC": "plant/flood", "FLOOD_PAYLOAD": FLOOD_PAYLOAD},
    "subscribe": {"MODE": "6", "CLIENT_ID": "sub-plc", "REPORT_TOPIC": "plant/sub/report"},
    "flood-sub": {
        "MODE": "7",
        "CLIENT_ID": "flood-sub",
        "SUB_FILTER": "plant/line1/#",
        "SUB_QOS": "0",
        "REPORT_TOPIC": "plant/flood/report",
    },
}

PROJECT = {
    "meta": {"name": "", "type": "plc-project"},
    "data": {
        "dataTypes": [],
        "pous": [],
        "configuration": {
            "resource": {
                "tasks": [{"name": "task0", "triggering": "Cyclic", "interval": "T#10ms", "priority": 1}],
                "instances": [{"name": "instance0", "program": "main", "task": "task0"}],
                "globalVariables": [],
            }
        },
        "libraries": [],
        "debugVariables": {"global": [], "pous": {}},
    },
}

DEVICE = {
    "deviceBoard": "OpenPLC Runtime v4",
    "communicationPort": "",
    "runtimeIpAddress": "127.0.0.1",
    "selectedPlatformOptions": {},
}


def render(params):
    text = (HERE / "template" / "main.st.in").read_text()
    for key, value in params.items():
        text = text.replace("{{" + key + "}}", value)
    if "{{" in text:
        raise SystemExit(f"unfilled placeholder in {params['CLIENT_ID']}")
    return text


def write_project(name, program):
    root = HERE / name
    (root / "devices").mkdir(parents=True, exist_ok=True)
    (root / "pous" / "programs").mkdir(parents=True, exist_ok=True)
    project = json.loads(json.dumps(PROJECT))
    project["meta"]["name"] = name
    (root / "project.json").write_text(json.dumps(project, indent=2) + "\n")
    (root / "devices" / "configuration.json").write_text(json.dumps(DEVICE, indent=2) + "\n")
    (root / "devices" / "pin-mapping.json").write_text("{}\n")
    (root / "pous" / "programs" / "main.st").write_text(program)


def main():
    for name, overrides in VARIANTS.items():
        write_project(name, render(dict(COMMON, **overrides)))
    write_project("program-b", (HERE / "template" / "program-b.st").read_text())
    return 0


if __name__ == "__main__":
    sys.exit(main())
