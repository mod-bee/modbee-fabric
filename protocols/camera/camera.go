// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package camera is the gateway's driver for network cameras by ONVIF, the standard their services share, with a SOAP
// client of its own. It carries no picture: it finds the camera and its streams' addresses, tells whether it is there,
// takes its events as they happen (motion, inputs, whatever it declares), turns it, and switches its outputs. A camera
// without ONVIF is reached by the RTSP addresses it is given (mode rtsp), and then tells only that it is there.
//
// The points are online, motion, event/<topic>, info/…, stream/…, snapshot, ptz/… and output/<token> (address.go). The
// password stays in here: no error, trace or value holds it, and where a camera writes it into an address of its own
// the address shows {password} in its place.
package camera

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Protocol is the camera connection type.
type Protocol struct {
	kept *signIns
	// probe is where cameras are looked for (a test looks on its own machine)
	probe prober
}

func New() *Protocol { return &Protocol{kept: newSignIns(), probe: multicast} }

func (*Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "camera", Label: "Camera (ONVIF)", Operations: []string{"read", "write", "subscribe", "browse", "discover", "test"}}
}

// Dial signs in to the camera and reads what it has.
func (p *Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	cfg, err := parseConfig(configJSON)
	if err != nil {
		return nil, err
	}
	k := &conn{cfg: cfg, id: drv.ConnectionOf(ctx), kept: p.kept, addresses: map[string]string{}, set: map[string]bool{}, failed: make(chan error, 1)}
	if cfg.Mode == modeRTSP {
		if err := cfg.rtspCheck(ctx, cfg.MainURL, p.kept); err != nil {
			return nil, err
		}
		k.rtspAt.Store(time.Now().UnixMilli())
		return k, nil
	}
	if k.c, err = newClient(cfg, k.id); err != nil {
		return nil, err
	}
	if err := k.open(ctx); err != nil {
		k.c.close()
		return nil, err
	}
	return k, nil
}

// conn is one camera, signed in.
type conn struct {
	cfg  Config
	id   string
	kept *signIns
	c    *client // nil in RTSP mode

	rtspAt atomic.Int64 // when the stream server last answered (RTSP mode)

	info        information
	at          map[string]*url.URL
	list        []profile
	second      bool // the profiles are Media2's
	main, small *profile
	motor       *motor // nil: no profile has one
	ev          *events

	mu        sync.Mutex
	addresses map[string]string // stream and snapshot addresses by what they were asked by
	outAsked  bool
	outs      []output
	outAt     *url.URL
	set       map[string]bool // the outputs switched through this connection

	proof sync.Mutex
	wrong error // why the camera no longer takes the sign-in

	failed chan error
	once   sync.Once
}

func (k *conn) open(ctx context.Context) error {
	address := k.cfg.address()
	if err := k.c.clock(ctx); err != nil {
		var no *notONVIF
		switch {
		case errors.As(err, &no):
			return problem(problemNoONVIF, address, fmt.Sprintf("something answers at %s, but not ONVIF: many cameras have ONVIF switched off until it is switched on in their own page (look under network or integration), and some have it on a port of its own; a camera without ONVIF is reached with the RTSP mode and its stream's address", address))
		case !answered(err):
			return err
		}
	}
	var err error
	if k.info, err = k.c.signIn(ctx, k.kept); err != nil {
		return err
	}
	if k.at, err = k.c.services(ctx); err != nil {
		return err
	}
	// What the camera refuses from here on it does without; only its silence ends the connection.
	if k.list, k.second, err = k.c.profiles(ctx, k.at); err != nil && !answered(err) {
		return err
	}
	if len(k.list) > 0 {
		if k.main, err = choose(k.list, k.cfg.MainProfile, false, nil); err != nil {
			return err
		}
		if k.small, err = choose(k.list, k.cfg.SmallProfile, true, k.main); err != nil {
			return err
		}
	}
	if at := k.at[nsPTZ]; at != nil {
		if p := k.turnedBy(); p != nil {
			k.motor = &motor{c: k.c, at: at, profile: p.token, node: p.ptz}
		}
	}
	k.ev = newEvents(k.c, k.at[nsEvents], k.recheck, k.fail)
	return nil
}

// turnedBy is the profile the motor is turned by: the main one, or the first that has a motor.
func (k *conn) turnedBy() *profile {
	if k.main != nil && k.main.hasPTZ {
		return k.main
	}
	for i := range k.list {
		if k.list[i].hasPTZ {
			return &k.list[i]
		}
	}
	return nil
}

// recheck proves the sign-in again after a refused request: nil where only the right for it is missing. A sign-in
// found refused is not sent by this connection again.
func (k *conn) recheck(ctx context.Context) error {
	k.proof.Lock()
	defer k.proof.Unlock()
	if k.cfg.User == "" || k.wrong != nil {
		return k.wrong
	}
	_, err := k.c.information(ctx, false)
	var no *refusal
	if !errors.As(err, &no) {
		return nil
	}
	k.c.mu.Lock()
	k.c.out = true
	k.c.mu.Unlock()
	k.wrong = k.c.refusedBecause(no)
	k.kept.refuse(k.kept.key(k.cfg.address(), k.cfg.User, k.cfg.Password), k.wrong, no.locked)
	return k.wrong
}

// Close stops a camera left turning, ends the events' subscription and closes the connection.
func (k *conn) Close() error {
	if k.c == nil {
		return nil
	}
	k.motor.close()
	k.ev.stop()
	k.c.close()
	return nil
}

func (k *conn) Identity(ctx context.Context) (string, error) {
	if k.c == nil {
		return drv.Identified(ctx, drv.Say("The stream at {address} answered", "address", k.cfg.address())), nil
	}
	i := k.info
	parts := []drv.Words{drv.Say("ONVIF camera at {address}", "address", k.cfg.address())}
	if i.maker != "" || i.model != "" {
		parts = []drv.Words{{Message: "{maker} {model}", Values: map[string]string{"maker": i.maker, "model": i.model}}}
		if i.maker == "" || i.model == "" {
			parts = []drv.Words{{Message: "{model}", Values: map[string]string{"model": i.maker + i.model}}}
		}
	}
	if i.firmware != "" {
		parts = append(parts, drv.Say("firmware {firmware}", "firmware", i.firmware))
	}
	k.c.mu.Lock()
	offset, timed := k.c.offset, k.c.timed
	k.c.mu.Unlock()
	if timed && offset.Abs() > time.Minute {
		parts = append(parts, drv.Say("its clock is off by {time}", "time", off(offset)))
	}
	return drv.Identified(ctx, parts...), nil
}

// alive asks the camera something it answers without a sign-in, so that asking never counts as a wrong one.
func (k *conn) alive(ctx context.Context) error {
	if k.c == nil {
		if err := k.cfg.rtspAlive(ctx, k.cfg.MainURL); err != nil {
			return err
		}
		k.rtspAt.Store(time.Now().UnixMilli())
		return nil
	}
	if err := k.c.clock(ctx); err != nil && !answered(err) {
		return err
	}
	return nil
}

// quiet is how long the camera has not answered anything.
func (k *conn) quiet() time.Duration {
	last := k.rtspAt.Load()
	if k.c != nil {
		last = k.c.answeredAt.Load()
	}
	return time.Since(time.UnixMilli(last))
}

// stream is a profile's RTSP address; "" where the camera gives none.
func (k *conn) stream(ctx context.Context, p *profile) (string, error) {
	if p == nil {
		return "", nil
	}
	return k.remembered("stream "+p.token, func() (string, error) { return k.c.streamURI(ctx, k.at, k.second, p.token) })
}

func (k *conn) snapshot(ctx context.Context) (string, error) {
	if k.main == nil {
		return "", nil
	}
	return k.remembered("snapshot", func() (string, error) { return k.c.snapshotURI(ctx, k.at, k.second, k.main.token) })
}

// remembered is an address asked for once in a connection.
func (k *conn) remembered(what string, ask func() (string, error)) (string, error) {
	k.mu.Lock()
	a, ok := k.addresses[what]
	k.mu.Unlock()
	if ok {
		return a, nil
	}
	a, err := ask()
	if err != nil {
		return "", err
	}
	a = k.c.shown(a)
	k.mu.Lock()
	k.addresses[what] = a
	k.mu.Unlock()
	return a, nil
}

// outputs are the camera's outputs, asked for once.
func (k *conn) outputs(ctx context.Context) ([]output, *url.URL, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.outAsked {
		return k.outs, k.outAt, nil
	}
	list, at, err := k.c.outputs(ctx, k.at)
	if err != nil {
		return nil, nil, err
	}
	k.outs, k.outAt, k.outAsked = list, at, true
	return list, at, nil
}

// Read reads points now. The events are subscribed to at the first read of one, and its answer waited for.
func (k *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	var where *place
	asked := false
	for i, it := range items {
		a, err := addressOf(it.GetAddress())
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		switch a.kind {
		case kindOnline:
			if !asked {
				if err := k.alive(ctx); err != nil {
					return nil, err
				}
				asked = true
			}
		case kindMotion, kindEvent, kindOutput:
			k.awaitEvents(ctx)
		case kindPosition, kindMoving:
			if where == nil {
				if where, err = k.position(ctx); err != nil {
					return nil, err
				}
			}
		}
		if out[i], err = k.value(ctx, it, a, where); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// position is where the camera looks; empty where it does not say. An error is the connection's.
func (k *conn) position(ctx context.Context) (*place, error) {
	if k.motor == nil {
		return &place{}, nil
	}
	p, err := k.motor.where(ctx)
	if err != nil {
		return &place{}, k.lost(ctx, err)
	}
	return &p, nil
}

// lost is a failed request's error where it ends the connection: the camera's silence, or a sign-in it no longer
// takes; nil for a request the camera only refused.
func (k *conn) lost(ctx context.Context, err error) error {
	var no *refusal
	var gone *silence
	switch {
	case errors.As(err, &no):
		return k.recheck(ctx)
	case errors.As(err, &gone):
		return err
	}
	return nil
}

func (k *conn) awaitEvents(ctx context.Context) {
	if k.c == nil {
		return
	}
	k.ev.start()
	ctx, cancel := context.WithTimeout(ctx, k.cfg.timeout())
	defer cancel()
	select {
	case <-k.ev.ready:
	case <-ctx.Done():
	}
}

// value is one point's value, with the position the caller asked for. Its error is the connection's.
func (k *conn) value(ctx context.Context, it *pb.Item, a address, where *place) (*pb.Value, error) {
	id, now := it.GetItemId(), time.Now().UnixMilli()
	bad := drv.Bad(id, drv.QualityBad, now)
	text := func(s string, err error) (*pb.Value, error) {
		if err != nil {
			return bad, k.lost(ctx, err)
		}
		if s == "" {
			return bad, nil
		}
		return drv.ToValue(id, s, now), nil
	}
	if k.c == nil {
		switch {
		case a.kind == kindOnline:
			return drv.ToValue(id, true, now), nil
		case a.kind == kindStream && (a.name == "main" || k.cfg.SmallURL == ""):
			return text(withoutSecret(k.cfg.MainURL, k.cfg.Password), nil)
		case a.kind == kindStream:
			return text(withoutSecret(k.cfg.SmallURL, k.cfg.Password), nil)
		}
		return bad, nil
	}
	switch a.kind {
	case kindOnline:
		return drv.ToValue(id, true, now), nil
	case kindInfo:
		return text(map[string]string{"maker": k.info.maker, "model": k.info.model, "firmware": k.info.firmware, "serial": k.info.serial}[a.name], nil)
	case kindStream:
		if a.name == "small" {
			return text(k.stream(ctx, k.small))
		}
		return text(k.stream(ctx, k.main))
	case kindProfile:
		for i := range k.list {
			if k.list[i].token == a.name {
				return text(k.stream(ctx, &k.list[i]))
			}
		}
	case kindSnapshot:
		return text(k.snapshot(ctx))
	case kindMotion, kindEvent:
		return k.ev.value(it, a), nil
	case kindOutput:
		if on, known := k.ev.output(a.name); known {
			return drv.ToValue(id, on, now), nil
		}
		k.mu.Lock()
		on, known := k.set[a.name]
		k.mu.Unlock()
		if known { // the camera does not tell: what it was last told to be
			v := drv.ToValue(id, on, now)
			v.Quality = drv.QualityLastKnown
			return v, nil
		}
	case kindMoving:
		if where != nil && where.moving != nil {
			return drv.ToValue(id, *where.moving, now), nil
		}
	case kindPosition:
		if where != nil {
			if p := map[string]*float64{"pan": where.pan, "tilt": where.tilt, "zoom": where.zoom}[a.name]; p != nil {
				return drv.ToValue(id, *p, now), nil
			}
		}
	}
	return bad, nil
}

// Write acts on the camera, one point after the other. A refusal is the point's; the camera's silence, or a sign-in it
// no longer takes, the connection's.
func (k *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		out[i] = st
		err := k.write(ctx, w)
		if gone := k.lost(ctx, err); gone != nil {
			return nil, gone
		}
		if st.Ok = err == nil; err != nil {
			st.Error = err.Error()
		}
	}
	return out, nil
}

func (k *conn) write(ctx context.Context, w *pb.WriteItem) error {
	a, err := addressOf(w.GetItem().GetAddress())
	if err != nil {
		return err
	}
	if !a.writable() {
		return fmt.Errorf("%s is read, not written", a)
	}
	if k.c == nil {
		return errors.New("a camera reached by its stream alone (RTSP mode) takes no commands")
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return err
	}
	switch a.kind {
	case kindMove:
		s, err := speedOf(v)
		if err != nil {
			return err
		}
		return k.motor.move(ctx, s)
	case kindPreset:
		token, ok := v.(string)
		if !ok {
			return errors.New("a preset is named by its token, as text")
		}
		return k.motor.recall(ctx, token)
	}
	on, ok := yes(v)
	if !ok {
		return fmt.Errorf("%s takes true or false", a)
	}
	if a.kind == kindStop {
		if !on {
			return nil // nothing told to happen
		}
		return k.motor.stop(ctx)
	}
	list, at, err := k.outputs(ctx)
	if err != nil {
		return err
	}
	for _, o := range list {
		if o.token != a.name {
			continue
		}
		if err := k.c.setOutput(ctx, at, o.token, on); err != nil {
			return err
		}
		if !o.reverts {
			k.mu.Lock()
			k.set[o.token] = on
			k.mu.Unlock()
			k.ev.tell()
		}
		return nil
	}
	return fmt.Errorf("the camera has no output %q: browse it for the ones it has", a.name)
}

// yes reads a written value as true or false.
func yes(v any) (on, ok bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case int64:
		return x != 0, true
	case uint64:
		return x != 0, true
	case float64:
		return x != 0, true
	}
	return false, false
}
