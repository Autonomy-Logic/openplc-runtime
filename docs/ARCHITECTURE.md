# OpenPLC Runtime v4 Architecture

## Overview

OpenPLC Runtime v4 is a dual-process system that provides industrial automation capabilities through a REST API server for OpenPLC Editor communication and a real-time PLC execution engine.

## System Components

### 1. REST API Server Process (Python/Flask)

The REST API server is a Flask-based HTTPS application that provides:

- **REST API** for PLC control and management
- **WebSocket interface** for real-time debugging
- **Program compilation orchestration**
- **User authentication and security**
- **Runtime process management**

**Key Details:**
- Port: 8443 (HTTPS)
- Location: `webserver/app.py`
- TLS: Self-signed certificates (auto-generated)
- Authentication: JWT-based

### 2. PLC Runtime Core (C/C++)

The PLC runtime is a real-time execution engine that:

- **Executes compiled PLC programs** with deterministic timing
- **Manages I/O operations** through plugin drivers
- **Provides debug interface** for variable inspection
- **Monitors system health** via watchdog
- **Maintains lifecycle states** (INIT, RUNNING, STOPPED, ERROR, EMPTY)

**Key Details:**
- Executable: `build/plc_main`
- Location: `core/src/plc_app/`
- Scheduling: SCHED_FIFO (real-time priority)
- Requires: root privileges or CAP_SYS_NICE

## Inter-Process Communication

The two processes communicate via Unix domain sockets:

### PLC Runtime Socket
- **Path:** `/run/runtime/plc_runtime.socket`
- **Purpose:** Command and control (start, stop, status)
- **Protocol:** Text-based commands with synchronous responses
- **Implementation:** `core/src/plc_app/unix_socket.c` (server), `webserver/unixclient.py` (client)
- **Line limit:** a command is one line of at most 8,191 bytes (`COMMAND_BUFFER_SIZE` - 1). A longer line is discarded and answered `COMMAND:ERROR_TOO_LONG`; the client refuses one before sending it. A line cut by the client closing before its `\n` is dropped, never run. Each reply is sent whole, retrying a partial send. After a timeout or a reply out of step, the client reopens the connection so a late reply is never read as the next answer.

### Log Socket
- **Path:** `/run/runtime/log_runtime.socket`
- **Purpose:** Real-time log streaming from PLC runtime to REST API server
- **Implementation:** `core/src/plc_app/utils/log.c`

## PLC Lifecycle States

The PLC runtime maintains the following states:

```
EMPTY → INIT → RUNNING ⟷ STOPPED → ERROR
```

### State Descriptions

- **EMPTY**: No PLC program loaded
- **INIT**: Program loaded, initializing
- **RUNNING**: Actively executing scan cycles
- **STOPPED**: Program loaded but not executing
- **ERROR**: Recoverable error state, except after a failed plugin stop (below)

### The Stop Sequence

When every plugin stops, a stop runs these steps in order:

1. Join the PLC thread, which ends the scan.
2. Close every MQTT connection without waiting (`mqtt_service_close_all`), then unbind the program's
   MQTT bridge (`symbols_mqtt_unbind`), so plc_main keeps no pointer into the library it unloads.
   See [MQTT Client](#mqtt-client).
3. Flush the retained variables.
4. Call every running plugin's `stop_loop` (`plugin_driver_stop`).
5. Ask every initialised plugin that exports `detach_image` to detach from the I/O image
   (`plugin_driver_detach_images`), while the image is still allocated.
6. Clean up the journal and the debug-write journal.
7. Call `cleanup()` on every initialised plugin that did not detach
   (`plugin_driver_cleanup_attached`).
8. Under the image-tables mutex, clear the image pointers and free the image, which is refused
   while a plugin that did not detach is still initialised.
9. Release the Python blocks and unload the program library.
10. Publish STOPPED.

A plugin that detaches stays initialised with its threads, so a board package keeps reading the
run/stop switch while the PLC is stopped and can start it again. The runtime never calls its
`start_loop`; the next start reloads the plugin configuration, which cleans it up, unloads it and
initialises it again with the new image. The load rollbacks (a plugin `init()` failure or a PLC
thread that cannot be created) run steps 5, 7, 8 and 9 the same way, since no journal exists yet. See "Keep-alive across a stop" in
`core/src/drivers/README.md` for the plugin contract.

### The Start Gates

Every start path honours the run/stop mode switch: socket START (and `GET /api/start-plc`,
which forwards it), upload-then-start, the boot auto-start, a plugin's `request_plc_start` and
the correction that runs after a transition lands. The switch gate (`plc_switch_gate()` in
`core/src/plc_app/plc_switch.c`) reads:

- **RUN** when no plugin owns the switch, or when every owner has reported since its last
  `init()` and the last report is RUN;
- **STOP** when every owner has reported since its last `init()` and the last report is STOP;
- **UNKNOWN** while any owner has not reported since its last `init()`.

A plugin owns the switch once it reports a position, or when it declares it through the optional
`owns_mode_switch` symbol before its `init()`. Ownership is remembered per plugin across re-inits
and forgotten when the plugin leaves the configuration. A report stops counting when the plugin is
de-initialised (`cleanup()`), not when it detaches.

**Gate 1, before a transition begins.** RUN proceeds. STOP refuses with no transition
(`START:ERROR_SWITCH_STOP`). When a switch owner is registered (`plc_switch_has_owner()`, gate 1
RUN or UNKNOWN), socket START begins the start and replies only once gate 2 has decided (at most
`PLC_START_OUTCOME_WAIT_MS`, 12 s; past that the start is cancelled, lands STOPPED and the reply
is `START:ERROR`). With no owner, socket START replies as soon as the start begins. On UNKNOWN, a
plugin start request is refused, and the post-landing correction never starts. An owner enters the
registry only when `plugin_driver_init` declares it or the plugin reports, at boot or inside a
load. So on the first START after a plugin configuration adds an owner, with none registered,
`plc_switch_has_owner()` is false and socket START replies `START:OK` as soon as the start begins;
gate 2 can still refuse that start, with zero scans, and the PLC lands STOPPED.

**Gate 2, inside the start.** After the program loads and the plugins are re-initialised, and
before the PLC cycle thread is created, the start waits up to `PLC_SWITCH_REPORT_WAIT_MS` (2 s) for
every owner to report. RUN creates the thread. STOP, or UNKNOWN once the wait ran out, refuses: no
plugin `start_loop` and no scan, the load rollback steps of the stop sequence above (a keep-alive
owner detaches and keeps watching the switch), and the state lands STOPPED. When the socket START
waited for gate 2 (an owner was registered, see Gate 1), the reply is `START:ERROR_SWITCH_STOP` or
`START:ERROR_SWITCH_UNKNOWN`; on the first START after a plugin configuration adds an owner, with
none registered, the reply was already `START:OK`. The UNKNOWN refusal is logged as
`Start refused: no switch owner has reported a position within 2000 ms`. The socket reply comes as
soon as the gate refuses, before the rollback: until the state lands STOPPED, `STATUS` answers
`STATUS:TRANSITIONING` and other commands answer `COMMAND:BUSY`. A refusal never lands ERROR.

**Boot.** Inside the plugin request hold, the auto-start waits up to 2 s for a missing report.
STOP stays stopped, RUN starts, and still UNKNOWN stays stopped with the log line
`no switch owner has reported a position`.

`SWITCH` answers `SWITCH:RUN`, `SWITCH:STOP` or `SWITCH:UNKNOWN` from the same gate, and
`/api/status` reports it as `switchPosition` `"run"`, `"stop"` or `"unknown"`.

### A Plugin That Does Not Stop

A stop calls every running plugin's `stop_loop`. A Python `stop_loop` that returns
`False`, or raises, is a failed stop; any other result, `None` (no `return`)
included, is a successful stop. The runtime then logs
`Stop failed: plugin <name> did not stop; keeping the I/O image and entering ERROR
until the runtime restarts` for each such plugin and stops the teardown there: the
journal, the plugins' init state, the I/O image and the program library are all
kept, because the plugin's thread may still be using them. The state lands on
ERROR and stays there: every start or stop request is refused (`START:ERROR` on the
socket) until the runtime process restarts. On SIGINT or SIGTERM the process exits
without tearing down what the failed stop kept. A native `stop_loop` returns
nothing, so a native plugin cannot report a failed stop.

**State Manager:** `core/src/plc_app/plc_state_manager.cpp`

## Threading Model

### REST API Server Threads

1. **Main Flask Thread**: Handles HTTP/HTTPS requests from OpenPLC Editor
2. **WebSocket Thread**: Manages debug connections from OpenPLC Editor
3. **Compilation Thread**: Runs build process asynchronously
4. **Runtime Manager Thread**: Monitors PLC runtime process

### PLC Runtime Threads

1. **Main Thread**: Initialization and signal handling
2. **Unix Socket Thread**: Accepts and processes commands
3. **PLC Cycle Thread / Dispatcher**: Loads the program, then runs the GCD master-tick dispatcher at SCHED_FIFO 98
4. **Task Threads**: One per IEC TASK, SCHED_FIFO 49 - IEC priority (IEC 0..48, clamped)
5. **Watchdog Thread**: SCHED_FIFO 99; bounds stops and detects a stalled dispatcher
6. **Log Thread**: Manages log socket connection
7. **MQTT Service Thread** (`mqtt_service`): the network service of the MQTT client, below every task
   thread; its name lookups run on short-lived helper threads. See [MQTT Client](#mqtt-client)

## Real-Time Execution

The PLC cycle thread runs with SCHED_FIFO priority to ensure deterministic timing:

1. **Read Inputs**: Plugin drivers read from hardware
2. **Execute Logic**: Run compiled PLC program tasks (loaded via the `strucpp_get_config()` entry point)
3. **Write Outputs**: Plugin drivers write to hardware
4. **Sleep Until Next Cycle**: Precise timing using `clock_nanosleep()`

**Timing Configuration:**
- Scan cycle duration: Defined per task by the task interval in the compiled program configuration
- Timing stats tracked per task, from the second cycle on: min/max/avg scan time, cycle time,
  latency against the scheduled tick with its dispatch delay and wake latency, and overruns; and for
  the dispatcher, its wake jitter and the duration of the plugins' `cycle_start` hooks (see
  [Performance Monitoring](#performance-monitoring))

## Plugin System

The runtime supports dynamically loaded plugins for hardware I/O:

- **Plugin Types**: Python and C/C++
- **Configuration**: `plugins.conf` file
- **Virtual Environments**: Isolated Python dependencies per plugin
- **Buffer Protection**: Mutex-protected I/O buffers during scan cycles
- **Keep-alive across a stop**: A plugin that exports the optional `detach_image` symbol drops its
  I/O image pointers on a stop and stays initialised with its threads until the next start reloads
  it; any other plugin gets `cleanup()` on the stop (see [The Stop Sequence](#the-stop-sequence))

**Documentation:** See `docs/PLUGIN_VENV_GUIDE.md` and `core/src/drivers/README.md`

## MQTT Client

The MQTT function blocks (MQTT_CLIENT, MQTT_PUBLISH, MQTT_SUBSCRIBE, MQTT_UNSUBSCRIBE) of a program
reach the broker through a network service in plc_main. A block call never waits on the network or on a lock the service holds.

### The Bridge and the Bind

- The C contract is `core/src/plc_app/include/openplc_mqtt.h`, a byte-identical copy of the editor's
  `resources/sources/Baremetal/openplc_mqtt.h` (API version, error codes and the seven
  `openplc_mqtt_*` calls).
- `scripts/Makefile.strucpp` compiles `core/src/plc_app/mqtt_bridge.c` into every program `.so`. The
  bridge forwards each `openplc_mqtt_*` call to an operations table (`openplc_mqtt_ops`,
  `core/src/plc_app/include/openplc_mqtt_bind.h`) and answers `NOT_SUPPORTED_ON_TARGET` (17) while
  none is bound; `receive_pop` then returns -17. It also defines the weak empty
  `openplc_project_certs` table.
- The `.so` exports `int openplc_mqtt_bind(const openplc_mqtt_ops *ops, uint32_t version)`. It returns 0
  when bound, 0 for `ops` NULL (unbind), and -1 when `version` is not the bridge's
  `OPENPLC_MQTT_API_VERSION`, which leaves the bridge unbound.
- At start-up `plc_main` starts the service (`mqtt_service_start`) and hands its table to
  `symbols_set_mqtt_ops`. On each load `symbols_init` resolves `openplc_mqtt_bind` as optional and binds
  with `OPENPLC_MQTT_API_VERSION`; a refusal is logged and the blocks answer 17. Each stop closes every
  connection, then unbinds (step 2 of [The Stop Sequence](#the-stop-sequence)). At exit `plc_main`
  calls `mqtt_service_stop`, which closes all and joins the thread.
- The project certificate table lives in the program `.so`: the weak empty `openplc_project_certs` and
  `openplc_project_certs_count` of the bridge, overridden by a strong definition among the program's
  generated sources. `plc_main` never links them. At start-up it hands `mqtt_service_set_project_certs`
  to `symbols_set_mqtt_certs_handoff`; on each load `symbols_init` resolves both symbols as optional
  and, before the bind, hands the table and its count to the service, or an empty table when either is
  missing. `symbols_mqtt_unbind` hands over an empty table, so no pointer into an unloaded program
  survives. Only `core/src/plc_app/mqtt/mqtt_certs.c` reads the table: under one lock with its count,
  on the service thread while it sets up a TLS connection, comparing names byte for byte.

### The Network Service (`core/src/plc_app/netsvc/`)

Protocol-neutral parts the MQTT client runs on:

- `netsvc_host`: one service thread. Each iteration it collects the sockets to wait on, waits at most
  10 ms (`NETSVC_MAX_WAIT_MS`) with `poll()`, then services every connection.
- `netsvc_slot.h`: the slot lock. The service thread takes it with `netsvc_slot_enter`; a PLC task only
  calls `netsvc_slot_try_enter`, a try-lock that never waits.
- `netsvc_transport.h`: the transport interface (connect step, send, receive, close; every call returns
  at once). `netsvc_tcp.c` is the plain TCP transport over non-blocking POSIX sockets, without SIGPIPE.
  A receive reports the peer ending its side in order as `NETSVC_IO_CLOSED` and a reset as
  `NETSVC_IO_ERROR`, so a protocol can tell a close inside a packet from a drop.
- `netsvc_tls.c`: the TLS transport, OpenSSL over the same non-blocking socket through a socket BIO
  that never raises SIGPIPE. The handshake runs step by step on the service thread, waiting for the
  socket events OpenSSL asks for. Every session verifies the peer (`SSL_VERIFY_PEER`: chain, validity,
  and the host name, or the IP address when the broker is given as one, with no partial wildcards),
  accepts TLS 1.2 or later only and sends SNI for a host name; nothing turns a check off. A receive is
  `NETSVC_IO_CLOSED` only for the peer's close_notify; an end of stream without it (a possible
  truncation), a reset or any other TLS or socket error is `NETSVC_IO_ERROR`, and
  `SSL_OP_IGNORE_UNEXPECTED_EOF` is never set. A failed handshake ends the connect step with
  `NETSVC_CONNECT_CERT_INVALID` when verification failed and `NETSVC_CONNECT_HANDSHAKE_FAILED`
  otherwise.
- `netsvc_resolver`: a host name lookup (`getaddrinfo`) runs on its own detached thread, so a resolver
  that never answers holds neither the scan, nor the other connections, nor a stop. A numeric address
  is parsed in place, without a thread.
- `netsvc_clock.h`: `netsvc_now_ms()`, monotonic milliseconds (`CLOCK_MONOTONIC`, which MSYS2/Cygwin
  reads from `QueryPerformanceCounter`). Every MQTT and network service timer reads it. Test builds
  (`OPENPLC_MQTT_TEST_HOOKS`) can replace it with `netsvc_test_set_clock`.
- `netsvc_text.h`: `netsvc_escape` for untrusted text in a log line, `netsvc_secure_zero` for secrets.
- `netsvc_priority.h`: the Cygwin priority mapping the service uses to stay below the program's task
  threads on Windows ([Thread Priorities](#thread-priorities)).

### Sessions (`core/src/plc_app/mqtt/`)

- 16 connection slots, allocated statically before any program runs, each with 32 publish and
  unsubscribe jobs and 16 subscriptions of 16 queued messages each (`mqtt_internal.h`, about 6 MB in
  all). Topics, topic filters and strings are at most 254 bytes, payloads at most 1,024 bytes, as the
  editor's Runtime v4 MQTT profile declares. A topic, topic filter or payload over its limit given to
  `publish_start`, `subscribe_start` or `unsubscribe_start` answers `TOO_LONG` at once and is never
  sent; the length is checked before the filter's syntax, so an over-long malformed filter is also
  `TOO_LONG`.
- Packets are built and parsed with the vendored coreMQTT v2.3.1 serializer
  (`core/src/plc_app/mqtt/coreMQTT/`, MIT, listed in `security/components.json`); the sessions drive the
  non-blocking sockets themselves, so no coreMQTT call waits on the network. The coreMQTT
  configuration (`core/src/plc_app/mqtt/core_mqtt_config.h`) keeps its logging off.
- MQTT 3.1.1, clean session always, keep-alive 30 s and connect timeout 10 s by default (the timeout
  covers name resolution, TCP, the TLS handshake and CONNACK), Last Will when `WILL_TOPIC` is not
  empty. `PORT` 0 is 8883 with TLS and 1883 without. TLS is on unless the program sets `TLS` FALSE
  (see [TLS](#tls)). An empty `CLIENT_ID` becomes `openplc` and 16 characters of `[0-9A-Za-z]`, random
  per process and stable for the life of the slot.
- Errors: name lookup failed 1; TCP refused, a close or reset before CONNACK (after the TLS handshake,
  when there is one), or no CONNACK within the timeout 2; CONNACK 1 to 3 is 20 and 4 or 5 is 3; a drop
  after CONNACK (a reset, the broker closing at a packet boundary, or a TLS end of stream without
  close_notify) or a keep-alive without PINGRESP within 10 s is 19; a protocol violation is 16 and
  closes the connection (see Receiving below). The TLS codes 4 to 8 are in [TLS](#tls).
- Reconnection: while enabled, a failed or lost connection is tried again 1, 2, 4, 8 and 16 s after
  each failure in a row, then every 30 s, each delay counted from the previous failure; a connection
  that reaches CONNACK starts the schedule over. MQTT_CLIENT keeps reporting the last failure's code
  until it connects. Disabling the client stops the retries.
- Publish: QoS 0 and 1. Not connected answers `NOT_CONNECTED` at once and the message is never sent.
  A QoS 1 publish not acknowledged within 10 s of its start ends with `ACK_TIMEOUT`. A publish still in
  flight when the connection drops, when the program disables the client or when the PLC stops ends
  with `CONNECTION_LOST` and is not sent again. A finished job stays readable through `job_poll`
  until its job is taken for a new start: when no job of the connection is free, a start takes the
  finished job that ended longest ago among those whose end `job_poll` already returned (DONE, or
  FAILED with its code), and only when none was read, the finished job that ended longest ago; a new
  MQTT_CLIENT on the slot drops them all. A handle of an earlier use then answers
  `CONNECTION_LOST`. When all 32 jobs of a connection are in flight, `publish_start` answers
  `LIMIT_REACHED`. A publish leaves 16 bytes of the 8 KiB outgoing buffer free, so PINGREQ and
  DISCONNECT always fit; while a broker stops reading, publishes stay busy instead of blocking.
- Subscribe: one SUBSCRIBE per MQTT_SUBSCRIBE request, QoS 0 or 1, filters with `+` and `#`; a 17th
  subscription on one connection answers `LIMIT_REACHED`. A SUBACK makes it active (`SUBSCRIBED`);
  return code 0x80 ends it with `SUBSCRIPTION_REFUSED`; no SUBACK within 10 s ends it with
  `ACK_TIMEOUT`. A subscribe in flight when the connection drops or the program disables the client
  ends with `CONNECTION_LOST` and is not sent again. An active subscription survives a drop: it reads
  not subscribed until the client reconnects, is subscribed again with no program action, and keeps the
  messages it had queued. A disable or a PLC stop ends every subscription of the connection with
  `CONNECTION_LOST`, one an unsubscribe already ended included. An ended subscription stays readable
  until its entry is reused or another MQTT_CLIENT takes the slot; a handle of an earlier use then
  answers `CONNECTION_LOST`.
- Unsubscribe: a job like a publish (`job_poll`). The UNSUBACK ends it DONE and ends every active
  subscription with that exact filter; no UNSUBACK within 10 s is `ACK_TIMEOUT`, a drop or a disable is
  `CONNECTION_LOST`.
- Receiving: a PUBLISH is delivered, with its actual topic, to every active subscription whose filter
  matches it (`mqtt_topic.c`); a topic no active subscription matches reaches no queue. Each
  subscription queues up to 16 messages; a message reaching a full queue is refused, counted in
  `LOST_COUNT` and reported as `QUEUE_OVERFLOW`. A payload over 1,024 bytes or a topic over 254 bytes
  is reported as `TOO_LONG` and never stored, cut or not: on the subscriptions whose filter matches
  the topic when the topic fits the 2,048-byte incoming buffer (`MQTT_IN_BUFFER_BYTES`); otherwise
  the topic is dropped unread and every active subscription of the connection whose filter has a
  wildcard (`+` or `#`) reports it, since only such a filter can match a topic over 254 bytes. A
  subscription without a wildcard never gets it. Both keep the connection open, and a larger packet is
  dropped as it streams in rather than buffered. Each refusal is reported by the next
  `subscription_poll` of that subscription, which then resets the code from `TOO_LONG` to OK with a
  compare-exchange, so a code stored in between is kept; several refusals between two polls give one
  report, and a queue overflow does not replace a pending `TOO_LONG`. Every QoS 1 PUBLISH gets its
  PUBACK, the refused ones included; when the outgoing buffer has no room for it, the service stops
  reading that connection until it has.
- Protocol violations close the connection with 16: the broker ending its side of the stream inside a
  packet (a remaining length longer than the bytes that follow), a topic length past the end of the
  packet, a remaining length in 5 bytes, a wildcard or NUL in a received topic name, a second CONNACK,
  a packet type a broker never sends or not valid in the state, QoS 2 or 3, and a SUBACK return code
  other than 0, 1 or 0x80. Length fields are checked before coreMQTT reads a field and before any copy.
- Receive bound: each service iteration handles at most 16 incoming packets per connection
  (`MQTT_RECEIVE_BOUND`); what is left waits for the next iteration, so a flooding broker cannot keep
  the service on one connection, and the program's queue overflows instead.
- Disable sends DISCONNECT when it fits the socket at once, closes, ends the jobs in flight and stops
  the retries; the stop path does the same for every slot. Passwords and usernames are wiped from the
  slot and the outgoing buffer when the connection closes, and the TLS context is freed.
- Logs go through `utils/log.h` only: state changes and error categories, never a password, a topic or
  a payload. A failure is logged when its category changes, not at every retry.

### TLS

TLS uses the system OpenSSL, linked into `plc_main` (`OpenSSL::SSL` and `OpenSSL::Crypto` in
`core/src/CMakeLists.txt`, at least 3.0); program `.so` files do not link it. `install.sh` installs its
development package on every Linux package manager and on MSYS2 (`openssl-devel`); the runtime image
builds `plc_main` in its builder stage through `install.sh --native deps compile`, and the final
image adds nothing, because the base image already ships OpenSSL ([DOCKER.md](DOCKER.md), "Base
image").

- On the first attempt after an enable, the service thread builds the connection's TLS context
  (`mqtt/mqtt_tls.c`) and keeps it until the client is disabled or the PLC stops. Trust is OpenSSL's
  default verify locations (`SSL_CTX_set_default_verify_paths`; the runtime names no path of its own,
  and `SSL_CERT_FILE` and `SSL_CERT_DIR` choose those anchors, never a check) plus every certificate
  of the project certificate entry `CA_CERT` names. When the default locations hold nothing, only that
  CA is trusted and any other broker certificate ends with 4: a missing bundle fails closed.
- `CLIENT_CERT` names a project certificate entry whose first certificate the client presents, the
  rest as its chain; `CLIENT_KEY` holds its PEM private key, which OpenSSL reads from memory, never
  from a file. The key is copied into the slot on the enable edge and wiped as soon as the context is
  built, whatever the result; an encrypted key never loads and never prompts.
- Refusals before any connection, with nothing sent and no retry until the next enable:
  `CLIENT_CERT` or `CLIENT_KEY` with `TLS` FALSE is 7 (`CLIENT_CERT_REQUIRES_TLS`); a `CA_CERT` or
  `CLIENT_CERT` name not in the table, or a `CLIENT_KEY` with `CLIENT_CERT` empty, is 5
  (`CERT_NAME_UNKNOWN`); an entry holding no readable certificate is 4; with `CLIENT_CERT` given, a
  key that is empty, unreadable, encrypted or does not match the certificate is 6
  (`CLIENT_KEY_MISMATCH`).
- Handshake: verification failed (chain, expired or not yet valid, wrong host name or address) is 4
  (`CERT_INVALID`); any other handshake failure (a version below TLS 1.2, no shared cipher, an alert,
  the broker closing or resetting during the handshake) is 8 (`TLS_HANDSHAKE_FAILED`), also when
  OpenSSL cannot set TLS up. Both are retried on the reconnection schedule. A handshake still running
  at the connect timeout is 2, as any timeout before CONNACK. CONNECT is sent only after the handshake
  verified the broker.
- Windows (MSYS2): the trust is the same call, so it reads the default locations of the MSYS2
  OpenSSL (`openssl version -d`). Whether the installer's MSYS2 tree holds a CA bundle there is
  checked on the Windows build; without one, public-CA brokers fail closed with 4 or 8 and only a
  `CA_CERT` from the project works.
- Logs carry the error category only, never a key, a password or certificate text.

### The Try-Lock Rule

A block call never waits:

- `client_poll` takes the slot lock with a try-lock only, to act on an enable edge. When the service
  holds the slot it reports the previous state with `busy` TRUE, and the edge is acted on at a later
  call. The status itself is read from atomics.
- `publish_start`, `unsubscribe_start`, `subscribe_start`, `job_poll` and `subscription_poll` take no
  lock: a request claims a job or a subscription with a compare-and-swap, copies its inputs into it and
  hands it to the service; the polls read atomics, and `subscription_poll` resets a `TOO_LONG` it read
  with a compare-and-swap.
- `receive_pop` takes the slot lock with a try-lock only; while the service holds the slot it returns 0
  (no message this call) and the message waits for a later call.
- Each block call into the service runs with `SIGUSR2` (the task abort signal) blocked, from its entry
  to its return, so a watchdog abort lands after the call, never inside a slot lock: an aborted task
  never keeps a slot lock, a slot claim half done or a job half filled.

Test builds (`OPENPLC_MQTT_TEST_HOOKS`, defined by `tests/host/run.sh` and never by CMake or
`Makefile.strucpp`) add `mqtt_service_test_hold_slot`, which keeps the service thread inside one slot's
step, holding its lock, and `mqtt_service_test_on_block_lock`, which runs a function on the calling
thread each time a block call holds a slot lock it took with a try-lock.

### Thread Priorities

The service thread and its lookup threads run below the PLC task threads, with 256 KiB stacks:

| Platform | PLC task threads | MQTT service thread |
| --- | --- | --- |
| Linux | SCHED_FIFO 1 to 49 (49 - IEC priority) | SCHED_OTHER |
| Windows (MSYS2) | Windows priority from the IEC priority, table below | One level below the program's lowest task, table below |

On Windows the runtime runs on the Cygwin layer of MSYS2, whose `pthread_setschedparam` takes SCHED_FIFO
priorities 1 to 32 only and maps a priority p to the Windows level p / 2 - 8 in the normal priority
class, clamped to LOWEST..HIGHEST, with 1 as IDLE and 15 as TIME_CRITICAL (`winsup/cygwin/sched.cc`).
The PLC task threads (`plc_task_fifo_priority`) therefore get, in the normal priority class:

| IEC priority | SCHED_FIFO asked | Windows thread priority | MQTT service when it is the program's lowest task |
| --- | --- | --- | --- |
| 0 to 16 | 49 to 33, refused by Cygwin | NORMAL, inherited | BELOW_NORMAL |
| 17 to 19 | 32 to 30 | TIME_CRITICAL | HIGHEST |
| 20 to 29 | 29 to 20 | HIGHEST | ABOVE_NORMAL |
| 30 and 31 | 19 and 18 | ABOVE_NORMAL | NORMAL |
| 32 and 33 | 17 and 16 | NORMAL | BELOW_NORMAL |
| 34 and 35 | 15 and 14 | BELOW_NORMAL | LOWEST |
| 36 to 45 | 13 to 4 | LOWEST | IDLE |
| 46 to 48 | 3 to 1 | IDLE | IDLE, level with the task |

The service thread starts at BELOW_NORMAL, one level below the NORMAL it inherits. On each program
start, before the task threads are created, `plc_cycle_thread` passes every task's SCHED_FIFO priority
to `mqtt_service_follow_tasks`; within one service iteration the service thread moves one Windows level
below the lowest level any task gets, never below IDLE (`netsvc_cygwin_priority_below` in
`netsvc/netsvc_priority.c`, which mirrors the Cygwin mapping), and logs its level and the lowest task's.
A task whose priority Cygwin refuses counts at the level of the thread that creates it. The base of the
process priority class is read at start-up from the level Cygwin reports for POSIX priority 4, so the
same rule holds outside the normal class. These figures come from the Cygwin source, not from a Windows
measurement; the measured figures come from a manual test on Windows.

## Security Architecture

### TLS/HTTPS
- Self-signed certificates generated at first run
- Certificate files: `webserver/certOPENPLC.pem`, `webserver/keyOPENPLC.pem`
- Hostname validation to prevent injection attacks

### Authentication
- JWT tokens for API and WebSocket access
- Secret key stored in `.env` under the persistent data directory (see Data Persistence)
- 256-bit cryptographic pepper for password hashing

### File Upload Security
- ZIP file validation (path traversal, size limits, compression ratio)
- Disallowed extensions: .exe, .dll, .sh, .bat, .js, .vbs, .scr
- Maximum file size: 128 MB per file, 512 MB total
- macOS metadata stripped during extraction

**Implementation:** `webserver/plcapp_management.py`, `webserver/credentials.py`

## Data Persistence

### Runtime Data Directory
**Location:** `/var/run/runtime/` (ephemeral)

Contains:
- Socket files (created at runtime)

### Persistent Data Directory
**Location:** `/var/lib/openplc-runtime/` on native Linux; `/var/run/runtime/` in Docker (mounted as a persistent volume)

Contains:
- `.env` - Environment variables (JWT secret, database URI, pepper)
- `restapi.db` - SQLite database for user accounts

### Docker Volumes
When running in Docker, mount `/var/run/runtime` as a named volume for persistence:
```bash
docker run -v openplc-runtime-data:/var/run/runtime ...
```

## Watchdog System

Three layers, from the gentlest to the last resort. The numbers below are the
defaults of the constants in `core/src/plc_app/task_policy.h`.

1. **Stuck task (dispatcher).** A task found still in the same scan on 10
   consecutive due ticks (10 of its own periods) trips the dispatcher. It claims a
   stop, drains every task, and the stop lands in ERROR. The count resets whenever
   the task is found idle, so a task whose scans finish within 10 periods never
   trips. Ticks replayed after a late dispatcher count as missed periods too.
   A task's first scan (initialisation, e.g. Python function block start-up) is
   not counted; the main watchdog trips it only if it runs past 10 s.
2. **Drain and abort (dispatcher).** On every stop each in-flight scan may run until
   10 periods after its release (10 s for a first scan). A task still inside IEC
   program code then gets `SIGUSR2`, whose handler jumps to the task's recovery
   point. A stop that aborted a task lands in ERROR. On every stop, plugin writes
   are fenced off (the journal is closed), all `%Q` outputs are written to 0 and
   pushed by a final I/O cycle, and held for 500 ms before plugins stop (a plugin
   that fails to stop latches ERROR, see "A Plugin That Does Not Stop"). Runtime
   code reached from IEC bodies that must not be interrupted (the Python block
   loader and the MQTT block calls) blocks `SIGUSR2`; user C function blocks are
   not protected, and an abort landing inside one that holds a C-library lock
   ends in layer 3.
3. **Process exit (watchdog thread, FIFO 99).** If an aborted task does not exit
   within 2 s, a stop exceeds max(10 x the longest task interval, 10 s) + 30.5 s,
   or the dispatcher has not ticked for max(10 base ticks, 1 s), the runtime calls
   `_exit(42)` after writing `/run/runtime/watchdog_fault`. The webserver restarts
   the runtime with `--safe-mode --fault` (the marker forces the same when the exit
   code is not visible). That boot reports ERROR, does not load the program, and
   first starts the configured plugins just long enough to drive all outputs to 0.
   If that step itself hangs, the next exit records it in the marker and the
   following boot skips it, relying on the hardware safe-state watchdog.

All runtime mutexes that can take it use `PTHREAD_PRIO_INHERIT`, and state reads
are lock free, so a starved normal-priority thread cannot block the dispatcher or
the watchdog on a single CPU.

**Implementation:** `core/src/plc_app/utils/watchdog.c`, `core/src/plc_app/plc_state_manager.cpp`

## Performance Monitoring

The runtime tracks timing statistics per IEC task (min, max and average, in microseconds):

- **Scan Count**: Scans executed, the first included
- **Scan Time**: Duration of the scan body
- **Cycle Time**: From one scan start to the next scan start
- **Cycle Latency**: Scan start minus the scheduled tick that released the scan; never negative
- **Overruns**: Scans that ended after their next scheduled tick, one per scan
- **Dispatch Delay** (`dispatch_delay`): The task's release by the dispatcher minus the scheduled tick
- **Wake Latency** (`wake_latency`): Scan start minus the task's release; for each scan,
  `cycle_latency = dispatch_delay + wake_latency` in nanoseconds, and within a few microseconds in
  the reported values, which are truncated to microseconds one by one

The top-level `dispatcher` object tracks the dispatcher thread (min, max and average, in
microseconds):

- **Tick Count** (`tick_count`): Base ticks since the dispatcher started, the first included
- **Wake Jitter** (`wake_jitter`): The dispatcher's wake time minus the tick deadline, per base tick
- **Cycle Start Time** (`cycle_start_time`): Duration of the native plugins' `cycle_start` hooks,
  per task-bearing tick; its average uses the base-tick window, so it follows changes more slowly
  when the tasks run slower than the base tick

Every metric except Scan Count and Tick Count starts from the second sample after each PLC start:
the first scan, which may run long while the program initialises, the first tick and the first
`cycle_start` are left out of all of them. Until a task has a Scan Time, a Cycle Time and a Cycle
Latency sample, normally when its third scan starts, every min, max and average of that task is
`null`, Dispatch Delay and Wake Latency included, while its Scan Count and Overruns show the real
counts. A dispatcher metric with no sample yet is `null`. The statistics are returned by the `STATS`
command on the Unix socket and by `GET /api/status?include_stats=true`.

## Error Handling

### REST API Server
- Build failures tracked in `BuildStatus` enum
- Compilation logs streamed to OpenPLC Editor
- Graceful degradation on runtime disconnection

### PLC Runtime
- Signal handling for SIGINT (graceful shutdown)
- State transitions validated before execution
- Plugin failures isolated from core runtime
- Watchdog stops a stuck program, and exits for a safe-mode restart when it cannot

## Directory Structure

```
openplc-runtime/
├── webserver/              # Flask REST API server
│   ├── app.py             # Main application entry
│   ├── restapi.py         # REST API blueprint
│   ├── debug_websocket.py # WebSocket debug interface
│   ├── unixclient.py      # Unix socket client
│   ├── plcapp_management.py # Build orchestration
│   ├── runtimemanager.py  # Runtime process control
│   ├── credentials.py     # TLS certificate generation
│   └── config.py          # Configuration management
├── core/
│   ├── src/plc_app/       # PLC runtime source
│   │   ├── plc_main.c     # Main entry point
│   │   ├── plc_state_manager.cpp/h # State management
│   │   ├── unix_socket.c/h # IPC server
│   │   ├── debug_handler.c/h # Debug protocol
│   │   ├── mqtt_bridge.c  # MQTT bridge, compiled into each program .so
│   │   ├── include/       # openplc_mqtt.h contract, openplc_mqtt_bind.h
│   │   ├── netsvc/        # Network service: thread host, slots, resolver, TCP and TLS transports, clock
│   │   ├── mqtt/          # MQTT service, sessions, TLS setup, certificate table; coreMQTT/ vendored
│   │   └── utils/         # Utilities (log, watchdog, timing)
│   ├── src/drivers/       # Plugin driver system
│   └── generated/         # Generated PLC code (runtime)
├── scripts/               # Build and management scripts
│   ├── compile.sh         # Compile PLC program
│   ├── compile-clean.sh   # Clean and rename library
│   └── manage_plugin_venvs.sh # Plugin venv management
├── build/                 # Compilation output
│   ├── plc_main           # Compiled runtime executable
│   └── libplc_*.so        # Compiled PLC program libraries
└── venvs/                 # Python virtual environments
    ├── runtime/           # Web server venv
    └── {plugin_name}/     # Per-plugin venvs
```

## Deployment Models

### Native Linux
- Direct installation via `install.sh`
- System dependencies installed via package manager
- Runtime started with `start_openplc.sh`

### Docker Container
- Official image: `ghcr.io/autonomy-logic/openplc-runtime:latest`
- Multi-architecture support: amd64, arm64, armv7
- Persistent volume required for `/var/run/runtime`
- Port 8443 exposed for HTTPS access

### Development
- Local build with CMake
- Development container with test environment
- Pre-commit hooks for code quality

## Related Documentation

- [Editor Integration](EDITOR_INTEGRATION.md) - How OpenPLC Editor connects to runtime
- [Compilation Flow](COMPILATION_FLOW.md) - Build pipeline details
- [API Reference](API.md) - REST endpoints and responses
- [Debug Protocol](DEBUG_PROTOCOL.md) - WebSocket debug interface
- [Plugin System](PLUGIN_VENV_GUIDE.md) - Hardware I/O plugins
- [Security](SECURITY.md) - Authentication and file validation
- [Docker Deployment](DOCKER.md) - Container usage
- [Troubleshooting](TROUBLESHOOTING.md) - Common issues
