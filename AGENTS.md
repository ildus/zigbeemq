# AGENTS.md

Rules for agents in this repo. README is the project description.

## Hardware

- Sonoff CC2652 stick on ZNP (`goznp`). Port is usually `/dev/ttyUSB0`.
- **Do not call FormNetwork, factory reset, or `NvStartupOption` clear.** The network already exists (channel 11). A reset wipes every device on it.
- **Do not send on/off/brightness to lamps, plugs, or relays, and do not feed, unless the user explicitly asks.** Test “unavailable” only on a device that is known to be powered off, never on live lights. Saving relay or feeder settings the user edited is fine; do not fire inching from Save, and do not dispense from Save.
- The stick is exclusive. Before starting a new binary, stop the old `zigbeemq` and wait for serial release (`Serial port busy`).
- Do not run two processes on the same `/dev/ttyUSB0`, and do not run zigbee2mqtt in parallel.

## Stack

- Go, HTTP stdlib, UI — vanilla `internal/web/static/index.html`, no Svelte/React.
- After HTML edits: `go build` (prefer `-a`); the page is `go:embed`. Otherwise the UI stays stale.
- State: `data/devices.json`. Do not commit the `data/` directory.
- Known names: `internal/hub/known.go`. Add IEEE entries only as optional labels, not as the sole source of truth.

## Radio and goznp

- `WaitForIncomingMsg` takes **all** AF IncomingMsg; unmatched nwk/cluster frames are **dropped**. Interview / read attributes on a lamp steal button clicks. Do not leave permanent waiters; do not poll `/api/network` often (holds the radio mutex).
- Incoming clicks: `OnFrame` → queue `h.incoming` (not `go handleIncoming` per frame). Coordinator ep1 must have **OnOff as input**; `AfRegister` succeeds only with status `0`, not `0xB8 AlreadyRegistered`.
- Xiaomi WXKG01LM: press/release on genOnOff, multi-click in attr `0x8000`. Confirm a single click after a short pause (wait for double). Bind OnOff to the coordinator while the button is awake. Do not treat attr `0x8000` = 0/1 as `many`.
- Unavailability: `0xB7`, `0xCD`, timeout → `unavailable` on the card, not an alert with raw status.
- `%X` on goznp `ClusterID`, `Status`, and `DataType` prints the hex of `String()` (`OnOff` becomes `4F6E4F6666`). Compare status with `zcl.StatusSuccess`; log the numeric id.

## Temperature/humidity sensors

- SONOFF `SNZB-02D` is kind `sensor`. Standard values are temperature cluster `0x0402` attr `0x0000` (`int16`, 0.01 °C), humidity `0x0405` attr `0x0000` (`uint16`, 0.01%), and battery `0x0001` attr `0x0021` (`uint8`, 0.5%). Ignore invalid sentinels `0x8000`, `0xFFFF`, and `0xFF`.
- API and MQTT keys are `temperature`, `humidity`, and `battery`. Save received measurements to the device cache so they survive restarts.
- Sleeping sensors may answer only part of an interview or read. Keep each successful value independently. Never clear an existing value because another attribute timed out.
- Bind and configure reporting only while the sensor is awake: temperature 30–3600 s / 0.2 °C, humidity 30–3600 s / 1%, battery 3600–65000 s / 5%. Do not poll sleeping sensors in the background.
- A partial interview with zero discovered clusters must not erase existing manufacturer, model, kind, clusters, or endpoints. Preserve the last complete metadata snapshot.
- `SNZB-02D` vendor clusters `0xFC57` and `0xFC11` are not additional environmental measurements.

## Relay (SONOFF ZBMINIR2)

- Kind `relay` is only for model `ZBMINIR2` or white-label `MINI-ZBD`. An OnOff socket stays `plug` and does not get this dialog. Do not rename every plug to relay. Cache rows of a mini still stored as `plug` migrate to `relay` on load.
- Edit dialog: Save writes name, kind, and the whole relay form. `inching_control_set` is a one-shot pulse on its own Set button.
- JSON and MQTT keys stay the zigbee2mqtt names (`power_on_behavior`, `turbo_mode`, `detach_relay_mode`, …). Visible labels are translated (`en` / `ru` / `de`); do not show the raw keys as the label. `turbo_mode` is stronger TX power. `detach_relay_mode` means the wall switch no longer toggles the load.
- Reads and writes use `relayExchange` (`OnFrame`, AF `0x81` and `0x82`, up to 8s). goznp `WaitForIncomingMsg` only matches `0x81` and caps at 5s, so `startUpOnOff` and cluster `0xFC11` never arrive there. Read eWeLink attributes one at a time; a multi-read returns a subset. If a plain read fails, retry with manufacturer `0x1286`. Apply the startup result and the eWeLink result separately — `||` skips eWeLink when startup succeeded.
- Cold boot is several seconds of firmware. No setting shortens it. `delayed_power_on_*` adds a wait before the load; `turbo_mode` applies only after the radio is up.
- OTA is not implemented.

## Feeder (Aqara C1)

- Kind `feeder` is only for model `aqara.feeder.acn001`. Infer it before OnOff→plug. Cache rows of that model stored as `plug` migrate to `feeder` on load. OnOff exists on the device and is not a master switch.
- Cluster `0xFCC0`, manufacturer `0x115F`, attribute `0xFFF1` (octet string). Blob: `[0x00, 0x02, seq, attr BE u32, len, value…]`. Seq increments twice per command, matching zigbee2mqtt. Reports update only the fields present in the blob.
- Reads and writes use `relayExchangeWant` (AF `0x81` and `0x82`). goznp `WaitForIncomingMsg` only matches `0x81` and caps at 5s. Coordinator ep1 must list `0xFCC0` as an input cluster or reports are dropped.
- Bind OnOff and `0xFCC0` while the feeder is awake. Do not poll it in the background.
- Attrs: feed `0x04150055`, report `0x041502bc` (ASCII, source in the first two digits, size at index 3), portions/day `0x0d680055`, weight/day `0x0d690055`, error `0x0d0b0055`, schedule `0x080008c8`, LED `0x04170055` (ON disables the LED 21:00–09:00), child lock `0x04160055`, mode `0x04180055` (0 manual, 1 schedule), serving `0x0e5c0055` (1–10), portion weight `0x0e5f0055` (1–20 g).
- The device does not report `serving_size` or `portion_weight`. The dialog may show an inferred value. Save writes a field only after the user edits it.
- A schedule row is day, hour, minute, and portion count (1–10). The third number is not seconds and not grams. Day masks: 127 everyday, 31 workdays, 96 weekend, 1/2/4/8/16/32/64 mon–sun. Unknown schedule must not be wiped by Save.
- MQTT state keeps the JSON schedule array. The HA schedule sensor state is a readable line (`everyday 08:00 ×1`). Clear a leftover plug `switch` discovery for this IEEE.

## UI

- Primary UI and code language is English. Strings in `index.html` (`en` / `ru` / `de`), choice in `localStorage` (`zigbeemq.lang`).
- Edit dialog: delete and archive are icon buttons (trash, box; restore when archived). Cancel and Save stay text, one row. Do not put the long translated labels back on delete or archive.
- Device list filter: Active / Archived / All (`localStorage` `zigbeemq.filter`). Archive from the edit dialog; device stays on the network and in MQTT.
- Switch card: `click: <type> · HH:MM:SS`, no click counter. Time with seconds from `last_seen_ms`.
- Motion card: `motion detected · HH:MM:SS` when occupied.
- Sensor card: temperature, humidity, and battery as equal compact tiles on one line, in the footer. Values only: `°C` and `%`; no text labels. Tile type is `0.92rem` so three values fit a 300px card.
- Card footer: on/off/feed buttons and sensor tiles sit at the bottom. The divider is inset from the card edges, with a dark edge and a light edge under it. The brightness slider stays above that line.
- Cluster chips are behind the (i) button, to the left of interview and edit, pinned to the bottom of the info area. A device with `new: true` shows them open. After a name is saved they stay closed until (i). The (i) button exists only when clusters were stored.
- Do not overwrite a fresh click with a stale GET. API: `Cache-Control: no-store`.
- Unavailability is text on the card, no red border. API code: `unavailable`.
- Archived devices: skip background interview / recovery probes; still controllable if shown via All / Archived.

## MQTT

- Base `zigbee2mqtt`, broker `tcp://bb:1883`. Do not publish retained junk on foreign names. Client id `zigbeemq`.

## Workflow

- Change only what the task needs. Do not drive-by refactor.
- After Go edits: `gofmt -w` on changed files. CI fails on `gofmt -l .`.
- Do not commit until asked.
- Restart on a PC: build to `/tmp/zigbeemq.bin` or `./zigbeemq`, kill the old pid, pause 2–3 s, run `-port /dev/ttyUSB0 -listen 127.0.0.1:8088 -data <repo>/data -mqtt tcp://bb:1883`.
- On the router: `env -u GOOS -u GOARCH ./scripts/deploy-openwrt.sh` from this repo (SSH `router`, arm64, `/etc/init.d/zigbeemq`). No FormNetwork. If the old process ignores SIGTERM, `kill -9` before copying (`Text file busy`). `scp` to the router needs `-O`.
- Hit the router API with curl from this PC (`http://192.168.1.1:8080`). OpenWrt `wget` cannot PATCH. An `nc` request that closes stdin cancels the handler (`context canceled`).
- Click logs: `incoming` / `click` / `switch bound`. If clicks are missing from the log, it is radio/waiter, not “just UI”.
- On OpenWrt logs: `logread -e zigbeemq`.
