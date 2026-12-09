# MQTT fixture programs

These are editor projects for the MQTT integration suite (`tests/integration/mqtt/`). There is one project per input
set, so no test writes a variable at run time. Each program drives its own inputs from a scan counter in a 10 ms task.

All of them come from one template, `template/main.st.in`. The exception is `program-b`, which has no MQTT block and
uses `template/program-b.st`. `make_variants.py` fills the template for each variant and writes the project files.
Each variant's generated Runtime v4 C++ is committed under `<variant>/src`.
Every templated program also calls MQTT_SUBSCRIBE and MQTT_UNSUBSCRIBE. Only `two-clients`, `subscribe` and
`flood-sub` give MQTT_SUBSCRIBE a rising edge, and none gives one to MQTT_UNSUBSCRIBE.

| Variant | Broker | Client ID | What the program does | Tests |
| --- | --- | --- | --- | --- |
| `publish` | 10.0.0.5 | `line1-plc` | If the client is not connected at scan 50, it publishes "p1" once. 200 scans after connecting, it holds `EXECUTE` for 20 scans with QoS 1 `{"temp":21.5,"run":true}` on `plant/line1/state`. It then reports on `plant/line1/report` (`p1=<code>;busy=<0/1>;done=<0/1>;lost=<n>;lostcode=<code>`), and again 200 scans after each reconnection. It sets `ENABLE` FALSE 6,500 scans after the first connection, or at scan 1,500 if it never connected. | wiring, TC55, TC59, TC67, AC05 b1 |
| `tc63-ok`, `tc63-drop`, `tc63-silent`, `tc63-dns` | 10.0.0.5, 10.0.0.99, 10.0.0.6, `broker.plant.local` | the variant name | Calls MQTT_CLIENT, and MQTT_PUBLISH QoS 1 with a rising edge every other scan, on every scan. | TC63 |
| `login-anon`, `login-ok`, `login-wrong` | 10.0.0.5 | the variant name | Anonymous, `plc01` / `Mq-pass-184`, and `plc01` / `wrong-184`. On connecting it publishes `connected` on `plant/login/<variant>`. In `login-wrong`, a second client (`login-report`, `plc01` / `Mq-pass-184`) publishes `err=<ERROR_ID>` once the first reports an error. | TC69, TC73 |
| `two-clients` | 10.0.0.5 | `prog-a-1`, `prog-a-2` | Holds two connections; once `prog-a-1` connects it subscribes to `plant/+/cmd` at QoS 1. | TC68 (program A) |
| `flood` | 10.0.0.5 | `flood-a` | Publishes 1,024 bytes at QoS 1, with a rising edge every other scan. | AS-RT-04 (program A) |
| `subscribe` | 10.0.0.5 | `sub-plc` | Once connected it subscribes to `plant/+/cmd` at QoS 1, with one rising edge of `EXECUTE` and never another. Each message it receives is reported on `plant/sub/report` as `rx=<topic>=<payload>`. 200 scans after each reconnection it reports `lost=<n>;lostcode=<code>`. | wiring, TC56, TC66 |
| `flood-sub` | 10.0.0.5 | `flood-sub` | Once connected it subscribes to `plant/line1/#` at QoS 0 and reads at most one message per scan. While subscribed, it reports `lostcount=<LOST_COUNT>` on `plant/flood/report` every 100 scans. | AS-RT-03 |
| `program-b` | none | none | Counts scans. | TC68 and AS-RT-04 (replacement, and the no-MQTT baseline) |

## Regenerating

The `src/` folders come from the editor's own CLI, built from the editor worktree next to this repository
(`../openplc-editor`) with Node 22. Run this from the runtime root:

```bash
python3 tests/fixtures/mqtt/make_variants.py
(cd ../openplc-editor && npm run build:cli:dev)
for v in publish tc63-ok tc63-drop tc63-silent tc63-dns login-anon login-ok login-wrong two-clients flood subscribe flood-sub program-b; do
  p="$PWD/tests/fixtures/mqtt/$v"
  rm -rf "$p/src" "$p/build"
  (cd ../openplc-editor && npx electron ./openplc-cli.dev.js --no-sandbox --ozone-platform=headless --disable-gpu \
    --cli compile "$p" --target "OpenPLC Runtime v4")
  cp -r "$p/build/OpenPLC Runtime v4/src" "$p/src"
  rm -rf "$p/build"
done
```

This is `openplc-cli compile <project> --target "OpenPLC Runtime v4"`, run from the editor's sources. An installed
`openplc-cli` shim runs the released editor, which may not have the MQTT library yet. `build:cli:dev` also writes
`python-worker.js` and `simulator-worker.js` into the editor worktree; delete them afterwards.

Never commit `build/`.
