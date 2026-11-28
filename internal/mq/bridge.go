package mq

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/ildus/zigbeemq/internal/hub"
)

type Config struct {
	Broker   string
	Base     string
	ClientID string
}

type Bridge struct {
	log *slog.Logger
	hub *hub.Hub
	cfg Config
	cli mqtt.Client
}

func New(log *slog.Logger, h *hub.Hub, cfg Config) *Bridge {
	if cfg.Base == "" {
		cfg.Base = "zigbee2mqtt"
	}
	if cfg.ClientID == "" {
		cfg.ClientID = "zigbeemq"
	}
	return &Bridge{log: log, hub: h, cfg: cfg}
}

func (b *Bridge) Run(ctx context.Context) error {
	opts := mqtt.NewClientOptions()
	opts.AddBroker(b.cfg.Broker)
	opts.SetClientID(b.cfg.ClientID)
	opts.SetAutoReconnect(true)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(3 * time.Second)
	opts.SetKeepAlive(30 * time.Second)
	opts.SetOrderMatters(false)
	opts.SetWill(b.cfg.Base+"/bridge/state", `{"state":"offline"}`, 1, true)
	opts.OnConnect = func(c mqtt.Client) {
		b.log.Info("mqtt connected", "broker", b.cfg.Broker)
		b.publishRaw(b.cfg.Base+"/bridge/state", []byte(`{"state":"online"}`), true)
		if tok := c.Subscribe(b.cfg.Base+"/+/set", 0, b.onSet); tok.Wait() && tok.Error() != nil {
			b.log.Warn("mqtt subscribe", "err", tok.Error())
		}
		for _, d := range b.hub.Devices() {
			b.publishDiscovery(d)
			b.publishDevice(d)
		}
	}
	opts.OnConnectionLost = func(_ mqtt.Client, err error) {
		b.log.Warn("mqtt lost", "err", err)
	}

	b.cli = mqtt.NewClient(opts)
	if tok := b.cli.Connect(); tok.Wait() && tok.Error() != nil {
		return fmt.Errorf("mqtt connect: %w", tok.Error())
	}

	events, unsub := b.hub.Subscribe()
	defer unsub()
	defer func() {
		b.publishRaw(b.cfg.Base+"/bridge/state", []byte(`{"state":"offline"}`), true)
		b.cli.Disconnect(250)
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			switch ev.Type {
			case "device":
				if d, ok := ev.Data.(hub.Device); ok {
					b.publishDiscovery(d)
					b.publishDevice(d)
				}
			case "devices":
				if list, ok := ev.Data.([]hub.Device); ok {
					for _, d := range list {
						b.publishDiscovery(d)
						b.publishDevice(d)
					}
				}
			case "renamed":
				if r, ok := ev.Data.(hub.RenamedEvent); ok {
					b.unpublish(r.From)
				}
			case "removed":
				if r, ok := ev.Data.(hub.RemovedEvent); ok {
					b.unpublish(r.Name)
					b.unpublish(r.IEEE)
				}
			}
		}
	}
}

func (b *Bridge) onSet(_ mqtt.Client, msg mqtt.Message) {
	go b.handleSet(msg.Topic(), msg.Payload())
}

func (b *Bridge) handleSet(topic string, payload []byte) {
	name, ok := setName(b.cfg.Base, topic)
	if !ok {
		return
	}
	d, err := b.hub.DeviceByName(name)
	if err != nil {
		b.log.Warn("mqtt set unknown", "topic", topic)
		return
	}

	state, brightness, err := parseSet(payload)
	if err != nil {
		b.log.Warn("mqtt set payload", "err", err, "payload", string(payload))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if hub.IsFeeder(d) {
		patch, ok, err := hub.ParseFeederPatch(payload)
		if err != nil {
			b.log.Warn("mqtt feeder", "name", name, "err", err)
		} else if ok {
			if _, err := b.hub.ApplyFeeder(ctx, d.IEEE, patch); err != nil {
				if hub.IsUnavailable(err) {
					b.log.Info("mqtt feeder unavailable", "name", name)
				} else {
					b.log.Warn("mqtt feeder", "name", name, "err", err)
				}
			}
		}
	}

	if hub.IsSonoffMini(d) {
		if patch, ok := relayPatch(payload); ok {
			if _, err := b.hub.ApplyRelay(ctx, d.IEEE, patch); err != nil {
				if hub.IsUnavailable(err) {
					b.log.Info("mqtt relay unavailable", "name", name)
				} else {
					b.log.Warn("mqtt relay", "name", name, "err", err)
				}
			}
		}
	}

	if brightness != nil {
		if err := b.hub.SetBrightness(ctx, d.IEEE, *brightness); err != nil {
			if hub.IsUnavailable(err) {
				b.log.Info("mqtt brightness unavailable", "name", name)
			} else {
				b.log.Warn("mqtt brightness", "name", name, "err", err)
			}
		}
	}
	if state != nil && brightness == nil {
		on := *state
		if strings.EqualFold(*state, "toggle") {
			var err error
			if hub.IsSonoffMini(d) {
				err = b.hub.Toggle(ctx, d.IEEE)
			} else {
				cur := d.On != nil && *d.On
				err = b.hub.Turn(ctx, d.IEEE, !cur)
			}
			if err != nil {
				if hub.IsUnavailable(err) {
					b.log.Info("mqtt turn unavailable", "name", name)
				} else {
					b.log.Warn("mqtt turn", "name", name, "err", err)
				}
			}
			return
		}
		if err := b.hub.Turn(ctx, d.IEEE, strings.EqualFold(on, "on") || on == "1" || on == "true"); err != nil {
			if hub.IsUnavailable(err) {
				b.log.Info("mqtt turn unavailable", "name", name)
			} else {
				b.log.Warn("mqtt turn", "name", name, "err", err)
			}
		}
	}
}

func relayPatch(payload []byte) (hub.RelayPatch, bool) {
	var p hub.RelayPatch
	if json.Unmarshal(payload, &p) != nil || p.Empty() {
		return hub.RelayPatch{}, false
	}
	return p, true
}

func setName(base, topic string) (string, bool) {
	prefix := strings.TrimSuffix(base, "/") + "/"
	if !strings.HasPrefix(topic, prefix) || !strings.HasSuffix(topic, "/set") {
		return "", false
	}
	rest := strings.TrimPrefix(topic, prefix)
	if !strings.HasSuffix(rest, "/set") {
		return "", false
	}
	mid := strings.TrimSuffix(rest, "/set")
	if mid == "" || strings.Contains(mid, "/") {
		return "", false
	}
	return mid, true
}

func parseSet(payload []byte) (state *string, percent *uint8, err error) {
	s := strings.TrimSpace(string(payload))
	if s == "" {
		return nil, nil, fmt.Errorf("empty")
	}
	switch strings.ToUpper(s) {
	case "ON", "OFF", "TOGGLE":
		u := strings.ToUpper(s)
		return &u, nil, nil
	}

	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, nil, err
	}
	if v, ok := raw["state"]; ok {
		u := strings.ToUpper(fmt.Sprint(v))
		state = &u
	}
	if v, ok := raw["brightness_percent"]; ok {
		p := uint8(clamp(toFloat(v), 0, 100))
		percent = &p
	} else if v, ok := raw["brightness"]; ok {
		p := uint8(math.Round(clamp(toFloat(v), 0, 254) / 254 * 100))
		percent = &p
	}
	return state, percent, nil
}

func toFloat(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case json.Number:
		f, _ := t.Float64()
		return f
	default:
		var f float64
		_, _ = fmt.Sscanf(fmt.Sprint(v), "%f", &f)
		return f
	}
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func discoveryID(ieee, component string) string {
	return "0x" + strings.TrimPrefix(strings.ToLower(ieee), "0x") + "_" + component + "_zigbee2mqtt"
}

func discoveryTopic(component, ieee, object string) string {
	return "homeassistant/" + component + "/zigbeemq_" + strings.TrimPrefix(strings.ToLower(ieee), "0x") + "_" + object + "/config"
}

// feederScheduleTemplate renders schedule rows for the HA sensor state.
// The MQTT payload stays the JSON array zigbee2mqtt uses.
const feederScheduleTemplate = "" +
	"{%- if value_json.schedule is defined -%}" +
	"{%- for s in value_json.schedule -%}" +
	"{{ s.days }} {{ '%02d'|format(s.hour) }}:{{ '%02d'|format(s.minute) }} ×{{ s.size }}" +
	"{%- if not loop.last %}, {% endif -%}" +
	"{%- else -%}none{%- endfor -%}" +
	"{%- endif -%}"

func (b *Bridge) publishDiscovery(d hub.Device) {
	if d.Archived {
		return
	}
	name := strings.TrimSpace(d.Name)
	if name == "" {
		name = d.IEEE
	}
	stateTopic := b.cfg.Base + "/" + name
	commandTopic := stateTopic + "/set"
	device := map[string]any{
		"identifiers":  []string{"zigbee2mqtt_0x" + strings.TrimPrefix(strings.ToLower(d.IEEE), "0x")},
		"name":         name,
		"manufacturer": d.Manufacturer,
		"model":        d.Model,
	}
	publish := func(component, object string, config map[string]any) {
		config["unique_id"] = discoveryID(d.IEEE, object)
		config["device"] = device
		config["availability_topic"] = b.cfg.Base + "/bridge/state"
		config["availability_template"] = "{{ value_json.state }}"
		config["payload_available"] = "online"
		config["payload_not_available"] = "offline"
		raw, err := json.Marshal(config)
		if err == nil {
			b.publishRaw(discoveryTopic(component, d.IEEE, object), raw, true)
		}
	}

	if d.Kind == hub.KindLight {
		publish("light", "light", map[string]any{
			"name":                  nil,
			"state_topic":           stateTopic,
			"command_topic":         commandTopic,
			"schema":                "json",
			"brightness":            true,
			"brightness_scale":      254,
			"supported_color_modes": []string{"brightness"},
		})
	}
	if d.Kind == hub.KindFeeder {
		b.publishRaw(discoveryTopic("switch", d.IEEE, "switch"), []byte{}, true)
		publish("button", "feed", map[string]any{
			"name":          "Feed",
			"command_topic": commandTopic,
			"payload_press": `{"feed":"START"}`,
		})
		publish("sensor", "feeding_source", map[string]any{
			"name":           "Feeding source",
			"state_topic":    stateTopic,
			"value_template": "{{ value_json.feeding_source }}",
		})
		publish("sensor", "feeding_size", map[string]any{
			"name":                "Feeding size",
			"state_topic":         stateTopic,
			"value_template":      "{{ value_json.feeding_size }}",
			"unit_of_measurement": "portion",
		})
		publish("sensor", "portions_per_day", map[string]any{
			"name":           "Portions per day",
			"state_topic":    stateTopic,
			"value_template": "{{ value_json.portions_per_day }}",
			"state_class":    "measurement",
		})
		publish("sensor", "weight_per_day", map[string]any{
			"name":                "Weight per day",
			"state_topic":         stateTopic,
			"value_template":      "{{ value_json.weight_per_day }}",
			"unit_of_measurement": "g",
			"state_class":         "measurement",
		})
		publish("binary_sensor", "error", map[string]any{
			"name":           "Error",
			"state_topic":    stateTopic,
			"value_template": "{{ 'ON' if value_json.error else 'OFF' }}",
			"payload_on":     "ON",
			"payload_off":    "OFF",
			"device_class":   "problem",
		})
		publish("sensor", "schedule", map[string]any{
			"name":           "Schedule",
			"state_topic":    stateTopic,
			"value_template": feederScheduleTemplate,
		})
		publish("select", "mode", map[string]any{
			"name":             "Mode",
			"state_topic":      stateTopic,
			"command_topic":    commandTopic,
			"value_template":   "{{ value_json.mode }}",
			"command_template": `{"mode": "{{ value }}"}`,
			"options":          []string{"schedule", "manual"},
		})
		publish("number", "serving_size", map[string]any{
			"name":                "Serving size",
			"state_topic":         stateTopic,
			"command_topic":       commandTopic,
			"value_template":      "{{ value_json.serving_size }}",
			"command_template":    `{"serving_size": {{ value }}}`,
			"min":                 1,
			"max":                 10,
			"unit_of_measurement": "portion",
			"mode":                "box",
		})
		publish("number", "portion_weight", map[string]any{
			"name":                "Portion weight",
			"state_topic":         stateTopic,
			"command_topic":       commandTopic,
			"value_template":      "{{ value_json.portion_weight }}",
			"command_template":    `{"portion_weight": {{ value }}}`,
			"min":                 1,
			"max":                 20,
			"unit_of_measurement": "g",
			"mode":                "box",
		})
		publish("lock", "child_lock", map[string]any{
			"name":             "Child lock",
			"state_topic":      stateTopic,
			"command_topic":    commandTopic,
			"value_template":   "{{ value_json.child_lock }}",
			"command_template": `{"child_lock": "{{ value }}"}`,
			"payload_lock":     "LOCK",
			"payload_unlock":   "UNLOCK",
			"state_locked":     "LOCK",
			"state_unlocked":   "UNLOCK",
		})
		publish("switch", "led_indicator", map[string]any{
			"name":             "Disable LED at night",
			"state_topic":      stateTopic,
			"command_topic":    commandTopic,
			"value_template":   "{{ value_json.led_indicator }}",
			"command_template": `{"led_indicator": "{{ value }}"}`,
			"payload_on":       "ON",
			"payload_off":      "OFF",
		})
	}
	if d.Kind == hub.KindRelay || d.Kind == hub.KindPlug {
		publish("switch", "switch", map[string]any{
			"name":           nil,
			"state_topic":    stateTopic,
			"command_topic":  commandTopic,
			"value_template": "{{ value_json.state }}",
			"payload_on":     "ON",
			"payload_off":    "OFF",
		})
	}
	if d.Temperature != nil || d.Kind == hub.KindSensor {
		publish("sensor", "temperature", map[string]any{
			"name":                "Temperature",
			"state_topic":         stateTopic,
			"value_template":      "{{ value_json.temperature }}",
			"device_class":        "temperature",
			"state_class":         "measurement",
			"unit_of_measurement": "°C",
		})
	}
	if d.Humidity != nil || d.Kind == hub.KindSensor {
		publish("sensor", "humidity", map[string]any{
			"name":                "Humidity",
			"state_topic":         stateTopic,
			"value_template":      "{{ value_json.humidity }}",
			"device_class":        "humidity",
			"state_class":         "measurement",
			"unit_of_measurement": "%",
		})
	}
	if d.Battery != nil {
		publish("sensor", "battery", map[string]any{
			"name":                "Battery",
			"state_topic":         stateTopic,
			"value_template":      "{{ value_json.battery }}",
			"device_class":        "battery",
			"state_class":         "measurement",
			"unit_of_measurement": "%",
		})
	} else {
		b.publishRaw(discoveryTopic("sensor", d.IEEE, "battery"), []byte{}, true)
	}
	if d.Kind == hub.KindMotion || d.Occupancy != nil {
		publish("binary_sensor", "occupancy", map[string]any{
			"name":           nil,
			"state_topic":    stateTopic,
			"value_template": "{{ value_json.occupancy }}",
			"payload_on":     "True",
			"payload_off":    "False",
			"device_class":   "motion",
		})
	}
}

func (b *Bridge) publishDevice(d hub.Device) {
	body := map[string]any{}
	if d.On != nil {
		if *d.On {
			body["state"] = "ON"
		} else {
			body["state"] = "OFF"
		}
	}
	if d.Brightness != nil {
		body["brightness"] = int(math.Round(float64(*d.Brightness) / 100 * 254))
	}
	if d.LastClick != "" {
		body["action"] = d.LastClick
	}
	if d.Occupancy != nil {
		body["occupancy"] = *d.Occupancy
	}
	if d.Temperature != nil {
		body["temperature"] = *d.Temperature
	}
	if d.Humidity != nil {
		body["humidity"] = *d.Humidity
	}
	if d.Battery != nil {
		body["battery"] = *d.Battery
	}
	for k, v := range feederState(d.Feeder) {
		body[k] = v
	}
	if d.Relay != nil {
		if d.Relay.PowerOnBehavior != "" {
			body["power_on_behavior"] = d.Relay.PowerOnBehavior
		}
		if d.Relay.NetworkIndicator != nil {
			body["network_indicator"] = *d.Relay.NetworkIndicator
		}
		if d.Relay.TurboMode != nil {
			body["turbo_mode"] = *d.Relay.TurboMode
		}
		if d.Relay.DelayedPowerOnState != nil {
			body["delayed_power_on_state"] = *d.Relay.DelayedPowerOnState
		}
		if d.Relay.DelayedPowerOnTime != nil {
			body["delayed_power_on_time"] = *d.Relay.DelayedPowerOnTime
		}
		if d.Relay.DetachRelayMode != nil {
			body["detach_relay_mode"] = *d.Relay.DetachRelayMode
		}
		if d.Relay.ExternalTriggerMode != "" {
			body["external_trigger_mode"] = d.Relay.ExternalTriggerMode
		}
	}
	if len(body) == 0 {
		return
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	name := d.Name
	if name == "" {
		name = d.IEEE
	}
	b.publishRaw(b.cfg.Base+"/"+name, raw, true)
	if d.LastClick != "" {
		b.publishRaw(b.cfg.Base+"/"+name+"/action", []byte(d.LastClick), false)
		go func(topic string, snapshot map[string]any) {
			time.Sleep(150 * time.Millisecond)
			snapshot["action"] = ""
			raw, err := json.Marshal(snapshot)
			if err != nil {
				return
			}
			b.publishRaw(topic, raw, true)
		}(b.cfg.Base+"/"+name, body)
	}
}

func feederState(f *hub.Feeder) map[string]any {
	body := map[string]any{}
	if f == nil {
		return body
	}
	if f.FeedingSource != "" {
		body["feeding_source"] = f.FeedingSource
	}
	if f.FeedingSize != nil {
		body["feeding_size"] = *f.FeedingSize
	}
	if f.PortionsPerDay != nil {
		body["portions_per_day"] = *f.PortionsPerDay
	}
	if f.WeightPerDay != nil {
		body["weight_per_day"] = *f.WeightPerDay
	}
	if f.Error != nil {
		body["error"] = *f.Error
	}
	if f.Schedule != nil {
		body["schedule"] = *f.Schedule
	}
	if f.LedIndicator != "" {
		body["led_indicator"] = f.LedIndicator
	}
	if f.ChildLock != "" {
		body["child_lock"] = f.ChildLock
	}
	if f.Mode != "" {
		body["mode"] = f.Mode
	}
	if f.ServingSize != nil {
		body["serving_size"] = *f.ServingSize
	}
	if f.PortionWeight != nil {
		body["portion_weight"] = *f.PortionWeight
	}
	return body
}

func (b *Bridge) unpublish(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	b.publishRaw(b.cfg.Base+"/"+name, []byte{}, true)
}

func (b *Bridge) publishRaw(topic string, payload []byte, retain bool) {
	if b.cli == nil || !b.cli.IsConnected() {
		return
	}
	tok := b.cli.Publish(topic, 0, retain, payload)
	tok.Wait()
	if err := tok.Error(); err != nil {
		b.log.Warn("mqtt publish", "topic", topic, "err", err)
	}
}
