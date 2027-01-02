#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# compile-hmi.sh on Windows replaces build/hmi when the folder cannot be renamed
# while its plugin file is in it (the plugin is loaded), and keeps the installed
# HMI when the folder cannot be renamed at all; other platforms keep the single
# rename. A fake uname names the platform, a fake mv refuses the rename and a
# fake compiler writes the object and plugin files.
# Usage: test_compile_hmi_swap.sh (run from anywhere).

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/bin"
REAL_MV="$(command -v mv)"

cat > "$WORK/bin/mv" << FAKE
#!/usr/bin/env bash
# Refuses to rename build/hmi: MV_REFUSES=loaded while its plugin is inside it, =always always.
if [ "\$#" -eq 2 ] && [ "\$1" = "build/hmi" ]; then
    if [ "\${MV_REFUSES:-}" = "always" ] || { [ "\${MV_REFUSES:-}" = "loaded" ] && [ -e "build/hmi/libhmi_plugin.so" ]; }; then
        echo "mv: cannot move 'build/hmi' to '\$2': Permission denied" >&2
        exit 1
    fi
fi
exec "$REAL_MV" "\$@"
FAKE
cat > "$WORK/bin/uname" << 'FAKE'
#!/usr/bin/env bash
# Prints FAKE_UNAME.
echo "$FAKE_UNAME"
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
chmod +x "$WORK/bin/mv" "$WORK/bin/uname" "$WORK/bin/fakecc"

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

# Runs compile-hmi.sh in $RT; $1 is the platform's uname -s, $2 the fake mv's MV_REFUSES.
build() {
    (cd "$RT" && PATH="$WORK/bin:$PATH" FAKE_UNAME="$1" MV_REFUSES="$2" HMI_SRC_ROOT="$ROOT" \
        HMI_CC=fakecc bash "$ROOT/scripts/compile-hmi.sh" > "$WORK/log" 2>&1)
}

# Expects the build of $1 to pass (0) or fail (1), named $2.
expect() {
    local rc=0
    build "$3" "$4" || rc=1
    if [ "$rc" -eq "$1" ]; then
        echo "  ok    $2"
    else
        cat "$WORK/log"
        echo "  FAIL  $2"
        failures=$((failures + 1))
    fi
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

installed_new='[ "$(cat "$RT/build/hmi/libhmi_plugin.so" 2>/dev/null)" = "new" ] && [ "$(cat "$RT/build/hmi/client/index.html" 2>/dev/null)" = "new page" ] && grep -q "  libhmi_plugin.so$" "$RT/build/hmi/hmi.seal"'
installed_old='[ "$(cat "$RT/build/hmi/libhmi_plugin.so" 2>/dev/null)" = "old" ] && [ "$(cat "$RT/build/hmi/client/index.html" 2>/dev/null)" = "old page" ] && [ "$(cat "$RT/build/hmi/hmi.seal" 2>/dev/null)" = "old seal" ]'

for platform in MSYS_NT-10.0-26300 CYGWIN_NT-10.0-26300 MINGW64_NT-10.0-26300; do
    make_root "loaded-$platform"
    expect 0 "$platform: the build succeeds when build/hmi cannot be renamed with its plugin inside" "$platform" loaded
    check "$platform: the new plugin, client and seal are installed" "$installed_new"
    check "$platform: no leftover folder or file" "$no_leftovers"

    make_root "locked-$platform"
    expect 1 "$platform: the build fails when build/hmi cannot be renamed at all" "$platform" always
    check "$platform: the installed plugin, client and seal are kept" "$installed_old"
    check "$platform: no leftover folder or file after the failure" "$no_leftovers"
done

make_root linux-plain
expect 0 "Linux: the build replaces build/hmi when the rename works" Linux ""
check "Linux: the new plugin, client and seal are installed" "$installed_new"
check "Linux: no leftover folder or file" "$no_leftovers"

make_root linux-first
rm -rf "$RT/build/hmi"
expect 0 "Linux: the first build installs build/hmi" Linux ""
check "Linux: the new plugin, client and seal are installed on the first build" "$installed_new"

make_root linux-refused
expect 1 "Linux: a refused rename fails the build with no second attempt" Linux loaded
check "Linux: the installed plugin, client and seal are kept" "$installed_old"
check "Linux: the plugin was not moved out of build/hmi" '[ ! -e "$RT/build/hmi.plugin.old" ]'

# A failed traversal can still yield a compilable source before reporting an error.
make_root partial-list
cat > "$WORK/bin/find" << 'FAKE'
#!/usr/bin/env bash
printf '%s\0' "$1/hmi_access.c"
exit 1
FAKE
chmod +x "$WORK/bin/find"
expect 1 "Linux: a partial source listing fails the build" Linux ""
check "Linux: a failed listing preserves the installed HMI" "$installed_old"
check "Linux: a failed listing leaves no staging files" "$no_leftovers"

if [ "$failures" -eq 0 ]; then
    echo "compile-hmi swap test: all passed"
else
    echo "compile-hmi swap test: $failures failed"
    exit 1
fi
