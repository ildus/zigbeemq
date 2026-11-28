package hub

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/marstid/goznp/pkg/zcl"
)

func TestFeederBlobFeed(t *testing.T) {
	got := encodeFeederBlob(1, feederAttrFeed, []byte{1})
	want := []byte{0x00, 0x02, 0x01, 0x04, 0x15, 0x00, 0x55, 0x01, 0x01}
	if !bytes.Equal(got, want) {
		t.Fatalf("%x", got)
	}
}

func TestFeederReports(t *testing.T) {
	var f Feeder
	f.Mode = "manual"
	feed := []byte{0, 5, 83, 0x04, 0x15, 0x02, 0xbc, 4, '0', '1', '0', '1'}
	if !applyFeederBlob(&f, feed) || f.FeedingSource != "manual" || f.FeedingSize == nil || *f.FeedingSize != 1 {
		t.Fatalf("feed %+v", f)
	}
	if f.Mode != "manual" {
		t.Fatal("cleared mode")
	}
	weight := []byte{0, 5, 85, 0x0d, 0x69, 0x00, 0x55, 4, 0, 0, 0, 32}
	if !applyFeederBlob(&f, weight) || f.WeightPerDay == nil || *f.WeightPerDay != 32 {
		t.Fatalf("weight %+v", f)
	}
	portions := encodeFeederBlob(1, feederAttrPortions, []byte{0x00, 0x03})
	if !applyFeederBlob(&f, portions) || f.PortionsPerDay == nil || *f.PortionsPerDay != 3 {
		t.Fatalf("portions %+v", f)
	}
	slots := []FeedSlot{{Days: "everyday", Hour: 19, Minute: 0, Size: 1}, {Days: "weekend", Hour: 8, Minute: 30, Size: 2}}
	raw, err := encodeSchedule(slots)
	if err != nil {
		t.Fatal(err)
	}
	if !applyFeederBlob(&f, encodeFeederBlob(3, feederAttrSchedule, raw)) || f.Schedule == nil || len(*f.Schedule) != 2 {
		t.Fatalf("schedule %+v", f.Schedule)
	}
	got := (*f.Schedule)[1]
	if got.Days != "weekend" || got.Hour != 8 || got.Minute != 30 || got.Size != 2 {
		t.Fatalf("%+v", got)
	}
	if _, err := encodeSchedule([]FeedSlot{{Days: "nope", Hour: 1, Minute: 1, Size: 1}}); err == nil || !IsFeederInput(err) {
		t.Fatal(err)
	}
}

func TestFeederServingEncode(t *testing.T) {
	blob := encodeFeederBlob(3, feederAttrServing, u32be(2))
	if blob[7] != 4 || !bytes.Equal(blob[8:], []byte{0, 0, 0, 2}) {
		t.Fatalf("%x", blob)
	}
	var f Feeder
	if !applyFeederBlob(&f, blob) || f.ServingSize == nil || *f.ServingSize != 2 {
		t.Fatalf("%+v", f)
	}
}

func TestParseFeederPatch(t *testing.T) {
	p, ok, err := ParseFeederPatch([]byte(`{"feed":"START","serving_size":2,"child_lock":true}`))
	if err != nil || !ok || p.Feed == nil || *p.Feed != "START" || p.ServingSize == nil || *p.ServingSize != 2 || p.ChildLock == nil || *p.ChildLock != "LOCK" {
		t.Fatalf("%+v %v %v", p, ok, err)
	}
	if _, ok, err := ParseFeederPatch([]byte(`ON`)); ok || err != nil {
		t.Fatalf("plain %v %v", ok, err)
	}
	if _, _, err := ParseFeederPatch([]byte(`{"feed":"NOPE"}`)); err == nil || !IsFeederInput(err) {
		t.Fatal(err)
	}
	p, ok, err = ParseFeederPatch([]byte(`{"schedule":[{"days":"mon","hour":7,"minute":5,"size":1}]}`))
	if err != nil || !ok || p.Schedule == nil || len(*p.Schedule) != 1 || (*p.Schedule)[0].Hour != 7 {
		t.Fatalf("%+v %v %v", p, ok, err)
	}
}

func TestInferKindFeeder(t *testing.T) {
	onOff := []uint16{uint16(zcl.ClusterOnOff)}
	if inferKind("", "aqara.feeder.acn001", onOff) != KindFeeder {
		t.Fatal("feeder")
	}
	if !IsFeeder(Device{Model: "aqara.feeder.acn001", Kind: KindPlug}) {
		t.Fatal("model")
	}
}

func TestLoadCacheMigratesFeeder(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"devices":{"54ef441001753bc4":{"ieee":"54ef441001753bc4","kind":"plug","model":"aqara.feeder.acn001","name":"aqara.feeder.acn001"}}}`)
	if err := os.WriteFile(filepath.Join(dir, "devices.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h := New(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})), dir)
	h.loadCache()
	d, err := h.Device("54ef441001753bc4")
	if err != nil || d.Kind != KindFeeder || d.Name != "aqara.feeder.acn001" {
		t.Fatalf("%+v %v", d, err)
	}
}
