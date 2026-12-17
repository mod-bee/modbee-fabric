// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knxserver

import (
	"math"
	"strings"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/client"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type heard struct {
	v  float64
	at time.Time
}

// listen collects the group writes of a group address a tunnelling client hears, decoded as 9.001, until quiet has
// passed with none.
func listen(t *testing.T, c *client.Client, ga string, quiet time.Duration) []heard {
	t.Helper()
	sub := c.Subscribe(32, knx.MustParseGroupAddress(ga))
	defer sub.Unsubscribe()
	var out []heard
	for {
		select {
		case tg := <-sub.C():
			v, err := tg.Decode("9.001")
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, heard{v.(float64), time.Now()})
		case <-time.After(quiet):
			return out
		}
	}
}

func values(hs []heard) []float64 {
	out := make([]float64, len(hs))
	for i, h := range hs {
		out[i] = math.Round(h.v*100) / 100
	}
	return out
}

func same(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func temp(pt Point) Config {
	cfg := baseConfig()
	pt.TagID, pt.Path, pt.DataType, pt.Address, pt.Transmit = "t1", "Room/temp", "float", "1/2/3:DPT_Value_Temp", true
	cfg.Points = []Point{pt}
	return cfg
}

// A deadband: small moves only set the group object (a read answers them), a move of the deadband or more from the
// value last sent is sent, so a slow drift goes out once it has added up.
func TestLimits_Deadband(t *testing.T) {
	s, _, addr := start(t, temp(Point{Deadband: 0.5})) // 21.5 sent: the first value
	c := dial(t, addr)
	got := make(chan []heard)
	go func() { got <- listen(t, c, "1/2/3", 600*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	for _, v := range []float64{21.7, 21.9, 22.0, 22.2, 22.4, 22.6, 10.0, 10.2} {
		s.SetValues([]northbound.Value{{ID: "t1", V: v, Q: 192}})
		time.Sleep(40 * time.Millisecond)
	}
	if v := values(<-got); !same(v, []float64{22.0, 22.6, 10.0}) {
		t.Fatalf("sent %v, want [22 22.6 10]", v)
	}
	if v, err := read(t, c, "1/2/3", "9.001"); err != nil || v != 10.2 {
		t.Fatalf("a read answers %v %v, want the newest value 10.2", v, err)
	}
}

// A minimum interval: changes inside it wait, and the newest goes when it ends; a value back to the one last sent
// sends nothing.
func TestLimits_MinInterval(t *testing.T) {
	const iv = 300 * time.Millisecond
	s, _, addr := start(t, temp(Point{MinIntervalMs: int(iv / time.Millisecond)}))
	c := dial(t, addr)
	time.Sleep(iv) // the start-up write's interval is over
	got := make(chan []heard)
	go func() { got <- listen(t, c, "1/2/3", iv+300*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	for _, v := range []float64{1, 2, 3, 4} {
		s.SetValues([]northbound.Value{{ID: "t1", V: v, Q: 192}})
		time.Sleep(20 * time.Millisecond)
	}
	hs := <-got
	if v := values(hs); !same(v, []float64{1, 4}) {
		t.Fatalf("sent %v, want [1 4]", v)
	}
	if gap := hs[1].at.Sub(hs[0].at); gap < iv-30*time.Millisecond {
		t.Fatalf("the newest value came %v after the first, want the interval (%v)", gap, iv)
	}
	// Inside the interval: away and back to the value last sent.
	go func() { got <- listen(t, c, "1/2/3", iv+300*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "t1", V: 5.0, Q: 192}}) // the interval is over: sent at once
	time.Sleep(20 * time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "t1", V: 7.0, Q: 192}})
	time.Sleep(20 * time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "t1", V: 5.0, Q: 192}})
	if v := values(<-got); !same(v, []float64{5}) {
		t.Fatalf("sent %v, want [5]", v)
	}
}

// Both: the newest value at the interval's end goes only when it is outside the deadband.
func TestLimits_DeadbandAndInterval(t *testing.T) {
	const iv = 250 * time.Millisecond
	s, _, addr := start(t, temp(Point{Deadband: 1, MinIntervalMs: int(iv / time.Millisecond)}))
	c := dial(t, addr)
	time.Sleep(iv)
	got := make(chan []heard)
	go func() { got <- listen(t, c, "1/2/3", iv+300*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	for _, v := range []float64{25, 30, 25.5} { // 25 at once; 30 waits, then 25.5 is the newest: inside the deadband
		s.SetValues([]northbound.Value{{ID: "t1", V: v, Q: 192}})
		time.Sleep(20 * time.Millisecond)
	}
	if v := values(<-got); !same(v, []float64{25}) {
		t.Fatalf("sent %v, want [25]", v)
	}
	go func() { got <- listen(t, c, "1/2/3", iv+300*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "t1", V: 27.0, Q: 192}})
	if v := values(<-got); !same(v, []float64{27}) {
		t.Fatalf("sent %v, want [27]", v)
	}
}

// Without either, every change of the bytes is sent, as before (21.5 is carried in steps of 0.02 by DPT 9).
func TestLimits_NoneSendsEveryChange(t *testing.T) {
	s, _, addr := start(t, temp(Point{}))
	c := dial(t, addr)
	got := make(chan []heard)
	go func() { got <- listen(t, c, "1/2/3", 400*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	for _, v := range []float64{21.52, 21.54, 21.56, 21.5} {
		s.SetValues([]northbound.Value{{ID: "t1", V: v, Q: 192}})
		time.Sleep(40 * time.Millisecond)
	}
	if v := values(<-got); !same(v, []float64{21.52, 21.54, 21.56, 21.5}) {
		t.Fatalf("sent %v", v)
	}
}

// A client's write the group object takes is the bus's value: the deadband measures from it.
func TestLimits_ClientWriteIsTheBusValue(t *testing.T) {
	pt := Point{Deadband: 1, Writable: true}
	s, _, addr := start(t, temp(pt))
	c := dial(t, addr)
	if err := groupWrite(t, c, "1/2/3", "9.001", 30.0); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "t1", V: 30.0, Q: 192}}) // core's value after the write
	got := make(chan []heard)
	go func() { got <- listen(t, c, "1/2/3", 400*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "t1", V: 21.5, Q: 192}}) // the program sets it back: 8.5 from the bus's
	if v := values(<-got); !same(v, []float64{21.5}) {
		t.Fatalf("sent %v, want [21.5]", v)
	}
}

func TestLimits_Refused(t *testing.T) {
	for name, c := range map[string]struct {
		pt   Point
		want string
	}{
		"bool":     {Point{TagID: "x", Path: "x", DataType: "bool", Address: "1/2/3:DPT_Switch", Deadband: 1}, "not one"},
		"text":     {Point{TagID: "x", Path: "x", DataType: "string", Address: "1/2/3:DPT_String_ASCII", Deadband: 1}, "not one"},
		"enum":     {Point{TagID: "x", Path: "x", DataType: "int", Address: "1/2/3:DPT_HVACMode", Deadband: 1}, "not one"},
		"negative": {Point{TagID: "x", Path: "x", DataType: "float", Address: "1/2/3:DPT_Value_Temp", Deadband: -1}, "0 or more"},
		"interval": {Point{TagID: "x", Path: "x", DataType: "float", Address: "1/2/3:DPT_Value_Temp", MinIntervalMs: -5}, "minimum interval"},
		"too long": {Point{TagID: "x", Path: "x", DataType: "float", Address: "1/2/3:DPT_Value_Temp", MinIntervalMs: 3_600_001}, "minimum interval"},
		"nan":      {Point{TagID: "x", Path: "x", DataType: "float", Address: "1/2/3:DPT_Value_Temp", Deadband: math.NaN()}, "0 or more"},
	} {
		cfg := baseConfig()
		cfg.Points = []Point{c.pt}
		if _, err := cfg.compile(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	cfg := baseConfig()
	cfg.Points = []Point{
		{TagID: "a", Path: "a", DataType: "int", Address: "1/2/3:DPT_Value_2_Ucount", Deadband: 5},
		{TagID: "b", Path: "b", DataType: "float", Address: "1/2/4:DPT_Scaling", Deadband: 2, MinIntervalMs: 1000},
		{TagID: "c", Path: "c", DataType: "bool", Address: "1/2/5:DPT_Switch", MinIntervalMs: 500},
	}
	if _, err := cfg.compile(); err != nil {
		t.Fatal(err)
	}
}
