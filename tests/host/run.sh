#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# Host tests: plain C++17 executables, no framework, no device. For
# runtime code Ceedling cannot reach (uses std::thread/mutex) and that
# needs no plc_main. Add a test by appending it to TESTS below.
# The HMI plugin's socket and build tests need the editor's hmi_access.h: tests/host/hmi/run.sh.
# --sanitize builds and runs every test with AddressSanitizer and
# UndefinedBehaviorSanitizer; any report fails the test. Test names
# (the source's base name, such as test_mqtt_tls) run only those tests.

set -euo pipefail

SANITIZE=""
if [ "${1:-}" = "--sanitize" ]; then
  SANITIZE="-fsanitize=address,undefined -fno-sanitize-recover=all -fno-omit-frame-pointer"
  export ASAN_OPTIONS="${ASAN_OPTIONS:-abort_on_error=1}"
  export UBSAN_OPTIONS="${UBSAN_OPTIONS:-print_stacktrace=1:halt_on_error=1}"
  shift
fi
ONLY=("$@")

cd "$(dirname "$0")/../.."

CXX="${CXX:-c++}"
CXXFLAGS="-std=c++17 -Wall -Wextra -Wno-unused-parameter -g -DOPENPLC_MQTT_TEST_HOOKS $SANITIZE"
# Python headers: plugin_driver.h includes Python.h.
PY_INCLUDE=$(python3 -c 'import sysconfig; print(sysconfig.get_paths()["include"])')
# MQTT: the vendored coreMQTT headers and our core_mqtt_config.h.
MQTT_INCLUDES="-Icore/src/plc_app/mqtt/coreMQTT/source/include -Icore/src/plc_app/mqtt/coreMQTT/source/interface -Icore/src/plc_app/mqtt"
INCLUDES="-Icore/src/plc_app -Icore/src -I$PY_INCLUDE $MQTT_INCLUDES"
# A dependency pattern that matches no file adds nothing (the MQTT entries glob C and C++ sources).
shopt -s nullglob

OUT=$(mktemp -d)
trap 'rm -rf "$OUT"' EXIT

# test source : extra sources it links
TESTS=(
  "tests/host/test_plc_retain_file_store.cpp:core/src/plc_app/plc_retain_file_store.cpp"
  "tests/host/test_rt_mutex.cpp:"
  "tests/host/test_task_policy.cpp:core/src/plc_app/task_policy.c"
  "tests/host/test_image_outputs.cpp:core/src/plc_app/image_tables.cpp:core/src/plc_app/located_globals.c"
  "tests/host/test_plc_boot.cpp:core/src/plc_app/plc_boot.c:core/src/plc_app/plc_switch.c:core/src/drivers/plugin_plc_requests.c"
  "tests/host/test_debug_write_journal.cpp:core/src/plc_app/debug_write_journal.cpp"
  "tests/host/test_hmi_host_units.cpp:core/src/drivers/plugins/native/hmi/hmi_wire.c:core/src/drivers/plugins/native/hmi/hmi_values.c:core/src/drivers/plugins/native/hmi/hmi_codec.c"
  "tests/host/test_plugin_seal.cpp:core/src/drivers/vpp_plugin_seal.c"
  "tests/host/test_plc_switch_gate.cpp:core/src/plc_app/plc_switch.c"
  "tests/host/test_command_line.cpp:core/src/plc_app/command_line.c"
  "tests/host/mqtt/test_mqtt_contract_pin.cpp:"
  "tests/host/mqtt/test_mqtt_bridge.cpp:core/src/plc_app/mqtt_bridge.c"
  "tests/host/mqtt/test_mqtt_session.cpp:core/src/plc_app/mqtt_bridge.c:core/src/plc_app/netsvc/*.c:core/src/plc_app/netsvc/*.cpp:core/src/plc_app/mqtt/*.c:core/src/plc_app/mqtt/*.cpp:core/src/plc_app/mqtt/coreMQTT/source/*.c"
  "tests/host/mqtt/test_mqtt_subscribe.cpp:core/src/plc_app/mqtt_bridge.c:core/src/plc_app/netsvc/*.c:core/src/plc_app/netsvc/*.cpp:core/src/plc_app/mqtt/*.c:core/src/plc_app/mqtt/*.cpp:core/src/plc_app/mqtt/coreMQTT/source/*.c"
  "tests/host/mqtt/test_mqtt_timing.cpp:core/src/plc_app/mqtt_bridge.c:core/src/plc_app/netsvc/*.c:core/src/plc_app/netsvc/*.cpp:core/src/plc_app/mqtt/*.c:core/src/plc_app/mqtt/*.cpp:core/src/plc_app/mqtt/coreMQTT/source/*.c"
  "tests/host/mqtt/test_mqtt_tls.cpp:core/src/plc_app/mqtt_bridge.c:core/src/plc_app/netsvc/*.c:core/src/plc_app/netsvc/*.cpp:core/src/plc_app/mqtt/*.c:core/src/plc_app/mqtt/*.cpp:core/src/plc_app/mqtt/coreMQTT/source/*.c"
)

failures=0
ran=0
for entry in "${TESTS[@]}"; do
  test_src="${entry%%:*}"
  deps="${entry#*:}"
  name=$(basename "$test_src" .cpp)
  if [ "${#ONLY[@]}" -gt 0 ] && ! printf '%s\n' "${ONLY[@]}" | grep -qxF "$name"; then
    continue
  fi
  ran=$((ran + 1))

  printf '\n=== %s ===\n' "$name"
  # C sources are compiled as C, not C++.
  objs=()
  for dep in ${deps//:/ }; do
    if [[ "$dep" == *.c ]]; then
      obj="$OUT/$(basename "$dep" .c).o"
      # shellcheck disable=SC2086
      ${CC:-cc} -std=gnu11 -Wall -Wextra -g -DOPENPLC_MQTT_TEST_HOOKS $SANITIZE $INCLUDES -c "$dep" -o "$obj" || { objs=(); break; }
      objs+=("$obj")
    else
      objs+=("$dep")
    fi
  done
  # shellcheck disable=SC2086
  if ! $CXX $CXXFLAGS $INCLUDES "$test_src" ${objs[@]+"${objs[@]}"} -o "$OUT/$name" -lpthread -lssl -lcrypto; then
    echo "  FAIL  $name did not compile"
    failures=$((failures + 1))
    continue
  fi

  if ! "$OUT/$name"; then
    failures=$((failures + 1))
  fi
done

printf '\n'
if [ "$ran" -eq 0 ]; then
  echo "no host test named ${ONLY[*]}" >&2
  exit 2
fi
if [ "$failures" -eq 0 ]; then
  echo "host tests: all passed"
else
  echo "host tests: $failures failed"
  exit 1
fi
