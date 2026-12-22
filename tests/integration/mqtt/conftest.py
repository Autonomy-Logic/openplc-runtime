# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Plumbing for the MQTT integration suite; run only through tests/integration/mqtt/run.sh.

The session builds plc_main and every fixture variant in the scratch copy run.sh made
(OPENPLC_MQTT_WORK). Each test then starts what it needs: plc_main with one variant,
Mosquitto on 10.0.0.5 (1883 for the PLC, 1884 for the test's own subscriber), or a
stalling server in Mosquitto's place. Oracles are what an outside observer sees: the
command socket, the runtime journal, Mosquitto's log, the subscriber, the nftables
counters and the sockets plc_main holds.
"""

import os
import pathlib
import shutil
import subprocess

import pytest

from mqtt_it import FIXTURES, LOG_SOCK, REPO, VARIANTS, WORK, Mosquitto, Runtime, StallServer, Subscriber, wait_until
from mqtt_tls_it import (
    PLANT_ADDR,
    PLANT_HOST,
    TLS_VARIANTS,
    TlsRecorder,
    build_pki,
    prepare_tls_variant,
)


@pytest.fixture
def silent_dns():
    """Points the resolver at 10.0.0.53, which never answers, and restores it after the test."""
    path = pathlib.Path("/etc/resolv.conf")
    saved = path.read_text()
    path.write_text("nameserver 10.0.0.53\n")
    yield
    path.write_text(saved)


@pytest.fixture(scope="session")
def pki(tmp_path_factory):
    """The per-run test PKI (mqtt_tls_it.build_pki), built once."""
    return build_pki(tmp_path_factory.mktemp("pki"))


@pytest.fixture(scope="session")
def built(pki):
    """plc_main and one program .so per variant, built once in the scratch copy; each TLS variant
    is built with the test's certificate table and its per-run client key."""
    if not (WORK / "CMakeLists.txt").is_file():
        pytest.fail("OPENPLC_MQTT_WORK is not set to run.sh's scratch copy; run tests/integration/mqtt/run.sh")
    subprocess.run(["cmake", "-S", str(WORK), "-B", str(WORK / "build")], check=True, capture_output=True)
    subprocess.run(["make", "-C", str(WORK / "build"), f"-j{os.cpu_count() or 1}"], check=True, capture_output=True)
    (WORK / "plugins.conf").write_text("")
    out = WORK / "variants"
    out.mkdir(exist_ok=True)
    libs = {}
    for name in VARIANTS:
        generated = WORK / "core" / "generated"
        shutil.rmtree(generated, ignore_errors=True)
        shutil.copytree(FIXTURES / name / "src", generated)
        if name in TLS_VARIANTS:
            prepare_tls_variant(generated, name, pki)
        for stale in list((WORK / "build").glob("*.o")) + list((WORK / "build").glob("*.d")):
            stale.unlink()
        done = subprocess.run(["bash", "scripts/compile.sh"], cwd=WORK, capture_output=True, text=True)
        if done.returncode != 0:
            pytest.fail(f"fixture {name} did not compile:\n{done.stdout[-2000:]}\n{done.stderr[-2000:]}")
        libs[name] = out / f"{name}.so"
        shutil.move(str(WORK / "build" / "new_libplc.so"), libs[name])
    return libs


@pytest.fixture(scope="session")
def log_server():
    """tests/lifecycle/logserver.py, without which --print-logs writes nothing."""
    proc = subprocess.Popen(["python3", str(REPO / "tests" / "lifecycle" / "logserver.py")])
    wait_until(lambda: os.path.exists(LOG_SOCK), 5)
    yield proc
    proc.kill()
    proc.wait()


@pytest.fixture
def runtime(built, log_server, tmp_path):
    """Factory: runtime("publish", env=None) starts plc_main running that variant, with `env` added
    to its environment; killed after the test."""
    started = []

    def start(variant, env=None):
        rt = Runtime(built, variant, tmp_path / f"plc_main_{len(started)}.log", env)
        started.append(rt)
        return rt

    yield start
    for rt in started:
        rt.kill()


@pytest.fixture
def broker(tmp_path):
    """A Mosquitto that the test starts and stops; stopped after the test."""
    m = Mosquitto(tmp_path)
    yield m
    m.stop()


@pytest.fixture
def subscriber(tmp_path):
    """Factory: subscriber(password=None, topic="plant/#", probe_topic="plant/probe") subscribes on port 1884; stopped after the test."""
    made = []

    def make(password=None, topic="plant/#", probe_topic="plant/probe"):
        s = Subscriber(tmp_path, password, topic, probe_topic)
        made.append(s)
        return s

    yield make
    for s in made:
        s.stop()


@pytest.fixture
def stall_server():
    """Factory: stall_server(kind) listens on 10.0.0.5:1883 in Mosquitto's place; closed after the test."""
    made = []

    def make(kind):
        s = StallServer(kind)
        made.append(s)
        return s

    yield make
    for s in made:
        s.close()


@pytest.fixture
def plant_host():
    """Resolves broker.plant.local to 10.0.0.66 through /etc/hosts, restored after the test."""
    path = pathlib.Path("/etc/hosts")
    saved = path.read_text()
    path.write_text(f"{saved.rstrip()}\n{PLANT_ADDR} {PLANT_HOST}\n")
    yield
    path.write_text(saved)


@pytest.fixture
def tls_recorder(pki):
    """Factory: tls_recorder("server-expired", version=None) listens on 10.0.0.66:8883 presenting
    that certificate of the PKI (mqtt_tls_it.TlsRecorder); closed after the test."""
    made = []

    def make(cert, version=None):
        r = TlsRecorder(pki / f"{cert}.crt", pki / f"{cert}.key", version)
        made.append(r)
        return r

    yield make
    for r in made:
        r.close()
