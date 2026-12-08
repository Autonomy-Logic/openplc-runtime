#!/usr/bin/env bash
# Runs the Go toolchain in Docker: scripts/go.sh test ./internal/auth/...
# The repository is mounted so tests can read webserver/ and the pytest fixtures.
set -euo pipefail
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
exec docker run --rm \
  -v "$REPO":/repo -w /repo/openplc-runtime \
  -v autonomy-node-backend-go-mod:/go/pkg/mod \
  -v autonomy-node-backend-go-build:/root/.cache/go-build \
  ${GO_DOCKER_ARGS:-} \
  golang:1.26-alpine go "$@"
