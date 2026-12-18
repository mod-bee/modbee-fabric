// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	ethernetip "github.com/otfabric/go-ethernetip"
	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/client"
	"github.com/otfabric/go-ethernetip/implicit"
	"github.com/otfabric/go-ethernetip/scanner"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/ethernetipio"
)

// The gateway as a scanner: one implicit I/O connection (Class 1, or Class 0) to an adapter's assemblies, its input
// (T->O) arriving every packet interval, its output (O->T) sent every interval from what the points last wrote. An
// exclusive owner sends outputs; an input-only connection a heartbeat; a listen-only one rides on another scanner's
// multicast inputs. The connection reopens by itself after a timeout, with backoff.

// IOConfig is the I/O connection's part of the config bag.
type IOConfig struct {
	// IO is "none" (or empty), "exclusive-owner", "input-only" or "listen-only".
	IO             string `json:"io"`
	InputInstance  int    `json:"inputInstance"`
	InputSize      int    `json:"inputSize"`
	OutputInstance int    `json:"outputInstance"`
	OutputSize     int    `json:"outputSize"`
	ConfigInstance int    `json:"configInstance"`
	// ConfigData is the configuration data sent in the connection path, as hex octets.
	ConfigData string `json:"configData"`
	// RpiMs is the requested packet interval of both directions; OutputRpiMs and InputRpiMs replace it per direction.
	RpiMs       float64 `json:"rpiMs"`
	OutputRpiMs float64 `json:"outputRpiMs"`
	InputRpiMs  float64 `json:"inputRpiMs"`
	Multicast   bool    `json:"multicast"`
	// Transport is "class1" (the default: data with a sequence count) or "class0".
	Transport string `json:"transport"`
	// OutputFormat is "run-idle" (the default: a 32-bit run/idle header) or "modeless"; InputFormat "modeless" (the
	// default) or "run-idle".
	OutputFormat string `json:"outputFormat"`
	InputFormat  string `json:"inputFormat"`
	// TimeoutMultiplier: the connection times out after RPI × 4 << n (0–7).
	TimeoutMultiplier int  `json:"timeoutMultiplier"`
	StartIdle         bool `json:"startIdle"`
	// ElectronicKey is the device the connection is for — vendor/device type/product code/major.minor — matched
	// exactly or (Keying "compatible") by a device that emulates it.
	ElectronicKey string `json:"electronicKey"`
	Keying        string `json:"keying"`
	// EDSConnection is the ConnectionN of the EDS the I/O connection is; 0: the first of its kind.
	EDSConnection int `json:"edsConnection"`
}

var keyText = regexp.MustCompile(`^(\d{1,5})/(\d{1,5})/(\d{1,5})/(\d{1,3})\.(\d{1,3})$`)

// scanner is the I/O connection the config asks for, nil for none.
func (c IOConfig) scanner() (*scanner.IOConfig, error) {
	kind := c.IO
	switch kind {
	case "", "none":
		return nil, nil
	case "exclusive-owner", "input-only", "listen-only":
	default:
		return nil, fmt.Errorf("%q is not an I/O connection (exclusive-owner, input-only or listen-only)", kind)
	}
	inst := func(n int, what string) (uint32, error) {
		if n < 0 || n > 0xFFFF {
			return 0, fmt.Errorf("the %s assembly instance is 1 to 65535", what)
		}
		return uint32(n), nil
	}
	in, err := inst(c.InputInstance, "input")
	if err != nil {
		return nil, err
	}
	out, err := inst(c.OutputInstance, "output")
	if err != nil {
		return nil, err
	}
	cfgInst, err := inst(c.ConfigInstance, "configuration")
	if err != nil {
		return nil, err
	}
	if in == 0 || out == 0 {
		return nil, fmt.Errorf("an I/O connection names its input and output (or heartbeat) assembly instances")
	}
	if c.InputSize < 0 || c.InputSize > maxOffset || c.OutputSize < 0 || c.OutputSize > maxOffset {
		return nil, fmt.Errorf("an assembly holds 0 to %d octets", maxOffset)
	}
	ms := func(f float64) time.Duration { return time.Duration(f * float64(time.Millisecond)) }
	s := scanner.IOConfig{
		ConfigInstance: cfgInst, OutputInstance: out, InputInstance: in, InputSize: c.InputSize, OutputSize: c.OutputSize,
		RPI: ms(c.RpiMs), OTRPI: ms(c.OutputRpiMs), TORPI: ms(c.InputRpiMs), Multicast: c.Multicast,
		Idle: c.StartIdle, Reconnect: &scanner.Reconnect{},
	}
	if s.RPI <= 0 {
		s.RPI = 100 * time.Millisecond
	}
	if kind != "exclusive-owner" {
		s.OutputSize = 0
	}
	if kind == "listen-only" {
		s.Multicast = true
	}
	if c.TimeoutMultiplier < 0 || c.TimeoutMultiplier > 7 {
		return nil, fmt.Errorf("the timeout multiplier is 0 to 7")
	}
	s.TimeoutMultiplier = uint8(c.TimeoutMultiplier)
	if d := strings.ReplaceAll(strings.TrimSpace(c.ConfigData), " ", ""); d != "" {
		if s.ConfigData, err = hex.DecodeString(d); err != nil {
			return nil, fmt.Errorf("the configuration data is hex octets (01 0a ff): %w", err)
		}
	}
	switch c.Transport {
	case "", "class1":
	case "class0":
		s.ClassZero = true
	default:
		return nil, fmt.Errorf("%q is not an I/O transport (class1 or class0)", c.Transport)
	}
	switch c.OutputFormat {
	case "", "run-idle":
	case "modeless":
		f := implicit.FormatModeless
		s.OutputFormat = &f
	default:
		return nil, fmt.Errorf("%q is not an output format (run-idle or modeless)", c.OutputFormat)
	}
	switch c.InputFormat {
	case "", "modeless":
	case "run-idle":
		s.InputFormat = implicit.FormatHeader32
	default:
		return nil, fmt.Errorf("%q is not an input format (modeless or run-idle)", c.InputFormat)
	}
	if k := strings.TrimSpace(c.ElectronicKey); k != "" {
		m := keyText.FindStringSubmatch(k)
		if m == nil {
			return nil, fmt.Errorf("electronic key %q: vendor/device type/product code/major.minor, e.g. 1/12/65001/2.3", k)
		}
		n := make([]int, 5)
		for i := range n {
			n[i], _ = strconv.Atoi(m[i+1])
		}
		if n[0] > 0xFFFF || n[1] > 0xFFFF || n[2] > 0xFFFF || n[3] > 127 || n[4] > 255 {
			return nil, fmt.Errorf("electronic key %q: numbers out of range", k)
		}
		s.Key = &cip.KeySegment{VendorID: uint16(n[0]), DeviceType: uint16(n[1]), ProductCode: uint16(n[2]), Major: uint8(n[3]), Minor: uint8(n[4]),
			Compatible: c.Keying == "compatible"}
	}
	return &s, nil
}

// ioAddress is where the I/O connections' inputs arrive: port 2222, where targets send them. The gateway's
// EtherNet/IP server uses the port too (ethernetipio shares it).
var ioAddress = ":2222"

// endpoint is the UDP socket all of the driver's I/O connections share.
var endpoint struct {
	sync.Mutex
	ep    *implicit.Endpoint
	users int
}

func shareEndpoint() (*implicit.Endpoint, func(), error) {
	endpoint.Lock()
	defer endpoint.Unlock()
	if endpoint.ep == nil {
		ep, err := ethernetipio.Port{Addr: ioAddress}.Listen()
		if err != nil {
			return nil, nil, fmt.Errorf("the I/O port (UDP %s): %w", strings.TrimPrefix(ioAddress, ":"), err)
		}
		endpoint.ep = ep
	}
	endpoint.users++
	var once sync.Once
	return endpoint.ep, func() {
		once.Do(func() {
			endpoint.Lock()
			defer endpoint.Unlock()
			if endpoint.users--; endpoint.users == 0 {
				_ = endpoint.ep.Close()
				endpoint.ep = nil
			}
		})
	}, nil
}

// ioLink is an open I/O connection: its output image as the points wrote it, and who listens to its inputs.
type ioLink struct {
	sc      *scanner.Scanner
	io      *scanner.IO
	cfg     scanner.IOConfig
	release func()

	mu        sync.Mutex
	out       []byte
	run       bool
	next      int
	listeners map[int]chan struct{}
}

// facing is the interface the gateway reaches host through: where a device's multicast inputs arrive.
func facing(host string) *net.Interface {
	c, err := net.Dial("udp4", net.JoinHostPort(host, "2222"))
	if err != nil {
		return nil
	}
	local := c.LocalAddr().(*net.UDPAddr).IP
	_ = c.Close()
	ifs, _ := net.Interfaces()
	for i := range ifs {
		addrs, _ := ifs[i].Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(local) {
				return &ifs[i]
			}
		}
	}
	return nil
}

func openIO(ctx context.Context, cl *client.Client, host string, cfg scanner.IOConfig) (*ioLink, error) {
	if cfg.Multicast {
		// The endpoint is shared by every device's connection: each joins its group where its device is.
		cfg.MulticastInterface = facing(host)
	}
	ep, release, err := shareEndpoint()
	if err != nil {
		return nil, err
	}
	sc, err := scanner.New(cl, scanner.WithEndpoint(ep))
	if err != nil {
		release()
		return nil, err
	}
	l := &ioLink{sc: sc, release: release, out: make([]byte, cfg.OutputSize), run: !cfg.Idle, listeners: map[int]chan struct{}{}}
	cfg.Output = slices.Clone(l.out)
	cfg.OnInput = func([]byte, bool, uint64) { l.changed() }
	// a state the connection goes to (timed out, connecting again, connected) is reported at once, as an input is: the
	// I/O points are not connected from its timeout on, not from the subscription's next period
	cfg.OnState = func(ethernetip.State, error) { l.changed() }
	l.cfg = cfg
	if l.io, err = sc.Open(ctx, cfg); err != nil {
		_ = sc.Close(ctx)
		release()
		return nil, fmt.Errorf("the I/O connection: %w", err)
	}
	return l, nil
}

// changed tells the listeners that new inputs arrived (without blocking: one pending signal is enough).
func (l *ioLink) changed() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ch := range l.listeners {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (l *ioLink) listen() (chan struct{}, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := make(chan struct{}, 1)
	key := l.next
	l.next++
	l.listeners[key] = ch
	return ch, func() {
		l.mu.Lock()
		delete(l.listeners, key)
		l.mu.Unlock()
	}
}

func (l *ioLink) close(ctx context.Context) {
	_ = l.io.Close(ctx)
	_ = l.sc.Close(ctx)
	l.release()
}

// ioOpen is the I/O connection, opened now when it is not yet. A device that refuses it (another scanner owns its
// outputs) leaves the I/O points not connected; the next read asks again.
func (c *conn) ioOpen(ctx context.Context) (*ioLink, error) {
	c.ioMu.Lock()
	defer c.ioMu.Unlock()
	if c.io != nil {
		return c.io, nil
	}
	if c.ioCfg == nil {
		return nil, refuse("the connection has no I/O connection")
	}
	select {
	case <-c.closed:
		return nil, refuse("the connection is closed")
	default:
	}
	l, err := openIO(ctx, c.cl, strings.TrimSpace(c.cfg.Host), *c.ioCfg)
	if err != nil {
		c.ioErr = err
		return nil, err
	}
	c.io, c.ioErr = l, nil
	close(c.ioOpened)
	l.firstInput(ctx)
	return l, nil
}

// firstInput waits, for a few packet intervals at most, for the inputs the device sends once the connection is open:
// a point read as the connection opens reads them, not "not connected".
func (l *ioLink) firstInput(ctx context.Context) {
	arrived, stop := l.listen() // OnInput's signal: no polling of the image
	defer stop()
	deadline := time.NewTimer(max(4*l.io.Info().TORPI, time.Second))
	defer deadline.Stop()
	for {
		if _, _, at := l.io.Input(); !at.IsZero() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-arrived:
		}
	}
}

// describeIO is the I/O connection as Test reports it.
func (c *conn) describeIO() []drv.Words {
	c.ioMu.Lock()
	l, err := c.io, c.ioErr
	c.ioMu.Unlock()
	switch {
	case l != nil:
		return l.describe()
	case err != nil:
		return []drv.Words{drv.Say("I/O connection {output} → {input} not open: {error}", "output", c.ioCfg.OutputInstance, "input", c.ioCfg.InputInstance, "error", err.Error())}
	}
	return []drv.Words{drv.Say("I/O connection {output} → {input} (opened by the first I/O point)", "output", c.ioCfg.OutputInstance, "input", c.ioCfg.InputInstance)}
}

// describe is the connection as Test reports it: its kind and state, its packet intervals, and the multicast group its
// inputs come by.
func (l *ioLink) describe() []drv.Words {
	info := l.io.Info()
	v := []any{"output", l.cfg.OutputInstance, "input", l.cfg.InputInstance, "in", info.TORPI, "out", info.OTRPI}
	var w drv.Words
	switch st := l.io.State(); {
	case l.cfg.ClassZero && st == ethernetip.StateConnected:
		w = drv.Say("Class 0 I/O connection {output} → {input} (connected, packets every {in} in, {out} out)", v...)
	case l.cfg.ClassZero && st == ethernetip.StateConnecting:
		w = drv.Say("Class 0 I/O connection {output} → {input} (connecting, packets every {in} in, {out} out)", v...)
	case l.cfg.ClassZero && st == ethernetip.StateTimedOut:
		w = drv.Say("Class 0 I/O connection {output} → {input} (timed out, packets every {in} in, {out} out)", v...)
	case l.cfg.ClassZero:
		w = drv.Say("Class 0 I/O connection {output} → {input} (disconnected, packets every {in} in, {out} out)", v...)
	case st == ethernetip.StateConnected:
		w = drv.Say("I/O connection {output} → {input} (connected, packets every {in} in, {out} out)", v...)
	case st == ethernetip.StateConnecting:
		w = drv.Say("I/O connection {output} → {input} (connecting, packets every {in} in, {out} out)", v...)
	case st == ethernetip.StateTimedOut:
		w = drv.Say("I/O connection {output} → {input} (timed out, packets every {in} in, {out} out)", v...)
	default:
		w = drv.Say("I/O connection {output} → {input} (disconnected, packets every {in} in, {out} out)", v...)
	}
	parts := []drv.Words{w}
	if info.Group.IsValid() {
		parts = append(parts, drv.Say("inputs by multicast {group}", "group", info.Group))
	}
	return parts
}

// ioValue is an I/O point as the images hold it now: not connected while the connection is not.
func (c *conn) ioValue(ctx context.Context, it *pb.Item, p point) *pb.Value {
	now := time.Now().UnixMilli()
	l, err := c.ioOpen(ctx)
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityNotConnected, now)
	}
	if l.io.State() != ethernetip.StateConnected {
		return drv.Bad(it.GetItemId(), drv.QualityNotConnected, now)
	}
	var data []byte
	var run bool
	ts := now
	if p.output {
		l.mu.Lock()
		data, run = slices.Clone(l.out), l.run
		l.mu.Unlock()
	} else {
		var at time.Time
		data, run, at = l.io.Input()
		if at.IsZero() {
			// Connected, and no input has arrived yet.
			return drv.Bad(it.GetItemId(), drv.QualityNotConnected, now)
		}
		ts = at.UnixMilli()
	}
	v, err := imageValue(p, data, run)
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, ts)
	}
	return drv.ToValue(it.GetItemId(), v, ts)
}

// imageValue is a point of an image (or its run flag).
func imageValue(p point, data []byte, run bool) (any, error) {
	switch {
	case p.run:
		if p.wire == pb.WireType_BOOL {
			return run, nil
		}
		return map[bool]int64{true: 1}[run], nil
	case p.bit >= 0:
		at := p.offset + p.bit/8
		if at >= len(data) {
			return nil, fmt.Errorf("the image has %d octets", len(data))
		}
		on := data[at]>>(p.bit%8)&1 == 1
		if p.wire == pb.WireType_BOOL {
			return on, nil
		}
		return map[bool]int64{true: 1}[on], nil
	}
	if p.offset > len(data) {
		return nil, fmt.Errorf("the image has %d octets", len(data))
	}
	return elements(p.wire, data[p.offset:], p.count)
}

// writeIO changes the output image (sent from the next packet on), or the run/idle flag the outputs carry.
func (c *conn) writeIO(ctx context.Context, p point, v any) error {
	if !p.output {
		return refuse("the input image is the device's: it is read, not written")
	}
	l, err := c.ioOpen(ctx)
	if err != nil {
		return problem{fmt.Errorf("the I/O connection: %w", err)}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if p.run {
		on, err := drv.Truthy(v)
		if err != nil {
			return problem{err}
		}
		l.io.SetRun(on)
		l.run = on
		return nil
	}
	next := slices.Clone(l.out)
	if p.bit >= 0 {
		on, err := drv.Truthy(v)
		if err != nil {
			return problem{err}
		}
		at := p.offset + p.bit/8
		if at >= len(next) {
			return refuse("the output image has %d octets", len(next))
		}
		if on {
			next[at] |= 1 << (p.bit % 8)
		} else {
			next[at] &^= 1 << (p.bit % 8)
		}
	} else {
		b, err := encodeElements(p.wire, v, p.count)
		if err != nil {
			return problem{err}
		}
		if p.offset+len(b) > len(next) {
			return refuse("the output image has %d octets: %d at %d do not fit", len(next), len(b), p.offset)
		}
		copy(next[p.offset:], b)
	}
	if err := l.io.SetOutput(next); err != nil {
		return err
	}
	l.out = next
	return nil
}

// ioConn is a connection with an I/O connection: its points are reported as the inputs arrive (the rest read every
// period), and it says when the I/O connection has ended for good.
type ioConn struct{ *conn }

// Cyclic: each report goes on at once (drv.Cyclic), so that an input packet's data reaches the core with the packet.
func (c *ioConn) Cyclic() bool { return true }

// ioImage is what the I/O points read now, as one string (the connection's state, the input image and its run flag,
// the output image and its run flag): the same string, the same values.
func (c *conn) ioImage() string {
	c.ioMu.Lock()
	l := c.io
	c.ioMu.Unlock()
	if l == nil {
		return ""
	}
	in, run, at := l.io.Input()
	l.mu.Lock()
	out, outRun := string(l.out), l.run
	l.mu.Unlock()
	return fmt.Sprint(l.io.State(), at.IsZero(), run, outRun, len(in), string(in), out)
}

func (c *ioConn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	type ioPoint struct {
		it *pb.Item
		p  point
	}
	var pushed []ioPoint
	var polled []*pb.Item
	for _, it := range items {
		if p, err := parse(it); err == nil && p.kind == kindIO {
			pushed = append(pushed, ioPoint{it, p})
		} else {
			polled = append(polled, it)
		}
	}
	stop := make(chan struct{})
	var ch chan struct{} // nil, never ready, until the I/O connection is open
	unlisten := func() {}
	var mu sync.Mutex
	last, sent := "", false
	// push reports the I/O points: when an input packet arrived only if the images changed (most packets carry the
	// same data), every period whatever they are (the host sends only what changed; the period also reports the
	// connection's state).
	push := func(always bool) {
		if len(pushed) == 0 {
			return
		}
		mu.Lock()
		if ch == nil {
			if l, err := c.ioOpen(ctx); err == nil {
				ch, unlisten = l.listen()
			}
		}
		mu.Unlock()
		img := c.ioImage()
		if !always && sent && img == last {
			return
		}
		last, sent = img, true
		vals := make([]*pb.Value, len(pushed))
		for i, x := range pushed {
			vals[i] = c.ioValue(ctx, x.it, x.p)
		}
		report(vals)
	}
	listening := func() chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		return ch
	}
	period := max(time.Duration(periodMs)*time.Millisecond, 50*time.Millisecond)
	poll := func() bool {
		if len(polled) == 0 {
			return true
		}
		rctx, cancel := context.WithTimeout(ctx, max(3*period, 5*time.Second))
		defer cancel()
		vals, err := c.Read(rctx, polled)
		if err != nil {
			return false // the connection failed: the host redials, and subscribes again
		}
		report(vals)
		return true
	}
	// the I/O points and the others each on a goroutine of their own: an explicit read does not hold up an input
	go func() {
		tick := time.NewTicker(period)
		defer tick.Stop()
		push(true)
		for {
			select {
			case <-stop:
				return
			case <-listening():
				push(false)
			case <-tick.C:
				push(true)
			}
		}
	}()
	go func() {
		tick := time.NewTicker(period)
		defer tick.Stop()
		for poll() {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			mu.Lock()
			unlisten()
			mu.Unlock()
		})
	}, nil
}

// Failed yields when the opened I/O connection has ended and will not reopen.
func (c *ioConn) Failed() <-chan error {
	ch := make(chan error, 1)
	go func() {
		select {
		case <-c.closed:
			return
		case <-c.ioOpened:
		}
		c.ioMu.Lock()
		l := c.io
		c.ioMu.Unlock()
		<-l.io.Done()
		err := l.io.Err()
		if err == nil {
			err = fmt.Errorf("the I/O connection ended")
		}
		ch <- err
	}()
	return ch
}
