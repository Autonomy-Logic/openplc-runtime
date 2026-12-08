#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# Runs the MQTT integration suite in a container: builds the runtime's dev image and the
# test image on top of it, then runs run.sh --container with NET_ADMIN (addresses and
# nftables) and SYS_NICE (SCHED_FIFO). Needs Docker usable without sudo. Exits with
# pytest's exit code. Usage, from the runtime root:
#   bash tests/integration/mqtt/docker-run.sh [pytest args]

set -euo pipefail

BASE_IMAGE=openplc-runtime-dev:mqtt-it-base
TEST_IMAGE=openplc-runtime-mqtt-it:test

cd "$(dirname "$0")/../../.."

docker build -f Dockerfile.dev -t "$BASE_IMAGE" .
docker build -f tests/integration/mqtt/Dockerfile --build-arg "BASE=$BASE_IMAGE" -t "$TEST_IMAGE" .

exec docker run --rm --cap-add=NET_ADMIN --cap-add=SYS_NICE -v "$PWD":/src:ro "$TEST_IMAGE" \
    bash /src/tests/integration/mqtt/run.sh --container "$@"
