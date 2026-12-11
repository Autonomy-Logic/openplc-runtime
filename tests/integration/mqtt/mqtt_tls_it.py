# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

import pathlib
import socket
import ssl
import subprocess
import threading
import time
from dataclasses import dataclass, field

PLANT_HOST = "broker.plant.local"
PLANT_ADDR = "10.0.0.66"
TLS_PORT = 8883
DAY_S = 86400
EXPIRED = ("250101000000Z", "260101235959Z")
KEY_MARK = "IT-CLIENT-KEY"
CERT_TABLE = "mqtt_it_certs.cpp"
KEY_CAPACITY = 2048
PUBLIC_BROKER = ("test.mosquitto.org", 8886)
CLIENT_CONNECT_TIMEOUT_S = 10.0

TLS_VARIANTS = {
    "tls-public": None,
    "tls-plant": None,
    "tls-sysca": None,
    "tls-rt02": None,
    "tls-cert-ec": "client-plc01",
    "tls-cert-rsa": "client-plc01-rsa",
}

CA_EXTENSIONS = [
    "basicConstraints = critical, CA:TRUE",
    "keyUsage = critical, keyCertSign, cRLSign",
    "subjectKeyIdentifier = hash",
]


def _openssl(*args):
    """Runs the OpenSSL CLI; raises with its stderr when it fails."""
    done = subprocess.run(["openssl", *args], capture_output=True, text=True)
    if done.returncode != 0:
        raise RuntimeError(f"openssl {args[0]} failed: {done.stderr}")


def _utc(seconds):
    """`seconds` since the epoch as the YYMMDDHHMMSSZ time `openssl ca` takes."""
    return time.strftime("%y%m%d%H%M%SZ", time.gmtime(seconds))


def _leaf_extensions(usage, algorithm, san):
    """Extension lines of a server or client certificate issued by a CA of the test PKI."""
    lines = [
        "basicConstraints = critical, CA:FALSE",
        "keyUsage = critical, "
        + ("digitalSignature, keyEncipherment" if algorithm == "rsa" else "digitalSignature"),
        f"extendedKeyUsage = {usage}",
        "subjectKeyIdentifier = hash",
        "authorityKeyIdentifier = keyid",
    ]
    if san:
        lines.append("subjectAltName = " + ", ".join(san))
    return lines


def build_pki(out):
    """Writes the per-run test PKI into `out` as <name>.crt and <name>.key; returns `out`.

    The case list is the editor's tests/mqtt-tls/pki one: Plant CA 2026 and Line CA 2026; server-ok
    for broker.plant.local, 10.0.0.66 and 127.0.0.1; server-other-ip for other.plant.local and
    10.0.0.5; server-line-ca, from the CA the programs do not name; server-expired, 2025-01-01 to
    2026-01-01; and plc01 client certificates with EC P-256 and RSA-2048 keys. Keys are EC P-256
    unless the name says RSA; every other certificate is valid from a day ago for a year.
    """
    work = out / "work"
    (work / "newcerts").mkdir(parents=True)
    (work / "index.txt").write_text("")
    (work / "index.txt.attr").write_text("unique_subject = no\n")
    (work / "serial").write_text("01\n")
    conf = work / "ca.cnf"
    conf.write_text(
        "\n".join(
            [
                "[ca]",
                "default_ca = it_ca",
                "[it_ca]",
                f"database = {work / 'index.txt'}",
                f"new_certs_dir = {work / 'newcerts'}",
                f"serial = {work / 'serial'}",
                "default_md = sha256",
                "policy = it_policy",
                "unique_subject = no",
                "copy_extensions = none",
                "email_in_dn = no",
                "[it_policy]",
                "commonName = supplied",
                "",
            ]
        )
    )
    now = time.time()
    valid = (_utc(now - DAY_S), _utc(now + 365 * DAY_S))

    def key(name, algorithm="ec"):
        path = out / f"{name}.key"
        if algorithm == "rsa":
            options = ["-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048"]
        else:
            options = ["-algorithm", "EC", "-pkeyopt", "ec_paramgen_curve:P-256"]
            options += ["-pkeyopt", "ec_param_enc:named_curve"]
        _openssl("genpkey", *options, "-out", str(path))
        return path

    def issue(name, common_name, key_path, issuer, extensions, dates=valid):
        request = work / f"{name}.csr"
        ext = work / f"{name}.ext"
        subject = f"/CN={common_name}"
        _openssl("req", "-new", "-key", str(key_path), "-subj", subject, "-out", str(request))
        ext.write_text("[ext]\n" + "\n".join(extensions) + "\n")
        if issuer is None:
            signer = ["-selfsign", "-keyfile", str(key_path)]
        else:
            signer = ["-cert", str(out / f"{issuer}.crt"), "-keyfile", str(out / f"{issuer}.key")]
        args = ["ca", "-batch", "-config", str(conf), "-notext", "-rand_serial", "-md", "sha256"]
        args += ["-startdate", dates[0], "-enddate", dates[1]]
        args += ["-extfile", str(ext), "-extensions", "ext", *signer]
        args += ["-in", str(request), "-out", str(out / f"{name}.crt")]
        _openssl(*args)

    for name, common_name in (("plant-ca", "Plant CA 2026"), ("line-ca", "Line CA 2026")):
        issue(name, common_name, key(name), None, CA_EXTENSIONS)
    broker_san = [f"DNS:{PLANT_HOST}", f"IP:{PLANT_ADDR}", "IP:127.0.0.1"]
    servers = [
        ("server-ok", "plant-ca", broker_san, valid),
        ("server-other-ip", "plant-ca", ["DNS:other.plant.local", "IP:10.0.0.5"], valid),
        ("server-line-ca", "line-ca", broker_san, valid),
        ("server-expired", "plant-ca", broker_san, EXPIRED),
    ]
    for name, issuer, san, dates in servers:
        issue(name, name, key(name), issuer, _leaf_extensions("serverAuth", "ec", san), dates)
    for name, algorithm in (("client-plc01", "ec"), ("client-plc01-rsa", "rsa")):
        extensions = _leaf_extensions("clientAuth", algorithm, [])
        issue(name, "plc01", key(name, algorithm), "plant-ca", extensions)
    return out


def pem_body(path):
    """The base64 body of a PEM file: every line but BEGIN and END, joined."""
    lines = pathlib.Path(path).read_text().splitlines()
    return "".join(line.strip() for line in lines if line.strip() and not line.startswith("-----"))


def fragments_in(text, body, width=20):
    """Every `width`-character run of `body` found in `text`, whitespace ignored."""
    flat = "".join(text.split())
    runs = (body[i : i + width] for i in range(len(body) - width + 1))
    return [run for run in runs if run in flat]


def c_literal(text):
    """`text` as a C++ string literal."""
    escaped = text.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")
    return f'"{escaped}"'


def prepare_tls_variant(generated, name, pki):
    """Gives a TLS variant's program sources, in the run's temporary build tree, the test's
    certificate table and, for a client-certificate variant, its per-run private key in place of
    KEY_MARK.

    The table, `mqtt_it_certs.cpp`, has the shape of the editor's generated
    openplc_project_certs.cpp: it includes openplc_mqtt.h and holds only the strong definitions,
    "plant-ca" (Plant CA 2026) and "plc01-cert", the variant's client certificate. The key must
    replace exactly one literal and fit CLIENT_KEY's 2048 bytes as an escaped C++ literal.
    """
    client = TLS_VARIANTS[name] or "client-plc01"
    certs = [
        ("plant-ca", (pki / "plant-ca.crt").read_text()),
        ("plc01-cert", (pki / f"{client}.crt").read_text()),
    ]
    rows = "".join(
        f"    {{{c_literal(n)}, {len(n)}, {c_literal(p)}, {len(p)}}},\n" for n, p in certs
    )
    (generated / CERT_TABLE).write_text(
        '#include "openplc_mqtt.h"\n\n'
        f'extern "C" const openplc_project_cert openplc_project_certs[] = {{\n{rows}}};\n'
        f'extern "C" const size_t openplc_project_certs_count = {len(certs)};\n'
    )
    if TLS_VARIANTS[name] is None:
        return
    mark = c_literal(KEY_MARK)
    found = {p: p.read_text().count(mark) for p in generated.glob("*.cpp")}
    holders = [p for p, n in found.items() if n]
    if sum(found.values()) != 1:
        raise AssertionError(f"{name}: expected one {mark} literal, found {sum(found.values())}")
    key_literal = c_literal((pki / f"{client}.key").read_text())
    if len(key_literal) >= KEY_CAPACITY:
        size = len(key_literal)
        raise AssertionError(f"{name}: the key literal is {size} bytes, over {KEY_CAPACITY}")
    source = holders[0]
    source.write_text(source.read_text().replace(mark, key_literal))


def mosquitto_tls_lines(pki, require_client_cert):
    """Mosquitto config lines of a TLS listener on 10.0.0.66:8883 presenting server-ok.

    It takes TLS 1.2 and 1.3 only, Mosquitto 2.0's default; with `require_client_cert` it
    accepts only clients with a certificate issued by Plant CA 2026.
    """
    return [
        f"listener {TLS_PORT} {PLANT_ADDR}",
        f"cafile {pki / 'plant-ca.crt'}",
        f"certfile {pki / 'server-ok.crt'}",
        f"keyfile {pki / 'server-ok.key'}",
        f"require_certificate {'true' if require_client_cert else 'false'}",
    ]


def handshake_version(version):
    """Completes a handshake with whatever listens on 10.0.0.66:8883 as a client limited to
    `version`, at OpenSSL security level 0 and verifying nothing; returns the version agreed."""
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.minimum_version = version
    ctx.maximum_version = version
    ctx.set_ciphers("ALL:@SECLEVEL=0")
    with socket.create_connection((PLANT_ADDR, TLS_PORT), timeout=5) as raw:
        with ctx.wrap_socket(raw, server_hostname=PLANT_HOST) as tls:
            return tls.version()


def probe_public_broker(timeout=CLIENT_CONNECT_TIMEOUT_S):
    """Times a TLS handshake with test.mosquitto.org:8886, verified against the system CA store,
    then an MQTT CONNECT, all within `timeout` seconds, as MQTT_CLIENT's connect timeout bounds it.

    Returns (seconds, None) on an accepted CONNACK, or (seconds, why) when the broker did not give
    one in time. A certificate the system store does not verify raises ssl.SSLCertVerificationError:
    that is the behaviour under test, never a reason to skip.
    """
    client_id = f"it-probe-{time.time_ns() % 10**9}".encode()
    body = b"\x00\x04MQTT\x04\x02\x00\x3c" + len(client_id).to_bytes(2, "big") + client_id
    connect = b"\x10" + bytes([len(body)]) + body
    ctx = ssl.create_default_context()
    t0 = time.monotonic()
    try:
        with socket.create_connection(PUBLIC_BROKER, timeout=timeout) as raw:
            with ctx.wrap_socket(raw, server_hostname=PUBLIC_BROKER[0]) as tls:
                tls.settimeout(max(0.1, timeout - (time.monotonic() - t0)))
                tls.sendall(connect)
                ack = tls.recv(4)
                if ack == b"\x20\x02\x00\x00":
                    tls.sendall(b"\xe0\x00")
    except ssl.SSLCertVerificationError:
        raise
    except OSError as exc:
        return time.monotonic() - t0, f"{type(exc).__name__}: {exc}"
    took = time.monotonic() - t0
    if ack != b"\x20\x02\x00\x00":
        return took, f"no accepted CONNACK (got {ack!r})"
    return took, None


@dataclass
class Recorded:
    """One connection to the TlsRecorder: every byte that arrived, how the handshake ended, and
    what the client sent after it, where an MQTT CONNECT would be."""

    raw: bytearray = field(default_factory=bytearray)
    handshake: str = ""
    app_data: bytearray = field(default_factory=bytearray)


class TlsRecorder:
    """A TLS server on 10.0.0.66:8883 in the broker's place that records each connection and never
    answers MQTT. With `version` it offers that TLS version only, at OpenSSL security level 0 so
    that TLS 1.0 and 1.1 really are offered."""

    def __init__(self, cert, key, version=None):
        self.ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        if version is not None:
            self.ctx.minimum_version = version
            self.ctx.maximum_version = version
            self.ctx.set_ciphers("ALL:@SECLEVEL=0")
        self.ctx.load_cert_chain(str(cert), str(key))
        self.lock = threading.Lock()
        self.connections = []
        self.conns = []
        self.threads = []
        self.closing = threading.Event()
        self.srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.srv.bind((PLANT_ADDR, TLS_PORT))
        self.srv.listen(8)
        self.acceptor = threading.Thread(target=self._accept, daemon=True)
        self.acceptor.start()

    def attempts(self, since=0):
        """The connections recorded from index `since` on, in arrival order."""
        with self.lock:
            return list(self.connections[since:])

    def application_data(self, since=0):
        """Everything clients sent after a completed handshake, from connection `since` on."""
        return b"".join(bytes(c.app_data) for c in self.attempts(since))

    def _accept(self):
        while not self.closing.is_set():
            try:
                conn, _ = self.srv.accept()
            except OSError:
                return
            record = Recorded()
            with self.lock:
                self.connections.append(record)
            self.conns.append(conn)
            server = threading.Thread(target=self._serve, args=(conn, record), daemon=True)
            self.threads.append(server)
            server.start()

    def _serve(self, conn, record):
        incoming, outgoing = ssl.MemoryBIO(), ssl.MemoryBIO()
        tls = self.ctx.wrap_bio(incoming, outgoing, server_side=True)
        conn.settimeout(0.2)
        try:
            while not self.closing.is_set():
                try:
                    data = conn.recv(65536)
                except socket.timeout:
                    continue
                if not data:
                    return
                record.raw += data
                incoming.write(data)
                ended = self._advance(tls, record)
                pending = outgoing.read()
                if pending:
                    conn.sendall(pending)
                if ended:
                    return
        except OSError:
            return

    @staticmethod
    def _advance(tls, record):
        """Feeds what arrived to the TLS session; True once the session failed or ended."""
        try:
            if record.handshake != "ok":
                tls.do_handshake()
                record.handshake = "ok"
            while True:
                chunk = tls.read(65536)
                if not chunk:
                    return True
                record.app_data += chunk
        except ssl.SSLWantReadError:
            return False
        except ssl.SSLError as exc:
            if record.handshake != "ok":
                record.handshake = f"failed: {exc}"
            return True

    @staticmethod
    def _shut(sock):
        try:
            sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        sock.close()

    def close(self):
        """Releases 10.0.0.66:8883: every connection and the listener shut, their threads joined."""
        self.closing.set()
        self._shut(self.srv)
        self.acceptor.join(5)
        for conn in self.conns:
            self._shut(conn)
        for server in self.threads:
            server.join(5)
