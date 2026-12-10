# PROFINET

The runtime is a PROFINET IO-Controller through two parts, as with EtherCAT:

- **opennet**, a separate daemon, owns the network: it connects to the devices, exchanges their
  cyclic data and receives their alarms. Its protocol and bus configuration file are documented in
  the opennet repository (`docs/PROTOCOL.md`, `docs/BUSCONFIG.md`).
- **The client plugin** (`core/src/drivers/plugins/native/profinet/`) relays the process data
  between opennet and the PLC's `%I` and `%Q` image tables.

The plugin shares its protocol client with the EtherCAT plugin
(`core/src/drivers/plugins/native/daemon_link/`): session file, JSON control lines and the 24-byte
data frame header are the same, with opennet's magic and command names.

## Session file

The plugin finds opennet through a session file, `/run/runtime/opennet.json`. Nothing in the
runtime writes this file or starts opennet yet: until the web server does, both are set up by
hand.

```json
{"control": "unix:/run/opennet/opennet.socket", "data": "unix", "busconfig": "/path/to/busconfig.json"}
```

| Key | Meaning |
| --- | --- |
| `control` | opennet's control endpoint, `unix:<path>` or `tcp:127.0.0.1:<port>`. |
| `token` | Optional token sent in `hello`; required by opennet on tcp. |
| `data` | Data transport. opennet only supports `unix`. |
| `busconfig` | The bus configuration file opennet loads when the PLC program starts. |
| `disabled` | A reason, instead of the keys above, when PROFINET is not available. |

The plugin's data socket is created next to the session file, mode 0600.

## I/O mapping file

The plugin's configuration file (`./build/plugins/profinet_iomapping.json`) maps submodule data to
IEC locations and holds the per-device behaviour on loss. The file is validated when it is loaded:
an unknown field, a wrong type or an out-of-range value is refused with the failing field named.

```json
{
  "version": 1,
  "networks": [{
    "name": "line_a",
    "devices": [{
      "reference": "io-1",
      "input_safe_state": "value",
      "on_loss": "degrade",
      "entries": [
        {"slot": 1, "subslot": 1, "direction": "input", "byte": 0, "bit": 3, "bit_length": 1,
         "iec_location": "%IX100.3", "safe_value": 1},
        {"slot": 2, "subslot": 1, "direction": "input", "byte": 0, "bit_length": 16,
         "iec_location": "%IW10"},
        {"slot": 3, "subslot": 1, "direction": "output", "byte": 0, "bit_length": 16,
         "iec_location": "%QW10"}
      ]
    }]
  }]
}
```

| Field | Required | Meaning |
| --- | --- | --- |
| `version` | yes | `1`. |
| `networks[].name` | yes | The network's `name` in the bus configuration. At most 4 networks. |
| `devices[].reference` | yes | The device's reference in the bus configuration: its `name`, `station_name` or `ip_address`, the first it has. Unique within the network. |
| `devices[].input_safe_state` | no (`zero`) | What the device's mapped inputs do while it is not exchanging valid data: `zero`, `freeze` (keep the last value) or `value` (each entry's `safe_value`). |
| `devices[].on_loss` | no (`degrade`) | `degrade`: a lost device makes the plugin report itself degraded. `ignore`: the loss is only logged. Neither stops the PLC. |
| `entries[].slot`, `subslot` | yes | The submodule. `subslot` may be a number or a string such as `"0x8000"`. |
| `entries[].direction` | yes | `input` or `output`; it must agree with the location (`%I` or `%Q`). |
| `entries[].byte` | yes | Offset of the value inside the submodule's data of that direction. |
| `entries[].bit` | no (`0`) | Bit inside that byte, 0 (least significant) to 7. Only with `bit_length` 1. |
| `entries[].bit_length` | yes | 1, 8, 16, 32 or 64; it must be the width of the location (`X`, `B`, `W`, `D`, `L`). |
| `entries[].iec_location` | yes | `%I` or `%Q` location. A location may be mapped only once in the file. |
| `entries[].safe_value` | no (`0`) | Only on an input of a device whose `input_safe_state` is `value`. At most the largest value of the location, and at most 2^53 for a 64-bit one. |

The file does not hold frame offsets. When the networks start, the plugin joins each entry with
opennet's `layout` reply by (network, device reference, slot, subslot, direction). An entry whose
submodule has no data of that direction in the bus configuration, or whose `byte` is outside that
data, is a configuration error naming the device, slot and subslot.

PROFINET IO data is big-endian: 16, 32 and 64-bit values are converted to and from the PLC's byte
order by the plugin.

## What the plugin does

When the PLC program starts, a relay thread connects to opennet, has it load the bus configuration
named in the session file (stopping networks left started first), starts the networks, binds the
I/O mapping to the layout and opens the data sessions. Then, for each input frame of a network:

1. For each mapped device, the frame's `device_status` octet says whether the device is `RUNNING`
   with valid data. If so, its inputs are written to the `%I` image; if not, its inputs go to the
   device's `input_safe_state`, once per loss. An input whose submodule reports a bad provider
   status (IOPS), such as a pulled module of a running device, takes the safe state too while the
   other inputs of the device keep their data.
2. The `%Q` image is read under the image lock and sent back as one output frame.

The relay runs at SCHED_FIFO with the highest `controller.task_priority` of the bus configuration
(default 90, at most 97) while the link is up. The PLC scan never waits on PROFINET.

A second thread polls opennet every 500 ms for its alarm ring and device states, and writes them
to the runtime log:

| Event | Level | Text |
| --- | --- | --- |
| Alarm | warn (info when every diagnosis in it disappears) | Device, network, slot, subslot, alarm type and code, the AlarmSpecifier flags that are set, each diagnosis. |
| AR ended by an ERR-RTA | warn | Device, who ended it, the decoded reason and the PNIO status. |
| Device running | info | Device and network. |
| Device lost or not connected | warn (info with `on_loss: ignore`) | opennet's reason and what the inputs do. |
| Device replaced (same reference, new MAC) | info | Both MAC addresses. |

## Failures

| Situation | Behaviour |
| --- | --- |
| opennet unreachable, its session file missing, or `start` refused | The plugin is degraded: every mapped device's inputs go to their safe state, one log line per distinct reason, a retry every second. The PLC keeps running. |
| No input frame from a network for 1 s, or a data socket error | As above; the link is brought up again from the start, which stops and restarts every network of the bus configuration, not only the silent one. A link lost again within 10 s of coming up is logged once per reason and retried after 1 s, 2 s, 4 s and so on up to 30 s. |
| A mapped network for which opennet opens no data session (no device with cyclic data) | One warning; the network's I/O is not exchanged and its devices stay not up, so the plugin is degraded. The other networks run. |
| opennet drops only the plugin's status connection | One warning; alarms and device states are missing from the log and `STATS` until the connection is back, the process data is not affected. |
| A device is not `RUNNING` or its data is not valid | That device's inputs go to their safe state; with `on_loss: degrade` the plugin is degraded until it is back. |
| `PROFINET is disabled` in the session file | The reason is logged once; the plugin stays degraded. |
| opennet refuses the bus configuration file, or the mapping does not bind to the layout | A configuration error: the networks are stopped and the PLC is asked to stop, with the reason. A refusal for another cause, such as another client starting the networks meanwhile, is retried. |

Stopping the PLC closes the data sessions and stops the networks. opennet answers the stop once
every device released its connection, so the stop can take up to 15 s when a device does not
answer. If opennet does not confirm, a warning says the networks may still be running.

Outputs are opennet's concern while the plugin is not sending: after 100 ms without a valid output
frame it drives them to the bus configuration's `output_safe_state`.

## Statistics

The plugin's object in the runtime's `STATS` reply (key `profinet`):

```json
{"networks": [{"name": "line_a", "cycle_count": 2500, "overruns": 0, "watchdog_trips": 0,
               "frames_dropped": 0,
               "devices": [{"reference": "io-1", "state": "RUNNING", "up": true, "losses": 0,
                            "missed_frames": 0, "last_alarm": "Diagnosis slot 5 subslot 0x0001"}]}],
 "state": "running"}
```

| Key | Meaning |
| --- | --- |
| `state` | `running`, `degraded` (link down, or a device with `on_loss: degrade` is not up) or `stopped`. |
| `reason` | Why the link is down, when it is. |
| `networks[].cycle_count`, `overruns`, `watchdog_trips`, `frames_dropped` | opennet's counters for the network. |
| `devices[].state` | opennet's device state, `UNKNOWN` while the link is down or the states cannot be read. |
| `devices[].up` | The device is exchanging valid data with the PLC. |
| `devices[].losses` | Times opennet lost the device while it was running. |
| `devices[].missed_frames` | Input frames in which the device had no valid data. |
| `devices[].last_alarm` | Short text of the device's last alarm or AR end. |
| `output_send_failures` | Output frames the data socket refused, when there were any. |
| `devices_omitted` | Devices left out because the object must fit the 1024-byte slot. Devices that are not up are listed first, so the ones left out are the healthy ones while any fit. |

## Commands

`execute_command` forwards a raw opennet command line (for example `{"command":"status"}`) over a
short connection of its own and returns opennet's reply.
