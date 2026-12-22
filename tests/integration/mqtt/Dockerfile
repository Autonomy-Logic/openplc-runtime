# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# Test image of the MQTT integration suite: the runtime's dev image plus Mosquitto, its
# clients, iproute2, nftables, the OpenSSL CLI (the TLS tests' PKI), the system CA bundle and
# the test-env venv. Built by docker-run.sh.

ARG BASE=openplc-runtime-dev:mqtt-it-base
FROM ${BASE}

RUN apt-get update && apt-get install -y --no-install-recommends \
    mosquitto mosquitto-clients iproute2 nftables openssl ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY requirements.txt requirements-dev.txt /tmp/mqtt-it-req/
RUN python3 -m venv /workdir/venvs/test-env \
    && /workdir/venvs/test-env/bin/pip install --no-cache-dir -r /tmp/mqtt-it-req/requirements-dev.txt \
    && rm -rf /tmp/mqtt-it-req
