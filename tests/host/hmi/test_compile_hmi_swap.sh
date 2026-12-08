#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# compile-hmi.sh replaces build/hmi when the folder cannot be renamed while its
# plugin file is in it, as on Windows with the plugin loaded, and keeps the
# installed HMI when the folder cannot be renamed at all. A fake mv refuses the
# rename; a fake compiler writes the object and plugin files.
# Usage: test_compile_hmi_swap.sh (run from anywhere).

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/bin"
REAL_MV="$(command -v mv)"

cat > "$WORK/bin/mv" << FAKE
#!/usr/bin/env bash
# Refuses to rename build/hmi while its plugin is inside it, or always with MV_REFUSES=always.
if [ "\$#" -eq 2 ] && [ "\$1" = "build/hmi" ]; then
    if [ "\${MV_REFUSES:-}" = "always" ] || [ -e "build/hmi/libhmi_plugin.so" ]; then
        echo "mv: cannot move 'build/hmi' to '\$2': Permission denied" >&2
        exit 1
    fi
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

# A runtime root with an installed HMI and a newer one to build.
make_root() {
    RT="$WORK/$1"
    mkdir -p "$RT/core/generated/hmi/src" "$RT/core/generated/hmi/client" "$RT/build/hmi/client"
    printf '{"format": 2}\n' > "$RT/core/generated/hmi/manifest.json"
    printf 'int x;\n' > "$RT/core/generated/hmi/src/hmi_access.c"
    printf 'new page\n' > "$RT/core/generated/hmi/client/index.html"
    printf 'old\n' > "$RT/build/hmi/libhmi_plugin.so"
    printf 'old page\n' > "$RT/build/hmi/client/index.html"
    printf 'old seal\n' > "$RT/build/hmi/hmi.seal"
}

# Runs compile-hmi.sh in $RT; $1 is the fake mv's MV_REFUSES.
build() {
    (cd "$RT" && PATH="$WORK/bin:$PATH" MV_REFUSES="$1" HMI_SRC_ROOT="$ROOT" HMI_CC=fakecc \
        bash "$ROOT/scripts/compile-hmi.sh" > "$WORK/log" 2>&1)
}

failures=0
check() {
    if eval "$2"; then
        echo "  ok    $1"
    else
        echo "  FAIL  $1"
        failures=$((failures + 1))
    fi
}
no_leftovers='[ ! -e "$RT/build/hmi.old" ] && [ ! -e "$RT/build/hmi.new" ] && [ -z "$(find "$RT/build" -name "*.old")" ]'

make_root loaded
if build loaded; then
    echo "  ok    the build succeeds when build/hmi cannot be renamed with its plugin inside"
else
    cat "$WORK/log"
    echo "  FAIL  the build succeeds when build/hmi cannot be renamed with its plugin inside"
    failures=$((failures + 1))
fi
check "the new plugin is installed" '[ "$(cat "$RT/build/hmi/libhmi_plugin.so" 2>/dev/null)" = "new" ]'
check "the new client is installed" '[ "$(cat "$RT/build/hmi/client/index.html" 2>/dev/null)" = "new page" ]'
check "the seal names the new plugin" 'grep -q "  libhmi_plugin.so$" "$RT/build/hmi/hmi.seal"'
check "no leftover folder or file" "$no_leftovers"

make_root locked
if build always; then
    cat "$WORK/log"
    echo "  FAIL  the build fails when build/hmi cannot be renamed at all"
    failures=$((failures + 1))
else
    echo "  ok    the build fails when build/hmi cannot be renamed at all"
fi
check "the installed plugin is kept" '[ "$(cat "$RT/build/hmi/libhmi_plugin.so" 2>/dev/null)" = "old" ]'
check "the installed client is kept" '[ "$(cat "$RT/build/hmi/client/index.html" 2>/dev/null)" = "old page" ]'
check "the installed seal is kept" '[ "$(cat "$RT/build/hmi/hmi.seal" 2>/dev/null)" = "old seal" ]'
check "no leftover folder or file after the failure" "$no_leftovers"

if [ "$failures" -eq 0 ]; then
    echo "compile-hmi swap test: all passed"
else
    echo "compile-hmi swap test: $failures failed"
    exit 1
fi
