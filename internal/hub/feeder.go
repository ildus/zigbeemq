package hub

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/marstid/goznp/pkg/zcl"
)

const (
	clusterLumi  zcl.ClusterID   = 0xFCC0
	lumiManuf    uint16          = 0x115F
	attrLumiBlob zcl.AttributeID = 0xFFF1
)

// Lumi multiplexes feeder fields inside attribute 0xFFF1.
const (
	feederAttrFeed     uint32 = 0x04150055
	feederAttrReport   uint32 = 0x041502bc
	feederAttrPortions uint32 = 0x0d680055
	feederAttrWeight   uint32 = 0x0d690055
	feederAttrError    uint32 = 0x0d0b0055
	feederAttrSchedule uint32 = 0x080008c8
	feederAttrLED      uint32 = 0x04170055
	feederAttrLock     uint32 = 0x04160055
	feederAttrMode     uint32 = 0x04180055
	feederAttrServing  uint32 = 0x0e5c0055
	feederAttrPortion  uint32 = 0x0e5f0055
)

// FeedSlot is one zigbee2mqtt schedule row.
type FeedSlot struct {
	Days   string `json:"days"`
	Hour   int    `json:"hour"`
	Minute int    `json:"minute"`
	Size   int    `json:"size"`
}

// Feeder is the Aqara C1 state zigbee2mqtt publishes.
type Feeder struct {
	FeedingSource  string      `json:"feeding_source,omitempty"`
	FeedingSize    *int        `json:"feeding_size,omitempty"`
	PortionsPerDay *int        `json:"portions_per_day,omitempty"`
	WeightPerDay   *int        `json:"weight_per_day,omitempty"`
	Error          *bool       `json:"error,omitempty"`
	Schedule       *[]FeedSlot `json:"schedule,omitempty"`
	LedIndicator   string      `json:"led_indicator,omitempty"`
	ChildLock      string      `json:"child_lock,omitempty"`
	Mode           string      `json:"mode,omitempty"`
	ServingSize    *int        `json:"serving_size,omitempty"`
	PortionWeight  *int        `json:"portion_weight,omitempty"`
}

// FeederPatch is a partial update. Nil fields are left unchanged.
type FeederPatch struct {
	Feed          *string
	Schedule      *[]FeedSlot
	LedIndicator  *string
	ChildLock     *string
	Mode          *string
	ServingSize   *int
	PortionWeight *int
}

func (p FeederPatch) Empty() bool {
	return p.Feed == nil && p.Schedule == nil && p.LedIndicator == nil && p.ChildLock == nil &&
		p.Mode == nil && p.ServingSize == nil && p.PortionWeight == nil
}

var (
	errNotFeeder   = errors.New("not a feeder")
	errFeederInput = errors.New("bad feeder setting")
)

func IsNotFeeder(err error) bool   { return errors.Is(err, errNotFeeder) }
func IsFeederInput(err error) bool { return errors.Is(err, errFeederInput) }

func IsFeeder(d Device) bool {
	return d.Kind == KindFeeder || d.Model == "aqara.feeder.acn001"
}

var feederDayName = map[byte]string{
	127: "everyday",
	31:  "workdays",
	96:  "weekend",
	1:   "mon",
	2:   "tue",
	4:   "wed",
	8:   "thu",
	16:  "fri",
	32:  "sat",
	64:  "sun",
	85:  "mon-wed-fri-sun",
	42:  "tue-thu-sat",
}

func feederDayCode(name string) (byte, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	for code, label := range feederDayName {
		if label == name {
			return code, nil
		}
	}
	n, err := strconv.Atoi(name)
	if err != nil || n < 0 || n > 255 {
		return 0, fmt.Errorf("%w: days", errFeederInput)
	}
	return byte(n), nil
}

func (h *Hub) scheduleFeederSetup() {
	for _, d := range h.Devices() {
		if IsFeeder(d) && !d.Archived {
			go h.setupFeeder(d.IEEE)
		}
	}
}

func (h *Hub) setupFeeder(ieee string) {
	key := compactIEEE(ieee)
	h.feederMu.Lock()
	if _, ok := h.feederBusy[key]; ok {
		h.feederMu.Unlock()
		return
	}
	h.feederBusy[key] = struct{}{}
	h.feederMu.Unlock()
	defer func() {
		h.feederMu.Lock()
		delete(h.feederBusy, key)
		h.feederMu.Unlock()
	}()

	d, err := h.Device(key)
	if err != nil || !IsFeeder(d) || d.Archived || h.coordIEEE == [8]byte{} {
		return
	}
	addr, err := parseIEEE(d.IEEE)
	if err != nil {
		return
	}
	ep := feederEndpoint(d)
	for _, cluster := range []uint16{uint16(zcl.ClusterOnOff), uint16(clusterLumi)} {
		c, cancel := context.WithTimeout(context.Background(), commandTimeout)
		h.radio.Lock()
		err = h.adapter.Bind(c, addr, d.NwkAddr, ep, cluster, h.coordIEEE, 1)
		h.radio.Unlock()
		cancel()
		if err != nil {
			h.log.Info("feeder bind", "ieee", d.IEEE, "cluster", fmt.Sprintf("0x%04X", cluster), "err", err)
		}
	}
}

func (h *Hub) Feed(ctx context.Context, ieee string) (Feeder, error) {
	start := "START"
	return h.ApplyFeeder(ctx, ieee, FeederPatch{Feed: &start})
}

func (h *Hub) ApplyFeeder(ctx context.Context, ieee string, p FeederPatch) (Feeder, error) {
	d, err := h.Device(ieee)
	if err != nil {
		return Feeder{}, err
	}
	if !IsFeeder(d) {
		return Feeder{}, errNotFeeder
	}
	if p.Empty() {
		return Feeder{}, fmt.Errorf("%w: empty", errFeederInput)
	}
	var mode byte
	var led byte
	var lock byte
	var serving uint32
	var portion uint32
	var schedule []byte
	if p.Mode != nil {
		mode, err = feederModeValue(*p.Mode)
		if err != nil {
			return Feeder{}, err
		}
	}
	if p.LedIndicator != nil {
		led, err = feederOnOff(*p.LedIndicator)
		if err != nil {
			return Feeder{}, err
		}
	}
	if p.ChildLock != nil {
		lock, err = feederLockValue(*p.ChildLock)
		if err != nil {
			return Feeder{}, err
		}
	}
	if p.ServingSize != nil {
		if *p.ServingSize < 1 || *p.ServingSize > 10 {
			return Feeder{}, fmt.Errorf("%w: serving_size", errFeederInput)
		}
		serving = uint32(*p.ServingSize)
	}
	if p.PortionWeight != nil {
		if *p.PortionWeight < 1 || *p.PortionWeight > 20 {
			return Feeder{}, fmt.Errorf("%w: portion_weight", errFeederInput)
		}
		portion = uint32(*p.PortionWeight)
	}
	if p.Schedule != nil {
		schedule, err = encodeSchedule(*p.Schedule)
		if err != nil {
			return Feeder{}, err
		}
	}
	if p.Feed != nil && !strings.EqualFold(strings.TrimSpace(*p.Feed), "START") {
		return Feeder{}, fmt.Errorf("%w: feed", errFeederInput)
	}
	if h.adapter == nil {
		return Feeder{}, fmt.Errorf("adapter closed")
	}

	if p.Mode != nil {
		if err := h.writeFeeder(ctx, d, feederAttrMode, []byte{mode}); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		name := feederModeName(mode)
		h.rememberFeeder(d.IEEE, func(f *Feeder) { f.Mode = name })
	}
	if p.LedIndicator != nil {
		if err := h.writeFeeder(ctx, d, feederAttrLED, []byte{led}); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		name := "OFF"
		if led == 1 {
			name = "ON"
		}
		h.rememberFeeder(d.IEEE, func(f *Feeder) { f.LedIndicator = name })
	}
	if p.ChildLock != nil {
		if err := h.writeFeeder(ctx, d, feederAttrLock, []byte{lock}); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		name := "UNLOCK"
		if lock == 1 {
			name = "LOCK"
		}
		h.rememberFeeder(d.IEEE, func(f *Feeder) { f.ChildLock = name })
	}
	if p.ServingSize != nil {
		if err := h.writeFeeder(ctx, d, feederAttrServing, u32be(serving)); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		n := int(serving)
		h.rememberFeeder(d.IEEE, func(f *Feeder) { f.ServingSize = &n })
	}
	if p.PortionWeight != nil {
		if err := h.writeFeeder(ctx, d, feederAttrPortion, u32be(portion)); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		n := int(portion)
		h.rememberFeeder(d.IEEE, func(f *Feeder) { f.PortionWeight = &n })
	}
	if p.Schedule != nil {
		if err := h.writeFeeder(ctx, d, feederAttrSchedule, schedule); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		slots := append([]FeedSlot(nil), (*p.Schedule)...)
		h.rememberFeeder(d.IEEE, func(f *Feeder) { f.Schedule = &slots })
	}
	if p.Feed != nil {
		if err := h.writeFeeder(ctx, d, feederAttrFeed, []byte{1}); err != nil {
			return Feeder{}, h.relayRadio(d.IEEE, err)
		}
		h.rememberFeeder(d.IEEE, func(*Feeder) {})
	}
	out, err := h.Device(d.IEEE)
	if err != nil {
		return Feeder{}, err
	}
	if out.Feeder == nil {
		return Feeder{}, nil
	}
	return *out.Feeder, nil
}

func (h *Hub) writeFeeder(ctx context.Context, d Device, attr uint32, val []byte) error {
	h.feederMu.Lock()
	defer h.feederMu.Unlock()
	blob := encodeFeederBlob(h.bumpFeederSeq(), attr, val)
	if len(blob) > 255 {
		return fmt.Errorf("%w: payload", errFeederInput)
	}
	frame, err := zcl.BuildWriteAttributesRequest(0, map[zcl.AttributeID]zcl.AttributeValue{
		attrLumiBlob: {Type: zcl.TypeOctetString, Value: blob},
	})
	if err != nil {
		return err
	}
	frame.Control.ManufacturerSpecific = true
	frame.ManufCode = lumiManuf
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := h.relayExchangeWant(c, d.NwkAddr, feederEndpoint(d), clusterLumi, frame, []uint8{
		uint8(zcl.CmdWriteAttributesResponse),
		uint8(zcl.CmdDefaultResponse),
	})
	if err != nil {
		return err
	}
	return feederWriteStatus(resp)
}

func (h *Hub) bumpFeederSeq() uint8 {
	h.feederSeq++
	used := h.feederSeq
	h.feederSeq++
	return used
}

func feederWriteStatus(frame *zcl.Frame) error {
	if frame.CommandID == uint8(zcl.CmdDefaultResponse) {
		if len(frame.Payload) >= 2 && frame.Payload[1] != byte(zcl.StatusSuccess) {
			return fmt.Errorf("feeder status 0x%02X", frame.Payload[1])
		}
		return nil
	}
	results, err := zcl.ParseWriteAttributesResponse(frame.Payload)
	if err != nil {
		return err
	}
	for _, r := range results {
		if r.Status != zcl.StatusSuccess {
			return fmt.Errorf("write attribute 0x%04X status 0x%02X", r.AttributeID, r.Status)
		}
	}
	return nil
}

func (h *Hub) applyFeederReport(ieee string, frame *zcl.Frame) {
	if frame.Control.FrameType != zcl.FrameTypeGlobal || frame.CommandID != uint8(zcl.CmdReportAttributes) {
		return
	}
	attrs, err := zcl.ParseReportAttributesPayload(frame.Payload)
	if err != nil {
		h.log.Info("feeder report", "ieee", ieee, "err", err)
		return
	}
	h.mu.Lock()
	dev := h.devices[compactIEEE(ieee)]
	if dev == nil {
		h.mu.Unlock()
		return
	}
	cur := Feeder{}
	if dev.Feeder != nil {
		cur = *dev.Feeder
	}
	got := false
	for _, a := range attrs {
		if a.AttributeID != attrLumiBlob {
			continue
		}
		blob, ok := a.Value.([]byte)
		if !ok {
			continue
		}
		if applyFeederBlob(&cur, blob) {
			got = true
			continue
		}
		if len(blob) >= 7 {
			h.log.Info("feeder attr", "ieee", ieee, "attr", fmt.Sprintf("0x%08X", binary.BigEndian.Uint32(blob[3:7])))
		}
	}
	if !got {
		h.mu.Unlock()
		return
	}
	now := time.Now()
	dev.Feeder = &cur
	dev.Reachable = true
	dev.Error = ""
	dev.LastSeen = &now
	dev.LastSeenMs = now.UnixMilli()
	h.mu.Unlock()
	h.log.Info("feeder", "ieee", ieee, "mode", cur.Mode, "source", cur.FeedingSource)
	h.saveCache()
	h.broadcast(Event{Type: "device", Data: mustDevice(h, ieee)})
}

func (h *Hub) rememberFeeder(ieee string, fn func(*Feeder)) {
	now := time.Now()
	h.mu.Lock()
	dev := h.devices[compactIEEE(ieee)]
	if dev == nil {
		h.mu.Unlock()
		return
	}
	cur := Feeder{}
	if dev.Feeder != nil {
		cur = *dev.Feeder
	}
	fn(&cur)
	dev.Feeder = &cur
	dev.Reachable = true
	dev.Error = ""
	dev.LastSeen = &now
	dev.LastSeenMs = now.UnixMilli()
	h.mu.Unlock()
	h.saveCache()
	h.broadcast(Event{Type: "device", Data: mustDevice(h, ieee)})
}

func applyFeederBlob(f *Feeder, blob []byte) bool {
	if len(blob) < 8 {
		return false
	}
	n := int(blob[7])
	if len(blob) < 8+n {
		return false
	}
	val := blob[8 : 8+n]
	switch binary.BigEndian.Uint32(blob[3:7]) {
	case feederAttrFeed:
		return true
	case feederAttrReport:
		return applyFeedingReport(f, val)
	case feederAttrPortions:
		v, ok := feederUint(val)
		if !ok {
			return false
		}
		n := int(v)
		f.PortionsPerDay = &n
		return true
	case feederAttrWeight:
		v, ok := feederUint(val)
		if !ok {
			return false
		}
		n := int(v)
		f.WeightPerDay = &n
		return true
	case feederAttrError:
		if len(val) < 1 {
			return false
		}
		on := val[0] != 0
		f.Error = &on
		return true
	case feederAttrSchedule:
		slots := decodeSchedule(val)
		f.Schedule = &slots
		return true
	case feederAttrLED:
		if len(val) < 1 {
			return false
		}
		f.LedIndicator = "OFF"
		if val[0] != 0 {
			f.LedIndicator = "ON"
		}
		return true
	case feederAttrLock:
		if len(val) < 1 {
			return false
		}
		f.ChildLock = "UNLOCK"
		if val[0] != 0 {
			f.ChildLock = "LOCK"
		}
		return true
	case feederAttrMode:
		if len(val) < 1 {
			return false
		}
		f.Mode = feederModeName(val[0])
		return true
	case feederAttrServing:
		v, ok := feederUint(val)
		if !ok {
			return false
		}
		n := int(v)
		f.ServingSize = &n
		return true
	case feederAttrPortion:
		v, ok := feederUint(val)
		if !ok {
			return false
		}
		n := int(v)
		f.PortionWeight = &n
		return true
	default:
		return false
	}
}

func applyFeedingReport(f *Feeder, val []byte) bool {
	report := string(val)
	if len(report) < 2 {
		return false
	}
	src, err := strconv.Atoi(report[:2])
	if err != nil {
		return false
	}
	switch src {
	case 0:
		f.FeedingSource = "schedule"
	case 1:
		f.FeedingSource = "manual"
	case 2:
		f.FeedingSource = "remote"
	default:
		return false
	}
	if len(report) >= 4 {
		if size, err := strconv.Atoi(report[3:4]); err == nil {
			f.FeedingSize = &size
		}
	}
	return true
}

func decodeSchedule(val []byte) []FeedSlot {
	text := strings.TrimRight(string(val), "\x00")
	if text == "" {
		return []FeedSlot{}
	}
	parts := strings.Split(text, ",")
	out := make([]FeedSlot, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || part == "//" {
			continue
		}
		raw, err := hex.DecodeString(part)
		if err != nil || len(raw) < 4 {
			continue
		}
		name, ok := feederDayName[raw[0]]
		if !ok {
			name = strconv.Itoa(int(raw[0]))
		}
		out = append(out, FeedSlot{
			Days:   name,
			Hour:   int(raw[1]),
			Minute: int(raw[2]),
			Size:   int(raw[3]),
		})
	}
	return out
}

func encodeSchedule(slots []FeedSlot) ([]byte, error) {
	parts := make([]string, 0, len(slots))
	for _, slot := range slots {
		if slot.Hour < 0 || slot.Hour > 23 || slot.Minute < 0 || slot.Minute > 59 || slot.Size < 1 || slot.Size > 10 {
			return nil, fmt.Errorf("%w: schedule", errFeederInput)
		}
		day, err := feederDayCode(slot.Days)
		if err != nil {
			return nil, err
		}
		parts = append(parts, hex.EncodeToString([]byte{day, byte(slot.Hour), byte(slot.Minute), byte(slot.Size), 0}))
	}
	body := append([]byte(strings.Join(parts, ",")), 0)
	if len(body)+8 > 255 {
		return nil, fmt.Errorf("%w: schedule", errFeederInput)
	}
	return body, nil
}

func encodeFeederBlob(seq uint8, attr uint32, val []byte) []byte {
	out := make([]byte, 8+len(val))
	out[0] = 0x00
	out[1] = 0x02
	out[2] = seq
	binary.BigEndian.PutUint32(out[3:7], attr)
	out[7] = byte(len(val))
	copy(out[8:], val)
	return out
}

func feederUint(val []byte) (uint32, bool) {
	switch len(val) {
	case 1:
		return uint32(val[0]), true
	case 2:
		return uint32(binary.BigEndian.Uint16(val)), true
	case 4:
		return binary.BigEndian.Uint32(val), true
	default:
		return 0, false
	}
}

func u32be(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func feederModeValue(name string) (byte, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "manual":
		return 0, nil
	case "schedule":
		return 1, nil
	default:
		return 0, fmt.Errorf("%w: mode", errFeederInput)
	}
}

func feederModeName(v byte) string {
	if v != 0 {
		return "schedule"
	}
	return "manual"
}

func feederOnOff(name string) (byte, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "on", "1", "true":
		return 1, nil
	case "off", "0", "false":
		return 0, nil
	default:
		return 0, fmt.Errorf("%w: led_indicator", errFeederInput)
	}
}

func feederLockValue(name string) (byte, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "lock", "on", "1", "true":
		return 1, nil
	case "unlock", "off", "0", "false":
		return 0, nil
	default:
		return 0, fmt.Errorf("%w: child_lock", errFeederInput)
	}
}

func feederEndpoint(d Device) uint8 {
	if d.Endpoint == 0 {
		return 1
	}
	return d.Endpoint
}

// ParseFeederPatch reads a zigbee2mqtt /set object. ok is false when the
// object has no feeder keys. Plain ON/OFF payloads are ignored.
func ParseFeederPatch(payload []byte) (FeederPatch, bool, error) {
	s := strings.TrimSpace(string(payload))
	if !strings.HasPrefix(s, "{") {
		return FeederPatch{}, false, nil
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return FeederPatch{}, false, nil
	}
	var p FeederPatch
	if v, ok := raw["feed"]; ok && v != nil {
		text := strings.TrimSpace(fmt.Sprint(v))
		if text != "" {
			if !strings.EqualFold(text, "START") {
				return FeederPatch{}, false, fmt.Errorf("%w: feed", errFeederInput)
			}
			start := "START"
			p.Feed = &start
		}
	}
	if v, ok := raw["schedule"]; ok && v != nil {
		slots, err := parseSchedule(v)
		if err != nil {
			return FeederPatch{}, false, err
		}
		p.Schedule = &slots
	}
	if v, ok := raw["led_indicator"]; ok && v != nil {
		text, err := parseOnOff(v)
		if err != nil {
			return FeederPatch{}, false, fmt.Errorf("%w: led_indicator", errFeederInput)
		}
		p.LedIndicator = &text
	}
	if v, ok := raw["child_lock"]; ok && v != nil {
		text, err := parseLock(v)
		if err != nil {
			return FeederPatch{}, false, fmt.Errorf("%w: child_lock", errFeederInput)
		}
		p.ChildLock = &text
	}
	if v, ok := raw["mode"]; ok && v != nil {
		text := strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
		if _, err := feederModeValue(text); err != nil {
			return FeederPatch{}, false, err
		}
		p.Mode = &text
	}
	if v, ok := raw["serving_size"]; ok && v != nil {
		n, ok := asInt(v)
		if !ok {
			return FeederPatch{}, false, fmt.Errorf("%w: serving_size", errFeederInput)
		}
		p.ServingSize = &n
	}
	if v, ok := raw["portion_weight"]; ok && v != nil {
		n, ok := asInt(v)
		if !ok {
			return FeederPatch{}, false, fmt.Errorf("%w: portion_weight", errFeederInput)
		}
		p.PortionWeight = &n
	}
	return p, !p.Empty(), nil
}

func parseSchedule(v any) ([]FeedSlot, error) {
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: schedule", errFeederInput)
	}
	out := make([]FeedSlot, 0, len(items))
	for _, item := range items {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: schedule", errFeederInput)
		}
		days, _ := row["days"].(string)
		hour, hok := asInt(row["hour"])
		minute, mok := asInt(row["minute"])
		size, sok := asInt(row["size"])
		if days == "" || !hok || !mok || !sok {
			return nil, fmt.Errorf("%w: schedule", errFeederInput)
		}
		out = append(out, FeedSlot{Days: days, Hour: hour, Minute: minute, Size: size})
	}
	return out, nil
}

func parseOnOff(v any) (string, error) {
	switch t := v.(type) {
	case bool:
		if t {
			return "ON", nil
		}
		return "OFF", nil
	default:
		if _, err := feederOnOff(fmt.Sprint(v)); err != nil {
			return "", err
		}
		b, _ := feederOnOff(fmt.Sprint(v))
		if b == 1 {
			return "ON", nil
		}
		return "OFF", nil
	}
}

func parseLock(v any) (string, error) {
	switch t := v.(type) {
	case bool:
		if t {
			return "LOCK", nil
		}
		return "UNLOCK", nil
	default:
		b, err := feederLockValue(fmt.Sprint(v))
		if err != nil {
			return "", err
		}
		if b == 1 {
			return "LOCK", nil
		}
		return "UNLOCK", nil
	}
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	default:
		return 0, false
	}
}
