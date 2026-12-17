// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// plc-io-timing is the far end of a ModBee PLC's cyclic I/O round trip: the device or the controller the PLC exchanges
// cyclic data with. It changes the value it sends the PLC (a UDINT), and waits until the PLC sends it back: the PLC's
// program copies its input to its output each task cycle. The time from the change to the value seen back is one
// sample. modbee-plc's ide/scripts/io-timing.mts runs it beside the controller and prints the figures.
//
//	-mode pn-device      a PROFINET IO device (the PLC is its controller, protocol profinet-controller), laid out by a
//	                     GSDML file with one module: its submodule's data item 1 (Unsigned32) in and out
//	-mode pn-controller  a PROFINET IO controller (the PLC is the device, profinet-device): output slot 2, input slot 1
//	-mode eip-adapter    an EtherNet/IP adapter (the PLC scans it, ethernetip-scanner): assemblies 100 in, 150 out, 151 config
//	-mode eip-scanner    an EtherNet/IP scanner (the PLC is the adapter, ethernetip-adapter): the same assemblies
//
// The PROFINET ends look at the data every -poll (go-profinet keeps the last frame and says nothing when one arrives);
// the EtherNet/IP ends are told of each packet. One JSON line on stdout: each sample in microseconds, and the figures.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"time"

	ethernetip "github.com/otfabric/go-ethernetip"
	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/client"
	"github.com/otfabric/go-ethernetip/scanner"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/device"
	"github.com/otfabric/go-profinet/gsdml"
	"github.com/otfabric/go-profinet/pnio"

	"github.com/mod-bee/modbee-fabric/protocols/ethernetipserver"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/profinet"
	"github.com/mod-bee/modbee-fabric/protocols/profinetrpc"
	"github.com/mod-bee/modbee-fabric/protocols/profinetserver"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

var (
	mode    = flag.String("mode", "", "pn-device, pn-controller, eip-adapter or eip-scanner")
	iface   = flag.String("iface", "eth0", "PROFINET: the network interface")
	station = flag.String("station", "", "PROFINET: the device's station name (pn-device: this one's; pn-controller: the PLC's)")
	gsdmlF  = flag.String("gsdml", "", "PROFINET: the device's GSDML file")
	dap     = flag.String("dap", "", "pn-device: the device access point (blank: the file's first)")
	slot    = flag.Uint("slot", 4, "pn-device: the slot of the module")
	module  = flag.String("module", "IDM_40", "pn-device: the module plugged (its submodule 1 has an Unsigned32 data item 1 each way)")
	cycleMs = flag.Float64("cycle-ms", 4, "pn-controller: the update time; eip-scanner: the RPI")
	plcHost = flag.String("plc", "", "eip-scanner: the PLC's address")
	samples = flag.Int("samples", 500, "samples to take")
	warmup  = flag.Int("warmup", 20, "round trips first, not counted")
	timeout = flag.Duration("timeout", 5*time.Second, "a round trip longer than this is lost")
	poll    = flag.Duration("poll", 50*time.Microsecond, "PROFINET: how often the data sent back is looked at")
	ready   = flag.Duration("ready", 90*time.Second, "how long to wait for the exchange to start")
	hold    = flag.Duration("hold", 0, "after the samples, the exchange held this long with no change (its cost alone)")
)

// end is one far end: set sends a value to the PLC (in the next frames), back is the newest value the PLC sent and
// when it arrived (wait: a channel told on each arrival, nil for an end that is polled).
type end interface {
	set(k uint32) error
	back() (uint32, time.Time, bool)
	wait() <-chan struct{}
	close()
}

// seen holds what an end that is told of each arrival last got.
type seen struct {
	mu     sync.Mutex
	v      uint32
	at     time.Time
	has    bool
	notify chan struct{}
}

func newSeen() *seen { return &seen{notify: make(chan struct{}, 1)} }

func (s *seen) put(v uint32) {
	now := time.Now()
	s.mu.Lock()
	changed := !s.has || s.v != v
	if changed {
		s.v, s.at, s.has = v, now, true
	}
	s.mu.Unlock()
	if changed {
		select {
		case s.notify <- struct{}{}:
		default:
		}
	}
}

func (s *seen) get() (uint32, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.v, s.at, s.has
}

func main() {
	flag.Parse()
	ctx := context.Background()
	var e end
	var err error
	switch *mode {
	case "pn-device":
		e, err = pnDevice()
	case "pn-controller":
		e, err = pnController(ctx)
	case "eip-adapter":
		e, err = eipAdapter(ctx)
	case "eip-scanner":
		e, err = eipScanner(ctx)
	default:
		err = fmt.Errorf("-mode: pn-device, pn-controller, eip-adapter or eip-scanner")
	}
	if err != nil {
		fail(err)
	}
	defer e.close()
	if err := run(e); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "plc-io-timing:", err)
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": err.Error()})
	os.Exit(1)
}

// roundTrip changes the value and waits for it to come back: the time it took, or false when it did not within the
// timeout.
func roundTrip(e end, k uint32) (time.Duration, bool, error) {
	began := time.Now()
	if err := e.set(k); err != nil {
		return 0, false, err
	}
	deadline := time.NewTimer(*timeout)
	defer deadline.Stop()
	w := e.wait()
	for {
		if v, at, ok := e.back(); ok && v == k {
			if w == nil {
				at = time.Now()
			}
			return at.Sub(began), true, nil
		}
		if w != nil {
			select {
			case <-w:
			case <-deadline.C:
				return 0, false, nil
			}
			continue
		}
		select {
		case <-deadline.C:
			return 0, false, nil
		default:
		}
		time.Sleep(*poll)
	}
}

func run(e end) error {
	// the exchange running and the PLC's program copying: a first value comes back
	k := rand.Uint32()&0x7FFFFFFF | 1
	end := time.Now().Add(*ready)
	for {
		_, ok, err := roundTrip(e, k)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("no value came back within %s", *ready)
		}
		k++
	}
	var us []float64
	lost, failed := 0, 0
	firstErr := ""
	cycle := time.Duration(*cycleMs * float64(time.Millisecond))
	fmt.Fprintln(os.Stderr, "measuring")
	began := time.Now()
	for i := 0; i < *warmup+*samples; i++ {
		k++
		d, ok, err := roundTrip(e, k)
		if err != nil {
			// the exchange stopped (a PROFINET AR whose watchdog ran out): the sample is lost, the exchange restarts
			// by itself
			if failed++; failed == 1 {
				firstErr = err.Error()
			}
			fmt.Fprintln(os.Stderr, "plc-io-timing:", err)
			if failed > 50 {
				return fmt.Errorf("the exchange failed %d times: %s", failed, firstErr)
			}
			ok = false
			time.Sleep(200 * time.Millisecond)
		}
		if i >= *warmup {
			if ok {
				us = append(us, float64(d.Nanoseconds())/1e3)
			} else {
				lost++
			}
		}
		// the next change at another point of the cycles
		time.Sleep(time.Duration(rand.Int64N(int64(2*cycle) + 1)))
	}
	out := map[string]any{"ok": true, "mode": *mode, "cycleMs": *cycleMs, "samples": len(us), "lost": lost, "seconds": time.Since(began).Seconds(),
		"pollUs": float64(poll.Nanoseconds()) / 1e3, "failed": failed, "firstError": firstErr}
	for k, v := range figures(us) {
		out[k] = v
	}
	out["us"] = us
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		return err
	}
	if *hold > 0 {
		fmt.Fprintln(os.Stderr, "holding")
		time.Sleep(*hold)
	}
	return nil
}

// figures: min, median, p99, max and mean of the samples (microseconds).
func figures(us []float64) map[string]float64 {
	if len(us) == 0 {
		return map[string]float64{}
	}
	s := slices.Clone(us)
	slices.Sort(s)
	at := func(q float64) float64 {
		i := int(q*float64(len(s)-1) + 0.5)
		return s[i]
	}
	sum := 0.0
	for _, v := range s {
		sum += v
	}
	return map[string]float64{"minUs": s[0], "medianUs": at(0.5), "p99Us": at(0.99), "maxUs": s[len(s)-1], "meanUs": sum / float64(len(s))}
}

// ------------------------------------------------------------------ PROFINET IO device (the PLC its controller)

type pnDev struct {
	dev     *device.Device
	slot    uint16
	inLen   int
	outLen  int
	release func()
}

func pnDevice() (end, error) {
	raw, err := os.ReadFile(*gsdmlF)
	if err != nil {
		return nil, err
	}
	doc, err := gsdml.ParseBytes(raw)
	if err != nil {
		return nil, err
	}
	conf, err := gsdml.NewConfiguration(doc, *dap)
	if err != nil {
		return nil, err
	}
	if err := conf.Plug(uint16(*slot), *module); err != nil {
		return nil, err
	}
	m, err := conf.Resolve()
	if err != nil {
		return nil, err
	}
	port, err := profinetserver.OpenInterface(*iface)
	if err != nil {
		return nil, err
	}
	ep := &profinetrpc.Endpoint{Mux: port.Mux, Addr: port.IP.Addr, Mask: port.IP.Mask, Listen: profinetrpc.ListenPacketFunc(port.Listen), Role: profinetrpc.Device}
	d, err := device.New(device.Config{Model: m, Mux: port.Mux, StationName: *station, IP: port.IP, ListenPacket: ep.ListenPacket,
		ApplyIP: func(dcp.IPSuite, bool) error { return errors.New("the address is the container's") }})
	if err != nil {
		port.Close()
		return nil, err
	}
	p := &pnDev{dev: d, slot: uint16(*slot), release: port.Close}
	for _, sl := range m.Slots {
		if sl.Number != p.slot {
			continue
		}
		for _, sub := range sl.Module.Submodules {
			if sub.Subslot == 1 {
				p.inLen, p.outLen = int(sub.InputLen), int(sub.OutputLen)
			}
		}
	}
	if p.inLen < 8 || p.outLen < 8 {
		p.close()
		return nil, fmt.Errorf("slot %d subslot 1: %d octets in, %d out (8 each way wanted: a data item 1 of 4 octets at 4)", p.slot, p.inLen, p.outLen)
	}
	return p, nil
}

func (p *pnDev) set(k uint32) error {
	b := make([]byte, p.inLen)
	binary.BigEndian.PutUint32(b[4:], k)
	return p.dev.SetInput(p.slot, 1, b, pnio.IOxSGood)
}

func (p *pnDev) back() (uint32, time.Time, bool) {
	data, iops, ok := p.dev.Output(p.slot, 1)
	if !ok || len(data) < 8 || iops&pnio.IOxSGood == 0 {
		return 0, time.Time{}, false
	}
	return binary.BigEndian.Uint32(data[4:8]), time.Time{}, true
}

func (p *pnDev) wait() <-chan struct{} { return nil }
func (p *pnDev) close()                { _ = p.dev.Close(); p.release() }

// ------------------------------------------------------------------ PROFINET IO controller (the PLC the device)

type pnCtl struct {
	conn    drv.Conn
	out, in *pb.Item
}

func pnController(ctx context.Context) (end, error) {
	raw, err := os.ReadFile(*gsdmlF)
	if err != nil {
		return nil, err
	}
	cfg, _ := json.Marshal(map[string]any{"interface": *iface, "stationName": *station, "gsdml": string(raw), "updateTimeMs": int(*cycleMs),
		"connectTimeoutMs": int(ready.Milliseconds())})
	c, err := profinet.New().Dial(ctx, string(cfg))
	if err != nil {
		return nil, err
	}
	return &pnCtl{conn: c, out: &pb.Item{ItemId: 1, Address: "2.1/out/0", WireType: pb.WireType_UINT32, BitIndex: -1, Count: 1},
		in: &pb.Item{ItemId: 2, Address: "1.1/in/0", WireType: pb.WireType_UINT32, BitIndex: -1, Count: 1}}, nil
}

func (p *pnCtl) set(k uint32) error {
	res, err := p.conn.Write(context.Background(), []*pb.WriteItem{{Item: p.out, Value: drv.ToValue(1, uint64(k), time.Now().UnixMilli())}})
	if err != nil {
		return err
	}
	if len(res) != 1 || !res[0].GetOk() {
		return fmt.Errorf("the output was not set: %v", res)
	}
	return nil
}

func (p *pnCtl) back() (uint32, time.Time, bool) {
	vals, err := p.conn.Read(context.Background(), []*pb.Item{p.in})
	if err != nil || len(vals) != 1 || vals[0].GetQuality() != drv.QualityGood {
		return 0, time.Time{}, false
	}
	return uint32(vals[0].GetU() | uint64(vals[0].GetI())), time.Time{}, true
}

func (p *pnCtl) wait() <-chan struct{} { return nil }
func (p *pnCtl) close()                { _ = p.conn.Close() }

// ------------------------------------------------------------------ EtherNet/IP adapter (the PLC its scanner)

type eipAd struct {
	srv    *ethernetipserver.Server
	cancel context.CancelFunc
	s      *seen
}

type adWriter struct{ s *seen }

func (w adWriter) Write(_ context.Context, tagID string, v any, _ string) (*northbound.Value, cip.GeneralStatus, error) {
	if tagID == "Out" {
		w.s.put(uint32(toU(v)))
	}
	return nil, ethernetipserver.StatusOK, nil
}

func toU(v any) uint64 {
	switch x := v.(type) {
	case uint64:
		return x
	case int64:
		return uint64(x)
	case uint32:
		return uint64(x)
	case int32:
		return uint64(x)
	case int:
		return uint64(x)
	case float64:
		return uint64(x)
	}
	return 0
}

func eipAdapter(ctx context.Context) (end, error) {
	s := newSeen()
	srv := ethernetipserver.New(adWriter{s}, "", func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) })
	pt := func(id string, w bool) ethernetipserver.IOPoint {
		return ethernetipserver.IOPoint{TagID: id, Offset: 0, Bit: -1, WireType: "uint32", Writable: w, Path: id, DataType: "int"}
	}
	err := srv.SetConfig(ethernetipserver.Config{Version: 1, MaxSessions: 8, MaxConnections: 8, IdleSeconds: 120, RPIMinMs: 1, RPIMaxMs: 10000,
		RunIdleOutputs: true, Security: "none",
		Identity: ethernetipserver.Identity{VendorID: 0xFFFF, DeviceType: 12, ProductCode: 1, Major: 1, SerialNumber: 1, ProductName: "io-timing"},
		Assemblies: []ethernetipserver.Assembly{{Instance: 100, Kind: "input", Size: 4, Points: []ethernetipserver.IOPoint{pt("In", false)}},
			{Instance: 150, Kind: "output", Size: 4, Points: []ethernetipserver.IOPoint{pt("Out", true)}}, {Instance: 151, Kind: "config"}}})
	if err != nil {
		return nil, err
	}
	sctx, cancel := context.WithCancel(ctx)
	if err := srv.Start(sctx, 44818, 2222); err != nil {
		cancel()
		return nil, err
	}
	return &eipAd{srv: srv, cancel: cancel, s: s}, nil
}

func (a *eipAd) set(k uint32) error {
	a.srv.SetValues([]northbound.Value{{ID: "In", V: uint64(k), Q: 192, T: time.Now().UnixMilli()}})
	return nil
}

func (a *eipAd) back() (uint32, time.Time, bool) { return a.s.get() }
func (a *eipAd) wait() <-chan struct{}           { return a.s.notify }
func (a *eipAd) close()                          { a.srv.Stop(); a.cancel() }

// ------------------------------------------------------------------ EtherNet/IP scanner (the PLC the adapter)

type eipSc struct {
	cl *client.Client
	sc *scanner.Scanner
	io *scanner.IO
	s  *seen
}

func eipScanner(ctx context.Context) (end, error) {
	dctx, cancel := context.WithTimeout(ctx, *ready)
	defer cancel()
	var cl *client.Client
	var err error
	for {
		if cl, err = client.Dial(dctx, *plcHost+":44818"); err == nil || dctx.Err() != nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return nil, err
	}
	sc, err := scanner.New(cl)
	if err != nil {
		return nil, err
	}
	s := newSeen()
	rpi := time.Duration(*cycleMs * float64(time.Millisecond))
	io, err := sc.Open(dctx, scanner.IOConfig{ConfigInstance: 151, OutputInstance: 150, InputInstance: 100, OutputSize: 4, InputSize: 4, RPI: rpi,
		Output: make([]byte, 4), Reconnect: &scanner.Reconnect{},
		OnInput: func(data []byte, _ bool, _ uint64) {
			if len(data) >= 4 {
				s.put(binary.LittleEndian.Uint32(data))
			}
		}})
	if err != nil {
		return nil, err
	}
	return &eipSc{cl: cl, sc: sc, io: io, s: s}, nil
}

func (e *eipSc) set(k uint32) error {
	if e.io.State() != ethernetip.StateConnected {
		return nil // the round trip is lost; the connection reopens by itself
	}
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, k)
	return e.io.SetOutput(b)
}

func (e *eipSc) back() (uint32, time.Time, bool) { return e.s.get() }
func (e *eipSc) wait() <-chan struct{}           { return e.s.notify }
func (e *eipSc) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = e.io.Close(ctx)
	_ = e.sc.Close(ctx)
	_ = e.cl.Close()
}
