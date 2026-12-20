#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

set -o pipefail

# Build the docker image with tag "build-env"
docker build -t openplc-dev -f Dockerfile.dev . 2>&1 | tee install_log.txt
