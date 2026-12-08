#!/usr/bin/env bash
# Real-client interop check of /api/debug and /api/hmi.
# Builds the interop server, runs it in Docker with published ports, then drives it with the Node
# socket.io-client (SOCKET_IO_CLIENT, default: the one of the autonomy-node workspace).
# Usage: internal/socketio/interop/run.sh
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
MODULE="$(cd "$HERE/../../.." && pwd)"
SOCKET_IO_CLIENT="${SOCKET_IO_CLIENT:-$HOME/www/autonomy-logic/products/autonomy-node/node_modules/.pnpm/socket.io-client@4.8.3/node_modules/socket.io-client}"
CONTAINER="openplc-runtime-go-interop"
PING_MS="${INTEROP_PING_MS:-1500}"
OUT="$MODULE/build/interop"

cleanup() { docker rm -f "$CONTAINER" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

echo "== building the interop server"
mkdir -p "$OUT"
GO_DOCKER_ARGS="-e CGO_ENABLED=0" "$MODULE/scripts/go.sh" build -trimpath -ldflags="-s -w" \
  -o build/interop/interop-server ./internal/socketio/interop/server

echo "== starting it (13101 socket.io, 13102 control, ping ${PING_MS}ms)"
docker run -d --name "$CONTAINER" -p 13101:13101 -p 13102:13102 -e INTEROP_PING_MS="$PING_MS" \
  -v "$OUT":/app:ro alpine:3.22 /app/interop-server >/dev/null
for _ in $(seq 1 50); do
  curl -fsS http://127.0.0.1:13102/state >/dev/null 2>&1 && break
  sleep 0.2
done

status=0
SOCKET_IO_CLIENT="$SOCKET_IO_CLIENT" INTEROP_PING_MS="$PING_MS" node "$HERE/client.cjs" || status=1
echo "-- memory: $(docker stats --no-stream --format '{{.MemUsage}}' "$CONTAINER") | $(curl -fsS http://127.0.0.1:13102/state)"
if [ $status -ne 0 ]; then docker logs "$CONTAINER" | tail -40; fi
exit $status
