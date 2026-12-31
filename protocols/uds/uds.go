// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package uds is the gateway's driver for the diagnostics of control units, on a CAN bus (ISO 15765-2) or over Ethernet
// (DoIP, ISO 13400-2): Unified Diagnostic Services (ISO 14229), and the emissions diagnostics every road vehicle answers
// (ISO 15031-5). The gateway is the tester: it asks, and a control unit answers.
//
// A point is something a control unit is asked for (address.go has the grammar). @ and a request identifier says which
// one; a point without it asks the connection's:
//
//	did:F190            a data identifier's record as the point's wire type: here the vehicle's number, as text
//	did:0200:3          a value from byte 3 of a record (bytes are counted from 1); did:0200:1.5/2 two bits from bit 5
//	pid:0C              live data by its number, the same in every vehicle: the engine speed; pid:14/2 its second value
//	freeze:0C           the same, as it was when a fault was stored
//	info:02             about the vehicle: its number
//	faults:confirmed    the faults in words; faults:active, faults:pending; faults:confirmed:count, faults:active:P0301
//	obd:stored          the faults of the emissions diagnostics, in the same way; obd:pending, obd:permanent
//	faults:clear        written: the faults are cleared; obd:clear
//	routine:0203        written: a routine starts (true) or stops (false); read: what came of it
//	control:0200        written: an output is set by hand; control:0200:release gives it back
//	memory:20001000     memory by its address
//	reset:soft          written: the control unit starts again
//	session, did:F190@7E1, did:F190@1001 (over Ethernet a control unit has a logical address)
//
// Values are asked for at the point's scan rate. What a control unit refuses is bad, and says why when it is written.
package uds

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	canbus "github.com/otfabric/go-canbus"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/doip"
)

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "uds", Label: "UDS and OBD-II", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := pointOf(it, true)
	if err != nil {
		return "", err
	}
	return p.String(), nil
}

// Config is a UDS connection's config bag (edge-contract FIELD_PROTOCOLS 'uds').
type Config struct {
	// Transport "ethernet" reaches the vehicle over the network; the others are the CAN bus's.
	canlink.Link
	can.Managed
	doip.Endpoint
	// Target is the control unit, over Ethernet, of the points that name none ("": the one that answers there).
	Target string `json:"doipTarget"`
	// Frames: classic or fd.
	Frames string `json:"frames"`
	BRS    bool   `json:"bitRateSwitch"`
	// Unit is the control unit of the points that name none: 7E0, 7E0/7E8 or 18DA10F1.
	Unit string `json:"unit"`
	// NoPadding sends frames as short as they are; most control units want all eight bytes.
	NoPadding bool `json:"noPadding"`
	// Session is the diagnostic session it is kept in (0, 1: the one it is in by itself).
	Session uint8 `json:"session"`
	// SecurityMethod unlocks it before it is asked (none: not) and makes the key from the seed with SecurityKey,
	// hexadecimal digits: fixed, xor or add. SecurityLevel is the odd number its seed is asked with (1).
	SecurityLevel  uint8  `json:"securityLevel"`
	SecurityMethod string `json:"securityMethod"`
	SecurityKey    string `json:"securityKey"`
	TimeoutMs      int    `json:"timeoutMs"`
	ByteOrder      string `json:"byteOrder"`

	unit   ID
	secret []byte
}

// ethernet says whether the control units are reached over the network.
func (c *Config) ethernet() bool { return c.Transport == "ethernet" }

// Where is what the control units are on, for messages.
func (c *Config) Where() string {
	if c.ethernet() {
		return c.Endpoint.Address()
	}
	return c.Link.Where()
}

// reach checks how the control units are reached, and which one is asked.
func (c *Config) reach() error {
	if c.ethernet() {
		if err := c.Endpoint.Check(); err != nil || strings.TrimSpace(c.Target) == "" {
			return err
		}
		to, err := doip.ParseAddress(c.Target)
		c.unit = ID{To: uint32(to), Logical: true}
		return err
	}
	if c.Frames == "" {
		c.Frames = "classic"
	}
	if c.Frames != "classic" && c.Frames != "fd" {
		return fmt.Errorf("frames is classic or fd, not %q", c.Frames)
	}
	if err := c.Link.Check(c.Frames); err != nil {
		return err
	}
	if strings.TrimSpace(c.Unit) == "" {
		c.Unit = "7E0"
	}
	var err error
	c.unit, err = ParseID(c.Unit)
	if err == nil && c.unit.Logical {
		return fmt.Errorf("%s is a control unit's logical address over Ethernet: on a CAN bus it is named by the identifier it is asked on (7E0)", c.unit)
	}
	return err
}

func (c *Config) check() error {
	if err := c.reach(); err != nil {
		return err
	}
	var err error
	switch {
	case c.SecurityMethod == "none":
		c.SecurityLevel = 0
	case c.SecurityMethod != "" && c.SecurityLevel == 0:
		c.SecurityLevel = 1
	}
	switch {
	case c.Session > 0x7E:
		return fmt.Errorf("a diagnostic session is 1 to 126, not %d", c.Session)
	case c.SecurityLevel != 0 && (c.SecurityLevel%2 == 0 || c.SecurityLevel > 0x7D):
		return fmt.Errorf("the security level is the odd number its seed is asked with, 1 to 125, not %d", c.SecurityLevel)
	case c.ByteOrder != "" && c.ByteOrder != "little" && c.ByteOrder != "big":
		return fmt.Errorf("byteOrder is little or big, not %q", c.ByteOrder)
	}
	if c.SecurityLevel == 0 {
		return nil
	}
	if c.SecurityMethod == "" {
		c.SecurityMethod = "fixed"
	}
	if !slices.Contains([]string{"fixed", "xor", "add"}, c.SecurityMethod) {
		return fmt.Errorf("securityMethod is fixed, xor or add, not %q", c.SecurityMethod)
	}
	text := strings.TrimPrefix(strings.ToLower(strings.ReplaceAll(c.SecurityKey, " ", "")), "0x")
	if c.secret, err = hex.DecodeString(text); err != nil || len(c.secret) == 0 {
		return errors.New("the security key is pairs of hexadecimal digits (1A2B3C4D)")
	}
	return nil
}

// special says whether the control unit is brought into a session, or unlocked, before it is asked.
func (c *Config) special() bool { return c.Session > 1 || c.SecurityLevel > 0 }

// key is the answer to a seed.
func (c *Config) key(seed []byte) []byte {
	if c.SecurityMethod == "fixed" {
		return c.secret
	}
	out := slices.Clone(seed)
	carry := 0
	for i := range out {
		at := len(out) - 1 - i
		s := byte(0)
		if i < len(c.secret) {
			s = c.secret[len(c.secret)-1-i]
		}
		if c.SecurityMethod == "xor" {
			out[at] ^= s
			continue
		}
		sum := int(out[at]) + int(s) + carry
		out[at], carry = byte(sum), sum>>8
	}
	return out
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	c, err := open(ctx, configJSON)
	if err != nil {
		return nil, err
	}
	if err := c.main.present(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// open joins the bus or the vehicle's network, without a word to the control unit.
func open(ctx context.Context, configJSON string) (*conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	cn := &conn{cfg: c, timeout: defaultTimeout, up: canlink.Transports.Up, units: map[ID]*unit{}, failed: make(chan error, 1)}
	if c.TimeoutMs > 0 {
		cn.timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	if err := cn.join(ctx); err != nil {
		return nil, err
	}
	cn.run, cn.stop = context.WithCancel(context.Background())
	var err error
	if cn.main, err = cn.unitOf(nil); err != nil {
		_ = cn.Close()
		return nil, err
	}
	go cn.watch()
	return cn, nil
}

func (c *conn) join(ctx context.Context) error {
	if c.cfg.ethernet() {
		var err error
		if c.vehicle, err = doip.Dial(ctx, c.cfg.Endpoint); err != nil {
			return err
		}
		if c.cfg.unit.To == 0 {
			c.cfg.unit = ID{To: uint32(c.vehicle.Entity()), Logical: true}
		}
		return nil
	}
	if err := can.ManageInterface(c.cfg.Link, c.cfg.Frames, c.cfg.Managed); err != nil {
		return err
	}
	t, err := canlink.Open(ctx, c.cfg.Link, c.cfg.Frames, false)
	if err != nil {
		return err
	}
	if c.bus, err = canbus.NewBus(t, canbus.WithInterfaceName(c.cfg.Where())); err != nil {
		_ = t.Close()
	}
	return err
}

type conn struct {
	bus     *canbus.Bus  // on a CAN bus
	vehicle *doip.Client // over Ethernet
	up      func(name string) error
	cfg     Config
	timeout time.Duration
	run     context.Context
	stop    context.CancelFunc
	main    *unit

	mu    sync.Mutex
	units map[ID]*unit

	failed chan error
	once   sync.Once
}

func (c *conn) Close() error {
	c.once.Do(func() {
		c.stop()
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, u := range c.units {
			u.close()
		}
	})
	if c.vehicle != nil {
		return c.vehicle.Close()
	}
	return c.bus.Close()
}

// ended is closed when the bus or the vehicle went away.
func (c *conn) ended() <-chan struct{} {
	if c.vehicle != nil {
		return c.vehicle.Done()
	}
	return c.bus.Done()
}

// Failed: the bus went away or the interface down (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) gone() error {
	select {
	case <-c.ended():
		if c.vehicle != nil {
			return c.vehicle.Err()
		}
		if err := c.bus.Err(); err != nil {
			return fmt.Errorf("%s went away or down: %w", c.cfg.Where(), err)
		}
		return fmt.Errorf("%s went away or down", c.cfg.Where())
	default:
	}
	return nil
}

// watch fails the connection when the bus or the vehicle ends it, or its interface goes away or down, which nothing tells a socket; and
// keeps the control units in their session.
func (c *conn) watch() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	told := time.Now()
	for {
		select {
		case <-c.run.Done():
			return
		case <-c.ended():
			c.failed <- c.gone()
			return
		case <-t.C:
		}
		if c.bus != nil && c.bus.State() == canbus.StateDown {
			c.failed <- fmt.Errorf("%s went away or down", c.cfg.Where())
			return
		}
		if c.bus != nil && c.cfg.SocketCAN() {
			_ = can.RecoverBusOff(c.cfg.Link, c.cfg.Frames, c.cfg.Managed)
			if err := c.up(c.cfg.Interface); err != nil {
				c.failed <- err
				return
			}
		}
		if c.cfg.Session > 1 && time.Since(told) >= keepAlive-100*time.Millisecond {
			told = time.Now()
			c.mu.Lock()
			for _, u := range c.units {
				go u.keep(c.run)
			}
			c.mu.Unlock()
		}
	}
}

// unitOf is the control unit a point asks.
func (c *conn) unitOf(id *ID) (*unit, error) {
	if id == nil {
		id = &c.cfg.unit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if u := c.units[*id]; u != nil {
		return u, nil
	}
	if c.run.Err() != nil {
		return nil, canbus.ErrClosed
	}
	u, err := c.newUnit(*id)
	if err != nil {
		return nil, err
	}
	c.units[*id] = u
	return u, nil
}

// present says that the control unit answers, whatever it says, and brings it into the connection's session.
func (u *unit) present(ctx context.Context) error {
	if u.c.cfg.special() {
		return u.open(ctx, 0)
	}
	_, err := u.exchange(ctx, []byte{SvcTesterPresent, 0})
	if errors.Is(err, ErrSilent) {
		_, err = u.exchange(ctx, []byte{SvcLive, 0}) // one that only has the emissions diagnostics
	}
	if is(err) {
		return nil
	}
	return err
}

// Identity: the vehicle's number, or what the control unit says it is.
func (c *conn) Identity(ctx context.Context) (string, error) {
	words := []string{c.main.id.String()}
	if n := c.main.id.Name(); n != "" {
		words[0] = n + " " + words[0]
	}
	for _, id := range []uint16{0xF190, 0xF18A, 0xF197, 0xF187, 0xF18C} {
		b, err := c.main.ask(ctx, SvcRead, byte(id>>8), byte(id))
		if errors.Is(err, ErrSilent) && len(words) == 1 {
			break // one that only has the emissions diagnostics says nothing to a question it does not know
		}
		switch {
		case err != nil && !is(err):
			return "", err
		case err == nil && looksLikeText(b[2:]):
			words = append(words, textOf(b[2:]))
		}
	}
	if len(words) == 1 {
		b, err := c.main.ask(ctx, SvcVehicle, 2)
		if err != nil && !is(err) && !errors.Is(err, ErrSilent) {
			return "", err
		}
		if err == nil && len(b) > 2 && looksLikeText(b[2:]) {
			words = append(words, textOf(b[2:]))
		}
	}
	return drv.Identified(ctx, drv.Say("control unit {unit} on {where}", "unit", strings.Join(words, ", "), "where", c.cfg.Where())), nil
}

// question is what is asked for a point, and take makes its value of the answer. Points with the same question share it.
func (p *point) question() []byte {
	id := []byte{byte(p.num >> 8), byte(p.num)}
	switch p.kind {
	case kindData, kindControl:
		return []byte{SvcRead, id[0], id[1]}
	case kindLive:
		if p.freeze {
			return []byte{SvcFreeze, id[1], 0}
		}
		return []byte{SvcLive, id[1]}
	case kindVehicle:
		return []byte{SvcVehicle, id[1]}
	case kindFaults:
		return []byte{SvcFaults, 2, statusOf[p.what]}
	case kindStored:
		return []byte{map[string]byte{"stored": SvcStored, "pending": SvcPending, "permanent": SvcPermanent}[p.what]}
	case kindRoutine:
		return []byte{SvcRoutine, 3, id[0], id[1]}
	case kindMemory:
		return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint32([]byte{SvcReadMemory, 0x24}, p.num), uint16(max(drv.Size(p.wire), 1)*p.count))
	case kindSession:
		return []byte{SvcRead, 0xF1, 0x86}
	}
	return nil
}

// valueOf makes the point's value of the answer to its question, which has no service in front any more.
func (p *point) valueOf(answer []byte) (any, error) {
	short := errors.New("the answer is not whole")
	after := func(n int) ([]byte, error) {
		if len(answer) < n {
			return nil, short
		}
		return answer[n:], nil
	}
	n := 0
	switch p.kind {
	case kindData, kindControl:
		n = 2
	case kindRoutine:
		n = 3
	case kindLive:
		if n = 1; p.freeze {
			n = 2
		}
	case kindVehicle:
		b, err := after(2)
		if err != nil {
			return nil, err
		}
		if p.wire == pb.WireType_BYTES {
			return slices.Clone(b), nil
		}
		return textOf(b), nil
	case kindSession:
		if _, err := after(3); err != nil {
			return nil, err
		}
		return can.Shape(p.wire, float64(answer[2]), uint64(answer[2]), nil)
	case kindFaults, kindStored:
		read := ReadFaults
		if p.kind == kindStored {
			read = readStored
		}
		faults, err := read(answer)
		if err != nil {
			return nil, err
		}
		return p.ofFaults(faults)
	}
	b, err := after(n)
	if err != nil {
		return nil, err
	}
	return p.take(b)
}

// ofFaults is what the point wants to know of them. A control unit that does not know a status lists every fault: the
// ones without it are left out.
func (p *point) ofFaults(faults []Fault) (any, error) {
	if p.kind == kindFaults {
		faults = slices.DeleteFunc(faults, func(f Fault) bool { return f.Status&statusOf[p.what] == 0 })
	}
	switch p.ask {
	case "count":
		return can.Shape(p.wire, float64(len(faults)), uint64(len(faults)), nil)
	case "one":
		return slices.ContainsFunc(faults, func(f Fault) bool { return f.matches(p.fault, p.exact) }), nil
	}
	words := make([]string, len(faults))
	for i, f := range faults {
		words[i] = f.String()
	}
	return strings.Join(words, ", "), nil
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	if err := c.gone(); err != nil {
		return nil, err
	}
	type asked struct {
		question []byte
		items    []int
	}
	type todo struct {
		unit      *unit
		questions []*asked
	}
	out := make([]*pb.Value, len(items))
	ps := make([]*point, len(items))
	var units []*todo
	at := map[ID]*todo{}
	same := map[string]*asked{}
	for i, it := range items {
		p, err := pointOf(it, c.cfg.ByteOrder != "little")
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		ps[i] = p
		q := p.question()
		if q == nil { // what is only written
			out[i] = drv.ToValue(it.GetItemId(), false, time.Now().UnixMilli())
			continue
		}
		u, err := c.unitOf(p.unit)
		if errors.Is(err, canbus.ErrClosed) {
			return nil, err
		}
		if err != nil { // named as on a CAN bus over Ethernet, or the reverse
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		t := at[u.id]
		if t == nil {
			t = &todo{unit: u}
			at[u.id], units = t, append(units, t)
		}
		key := u.id.String() + " " + string(q)
		if same[key] == nil {
			same[key] = &asked{question: q}
			t.questions = append(t.questions, same[key])
		}
		same[key].items = append(same[key].items, i)
	}
	// Each control unit is asked one question at a time, and they all at once.
	var wg sync.WaitGroup
	errs := make([]error, len(units))
	for n, t := range units {
		wg.Go(func() {
			for _, q := range t.questions {
				var answer []byte
				err := errs[n]
				if err == nil && t.unit != c.main && t.unit.away() {
					err = ErrSilent
				}
				if err == nil {
					answer, err = t.unit.ask(ctx, q.question...)
				}
				if err != nil && !is(err) {
					errs[n] = err // it does not answer: the rest is not asked
				}
				now := time.Now().UnixMilli()
				for _, i := range q.items {
					var v any
					if e := err; e == nil {
						v, e = ps[i].valueOf(answer)
						if e == nil {
							out[i] = drv.ToValue(items[i].GetItemId(), v, now)
							continue
						}
					}
					out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now)
				}
			}
		})
	}
	wg.Wait()
	for n, t := range units {
		if errs[n] != nil && (t.unit == c.main || c.gone() != nil) {
			return nil, errs[n]
		}
	}
	return out, nil
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	if err := c.gone(); err != nil {
		return nil, err
	}
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		err := c.write(ctx, w)
		if err != nil {
			if e := c.gone(); e != nil {
				return nil, e
			}
			out[i].Error = err.Error()
			continue
		}
		out[i].Ok = true
	}
	return out, nil
}

func (c *conn) write(ctx context.Context, w *pb.WriteItem) error {
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return err
	}
	p, err := pointOf(w.GetItem(), c.cfg.ByteOrder != "little")
	if err != nil {
		return err
	}
	u, err := c.unitOf(p.unit)
	if err != nil {
		return err
	}
	select {
	case u.turn.writing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-u.turn.writing }()
	on, _ := v.(bool)
	id := []byte{byte(p.num >> 8), byte(p.num)}
	switch p.kind {
	case kindData:
		record, err := c.record(ctx, u, p, v)
		if err != nil {
			return err
		}
		_, err = u.ask(ctx, append([]byte{SvcWrite, id[0], id[1]}, record...)...)
		return err
	case kindControl:
		if p.what == "release" {
			if !on {
				return nil
			}
			_, err = u.ask(ctx, SvcControl, id[0], id[1], 0)
			return err
		}
		record, err := c.record(ctx, u, p, v)
		if err != nil {
			return err
		}
		_, err = u.ask(ctx, append([]byte{SvcControl, id[0], id[1], 3}, record...)...)
		return err
	case kindRoutine:
		if p.wire == pb.WireType_BOOL && !on {
			_, err = u.ask(ctx, SvcRoutine, 2, id[0], id[1])
			return err
		}
		var with []byte
		if p.wire != pb.WireType_BOOL {
			if with, err = p.lay(nil, v); err != nil {
				return err
			}
		}
		_, err = u.ask(ctx, append([]byte{SvcRoutine, 1, id[0], id[1]}, with...)...)
		return err
	case kindMemory:
		size := max(drv.Size(p.wire), 1) * p.count
		var base []byte
		if p.wire == pb.WireType_BOOL { // the byte's other bits stay as they are
			if base, err = u.ask(ctx, p.question()...); err != nil {
				return err
			}
		}
		record, err := p.layout.Encode(base, v, size)
		if err != nil {
			return err
		}
		_, err = u.ask(ctx, append(binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint32([]byte{SvcWriteMemory, 0x24}, p.num), uint16(size)), record...)...)
		return err
	case kindClear:
		if !on {
			return nil
		}
		if p.what == "obd" {
			_, err = u.ask(ctx, SvcClearStored)
		} else {
			_, err = u.ask(ctx, SvcClear, 0xFF, 0xFF, 0xFF)
		}
		return err
	case kindReset:
		if !on {
			return nil
		}
		_, err = u.ask(ctx, SvcReset, resets[p.what])
		u.mu.Lock()
		u.opened = false
		u.mu.Unlock()
		return err
	case kindSession:
		n, err := can.Number(v, nil)
		if err != nil || n < 1 || n > 0x7E {
			return errors.New("a diagnostic session is 1 to 126")
		}
		_, err = u.exchange(ctx, []byte{SvcSession, byte(n)})
		return err
	}
	return fmt.Errorf("%s is read, not written", p)
}

// record is what is written: the value over what the control unit has there now. A record that can only be written is the
// value by itself; one of several values, or of bits, in it cannot be written then, as the others would be lost.
func (c *conn) record(ctx context.Context, u *unit, p *point, v any) ([]byte, error) {
	if p.wire == pb.WireType_BYTES && p.byte == 0 {
		return p.lay(nil, v)
	}
	b, err := u.ask(ctx, p.question()...)
	switch {
	case err == nil && len(b) > 2:
		return p.lay(b[2:], v)
	case err != nil && !is(err, CodeOutOfRange, CodeNoSuchService, CodeNoSuchSub, CodeDenied, CodeNotInSession, CodeServiceNotNow):
		return nil, err
	case p.byte > 0 || p.wire == pb.WireType_BOOL:
		if err == nil {
			err = errors.New("it is empty")
		}
		return nil, fmt.Errorf("the rest of the record would be lost, as it cannot be read before it is written: %w", err)
	}
	return p.lay(nil, v)
}
