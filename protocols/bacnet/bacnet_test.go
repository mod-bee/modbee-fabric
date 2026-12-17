// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"testing"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func item(a string, w pb.WireType) *pb.Item { return &pb.Item{Address: a, WireType: w, BitIndex: -1} }

func TestAPointBecomesItsBACnetAddressOrSaysWhyNot(t *testing.T) {
	for _, c := range []struct {
		item     *pb.Item
		want     string // object type, instance / property [index]
		priority bool   // a write goes to the priority array
	}{
		{item("analog-value,1/present-value", pb.WireType_FLOAT32), "2,1/85", true},
		{item("Analog-Output,2/Present-Value", pb.WireType_FLOAT32), "1,2/85", true},
		{item("analog-output,2/priority-array[8]", pb.WireType_FLOAT32), "1,2/87[8]", false},
		{item("2,1/85", pb.WireType_FLOAT32), "2,1/85", true},
		{item("device,1001/object-name", pb.WireType_STRING), "8,1001/77", false},
		// An object alone means its present value; a name may be spelled with underscores (the BACnet enum form).
		{item("analog-value,1", pb.WireType_FLOAT32), "2,1/85", true},
		{item("ANALOG_VALUE,1/PRESENT_VALUE", pb.WireType_FLOAT32), "2,1/85", true},
		// Every standard name, not only the common ones; a proprietary type or property by its number.
		{item("large-analog-value,3/present-value", pb.WireType_FLOAT64), "46,3/85", false},
		{item("analog-input,1/cov-increment", pb.WireType_FLOAT32), "0,1/22", false},
		{item("600,1/1000", pb.WireType_FLOAT32), "600,1/1000", false},
		// The priority only where it belongs: not on a property other than present-value, not on an input.
		{item("analog-output,2/description", pb.WireType_STRING), "1,2/28", false},
		{item("analog-input,2/present-value", pb.WireType_FLOAT32), "0,2/85", false},
		{item("binary-value,3", pb.WireType_BOOL), "5,3/85", true},
	} {
		p, err := parse(c.item)
		if err != nil || p.key() != c.want {
			t.Errorf("%s: %q, %v (want %q)", c.item.Address, p.key(), err, c.want)
			continue
		}
		if got := p.isPresentValue() && commandable(p.object.Type); got != c.priority {
			t.Errorf("%s: written at a priority %v (want %v)", c.item.Address, got, c.priority)
		}
	}
	for _, a := range []string{"analog-value", "analog-value,1/", "analog value,1/present-value", ",1/85", "analogue-value,1", "analog-value,1/present-valve", "2,4194304", "1024,1"} {
		if _, err := parse(item(a, pb.WireType_FLOAT32)); err == nil {
			t.Errorf("%q was accepted", a)
		}
	}
	if _, err := parse(item("analog-value,1/present-value", pb.WireType_INT8)); err == nil {
		t.Error("an int8 BACnet property was accepted")
	}
	// Names the library adds (audit-log), and both spellings of a type it renamed.
	for _, a := range []string{"audit-log,1/log-buffer", "time-pattern-value,1", "timepattern-value,1", "staging,1/present-value"} {
		if _, err := parse(item(a, pb.WireType_JSON)); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
}

// A service point belongs to its object and reads as its own wire types; a log's buffer reads as json, the count its
// newest records.
func TestServicePointsAndLogs(t *testing.T) {
	for _, c := range []struct {
		a    string
		w    pb.WireType
		want string
	}{
		{"device,1001/@time-sync", pb.WireType_DATETIME, "8,1001/@time-sync"},
		{"DEVICE,1001/@UTC_TIME_SYNC", pb.WireType_STRING, "8,1001/@utc-time-sync"},
		{"analog-input,3/@events", pb.WireType_JSON, "0,3/@events"},
		{"file,1/@contents", pb.WireType_BYTES, "10,1/@contents"},
		{"life-safety-zone,1/@operation", pb.WireType_STRING, "22,1/@operation"},
		{"device,5/@operation", pb.WireType_STRING, "8,5/@operation"},
		{"analog-value,9/@exists", pb.WireType_BOOL, "2,9/@exists"},
	} {
		p, err := parse(item(c.a, c.w))
		if err != nil || p.key() != c.want || p.plain() {
			t.Errorf("%s: %q, %v", c.a, p.key(), err)
		}
	}
	for _, c := range []struct {
		a string
		w pb.WireType
	}{
		{"analog-value,1/@time-sync", pb.WireType_DATETIME},    // a device's service
		{"device,1/@time-sync", pb.WireType_FLOAT32},           // a clock reads as datetime or text
		{"analog-value,1/@contents", pb.WireType_BYTES},        // a file's
		{"analog-value,1/@operation", pb.WireType_STRING},      // a life safety object's
		{"device,1/@nothing", pb.WireType_JSON},                // no such service
		{"event-log,1/log-buffer", pb.WireType_FLOAT32},        // an event log's records are json
		{"trend-log,1/log-buffer[3]", pb.WireType_JSON},        // the count says how many
		{"analog-value,1/priority-array", pb.WireType_FLOAT32}, // a whole array is json
	} {
		it := item(c.a, c.w)
		if c.a == "analog-value,1/priority-array" {
			it.Count = 16
		}
		if _, err := parse(it); err == nil {
			t.Errorf("%s as %s was accepted", c.a, c.w)
		}
	}
	logs := item("trend-log,1/log-buffer", pb.WireType_JSON)
	logs.Count = 25
	if p, err := parse(logs); err != nil || !p.isLog() || p.records != 25 {
		t.Fatalf("log buffer: %+v, %v", p, err)
	}
	// A trend log read as a value: its newest record's, with backfill when asked; a window reads json records.
	val := item("trend-log,1/log-buffer", pb.WireType_FLOAT32)
	val.OptionsJson = `{"backfill":true}`
	if p, err := parse(val); err != nil || !p.asValue || !p.backfill {
		t.Fatalf("trend log as a value: %+v, %v", p, err)
	}
	for opts, ok := range map[string]bool{
		`{"since":"1h"}`: true, `{"since":"last 30m","until":"2026-11-19T08:00:00Z"}`: true, `{"fromSequence":10,"toSequence":20}`: true,
		`{"until":"1h"}`: false, `{"since":"yesterday"}`: false, `{"since":"1h","fromSequence":1}`: false, `{"fromSequence":20,"toSequence":10}`: false,
		`{"fromSequence":0}`: false, `{"backfill":true}`: false,
	} {
		it := item("trend-log,1/log-buffer", pb.WireType_JSON)
		it.OptionsJson = opts
		if _, err := parse(it); (err == nil) != ok {
			t.Errorf("%s: %v", opts, err)
		}
	}
	win := item("trend-log,1/log-buffer", pb.WireType_FLOAT32)
	win.OptionsJson = `{"since":"1h"}`
	if _, err := parse(win); err == nil {
		t.Error("a window read as one value was accepted")
	}
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	for s, want := range map[string]time.Time{"90s": now.Add(-90 * time.Second), "last 2h": now.Add(-2 * time.Hour), "1.5d": now.Add(-36 * time.Hour), "1w": now.Add(-7 * 24 * time.Hour)} {
		if got, err := pointInTime(s, now); err != nil || !got.Equal(want) {
			t.Errorf("%s: %v, %v", s, got, err)
		}
	}
	if got := canonical("Device,1001/@Time_Sync"); got != "device,1001/@time-sync" {
		t.Fatalf("canonical %q", got)
	}
}

func TestDatesAndTimesAsText(t *testing.T) {
	for _, s := range []string{"2026-11-19", "*-12-25", "*-*-* mon", "2026-14-32", "*-*-*"} {
		d, err := parseDate(s)
		if err != nil || dateText(d) != s {
			t.Errorf("%s: %q, %v", s, dateText(d), err)
		}
	}
	if d, _ := parseDate("2026-11-19"); d.Weekday != 4 {
		t.Errorf("19 November 2026 is a Thursday, not weekday %d", d.Weekday)
	}
	for _, s := range []string{"2026-02-30", "26-11-19", "2026-11", "*-*-* noday"} {
		if _, err := parseDate(s); err == nil {
			t.Errorf("%q was taken as a date", s)
		}
	}
	for s, want := range map[string]string{"08:00": "08:00:00.00", "23:59:59.99": "23:59:59.99", "*:30": "*:30:00.00"} {
		if tm, err := parseTime(s); err != nil || timeText(tm) != want {
			t.Errorf("%s: %q, %v", s, timeText(tm), err)
		}
	}
	if _, err := parseTime("24:00"); err == nil {
		t.Error("24:00 was taken as a time")
	}
}

// A write is encoded as the property's own datatype when a read has shown it; before that, as the wire type says: a
// bool as the enumeration (inactive, active) a binary object's present value is, and as a BACnet boolean elsewhere.
func TestAWriteIsEncodedAsThePropertysOwnType(t *testing.T) {
	pt := func(a string) point { p, _ := parse(item(a, pb.WireType_FLOAT32)); return p }
	for _, c := range []struct {
		p     point
		w     pb.WireType
		kind  gobacnet.ValueKind
		known bool
		v     any
		want  gobacnet.ApplicationValue
	}{
		{pt("binary-output,1"), pb.WireType_BOOL, 0, false, true, gobacnet.EnumValue(1)},
		{pt("binary-output,1"), pb.WireType_BOOL, 0, false, int64(0), gobacnet.EnumValue(0)},
		{pt("analog-output,1/out-of-service"), pb.WireType_BOOL, 0, false, true, gobacnet.BoolValue(true)},
		{pt("analog-output,1"), pb.WireType_FLOAT32, 0, false, 12.5, gobacnet.RealValue(12.5)},
		{pt("analog-value,5"), pb.WireType_FLOAT64, 0, false, 1.25, gobacnet.DoubleValue(1.25)},
		// units is an enumeration: a uint32 goes as one once a read has shown it.
		{pt("analog-output,1/units"), pb.WireType_UINT32, gobacnet.ValueEnumerated, true, uint64(98), gobacnet.EnumValue(98)},
		{pt("analog-output,1/units"), pb.WireType_UINT32, 0, false, uint64(98), gobacnet.UnsignedValue(98)},
		// A float the device keeps as a double goes as a double.
		{pt("analog-value,2"), pb.WireType_FLOAT32, gobacnet.ValueDouble, true, 2.5, gobacnet.DoubleValue(2.5)},
	} {
		got, err := encode(c.p, c.w, c.kind, c.known, c.v)
		if err != nil || got.Kind != c.want.Kind || got.Enumerated != c.want.Enumerated || got.Boolean != c.want.Boolean ||
			got.Real != c.want.Real || got.Double != c.want.Double || got.Unsigned != c.want.Unsigned {
			t.Errorf("%s %v: %+v, %v (want %+v)", c.p.key(), c.v, got, err, c.want)
		}
	}
	if _, err := encode(pt("analog-output,1/units"), pb.WireType_UINT32, 0, false, float64(-1)); err == nil {
		t.Fatal("-1 fitted an unsigned")
	}
	if _, err := encode(pt("multi-state-value,1"), pb.WireType_UINT32, gobacnet.ValueEnumerated, true, 2.5); err == nil {
		t.Fatal("2.5 was taken as an enumeration value")
	}
}

func TestTheRouteToADeviceBehindARouter(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{}, ""},
		{Config{Reach: "router", Network: 5, DeviceAddress: "12"}, "net=5:0c"},
		{Config{Reach: "router", Network: 7, DeviceAddress: "10.0.5.20:47808"}, "net=7:0a000514bac0"},
	} {
		a, routed, err := c.cfg.route()
		got := ""
		if routed {
			got = a.String()
		}
		if err != nil || got != c.want {
			t.Errorf("%+v: %q, %v (want %q)", c.cfg, got, err, c.want)
		}
	}
	for _, cfg := range []Config{{Reach: "router", Network: 0, DeviceAddress: "12"}, {Reach: "router", Network: 5, DeviceAddress: "255"},
		{Reach: "router", Network: 5, DeviceAddress: "a device"}, {Reach: "sideways"}} {
		if _, _, err := cfg.route(); err == nil {
			t.Errorf("%+v was taken as a route", cfg)
		}
	}
	// Any free port by default: several BACnet connections share a gateway; "standard" sends from 47808.
	for cfg, want := range map[Config]string{{}: "0.0.0.0:0", {LocalPort: "standard"}: "0.0.0.0:47808"} {
		if got, err := cfg.localAddr(); err != nil || got != want {
			t.Errorf("%+v: %q, %v", cfg, got, err)
		}
	}
	if _, err := (Config{LocalPort: "47809"}).localAddr(); err == nil {
		t.Error("47809 was taken as a gateway port")
	}
	// A found device behind a router is saved as the connection takes it.
	for mac, want := range map[string]string{"\x0c": "12", "\x0a\x00\x05\x14\xba\xc0": "10.0.5.20:47808"} {
		if got := routedAddress(gobacnet.MustMAC([]byte(mac))); got != want {
			t.Errorf("%x: %q (want %q)", mac, got, want)
		}
	}
}

// A read value is taken by its own kind: a number of another width converts, NULL (a relinquished slot) is null, and
// a value of another kind reads bad.
func TestAReadValueIsTakenByItsOwnType(t *testing.T) {
	str := func(s string) gobacnet.ApplicationValue {
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueCharacterString, Character: gobacnet.CharacterString{Value: s}}
	}
	for _, c := range []struct {
		v    gobacnet.ApplicationValue
		w    pb.WireType
		want any
		ok   bool
	}{
		{gobacnet.RealValue(55), pb.WireType_FLOAT32, float64(55), true},
		{gobacnet.EnumValue(1), pb.WireType_BOOL, true, true},
		{gobacnet.EnumValue(98), pb.WireType_UINT32, uint64(98), true},
		{gobacnet.BoolValue(false), pb.WireType_BOOL, false, true},
		{gobacnet.SignedValue(-4), pb.WireType_INT32, int64(-4), true},
		{gobacnet.DoubleValue(1.5), pb.WireType_FLOAT64, 1.5, true},
		{gobacnet.NullValue(), pb.WireType_FLOAT32, nil, true},
		{str("AV1"), pb.WireType_STRING, "AV1", true},
		{str("a priority array"), pb.WireType_FLOAT32, nil, false},
		{gobacnet.RealValue(1), pb.WireType_STRING, nil, false},
		{gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed}, pb.WireType_FLOAT32, nil, false},
	} {
		got, ok := valueOf(point{}, c.v, c.w)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%+v as %s: %v %v (want %v %v)", c.v.Kind, c.w, got, ok, c.want, c.ok)
		}
	}
}

func TestAnObjectsStateTextsAreItsValueTexts(t *testing.T) {
	got := multiStateTexts([]string{"Off", "Low", "", "High"})
	if len(got.GetEntries()) != 3 || got.GetEntries()[0].GetValue() != "1" || got.GetEntries()[0].GetText() != "Off" || got.GetEntries()[2].GetValue() != "4" {
		t.Fatalf("multi-state: %v", got)
	}
	got = binaryTexts("Closed", "Open")
	if len(got.GetEntries()) != 2 || got.GetEntries()[0].GetValue() != "0" || got.GetEntries()[1].GetText() != "Open" {
		t.Fatalf("binary: %v", got)
	}
	if multiStateTexts(nil) != nil || binaryTexts("", "") != nil {
		t.Fatal("an object that names no states has no value texts")
	}
}

// A refused write says what the device said, by BACnet's names, not the PDU's numbers.
func TestRefusalInWords(t *testing.T) {
	err := &gobacnet.ErrorResponse{InvokeID: 16, Service: 15, Class: 1, Code: uint16(gobacnet.ErrorCodeUnknownObject)}
	if got := refusal(err); got != "the device refused the write: unknown object (object)" {
		t.Fatalf("%q", got)
	}
}
