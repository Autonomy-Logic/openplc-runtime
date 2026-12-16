#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# S7comm plugin and vendored Snap7 server tests. Per compiler pair it builds test_s7comm_server
# under ASan/UBSan (the Snap7 and plugin sources keep their warning suppressions and are not built
# with -Werror; the test sources are) and runs each scenario in its own process, so a sanitizer
# abort in one does not hide the others. It then builds the plugin with its own CMake, as
# install.sh does, and runs test_s7comm_wiring against libs7comm_plugin.so. Sanitizers are
# mandatory: when no compiler pair can build with AddressSanitizer, the script exits non-zero,
# because the scenarios' "no memory error" cannot be checked without them. Not run in CI.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
HERE="$ROOT/tests/host/s7comm"
S7="$ROOT/core/src/drivers/plugins/native/s7comm"
SNAP7="$S7/snap7"
NATIVE="$ROOT/core/src/drivers/plugins/native"

OUT=$(mktemp -d)
trap 'rm -rf "$OUT"' EXIT

INCLUDES=(
    -I "$S7"
    -I "$SNAP7/core"
    -I "$SNAP7/sys"
    -I "$SNAP7/lib"
    -I "$NATIVE/cjson"
    -I "$NATIVE"
    -I "$ROOT/core/src/drivers"
    -I "$ROOT/core/src/lib"
    -I "$ROOT/core/src/plc_app"
    -I "$HERE"
)

SNAP7_CPP=(
    "$SNAP7/core/s7_server.cpp"
    "$SNAP7/core/s7_isotcp.cpp"
    "$SNAP7/core/s7_peer.cpp"
    "$SNAP7/core/s7_text.cpp"
    "$SNAP7/core/s7_client.cpp"
    "$SNAP7/core/s7_micro_client.cpp"
    "$SNAP7/core/s7_partner.cpp"
    "$SNAP7/sys/snap_msgsock.cpp"
    "$SNAP7/sys/snap_tcpsrvr.cpp"
    "$SNAP7/sys/snap_threads.cpp"
    "$SNAP7/sys/snap_sysutils.cpp"
    "$SNAP7/lib/snap7_libmain.cpp"
    "$S7/s7comm_plugin.cpp"
)

VENDOR_C=(
    "$NATIVE/cjson/cJSON.c"
    "$S7/s7comm_config.c"
    "$NATIVE/plugin_logger.c"
    "$NATIVE/plugin_image_sizes.c"
)

PAIRS=()
for pair in "gcc:g++" "clang:clang++"; do
    cc="${pair%%:*}"
    cxx="${pair#*:}"
    command -v "$cc" > /dev/null 2>&1 && command -v "$cxx" > /dev/null 2>&1 || continue
    if [ "$cc" = gcc ] && "$cc" --version 2>/dev/null | grep -qi clang; then
        continue
    fi
    PAIRS+=("$pair")
done
if [ ${#PAIRS[@]} -eq 0 ]; then
    echo "no C/C++ compiler pair found" >&2
    exit 2
fi

failures=0
fail() {
    echo "  FAIL  $1"
    failures=$((failures + 1))
}

sanitized_pairs=0

for pair in "${PAIRS[@]}"; do
    cc="${pair%%:*}"
    cxx="${pair#*:}"
    printf '\n=== %s / %s ===\n' "$cc" "$cxx"

    probe="$OUT/probe-$cc.c"
    printf 'int main(void){return 0;}\n' > "$probe"
    if "$cc" -fsanitize=address,undefined "$probe" -o "$OUT/probe-$cc" > /dev/null 2>&1; then
        SAN="-fsanitize=address,undefined -fno-omit-frame-pointer -fno-sanitize-recover=all"
    elif "$cc" -fsanitize=address "$probe" -o "$OUT/probe-$cc" > /dev/null 2>&1; then
        echo "  note  UndefinedBehaviorSanitizer not available with $cc; AddressSanitizer only"
        SAN="-fsanitize=address -fno-omit-frame-pointer"
    else
        echo "  skip  AddressSanitizer not available with $cc"
        continue
    fi
    sanitized_pairs=$((sanitized_pairs + 1))

    objdir="$OUT/obj-$cc"
    mkdir -p "$objdir"

    # shellcheck disable=SC2206
    vendor_warn=(-Wno-unused-parameter -Wno-sign-compare -Wno-deprecated-declarations)
    if [ "$cxx" = "g++" ]; then
        vendor_warn+=(-Wno-class-memaccess)
    else
        vendor_warn+=(-Wno-macro-redefined)
    fi

    ok=1
    objs=()
    # shellcheck disable=SC2206
    san_flags=($SAN)
    # The vendored Snap7 code reads multi-byte wire fields through unaligned pointer casts
    # (e.g. (longword*)(&Area) in ReadArea), a pre-existing property of the third-party sources
    # applied as received and unrelated to the 4 hunks. Leaving the UBSan alignment check on them
    # would abort every normal read before the overflow under test is reached, hiding the symptom
    # the scenarios must reproduce. It stays on for the test sources.
    vendor_san=("${san_flags[@]}" -fno-sanitize=alignment)
    for src in "${SNAP7_CPP[@]}"; do
        obj="$objdir/$(basename "${src%.cpp}").o"
        if ! "$cxx" -std=gnu++11 -g -O1 -fPIC -DOS_UNIX "${vendor_warn[@]}" "${vendor_san[@]}" \
            "${INCLUDES[@]}" -c "$src" -o "$obj"; then
            ok=0
            break
        fi
        objs+=("$obj")
    done
    if [ "$ok" -eq 1 ]; then
        for src in "${VENDOR_C[@]}"; do
            obj="$objdir/$(basename "${src%.c}").o"
            if ! "$cc" -std=gnu11 -g -O1 -fPIC -DOS_UNIX "${vendor_warn[@]}" "${vendor_san[@]}" \
                "${INCLUDES[@]}" -c "$src" -o "$obj"; then
                ok=0
                break
            fi
            objs+=("$obj")
        done
    fi
    if [ "$ok" -ne 1 ]; then
        fail "Snap7/plugin sources did not compile with $cc"
        continue
    fi

    if ! "$cxx" -std=c++17 -g -O1 -Wall -Wextra -Werror -DOS_UNIX "${san_flags[@]}" \
        "${INCLUDES[@]}" -c "$HERE/test_s7comm_server.cpp" -o "$objdir/test_s7comm_server.o"; then
        fail "test_s7comm_server.cpp did not compile with $cxx"
        continue
    fi

    if ! "$cxx" -g -O1 "${san_flags[@]}" "$objdir/test_s7comm_server.o" "${objs[@]}" \
        -lpthread -lrt -ldl -o "$objdir/test_s7comm_server"; then
        fail "test_s7comm_server did not link with $cxx"
        continue
    fi

    for scenario in as-01 as-02 as-03-cr as-03-dr ac3; do
        echo "  --- test_s7comm_server $scenario"
        if ! "$objdir/test_s7comm_server" "$scenario"; then
            fail "test_s7comm_server $scenario with $cc"
        fi
    done
done

if [ "$sanitized_pairs" -eq 0 ]; then
    echo "no compiler pair could build with AddressSanitizer" >&2
    exit 2
fi

# Wiring: build the plugin exactly as install.sh does, then dlopen it.
echo ""
echo "=== wiring ==="
if ! command -v cmake > /dev/null 2>&1; then
    fail "cmake not found; cannot build the plugin for the wiring test"
else
    cc="${PAIRS[0]%%:*}"
    cxx="${PAIRS[0]#*:}"
    build_dir="$OUT/s7comm-build"
    if cmake -S "$S7" -B "$build_dir" -DOPENPLC_ROOT="$ROOT" > "$OUT/cmake-cfg.log" 2>&1 &&
        cmake --build "$build_dir" -j"$(nproc 2>/dev/null || echo 2)" > "$OUT/cmake-build.log" 2>&1; then
        so="$build_dir/plugins/libs7comm_plugin.so"
        if [ ! -f "$so" ]; then
            so=$(find "$build_dir" -name 'libs7comm_plugin.so' -type f 2>/dev/null | head -1)
        fi
        if [ -z "$so" ] || [ ! -f "$so" ]; then
            fail "libs7comm_plugin.so not found after the plugin build"
        elif ! "$cxx" -std=c++17 -g -O1 -Wall -Wextra -Werror "${INCLUDES[@]}" \
            "$HERE/test_s7comm_wiring.cpp" -lpthread -ldl -o "$OUT/test_s7comm_wiring"; then
            fail "test_s7comm_wiring.cpp did not compile"
        else
            echo "  --- test_s7comm_wiring"
            if ! "$OUT/test_s7comm_wiring" "$so"; then
                fail "test_s7comm_wiring"
            fi
        fi
    else
        cat "$OUT/cmake-cfg.log" "$OUT/cmake-build.log" 2>/dev/null
        fail "plugin CMake build failed"
    fi
fi

printf '\n'
if [ "$failures" -eq 0 ]; then
    echo "s7comm tests: all passed"
else
    echo "s7comm tests: $failures failed"
    exit 1
fi
