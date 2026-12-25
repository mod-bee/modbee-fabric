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
	// md5, sha1 and sha256 of secret-1, admin:secret-1 and admin:IP Camera:secret-1 (made by the coreutils programs)
	for _, c := range [][3]string{
		{"p&ss/1", "a p&ss/1 b p%26ss%2F1 c", "a {password} b {password} c"},
		{"abc", "rtsp://h/abc?abcd=abc", "rtsp://h/{password}?abcd={password}"},
		{"password", "user=a&password=password", "user=a&{password}={password}"},
		{"", "as it is", "as it is"},
		{"secret-1", "?u=admin&p=5926ed10493e613137208e1d5360d8f3&x", "?u=admin&p={md5:password}&x"},
		{"secret-1", "/5926ED10493E613137208E1D5360D8F3/", "/{MD5:password}/"},
		{"secret-1", "?u=admin&p=83a5b8a7b2e181736b4cad2391e48691b4434fdb&x", "?u=admin&p={sha1:password}&x"},
		{"secret-1", "?u=admin&p=f7e7c36e458e80e6b6a2c67d0a9ec09bd718dadd7bfa8d6bf6e7ad526e46c2f7&x", "?u=admin&p={sha256:password}&x"},
		{"secret-1", "?u=admin&p=b1ee71bcef4da69ea59de98d8706fea1&x", "?u=admin&p={md5:user:password}&x"},
		{"secret-1", "/B1EE71BCEF4DA69EA59DE98D8706FEA1/", "/{MD5:user:password}/"},
		{"secret-1", "?u=admin&p=d3f4faffd74517a0f9724a6f52d580c7bf313dc4&x", "?u=admin&p={sha1:user:password}&x"},
		{"secret-1", "?u=admin&p=e2bd5c451fc1a30aab88bfc1480524b7f94d0c9e0ad180fd593d7f574b2b4dae&x", "?u=admin&p={sha256:user:password}&x"},
		{"secret-1", "?u=admin&p=706b8d040050134edd243c84cd9b63ab&x", "?u=admin&p={md5:user:realm=IP%20Camera:password}&x"},
		{"secret-1", "/706B8D040050134EDD243C84CD9B63AB/", "/{MD5:user:realm=IP%20Camera:password}/"},
		{"secret-1", "?u=admin&p=9224a6c5d36f0f3d21c60653a87d44c58ef78997&x", "?u=admin&p={sha1:user:realm=IP%20Camera:password}&x"},
		{"secret-1", "?u=admin&p=4b393eeee175277f3fa39286bdbff2105d0000a53c2dc33914083f09dbe63438&x", "?u=admin&p={sha256:user:realm=IP%20Camera:password}&x"},
		{"secret-1", "/5926ed10493e6131/x", "/5926ed10493e6131/x"},
	} {
		if got := maskOf("admin", c[0], "IP Camera").hide(c[1]); got != c[2] {
			t.Errorf("%q: %q, want %q", c[1], got, c[2])
		}
	}
	if got := maskOf("", "secret-1", "").hide("b1ee71bcef4da69ea59de98d8706fea1"); got != "b1ee71bcef4da69ea59de98d8706fea1" {
		t.Errorf("a hash of a user that is not set: %q", got)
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
