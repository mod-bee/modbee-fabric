// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "camera", func(a string) error {
		_, err := addressOf(a)
		return err
	})
}

func TestValidate(t *testing.T) {
	p := New()
	for _, c := range []struct {
		address string
		w       pb.WireType
		want    string // "" refused
	}{
		{" online ", pb.WireType_BOOL, "online"}, {"online", pb.WireType_STRING, ""},
		{"event/tns1:RuleEngine/tns1:CellMotionDetector/Motion", pb.WireType_BOOL, "event/RuleEngine/CellMotionDetector/Motion"},
		{"event/Device/Trigger/DigitalInput", pb.WireType_JSON, "event/Device/Trigger/DigitalInput"}, {"event/X", pb.WireType_BYTES, ""},
		{"ptz/pan", pb.WireType_FLOAT64, "ptz/pan"}, {"ptz/pan", pb.WireType_BOOL, ""}, {"ptz/move", pb.WireType_JSON, "ptz/move"}, {"ptz/move", pb.WireType_STRING, "ptz/move"},
		{"output/Relay 1", pb.WireType_BOOL, "output/Relay 1"}, {"stream/profile/a/b", pb.WireType_STRING, "stream/profile/a/b"},
		{"output/" + strings.Repeat("x", 129), pb.WireType_BOOL, ""},
	} {
		got, err := p.Validate(&pb.Item{Address: c.address, WireType: c.w})
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s as %s: %q %v, want %q", c.address, c.w, got, err, c.want)
		}
	}
	if _, err := p.Validate(&pb.Item{Address: "online", WireType: pb.WireType_BOOL, Count: 2}); err == nil {
		t.Error("an array of online")
	}
	for a, want := range map[string]drv.Command{"ptz/move": drv.Control, "ptz/preset": drv.Control, "ptz/stop": drv.Trigger, "output/1": drv.NotCommand, "x": drv.NotCommand} {
		if got := p.Command(&pb.Item{Address: a}); got != want {
			t.Errorf("%s is command %v, want %v", a, got, want)
		}
	}
}

func TestDurations(t *testing.T) {
	for s, want := range map[string]time.Duration{"PT10S": 10 * time.Second, "PT0.5S": 500 * time.Millisecond, "P1DT1H1M1S": 25*time.Hour + 61*time.Second, "PT1M": time.Minute} {
		if d, ok := durationOf(s); !ok || d != want {
			t.Errorf("%s is %s", s, d)
		}
	}
	for _, s := range []string{"", "10", "PT-1S", "P1Y", "PT999999999999S"} {
		if d, ok := durationOf(s); ok {
			t.Errorf("%q is %s", s, d)
		}
	}
	if durationText(1500*time.Millisecond) != "PT2S" || durationText(0) != "PT1S" {
		t.Error("whole seconds, at least one")
	}
}

func TestASecretIsTakenOut(t *testing.T) {
	for _, c := range [][3]string{
		{"p&ss/1", "a p&ss/1 b p%26ss%2F1 c", "a {password} b {password} c"},
		{"abc", "rtsp://h/abc?abcd=abc", "rtsp://h/{password}?abcd={password}"},
		{"", "as it is", "as it is"},
	} {
		if got := withoutSecret(c[1], c[0]); got != c[2] {
			t.Errorf("%q: %q, want %q", c[1], got, c[2])
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{`<a b="c">d</a>`, `<?xml version="1.0" encoding="gb2312"?><a>` + "\xc4\xe3" + `</a>`, `<!DOCTYPE a [<!ENTITY x "y">]><a>&x;</a>`, "<a><b></a>"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, err := parse([]byte(s))
		if err != nil {
			return
		}
		// What is read is written so that it can be read again.
		var b strings.Builder
		n.write(&b, "")
		_, _ = eventOf(n)
		_ = faultCodes(n)
		_, _ = challengeOf([]string{s})
		_ = tidy(n.text)
	})
}
