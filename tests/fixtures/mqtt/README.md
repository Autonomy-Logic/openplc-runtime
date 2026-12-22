# MQTT fixture programs

These are editor projects for the MQTT integration suite (`tests/integration/mqtt/`). There is one project per input
set, so no test writes a variable at run time. Each program drives its own inputs from a scan counter in a 10 ms task.

All of them come from one template, `template/main.st.in`, except two kinds. `program-b` has no MQTT block and uses
`template/program-b.st`. The `tls-*` variants use `template/tls.st.in`. `make_variants.py` fills the template for
each variant and writes the project files.
Each variant's generated Runtime v4 C++ is committed under `<variant>/src`.
Every program from `main.st.in` also calls MQTT_SUBSCRIBE and MQTT_UNSUBSCRIBE. Only `two-clients`, `subscribe`,
`resubscribe`, `unsub-disable` and `flood-sub` give MQTT_SUBSCRIBE a rising edge, and only `unsub-disable` gives one
to MQTT_UNSUBSCRIBE.

| Variant | Broker | Client ID | What the program does | Tests |
| --- | --- | --- | --- | --- |
| `publish` | 10.0.0.5 | `line1-plc` | If the client is not connected at scan 50, it publishes "p1" once. 200 scans after connecting, it holds `EXECUTE` for 20 scans with QoS 1 `{"temp":21.5,"run":true}` on `plant/line1/state`. It then reports on `plant/line1/report` (`p1=<code>;busy=<0/1>;done=<0/1>;lost=<n>;lostcode=<code>`), and again 200 scans after each reconnection. It sets `ENABLE` FALSE 6,500 scans after the first connection, or at scan 1,500 if it never connected. | wiring, TC55, TC59, TC67, AC05 b1 |
| `publish-unbound` | 10.0.0.5 | `line1-plc` | As `publish`, with MQTT_PUBLISH's `CLIENT` left unbound, and "p1" published once the client is connected at scan 50 or later. | TC59 (CLIENT left unbound) |
| `tc63-ok`, `tc63-drop`, `tc63-silent`, `tc63-dns` | 10.0.0.5, 10.0.0.99, 10.0.0.6, `broker.plant.local` | the variant name | Calls MQTT_CLIENT, and MQTT_PUBLISH QoS 1 with a rising edge every other scan, on every scan. | TC63 |
| `login-anon`, `login-ok`, `login-wrong` | 10.0.0.5 | the variant name | Anonymous, `plc01` / `Mq-pass-184`, and `plc01` / `wrong-184`. On connecting it publishes `connected` on `plant/login/<variant>`. In `login-wrong`, a second client (`login-report`, `plc01` / `Mq-pass-184`) publishes `err=<ERROR_ID>` once the first reports an error. | TC69, TC73 |
| `two-clients` | 10.0.0.5 | `prog-a-1`, `prog-a-2` | Holds two connections; once `prog-a-1` connects it subscribes to `plant/+/cmd` at QoS 1. | TC68 (program A) |
| `flood` | 10.0.0.5 | `flood-a` | Publishes 1,024 bytes at QoS 1, with a rising edge every other scan. | AS-RT-04 (program A) |
| `subscribe` | 10.0.0.5 | `sub-plc` | Once connected it subscribes to `plant/+/cmd` at QoS 1, with one rising edge of `EXECUTE` and never another. Each message it receives is reported on `plant/sub/report` as `rx=<topic>=<payload>`. 200 scans after each reconnection it reports `lost=<n>;lostcode=<code>`. | wiring, TC56, TC66 |
| `resubscribe` | 10.0.0.5 | `resub-plc` | Once connected it gives MQTT_SUBSCRIBE on `plant/+/cmd` at QoS 1 20 rising edges of `EXECUTE`, one every other scan, and then holds it TRUE. 200 scans after the 20th edge it reports `sub=<SUBSCRIBED 0/1>;err=<ERROR_ID>` once on `plant/sub/report`; after that, each message it receives is reported there as `rx=<topic>=<payload>`. | one subscription per MQTT_SUBSCRIBE instance |
| `unsub-disable` | 10.0.0.5 | `unsub-disable` | MQTT_SUBSCRIBE on `plant/+/cmd` at QoS 1 with `EXECUTE := client.CONNECTED`. Once subscribed, it gives MQTT_UNSUBSCRIBE on the same filter one rising edge, and on its DONE it disables the client. 100 scans later it samples `sub=<SUBSCRIBED 0/1>;err=<ERROR_ID>` and enables the client again. Once connected, it reports the sample once on `plant/sub/report`; after that, each message it receives is reported there as `rx=<topic>=<payload>`. | a disable ends an unsubscribed subscription with 19, and a new rising edge subscribes |
| `flood-sub` | 10.0.0.5 | `flood-sub` | Once connected it subscribes to `plant/line1/#` at QoS 0 and reads at most one message per scan. While subscribed, it reports `lostcount=<LOST_COUNT>;err=<ERROR_ID>` on `plant/flood/report` every 100 scans. | AS-RT-03 |
| `program-b` | none | none | Counts scans. | TC68 and AS-RT-04 (replacement, and the no-MQTT baseline) |
| `tls-public` | `test.mosquitto.org:8886` | `tls-public` | A TLS client with the TLS input left unset, no CA name and no login. | TC70 row 1 |
| `tls-plant` | `broker.plant.local` | `tls-plant` | A TLS client with the TLS input left unset, CA `plant-ca` and `plc01` / `Mq-pass-184`. | wiring, TC70 row 2, TC71 |
| `tls-sysca` | `broker.plant.local` | `tls-sysca` | As `tls-plant`, with no CA name. | fail closed without a system CA bundle |
| `tls-rt02` | `broker.plant.local` | `tls-rt02` | As `tls-plant`, with password `Mq-marker-RT02`. | AS-RT-02 |
| `tls-cert-ec`, `tls-cert-rsa` | `broker.plant.local` | the variant name | As `tls-plant`, with client certificate `plc01-cert` and `CLIENT_KEY` set to the mark `IT-CLIENT-KEY`. | TC72, TC73 |

Each `tls-*` program also runs a plain client, `<client ID>-r`, to 10.0.0.5. Once that client is connected, it reports
its TLS client's state once on `plant/tls/<client ID>`: `connected`, or `err=<ERROR_ID>`. The test PKI is made per
run, so the suite adds the rest when it builds these variants (`prepare_tls_variant` in
`tests/integration/mqtt/mqtt_tls_it.py`). It adds `mqtt_it_certs.cpp`, the `openplc_project_certs` table with
`plant-ca` and `plc01-cert`, to the program sources. In `tls-cert-ec` and `tls-cert-rsa` it also replaces the C++
literal `"IT-CLIENT-KEY"` with the PEM of that run's client key.

## Regenerating

The `src/` folders come from the editor's own CLI, built from the editor worktree next to this repository
(`../openplc-editor`) with Node 22. Run this from the runtime root:

```bash
python3 tests/fixtures/mqtt/make_variants.py
(cd ../openplc-editor && npm run build:cli:dev)
for v in publish publish-unbound tc63-ok tc63-drop tc63-silent tc63-dns login-anon login-ok login-wrong two-clients flood subscribe resubscribe unsub-disable flood-sub program-b \
         tls-public tls-plant tls-sysca tls-rt02 tls-cert-ec tls-cert-rsa; do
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

Generated with: the committed `src/` folders were last regenerated in runtime commit b0aa14f (2026-12-11), from
editor commit 6f2f5ef09 with its CLI built with Node 22.23.5 (`npm run build:cli:dev`), and STruC++ 1.0.0 built
locally from STruCpp commit cf6dee2, not a published release (package SHA-256
a1a1d4dd90ad3876b8852c0fc8e3f4d5c0452dd31751a4469dc6443a11e42c61).

The 22 `src/strucpp_runtime` folders are identical copies of the STruC++ runtime headers the CLI writes into each
build.

Never commit `build/`.
