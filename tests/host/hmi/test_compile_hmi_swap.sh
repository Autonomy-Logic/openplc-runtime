#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# compile-hmi.sh replaces build/hmi when the folder cannot be renamed while its
# plugin file is in it, as on Windows with the plugin loaded. A fake mv refuses
# that rename; a fake compiler writes the object and plugin files.
# Usage: test_compile_hmi_swap.sh (run from anywhere).

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/bin" "$WORK/rt/core/generated/hmi/src" "$WORK/rt/core/generated/hmi/client" \
    "$WORK/rt/build/hmi/client"
REAL_MV="$(command -v mv)"

cat > "$WORK/bin/mv" << FAKE
#!/usr/bin/env bash
# Refuses to rename build/hmi while libhmi_plugin.so is inside it.
if [ "\$#" -eq 2 ] && [ "\$1" = "build/hmi" ] && [ -e "build/hmi/libhmi_plugin.so" ]; then
    echo "mv: cannot move 'build/hmi' to '\$2': Permission denied" >&2
    exit 1
fi
exec "$REAL_MV" "\$@"
FAKE
cat > "$WORK/bin/fakecc" << 'FAKE'
#!/usr/bin/env bash
# Writes the file named after -o.
out=""
while [ "$#" -gt 0 ]; do
    if [ "$1" = "-o" ]; then out="$2"; shift; fi
    shift
done
[ -n "$out" ] && printf 'new\n' > "$out"
FAKE
chmod +x "$WORK/bin/mv" "$WORK/bin/fakecc"

printf '{"format": 2}\n' > "$WORK/rt/core/generated/hmi/manifest.json"
printf 'int x;\n' > "$WORK/rt/core/generated/hmi/src/hmi_access.c"
printf 'new page\n' > "$WORK/rt/core/generated/hmi/client/index.html"
printf 'old\n' > "$WORK/rt/build/hmi/libhmi_plugin.so"
printf 'old page\n' > "$WORK/rt/build/hmi/client/index.html"
printf 'old seal\n' > "$WORK/rt/build/hmi/hmi.seal"

failures=0
check() {
    if eval "$2"; then
        echo "  ok    $1"
    else
        echo "  FAIL  $1"
        failures=$((failures + 1))
    fi
}

if (cd "$WORK/rt" && PATH="$WORK/bin:$PATH" HMI_SRC_ROOT="$ROOT" HMI_CC=fakecc \
    bash "$ROOT/scripts/compile-hmi.sh" > "$WORK/log" 2>&1); then
    echo "  ok    the build succeeds when build/hmi cannot be renamed"
else
    cat "$WORK/log"
    echo "  FAIL  the build succeeds when build/hmi cannot be renamed"
    failures=$((failures + 1))
fi
check "the new plugin is installed" '[ "$(cat "$WORK/rt/build/hmi/libhmi_plugin.so" 2>/dev/null)" = "new" ]'
check "the new client is installed" '[ "$(cat "$WORK/rt/build/hmi/client/index.html" 2>/dev/null)" = "new page" ]'
check "the seal names the new plugin" 'grep -q "  libhmi_plugin.so$" "$WORK/rt/build/hmi/hmi.seal"'
check "no leftover folder or file" '[ ! -e "$WORK/rt/build/hmi.old" ] && [ ! -e "$WORK/rt/build/hmi.new" ] && [ -z "$(find "$WORK/rt/build" -name "*.old")" ]'

if [ "$failures" -eq 0 ]; then
    echo "compile-hmi swap test: all passed"
else
    echo "compile-hmi swap test: $failures failed"
    exit 1
fi
