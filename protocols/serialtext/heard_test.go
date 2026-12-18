// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"io"
	"testing"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A listening line's value point is reported as each message reaches it, with the scan class read once a minute:
// none is lost between reads, and none waits for one.
func TestEveryMessageReachesItsPointAsItArrives(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", StaleMs: 60_000})
	r := subscribe(t, c, 60_000, item(1, "when:^ST,|field:3", pb.WireType_FLOAT64))
	go func() {
		_, _ = io.WriteString(dev, "ST,GS,+0001.500,kg\r\nUS,GS,+0009.000,kg\r\nST,GS,+0002.500,kg\r\nST,GS,+0003.500,kg\r\n")
	}()
	// The first read may come after a message and say it again: the same value, which the host does not report twice.
	weights := func() []any {
		var out []any
		for _, v := range goodOf(r.of(1)) {
			x, _ := drv.FromValue(v)
			if len(out) == 0 || out[len(out)-1] != x {
				out = append(out, x)
			}
		}
		return out
	}
	eventually(t, "three weights", func() bool { return len(weights()) >= 3 })
	if got := weights(); len(got) != 3 || got[0] != 1.5 || got[1] != 2.5 || got[2] != 3.5 {
		t.Errorf("weights %v, want [1.5 2.5 3.5] in the order read", got)
	}
}

// What no message tells, that a point's value has gone stale, the read at the period does.
func TestAHeardPointGoesStaleAtTheRead(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", StaleMs: 200})
	r := subscribe(t, c, 50, item(1, "line", pb.WireType_STRING))
	go func() { _, _ = io.WriteString(dev, "hello\r\n") }()
	eventually(t, "the message", func() bool { return len(goodOf(r.of(1))) > 0 })
	eventually(t, "stale", func() bool {
		v := r.of(1)
		return v[len(v)-1].GetQuality() == drv.QualityStale
	})
	go func() { _, _ = io.WriteString(dev, "again\r\n") }()
	eventually(t, "good again", func() bool {
		v := r.of(1)
		return v[len(v)-1].GetQuality() == drv.QualityGood
	})
}
