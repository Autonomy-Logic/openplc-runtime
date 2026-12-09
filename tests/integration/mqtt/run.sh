#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# MQTT integration suite runner, in one of two isolated namespaces:
#   container: bash tests/integration/mqtt/docker-run.sh [pytest args]
#              (runs this script as run.sh --container inside the test image)
#   host:      sudo unshare --net --mount --fork bash tests/integration/mqtt/run.sh [pytest args]
# In either one it puts 10.0.0.5, 10.0.0.6, 10.0.0.53, 10.0.0.66 and 10.0.0.99 on lo. It drops every
# packet to 10.0.0.99 and counts connection attempts with nftables. It also starts a TCP server
# on 10.0.0.6:1883 and a UDP DNS server on 10.0.0.53:53, neither of which ever answers.
# The conftest builds the runtime and the fixture programs in a scratch copy and starts
# plc_main, the log server, Mosquitto and the stalling servers. A fixture points the
# resolver at 10.0.0.53 for TC63's DNS row only, and the TLS tests map broker.plant.local to
# 10.0.0.66 in /etc/hosts, restored after each test.

set -euo pipefail

die() { printf '[mqtt-it] %s\n' "$*" >&2; exit 2; }

MODE=host
if [ "${1:-}" = "--container" ]; then
    MODE=container
    shift
fi

[ "$(id -u)" -eq 0 ] || die "needs root: bash tests/integration/mqtt/docker-run.sh, or sudo unshare --net --mount --fork bash $0"

for tool in mosquitto mosquitto_passwd mosquitto_sub mosquitto_pub nft ip cmake make g++ stdbuf openssl; do
    command -v "$tool" >/dev/null 2>&1 || die "missing $tool"
done

REPO="$(cd "$(dirname "$0")/../../.." && pwd)"

if [ "$MODE" = host ]; then
    others=$(ip -o link show | awk -F': ' '{print $2}' | sed 's/@.*//' | grep -vx lo || true)
    [ -z "$others" ] || die "refusing to run: this network namespace has links other than lo ($others); start it with unshare --net"
    PYTHON="$REPO/venvs/test-env/bin/python"
    [ -x "$PYTHON" ] || die "missing $PYTHON; create it with scripts/run-pytest.sh first"
    mount --make-rprivate /
    ETC=$(mktemp -d)
    cp /etc/resolv.conf "$ETC/resolv.conf" 2>/dev/null || : > "$ETC/resolv.conf"
    printf 'passwd: files\ngroup: files\nhosts: files dns\n' > "$ETC/nsswitch.conf"
    cp /etc/hosts "$ETC/hosts"
    mount --bind "$ETC/resolv.conf" /etc/resolv.conf
    mount --bind "$ETC/hosts" /etc/hosts
    mount --bind "$ETC/nsswitch.conf" /etc/nsswitch.conf
    mkdir -p /run/runtime
    mount -t tmpfs tmpfs /run/runtime
    WORK=$(mktemp -d)
    (cd "$REPO" && tar cf - --exclude=./build --exclude=./venvs --exclude=./.git --exclude=./core/generated .) | (cd "$WORK" && tar xf -)
    SUITE_ROOT="$REPO"
else
    PYTHON=/workdir/venvs/test-env/bin/python
    [ -x "$PYTHON" ] || die "missing $PYTHON; rebuild the image with docker-run.sh"
    mkdir -p /run/runtime /work
    (cd "$REPO" && tar cf - --exclude=./build --exclude=./venvs --exclude=./.git --exclude=./core/generated .) | (cd /work && tar xf -)
    cp -r /workdir/venvs /work/venvs
    WORK=/work
    SUITE_ROOT=/work
fi

ip link set lo up
for addr in 10.0.0.5 10.0.0.6 10.0.0.53 10.0.0.66 10.0.0.99; do
    ip addr add "$addr/32" dev lo
done

nft -f - <<'EOF'
table inet mqttit {
    counter syn_5 {}
    counter syn_6 {}
    counter to_99 {}
    counter dns_53 {}
    chain gate5 {
    }
    chain output {
        type filter hook output priority 0; policy accept;
        ip daddr 10.0.0.5 tcp dport 1883 tcp flags & (syn | ack) == syn counter name "syn_5"
        ip daddr 10.0.0.6 tcp dport 1883 tcp flags & (syn | ack) == syn counter name "syn_6"
        ip daddr 10.0.0.53 udp dport 53 counter name "dns_53"
        ip daddr 10.0.0.99 counter name "to_99" drop
        ip daddr 10.0.0.5 tcp dport 1883 jump gate5
        ip saddr 10.0.0.5 tcp sport 1883 jump gate5
    }
}
EOF

python3 "$REPO/tests/integration/mqtt/silent_servers.py" &
SILENT=$!
trap 'kill "$SILENT" 2>/dev/null || true' EXIT

cd "$SUITE_ROOT"
set +e
OPENPLC_MQTT_IT=1 OPENPLC_MQTT_WORK="$WORK" PYTHONDONTWRITEBYTECODE=1 \
    "$PYTHON" -m pytest tests/integration/mqtt -q -p no:cacheprovider "$@"
rc=$?
set -e
exit "$rc"
