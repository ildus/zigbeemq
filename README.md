# zigbeemq

A Zigbee bridge in one Go binary. It drives a CC2652 coordinator, shows
devices in a small web UI, and publishes MQTT in the zigbee2mqtt shape,
including Home Assistant discovery.

Device support is intentionally limited. The usual workflow is to join an
unsupported device, inspect its Zigbee behavior, and add support with help from
an LLM.

![ZigbeeMQ device list](screen.png)

The coordinator network is already formed on channel 11. Reforming it drops
every joined device. The stick is exclusive: zigbee2mqtt cannot use the same
port at the same time.

## Hardware

- Stick: Sonoff Zigbee 3.0 USB Dongle Plus (CC2652, Z-Stack / ZNP), usually
  `/dev/ttyUSB0`
- Radio stack: [goznp](https://github.com/marstid/goznp)
- MQTT broker: Mosquitto on host `bb`, `tcp://bb:1883`
- Usual host: an OpenWrt router. `scripts/deploy-openwrt.sh` installs over
  SSH host `router`

## Run

Go 1.22 or newer. `go.mod` pins 1.27.1.

```bash
go build -o zigbeemq ./cmd/zigbeemq

./zigbeemq \
  -port /dev/ttyUSB0 \
  -listen 127.0.0.1:8088 \
  -data ./data \
  -mqtt tcp://bb:1883
```

The UI is at <http://127.0.0.1:8088/>. The page is English, Russian, or
German; the browser remembers the choice.

On the router:

```bash
./scripts/deploy-openwrt.sh
```

That installs `/usr/sbin/zigbeemq`, init script `/etc/init.d/zigbeemq`,
config `/etc/config/zigbeemq`, and data `/etc/zigbeemq`. HTTP listens on
`0.0.0.0:8080`. The stick driver is `kmod-usb-serial-cp210x`.

| Flag | Env | Default |
|------|-----|---------|
| `-port` | `GOZNP_PORT` | `/dev/ttyUSB0` |
| `-listen` | `ZIGBEEMQ_LISTEN` | `:8080` |
| `-data` | `ZIGBEEMQ_DATA` | `./data` |
| `-mqtt` | `ZIGBEEMQ_MQTT` | `tcp://bb:1883` (`-` or empty disables MQTT) |
| `-mqtt-base` | `ZIGBEEMQ_MQTT_BASE` | `zigbee2mqtt` |

## Devices

The coordinator table is the device list. Names live in the on-disk cache;
`internal/hub/known.go` only supplies optional labels. Interview results and
labels are stored in `data/devices.json` (gitignored). Archive keeps the
device on the network and in MQTT, and hides it from the default Active list.
The list filter is Active, Archived, or All.

| Kind | What the card does |
|------|--------------------|
| `light` | On, off, brightness |
| `plug` | On, off |
| `relay` | ZBMINIR2 or `MINI-ZBD`. On, off, toggle, startup settings |
| `switch` | Last click and the time it arrived |
| `motion` | Occupancy and the time it was seen |
| `sensor` | `SNZB-02D`. Temperature, humidity, and battery |
| `feeder` | Aqara C1. Feed, status, schedule, and settings |
| `unknown` | Generic card. Interview adds a cluster list |

`relay` startup settings are power-on behavior, network LED, radio power,
wall-switch detach, external trigger, and delayed power-on. Inching is a
separate pulse.

`feeder` is the Aqara Pet Feeder C1 (`aqara.feeder.acn001`). The card shows
the last feeding, portions and grams for the day, mode, schedule, serving
size, portion weight, child lock, the night LED, and a Feed button.

A device that does not answer shows `unavailable` on the card. Sleeping
sensors and buttons answer while they are awake.

## HTTP API

| Method | Path |
|--------|------|
| `GET` | `/api/network` |
| `GET` | `/api/devices` |
| `GET` | `/api/events` (SSE) |
| `POST` | `/api/refresh` |
| `POST` | `/api/permit-join` `{"seconds":60}` |
| `POST` | `/api/devices/{ieee}/on` |
| `POST` | `/api/devices/{ieee}/off` |
| `POST` | `/api/devices/{ieee}/brightness` `{"percent":0-100}` |
| `POST` | `/api/devices/{ieee}/toggle` |
| `GET` | `/api/devices/{ieee}/relay` |
| `PATCH` | `/api/devices/{ieee}/relay` |
| `GET` | `/api/devices/{ieee}/feeder` |
| `PATCH` | `/api/devices/{ieee}/feeder` |
| `POST` | `/api/devices/{ieee}/feed` |
| `POST` | `/api/devices/{ieee}/interview` |
| `PATCH` | `/api/devices/{ieee}` `{"name","kind","archived"}` |
| `DELETE` | `/api/devices/{ieee}` |

`kind` is `light`, `plug`, `relay`, `switch`, `sensor`, `motion`, `feeder`,
or `unknown`. `archived` is optional.

Relay and feeder patches accept any subset of their fields. Omitted fields
stay as they are. Relay fields follow zigbee2mqtt names: `power_on_behavior`
(`off` / `on` / `toggle` / `previous`), `network_indicator`, `turbo_mode`,
`detach_relay_mode`, `external_trigger_mode` (`edge` / `pulse` /
`following(off)` / `following(on)`), `delayed_power_on_state`,
`delayed_power_on_time` (0.5–3599.5 s, step 0.5), and one-shot
`inching_control_set`.

Feeder fields: `mode` (`manual` / `schedule`), `serving_size` (1–10 portions),
`portion_weight` (1–20 g), `child_lock` (`LOCK` / `UNLOCK`), `led_indicator`
(`ON` / `OFF`; ON means the LED is off from 21:00 to 09:00), and `schedule`.
A schedule row is `{days, hour, minute, size}`. `size` is the portion count.
`POST …/feed` dispenses one serving.

## MQTT

Topics follow zigbee2mqtt. The client id is `zigbeemq`.

- `zigbee2mqtt/<name>` — retained JSON: `state`, `brightness`, `action`,
  `occupancy`, `temperature`, `humidity`, `battery`, and the relay or feeder
  fields
- `zigbee2mqtt/<name>/set` — `ON` / `OFF` / `TOGGLE`, or a JSON patch.
  `{"feed":"START"}` dispenses. `TOGGLE` on a ZBMINIR2 is a ZCL toggle
- `zigbee2mqtt/<name>/action` — click pulse
- `zigbee2mqtt/bridge/state` — `online` / `offline` (retained, with a will)

Home Assistant discovery is published on `homeassistant/…`. The feeder
schedule in MQTT stays a JSON array. The HA schedule sensor shows a line such
as `everyday 08:00 ×1`.

## Layout

```
cmd/zigbeemq/          entrypoint
internal/hub/          coordinator, devices, clicks, motion, relay, feeder
internal/web/          HTTP and the embedded UI
internal/web/static/   index.html
internal/mq/           MQTT bridge and HA discovery
```

The UI is one vanilla `index.html`, compiled into the binary.
