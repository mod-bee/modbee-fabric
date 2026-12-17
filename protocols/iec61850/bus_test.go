// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-iec61850/l2"
	"github.com/otfabric/go-iec61850/rsession"
	"github.com/otfabric/go-iec61850/scl"
	"github.com/otfabric/go-iec61850/sv"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// onHub opens the subscriber's side of an in-memory Ethernet segment instead of an interface.
func onHub(h *l2.Hub) opener {
	return func(busConfig, rsession.SessionID, uint16, []l2.MAC) (l2.Transport, error) {
		return h.NewPort(l2.MAC{0x02, 0, 0, 0, 0, 9}), nil
	}
}

func demoDoc(t *testing.T) *scl.SCL {
	t.Helper()
	doc, err := scl.Parse(bytes.NewReader(demoICD))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal(what)
}

// GOOSE: the members of gcb01 read from the last message (named by the SCL file), a new state is reported, and a
// publisher that stops reads as not connected once its timeAllowedToLive has passed.
func TestGOOSESubscriber(t *testing.T) {
	hub := goose.NewHub()
	cb, err := goose.ControlBlockFromSCL(demoDoc(t), "DemoIED", "LD1", "gcb01")
	if err != nil {
		t.Fatal(err)
	}
	pcfg, err := cb.PublisherConfig()
	if err != nil {
		t.Fatal(err)
	}
	port := hub.NewPort(goose.MAC{0x02, 0, 0, 0, 0, 1})
	pcfg.Src, pcfg.MaxTime, pcfg.TimeAllowedToLive = port.HardwareAddr(), 100*time.Millisecond, 300*time.Millisecond
	pub, err := goose.NewPublisher(port, pcfg)
	if err != nil {
		t.Fatal(err)
	}
	pctx, stopPub := context.WithCancel(context.Background())
	go func() { _ = pub.Run(pctx) }()

	cfg, _ := json.Marshal(map[string]any{"interface": "eth0", "scl": string(demoICD)})
	c, err := (&GOOSE{open: onHub(hub)}).Dial(context.Background(), string(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ref := cb.GocbRef
	ind1 := item(1, ref+"#0", pb.WireType_BOOL, `{"qualityMember":"1"}`)
	st := item(2, ref+"#stNum", pb.WireType_UINT32, "")
	var mu sync.Mutex
	var last *pb.Value
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{ind1, st}, 1000, func(vals []*pb.Value) {
		for _, v := range vals {
			if v.GetItemId() == 1 {
				mu.Lock()
				last = v
				mu.Unlock()
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	waitFor(t, "the first message", func() bool { v := read(t, c, ind1); return v.GetQuality() == drv.QualityGood && !v.GetB() })
	vals := cb.DefaultValues()
	vals[0] = mms.NewBoolean(true)
	if err := pub.Publish(vals); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new state reported", func() bool { mu.Lock(); defer mu.Unlock(); return last != nil && last.GetB() })
	if v := read(t, c, st); v.GetU() < 2 {
		t.Fatalf("stNum %v after a state change", v)
	}
	stopPub()
	waitFor(t, "the timeout", func() bool { return read(t, c, ind1).GetQuality() == drv.QualityNotConnected })

	var nodes []string
	_ = c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{From: ref}, func(n *pb.BrowseNode) error {
		nodes = append(nodes, n.GetAddress()+" "+n.GetName())
		return nil
	})
	if !strings.Contains(strings.Join(nodes, "\n"), ref+"#0 LD1/GGIO1.Ind1.stVal") {
		t.Fatalf("browse %s: %v", ref, nodes)
	}
}

// Sampled Values: a 9-2LE stream's channels read as their RMS over a period, and the stream's state.
func TestSVSubscriber(t *testing.T) {
	hub := sv.NewHub()
	cb, err := sv.ControlBlockFromSCL(demoDoc(t), "DemoIED", "LD1", "MSVCB01")
	if err != nil {
		t.Fatal(err)
	}
	pcfg, err := cb.PublisherConfig()
	if err != nil {
		t.Fatal(err)
	}
	port := hub.NewPort(sv.MAC{0x02, 0, 0, 0, 0, 1})
	pcfg.Src = port.HardwareAddr()
	pcfg.Source = func(info sv.SampleInfo, dst []byte) []byte {
		wt := 2 * math.Pi * 50 * float64(info.Index) / 4000
		var s sv.LESample
		s.Current[0].Value = sv.AmpsCount(100 * math.Sqrt2 * math.Sin(wt))
		s.Voltage[0].Value = sv.VoltsCount(230 * math.Sqrt2 * math.Sin(wt))
		return s.Append(dst)
	}
	pub, err := sv.NewPublisher(port, pcfg)
	if err != nil {
		t.Fatal(err)
	}
	pctx, stopPub := context.WithCancel(context.Background())
	defer stopPub()
	go func() { _ = pub.Run(pctx) }()

	cfg, _ := json.Marshal(map[string]any{"interface": "eth0", "streamTimeoutMs": 500})
	c, err := (&SV{open: onHub(hub)}).Dial(context.Background(), string(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ia := item(1, "DemoMU01#IA", pb.WireType_FLOAT64, "")
	va := item(2, "DemoMU01#VA", pb.WireType_FLOAT64, `{"value":"peak"}`)
	waitFor(t, "a full period", func() bool { return math.Abs(read(t, c, ia).GetD()-100) < 2 })
	if v := read(t, c, va).GetD(); math.Abs(v-230*math.Sqrt2) > 5 {
		t.Fatalf("VA peak %v, want %v", v, 230*math.Sqrt2)
	}
	if v := read(t, c, item(4, "DemoMU01#rate", pb.WireType_FLOAT64, "")).GetD(); v < 3000 || v > 5000 {
		t.Fatalf("rate %v samples/s, want about 4000", v)
	}
	if v := read(t, c, item(3, "DemoMU01#status", pb.WireType_STRING, "")); v.GetS() != "ok" {
		t.Fatalf("status %v", v)
	}
	stopPub()
	waitFor(t, "the stream's timeout", func() bool { return read(t, c, ia).GetQuality() == drv.QualityNotConnected })
}

// R-GOOSE: two connections on one UDP port (a browse beside the open link) both hear the signed messages, and a
// message under another key is refused.
func TestRGOOSESharesItsPort(t *testing.T) {
	cb, err := goose.ControlBlockFromSCL(demoDoc(t), "DemoIED", "LD1", "gcb01")
	if err != nil {
		t.Fatal(err)
	}
	key := "6d6f646265652d746573742d6b657931"
	cfg := `{"transport":"udp","listen":"127.0.0.1:18102","keyId":1,"key":"` + key + `","mac":"hmac-sha256-128","silenceMs":3000}`
	material, _ := hex.DecodeString(key)
	ring, _ := rsession.NewKeyRing(rsession.Key{ID: 1, Material: material, MAC: rsession.MACHMACSHA256_128})
	tx, err := rsession.Open(rsession.Config{SI: rsession.SIGOOSE, RemoteAddr: netip.MustParseAddrPort("127.0.0.1:18102"), Keys: ring})
	if err != nil {
		t.Fatal(err)
	}
	pcfg, _ := cb.PublisherConfig()
	pcfg.MaxTime = 100 * time.Millisecond
	pub, err := goose.NewPublisher(tx, pcfg)
	if err != nil {
		t.Fatal(err)
	}
	pctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = pub.Run(pctx) }()
	var conns []drv.Conn
	for i := 0; i < 2; i++ {
		c, err := NewGOOSE().Dial(context.Background(), cfg)
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		defer func() { _ = c.Close() }()
		conns = append(conns, c)
	}
	for i, c := range conns {
		if v := read(t, c, item(1, cb.GocbRef+"#stNum", pb.WireType_UINT32, "")); v.GetU() != 1 || v.GetQuality() != drv.QualityGood {
			t.Fatalf("connection %d read stNum %v", i+1, v)
		}
	}
	other := strings.Replace(cfg, `"keyId":1`, `"keyId":2`, 1)
	if _, err := NewGOOSE().Dial(context.Background(), other); err == nil || !strings.Contains(err.Error(), "other settings") {
		t.Fatalf("a connection with another key on the same port: %v", err)
	}
}
