# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

"""Helpers of the MQTT integration suite: plc_main, Mosquitto, the subscriber, the stalling servers and nftables."""

import json
import os
import pathlib
import re
import shutil
import socket
import subprocess
import threading
import time

from mqtt_tls_it import TLS_VARIANTS

REPO = pathlib.Path(__file__).resolve().parents[3]
FIXTURES = REPO / "tests" / "fixtures" / "mqtt"
WORK = pathlib.Path(os.environ.get("OPENPLC_MQTT_WORK", "/nonexistent"))
SOCK = "/run/runtime/plc_runtime.socket"
LOG_SOCK = "/run/runtime/log_runtime.socket"
BROKER_HOST = "10.0.0.5"
PLC_PORT = 1883
SUB_PORT = 1884
PASSWORD = "Mq-pass-184"

VARIANTS = [
    "publish",
    "publish-unbound",
    "tc63-ok",
    "tc63-drop",
    "tc63-silent",
    "tc63-dns",
    "login-anon",
    "login-ok",
    "login-wrong",
    "two-clients",
    "flood",
    "subscribe",
    "resubscribe",
    "unsub-disable",
    "flood-sub",
    "program-b",
    *TLS_VARIANTS,
]


def wait_until(predicate, limit, step=0.1):
    """Polls `predicate` until it holds or `limit` seconds pass; returns its last value."""
    end = time.monotonic() + limit
    while time.monotonic() < end:
        value = predicate()
        if value:
            return value
        time.sleep(step)
    return predicate()


def report_fields(payload):
    """A program's report, `key=value;key=value`, as a dict."""
    return dict(item.split("=", 1) for item in payload.decode().split(";") if "=" in item)


def publish_external(topic, payload, qos=1):
    """Publishes one message to `topic` as an external client on port 1884."""
    subprocess.run(
        ["mosquitto_pub", "-h", BROKER_HOST, "-p", str(SUB_PORT), "-q", str(qos), "-t", topic, "-m", payload],
        check=True,
        capture_output=True,
        timeout=5,
    )


def cmd(command, timeout=20):
    """Sends one command on plc_main's command socket and returns the reply line."""
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(timeout)
    try:
        s.connect(SOCK)
        s.sendall((command + "\n").encode())
        return s.recv(4096).decode().strip()
    finally:
        s.close()


def status():
    """STATUS reply, or "unreachable" when the socket does not answer."""
    try:
        return cmd("STATUS")
    except OSError:
        return "unreachable"


def wait_final(limit=60.0):
    """Waits for a state other than TRANSITIONING; returns (state, seconds waited)."""
    t0 = time.monotonic()
    while time.monotonic() - t0 < limit:
        st = status()
        if "TRANSITIONING" not in st and st != "unreachable":
            return st, time.monotonic() - t0
        time.sleep(0.01)
    return status(), time.monotonic() - t0


def nft_counter(name):
    """Packets counted by the named counter of run.sh's nftables table."""
    out = subprocess.run(
        ["nft", "-j", "list", "counter", "inet", "mqttit", name], check=True, capture_output=True, text=True
    ).stdout
    for item in json.loads(out)["nftables"]:
        if "counter" in item:
            return item["counter"]["packets"]
    raise AssertionError(f"no nftables counter {name}")


def block_broker_port():
    """Drops every packet to and from 10.0.0.5:1883 (the PLC's port only)."""
    subprocess.run(["nft", "add", "rule", "inet", "mqttit", "gate5", "drop"], check=True)


def unblock_broker_port():
    """Lets 10.0.0.5:1883 through again."""
    subprocess.run(["nft", "flush", "chain", "inet", "mqttit", "gate5"], check=True)


class Runtime:
    """One plc_main process running one fixture variant, its journal captured; `env` adds
    environment variables to plc_main's own."""

    def __init__(self, libs, variant, logpath, env=None):
        self.libs = libs
        self.logpath = logpath
        try:
            os.unlink(SOCK)
        except OSError:
            pass
        self.install(variant)
        self.log = open(logpath, "w")
        self.proc = subprocess.Popen(
            ["stdbuf", "-oL", "-eL", "./build/plc_main", "--print-logs"],
            cwd=WORK,
            env={**os.environ, **env} if env else None,
            stdout=self.log,
            stderr=subprocess.STDOUT,
        )
        pinged = wait_until(lambda: self._ping(), 10)
        assert pinged, f"plc_main never answered PING:\n{self.journal()[-3000:]}"
        assert self.ensure_running() == "STATUS:RUNNING", self.journal()[-3000:]
        self.started_at = time.monotonic()

    def _ping(self):
        try:
            return cmd("PING", timeout=2) == "PING:OK"
        except OSError:
            return False

    def install(self, variant):
        """Puts the variant's .so in place as the upload does: the old libplc_*.so removed, a new timestamped name."""
        for old in (WORK / "build").glob("libplc_*.so"):
            old.unlink()
        self.so_path = WORK / "build" / f"libplc_{time.time_ns()}.so"
        shutil.copy(self.libs[variant], self.so_path)

    def ensure_running(self, limit=25.0):
        """Reaches RUNNING, asking START when the boot start does not come."""
        end = time.monotonic() + limit
        while time.monotonic() < end:
            st = status()
            if st == "STATUS:RUNNING":
                return st
            if "TRANSITIONING" in st:
                wait_final()
                continue
            if st in ("STATUS:STOPPED", "STATUS:EMPTY", "STATUS:ERROR"):
                if "OK" in cmd("START"):
                    wait_final()
                    continue
            time.sleep(0.05)
        return status()

    def stop(self):
        """STOP and wait for the final state; returns (final state, seconds from the command to it)."""
        t0 = time.monotonic()
        cmd("STOP")
        st, _ = wait_final()
        return st, time.monotonic() - t0

    def replace(self, variant):
        """Program replacement as the upload does it: STOP, swap the .so, START; returns (final state, seconds)."""
        t0 = time.monotonic()
        cmd("STOP")
        wait_final()
        self.install(variant)
        cmd("START")
        st, _ = wait_final()
        return st, time.monotonic() - t0

    def alive(self):
        return self.proc.poll() is None and self._ping()

    def maps(self):
        try:
            return pathlib.Path(f"/proc/{self.proc.pid}/maps").read_text()
        except OSError:
            return ""

    def sockets_to(self, host, port):
        """TCP sockets plc_main holds open whose remote end is host:port."""
        inodes = set()
        fd_dir = pathlib.Path(f"/proc/{self.proc.pid}/fd")
        for fd in fd_dir.iterdir():
            try:
                link = os.readlink(fd)
            except OSError:
                continue
            m = re.fullmatch(r"socket:\[(\d+)\]", link)
            if m:
                inodes.add(m.group(1))
        remote = f"{socket.inet_aton(host)[::-1].hex().upper()}:{port:04X}"
        held = []
        rows = pathlib.Path(f"/proc/{self.proc.pid}/net/tcp").read_text().splitlines()[1:]
        for row in rows:
            fields = row.split()
            if fields[2] == remote and fields[9] in inodes:
                held.append(row.strip())
        return held

    def journal(self):
        self.log.flush()
        try:
            return pathlib.Path(self.logpath).read_text(errors="replace")
        except OSError:
            return ""

    def kill(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()
        self.log.close()


class Mosquitto:
    """Mosquitto 2.0 on 10.0.0.5: 1883 for the PLC, 1884 for the test's subscriber."""

    def __init__(self, workdir):
        self.dir = workdir
        self.proc = None
        self.starts = 0
        self.password_for_plc01 = None

    def start(self, password_for_plc01=None, extra_lines=()):
        """Starts it anonymous, or requiring a password with plc01's set to `password_for_plc01`.

        `extra_lines` go at the end of its config, such as a TLS listener's.
        """
        self.password_for_plc01 = password_for_plc01
        self.starts += 1
        lines = [
            "per_listener_settings false",
            f"listener {PLC_PORT} {BROKER_HOST}",
            f"listener {SUB_PORT} {BROKER_HOST}",
            "persistence false",
            "user root",
            "connection_messages true",
            "log_type error",
            "log_type warning",
            "log_type notice",
            "log_type information",
            f"log_dest file {self.dir / f'mosquitto_{self.starts}.log'}",
        ]
        if password_for_plc01 is None:
            lines.append("allow_anonymous true")
        else:
            pwfile = self.dir / "passwords"
            subprocess.run(["mosquitto_passwd", "-b", "-c", str(pwfile), "plc01", password_for_plc01], check=True)
            os.chmod(pwfile, 0o600)
            lines += ["allow_anonymous false", f"password_file {pwfile}"]
        lines += list(extra_lines)
        conf = self.dir / f"mosquitto_{self.starts}.conf"
        conf.write_text("\n".join(lines) + "\n")
        self.proc = subprocess.Popen(["mosquitto", "-c", str(conf)], stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT)
        assert wait_until(lambda: self._listening(SUB_PORT), 10), "Mosquitto did not start"

    def _listening(self, port):
        try:
            with socket.create_connection((BROKER_HOST, port), timeout=0.5):
                return True
        except OSError:
            return False

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            self.proc.wait(timeout=10)
        self.proc = None

    def log(self):
        """Every start's log, in order."""
        text = ""
        for n in range(1, self.starts + 1):
            path = self.dir / f"mosquitto_{n}.log"
            if path.exists():
                text += path.read_text(errors="replace")
        return text

    def connections_of(self, client_id, since=0):
        """Lines from offset `since` in which client_id connected."""
        return re.findall(rf"New client connected from \S+ as {re.escape(client_id)} ", self.log()[since:])

    def wait_connected(self, client_id, limit, since=0, count=1):
        return wait_until(lambda: len(self.connections_of(client_id, since)) >= count, limit)

    def gone(self, client_id, since=0):
        """Whether the log after `since` shows client_id disconnected, closed or timed out."""
        pattern = rf"Client {re.escape(client_id)} (disconnected|closed its connection|has exceeded timeout)"
        return re.search(pattern, self.log()[since:]) is not None


class Subscriber:
    """mosquitto_sub on port 1884 for `topic` (plant/# by default), each message recorded as topic and payload bytes.

    `probe_topic` must match `topic`: the constructor publishes to it until the subscriber sees it.
    """

    def __init__(self, workdir, password=None, topic="plant/#", probe_topic="plant/probe"):
        self.path = workdir / f"sub_{time.time_ns()}.txt"
        self.out = open(self.path, "w")
        argv = ["stdbuf", "-oL", "mosquitto_sub", "-h", BROKER_HOST, "-p", str(SUB_PORT), "-q", "1",
                "-i", f"it-sub-{time.time_ns()}", "-t", topic, "-F", "%t %x"]
        if password is not None:
            argv += ["-u", "plc01", "-P", password]
        self.proc = subprocess.Popen(argv, stdout=self.out, stderr=subprocess.STDOUT)
        probe = ["mosquitto_pub", "-h", BROKER_HOST, "-p", str(SUB_PORT), "-q", "1", "-t", probe_topic, "-m", "probe"]
        if password is not None:
            probe += ["-u", "plc01", "-P", password]

        def subscribed():
            subprocess.run(probe, capture_output=True, timeout=5)
            return any(t == probe_topic for t, _ in self.messages())

        assert wait_until(subscribed, 10, step=0.3), "the test subscriber never subscribed"

    def messages(self):
        self.out.flush()
        found = []
        for line in self.path.read_text(errors="replace").splitlines():
            topic, _, hexpayload = line.partition(" ")
            try:
                found.append((topic, bytes.fromhex(hexpayload)))
            except ValueError:
                continue
        return found

    def payloads(self, topic):
        return [p for t, p in self.messages() if t == topic]

    def wait_payload(self, topic, limit, predicate=lambda p: True):
        """The first payload on `topic` that satisfies `predicate`, or None after `limit` seconds."""
        def first():
            for p in self.payloads(topic):
                if predicate(p):
                    return p
            return None

        return wait_until(first, limit)

    def stop(self):
        if self.proc.poll() is None:
            self.proc.terminate()
            self.proc.wait()
        self.out.close()


def _remaining_length(n):
    out = bytearray()
    while True:
        byte, n = n % 128, n // 128
        out.append(byte | (0x80 if n else 0))
        if not n:
            return bytes(out)


class Flooder:
    """A raw MQTT 3.1.1 client on port 1884 that publishes `payload` at QoS 0 to `topic`, `rate` messages per second for `seconds`.

    It sends in batches of 10 on a fixed schedule; `sent` holds how many it sent once the thread ends.
    """

    BATCH = 10

    def __init__(self, client_id, topic, payload, rate, seconds):
        self.client_id = client_id
        self.topic = topic
        self.payload = payload
        self.rate = rate
        self.seconds = seconds
        self.sent = 0
        self.thread = threading.Thread(target=self._run, daemon=True)

    def start(self):
        self.thread.start()

    def join(self, timeout):
        self.thread.join(timeout)

    def _run(self):
        cid = self.client_id.encode()
        body = b"\x00\x04MQTT\x04\x02\x00\x3c" + len(cid).to_bytes(2, "big") + cid
        connect = b"\x10" + _remaining_length(len(body)) + body
        topic = self.topic.encode()
        body = len(topic).to_bytes(2, "big") + topic + self.payload
        batch = (b"\x30" + _remaining_length(len(body)) + body) * self.BATCH
        with socket.create_connection((BROKER_HOST, SUB_PORT), timeout=10) as s:
            s.sendall(connect)
            s.recv(4)
            t0 = time.monotonic()
            while time.monotonic() - t0 < self.seconds:
                s.sendall(batch)
                self.sent += self.BATCH
                delay = t0 + self.sent / self.rate - time.monotonic()
                if delay > 0:
                    time.sleep(delay)
            s.sendall(b"\xe0\x00")


class StallServer:
    """A broker host that stalls on 10.0.0.5:1883 (Mosquitto stopped), for AS-RT-04.

    "trickle": after the CONNECT, sends one byte every 5 s and never completes a packet.
    "stop-reading": answers CONNACK accepted, then never reads again; its small receive
    buffer fills from the client's QoS 1 publishes, which are never acknowledged.
    """

    def __init__(self, kind):
        self.kind = kind
        self.conns = []
        self.threads = []
        self.accepted = threading.Event()
        self.closing = threading.Event()
        self.srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.srv.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
        self.srv.bind((BROKER_HOST, PLC_PORT))
        self.srv.listen(8)
        self.acceptor = threading.Thread(target=self._accept, daemon=True)
        self.acceptor.start()

    def _read_packet(self, conn):
        head = conn.recv(1)
        if not head:
            return False
        remaining, shift = 0, 0
        while True:
            byte = conn.recv(1)
            if not byte:
                return False
            remaining |= (byte[0] & 0x7F) << shift
            shift += 7
            if not byte[0] & 0x80:
                break
        while remaining > 0:
            chunk = conn.recv(remaining)
            if not chunk:
                return False
            remaining -= len(chunk)
        return True

    def _accept(self):
        while not self.closing.is_set():
            try:
                conn, _ = self.srv.accept()
            except OSError:
                return
            self.conns.append(conn)
            server = threading.Thread(target=self._serve, args=(conn,), daemon=True)
            self.threads.append(server)
            server.start()

    def _serve(self, conn):
        try:
            if not self._read_packet(conn):
                return
            self.accepted.set()
            if self.kind == "stop-reading":
                conn.sendall(b"\x20\x02\x00\x00")
                return
            trickle = b"\x20\x7f" + b"\x00" * 127
            for byte in trickle:
                if self.closing.wait(0 if byte == 0x20 else 5):
                    return
                conn.sendall(bytes([byte]))
        except OSError:
            return

    @staticmethod
    def _shut(sock):
        """Shuts a socket down before closing it, so a thread blocked in accept() or recv() on it returns."""
        try:
            sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        sock.close()

    def close(self):
        """Releases 10.0.0.5:1883: every connection and the listener are shut down and their threads joined."""
        self.closing.set()
        self._shut(self.srv)
        self.acceptor.join(5)
        for conn in self.conns:
            self._shut(conn)
        for server in self.threads:
            server.join(5)
