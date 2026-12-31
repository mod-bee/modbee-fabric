// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/bits"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-serial"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A LINE is one go-modbus client that several gateway connections share: every Modbus RTU device on one serial port
// (or behind one serial server) is its own connection with its own unit id, but the port is opened once — two
// readers on one tty each take the other's answers. Each request names its unit, and the client runs them one at a
// time. A Modbus TCP connection has a line of its own.
type line struct {
	key    string
	tcp    drv.Dialer
	cl     *gomodbus.Client
	refs   int
	shared bool
	// check says what the serial port saw when a request on it failed.
	check *serialtext.LineCheck
	lost  *lost
}

// lost counts the requests on a line that began and were not answered: a write called off with none of them more was still
// waiting for its turn.
type lost struct{ atomic.Int64 }

func (l *lost) OnAttempt(_ uint8, _ gomodbus.FunctionCode, _ int, _ time.Duration, err error) {
	if err != nil && !refused(err) {
		l.Add(1)
	}
}
func (*lost) OnRetryDial(int, time.Duration, error)                      {}
func (*lost) OnRequest(uint8, gomodbus.FunctionCode)                     {}
func (*lost) OnResponse(uint8, gomodbus.FunctionCode, time.Duration)     {}
func (*lost) OnError(uint8, gomodbus.FunctionCode, time.Duration, error) {}
func (*lost) OnTimeout(uint8, gomodbus.FunctionCode, time.Duration)      {}

// broadcastRest is the pause after a broadcast (Modbus over Serial Line: 100 to 200 ms).
const broadcastRest = 200 * time.Millisecond

var (
	linesMu sync.Mutex
	lines   = map[string]*line{}
)

// endpoint is where a line goes: go-modbus's URL (tcp://, tcp+tls://, udp://, rtu://, ascii://, rtuovertcp://,
// rtuoverudp://, asciiovertcp://), a serial port's settings, and a TLS line's certificates.
type endpoint struct {
	url      string
	speed    uint
	dataBits uint
	parity   gomodbus.Parity
	stopBits uint
	verify   bool
	flow     serial.FlowControl
	rs485    serial.RS485Config
	cert     *tls.Certificate
	roots    *x509.CertPool
}

// key: the same port, framing and settings are the same line, whatever each device on it waits for an answer (two
// devices with different timeouts must not open one serial port twice).
func (e endpoint) key() string {
	return fmt.Sprintf("%s|%d|%d|%d|%d|%s|%+v", e.url, e.speed, e.dataBits, e.parity, e.stopBits, e.flow, e.rs485)
}

// lineOptions: how a line's client behaves — how long a device has to answer, how often a failed request is sent
// again, how many TCP connections it may hold to the device.
type lineOptions struct {
	timeout time.Duration
	retries int
	conns   int
	// allowed: the function codes the client may send (none: every one).
	allowed []gomodbus.FunctionCode
}

// openLine opens a line to e, or — shared — joins the one already open (the first device to open a shared line sets
// its options).
func openLine(ctx context.Context, e endpoint, o lineOptions, shared bool) (*line, error) {
	linesMu.Lock()
	defer linesMu.Unlock()
	if l := lines[e.key()]; shared && l != nil {
		l.refs++
		l.tcp.Share(ctx)
		return l, nil
	}
	unanswered := &lost{}
	tcp := drv.LineDialer(ctx)
	// On a serial line of the gateway's own, unit 0 is every device: a write to it is sent once, nobody answers, and
	// the line rests while the devices take it.
	var rest time.Duration
	if strings.HasPrefix(e.url, "rtu://") || strings.HasPrefix(e.url, "ascii://") {
		rest = broadcastRest
	}
	conf := gomodbus.Config{
		Metrics: unanswered, Dialer: tcp.DialContext, BroadcastDelay: rest,
		URL: e.url, Speed: e.speed, DataBits: e.dataBits, Parity: e.parity, StopBits: e.stopBits, SerialVerifySettings: e.verify,
		SerialFlowControl: e.flow, SerialRS485: e.rs485,
		Timeout: o.timeout, DialTimeout: o.timeout, TLSClientCert: e.cert, TLSRootCAs: e.roots, MaxConns: o.conns,
		AllowedFunctionCodes: o.allowed, PDUTap: gomodbus.PDUTapFunc(trace),
	}
	if o.retries > 0 {
		// A request that timed out is sent again too: on a busy serial line that is what a retry is for. A write may
		// then reach the device twice.
		conf.RetryPolicy = gomodbus.NewExponentialBackoff(gomodbus.ExponentialBackoffConfig{
			BaseDelay: 100 * time.Millisecond, MaxDelay: 2 * time.Second, MaxAttempts: o.retries, RetryOnTimeout: true, Jitter: gomodbus.JitterEqual,
		})
	}
	cl, err := gomodbus.New(conf)
	if err != nil {
		return nil, err
	}
	if err := cl.OpenContext(ctx); err != nil {
		return nil, err
	}
	l := &line{key: e.key(), tcp: tcp, cl: cl, lost: unanswered, refs: 1, shared: shared, check: &serialtext.LineCheck{Flow: e.flow}}
	if shared {
		lines[l.key] = l
	}
	return l, nil
}

// trace puts each request and its answer into the trace of the connection that made it (the driver host's
// Diagnostics: the gateway's Logs page), while someone follows that connection.
func trace(ctx context.Context, ex gomodbus.PDUExchange) {
	id := drv.ConnectionOf(ctx)
	if id == "" || !drv.Tracing(id) {
		return
	}
	note := fmt.Sprintf("unit %d", ex.UnitID)
	drv.Trace(id, "tx", ex.Request, note)
	if len(ex.Response) > 0 { // nobody answers a broadcast
		drv.Trace(id, "rx", ex.Response, note)
	}
}

// leave: a connection is done with the line; the last one out closes it.
func (l *line) leave() error {
	linesMu.Lock()
	l.refs--
	last := l.refs == 0
	if last && lines[l.key] == l {
		delete(lines, l.key)
	}
	linesMu.Unlock()
	if last {
		return l.cl.Close()
	}
	return nil
}

// retire: the line's connection failed. The next connection to dial opens a new one; this one closes when the
// connections still holding it have left.
func (l *line) retire() {
	linesMu.Lock()
	if lines[l.key] == l {
		delete(lines, l.key)
	}
	linesMu.Unlock()
}

// exceptions are the device's own answers: it is there, and refused the request. A gateway's two (no path to the
// unit, the unit did not answer) are the unit's: the link to the gateway is up.
var exceptions = []error{
	gomodbus.ErrIllegalFunction, gomodbus.ErrIllegalDataAddress, gomodbus.ErrIllegalDataValue,
	gomodbus.ErrServerDeviceFailure, gomodbus.ErrAcknowledge, gomodbus.ErrServerDeviceBusy,
	gomodbus.ErrMemoryParityError, gomodbus.ErrGWPathUnavailable, gomodbus.ErrGWTargetFailedToRespond,
}

// refused: the device answered with an exception (the link is up, the point is bad), or a read-only connection kept
// the request from the wire.
func refused(err error) bool {
	if errors.Is(err, gomodbus.ErrFunctionCodeNotAllowed) {
		return true
	}
	for _, e := range exceptions {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// failed: an error that is neither the device's own answer nor a request called off retires a shared line.
func (c *conn) failed(err error) error {
	if err != nil && c.line.shared && !refused(err) && !errors.Is(err, context.Canceled) {
		c.line.retire()
	}
	if c.line.check != nil && !refused(err) {
		err = c.line.check.Note(c.line.cl.SerialPort(), err)
	}
	return err
}

// The data tables, by 1-based number, for the unit u.

func (c *conn) readBits(ctx context.Context, u uint8, t Table, first, n int) ([]bool, error) {
	var bits []bool
	var err error
	if t == Coil {
		bits, err = c.line.cl.ReadCoils(ctx, u, uint16(first-1), uint16(n))
	} else {
		bits, err = c.line.cl.ReadDiscreteInputs(ctx, u, uint16(first-1), uint16(n))
	}
	return bits, c.failed(err)
}

func (c *conn) readRegs(ctx context.Context, u uint8, t Table, first, n int) ([]uint16, error) {
	kind := gomodbus.HoldingRegister
	if t == InputRegister {
		kind = gomodbus.InputRegister
	}
	regs, err := c.line.cl.ReadRegisters(ctx, u, uint16(first-1), uint16(n), kind)
	return regs, c.failed(err)
}

// writeCoils writes one coil with Write Single Coil (5) and several with Write Multiple Coils (15), or every write
// with 15 when the connection says so.
func (c *conn) writeCoils(ctx context.Context, u uint8, first int, bits []bool) error {
	if len(bits) == 1 && c.cfg.CoilWrite != "multiple" {
		return c.failed(c.line.cl.WriteCoil(ctx, u, uint16(first-1), bits[0]))
	}
	return c.failed(c.line.cl.WriteCoils(ctx, u, uint16(first-1), bits))
}

// writeRegs writes one register with Write Single Register (6) and several with Write Multiple Registers (16), or
// every write with 16, or with Read/Write Multiple Registers (23) reading the registers back in the same request —
// a written value the device does not hold is an error.
func (c *conn) writeRegs(ctx context.Context, u uint8, first int, regs []uint16) error {
	addr := uint16(first - 1)
	switch {
	case c.cfg.RegisterWrite == "read-write" && !c.everybody(u): // a broadcast reads nothing back
		back, err := c.line.cl.ReadWriteMultipleRegisters(ctx, u, addr, uint16(len(regs)), addr, regs)
		if err != nil {
			return c.failed(err)
		}
		for i := range regs {
			if i >= len(back) || back[i] != regs[i] {
				return refuse("the device holds %v after the write, not %v", back, regs)
			}
		}
		return nil
	case len(regs) == 1 && c.cfg.RegisterWrite != "multiple":
		return c.failed(c.line.cl.WriteRegister(ctx, u, addr, regs[0]))
	}
	return c.failed(c.line.cl.WriteRegisters(ctx, u, addr, regs))
}

// writeBit sets or clears one bit of a holding register: with Mask Write Register (22), which the device applies on
// its own, or, where the device has no such function or the connection says so, by reading the register and writing it
// back, which `alone` does not allow.
func (c *conn) writeBit(ctx context.Context, u uint8, first, bit int, on, alone bool) error {
	if done, err := c.maskBit(ctx, u, first, uint16(1)<<bit, on); done || err != nil {
		return err
	}
	if c.everybody(u) {
		return refuse("a bit sent to every device needs Mask Write (function 22): choose it as the connection's way to write a bit, or write the whole register")
	}
	if alone {
		return drv.Shared(fmt.Sprintf("bit %d of holding-register:%d", bit, first))
	}
	done, err := c.bits.Take(ctx)
	if err != nil {
		return err
	}
	defer done()
	cur, err := c.readRegs(ctx, u, HoldingReg, first, 1)
	if err != nil {
		return err
	}
	reg := cur[0]
	if on {
		reg |= 1 << bit
	} else {
		reg &^= 1 << bit
	}
	return c.writeRegs(ctx, u, first, []uint16{reg})
}

// maskBit sets or clears the bits of mask in one holding register with Mask Write Register (22). Not done: the
// connection writes registers whole, or this unit has answered that it has no such function; nothing was written then.
func (c *conn) maskBit(ctx context.Context, u uint8, first int, mask uint16, on bool) (bool, error) {
	if c.cfg.BitWrite == "read-modify-write" {
		return false, nil
	}
	auto := c.cfg.BitWrite != "mask"
	// Nobody answers a write to every device, so none says that it lacks the function: it is sent only where chosen.
	if auto && (c.everybody(u) || c.masks.without(u)) {
		return false, nil
	}
	or := uint16(0)
	if on {
		or = mask
	}
	err := c.line.cl.MaskWriteRegister(ctx, u, uint16(first-1), ^mask, or)
	switch {
	case auto && errors.Is(err, gomodbus.ErrIllegalFunction):
		c.masks.set(u, masksNone)
		return false, nil
	case err == nil:
		c.masks.set(u, masksWell)
	case !refused(err) && !errors.Is(err, context.Canceled):
		c.masks.silent(u)
	}
	return err == nil, c.failed(err)
}

// maskWrites is what the units on one line have shown of Mask Write Register (22). Some devices leave a function they do
// not know unanswered: a unit that never answered it and was silent twice is taken to lack it. It outlives a connection,
// as an unanswered request ends one.
type maskWrites struct {
	mu    sync.Mutex
	units map[uint8]int
}

const (
	masksWell   = -1 // it answered
	silentLimit = 2
	masksNone   = 100 // it said that it has no such function
)

var (
	masksMu sync.Mutex
	masksOf = map[string]*maskWrites{}
)

// masksOn is what is known of the units at url. A unit that said it has no such function is asked again on every new
// connection: another device may stand there.
func masksOn(url string) *maskWrites {
	masksMu.Lock()
	defer masksMu.Unlock()
	m := masksOf[url]
	if m == nil {
		m = &maskWrites{units: map[uint8]int{}}
		masksOf[url] = m
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for u, n := range m.units {
		if n == masksNone {
			delete(m.units, u)
		}
	}
	return m
}

func (m *maskWrites) set(u uint8, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.units[u] = n
}

func (m *maskWrites) silent(u uint8) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.units[u] >= 0 {
		m.units[u]++
	}
}

func (m *maskWrites) without(u uint8) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.units[u] >= silentLimit
}

// WriteBit writes one bit of an integer in holding registers, wherever the point's byte and word order put it.
func (c *conn) WriteBit(ctx context.Context, it *pb.Item, on bool) (*pb.WriteStatus, bool, error) {
	a, _, err := validate(it)
	if err != nil || a.Table != HoldingReg || c.cfg.ReadOnly || drv.Count(it) > 1 {
		return nil, false, nil // refused, or written, as any other point
	}
	u, err := c.unitOf(a)
	if err != nil {
		return nil, false, nil
	}
	at, mask, ok := c.bitAt(it)
	if !ok {
		return nil, false, nil
	}
	before := c.line.lost.Load()
	done, err := c.maskBit(ctx, u, a.Number+at, mask, on)
	if errors.Is(err, context.Canceled) && c.line.lost.Load() == before {
		err = drv.NeverSent(err)
	}
	switch {
	case err == nil:
		return &pb.WriteStatus{ItemId: it.GetItemId(), Ok: true}, done, nil
	case refused(err):
		return &pb.WriteStatus{ItemId: it.GetItemId(), Error: err.Error()}, true, nil
	}
	return nil, true, err
}

// bitAt is the register of the point's integer that holds its bit, counted from its first, and the bit there: the only
// one that is set when only that bit of the integer is.
func (c *conn) bitAt(it *pb.Item) (int, uint16, bool) {
	one, err := drv.OnlyBit(it)
	if err != nil {
		return 0, 0, false
	}
	regs, err := c.encode(drv.BitsOf(it), one)
	if err != nil {
		return 0, 0, false
	}
	at, mask := -1, uint16(0)
	for i, r := range regs {
		if r == 0 {
			continue
		}
		if at >= 0 || bits.OnesCount16(r) != 1 {
			return 0, 0, false // not a plain integer (BCD, sign and magnitude)
		}
		at, mask = i, r
	}
	return at, mask, at >= 0
}
