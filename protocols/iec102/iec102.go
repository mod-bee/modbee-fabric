// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec102 is the gateway's IEC 60870-5-102 driver, the controlling station of an electricity meter or metering
// data concentrator on a serial line or serial server, on otfabric's go-iec60870-5. IEC 102 is request driven: a point
// is read by asking the meter. An integrated total (`11/1`: record 11, total address 1) reads as the newest integration
// period of the time read back (or the oldest the meter holds), stamped with the period's end; a subscription passes
// on every period, so the history fills after an outage. Single points (`52/sp/3`), the clock (`time`) and the product
// (`product`) read the same way; the REE profile adds a session with the access key, the clock set by a write and the
// tariffs of a contract (`tariff/134`, `tariff/134/stored`).
package iec102

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/client"
	"github.com/otfabric/go-iec60870-5/iec102/ree"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// wireTypes are the wire types each kind of point reads as.
var wireTypes = map[kind]map[pb.WireType]bool{
	kindTotal:   {pb.WireType_UINT32: true, pb.WireType_INT64: true, pb.WireType_UINT64: true, pb.WireType_FLOAT64: true, pb.WireType_JSON: true},
	kindSingle:  {pb.WireType_BOOL: true, pb.WireType_JSON: true},
	kindTime:    {pb.WireType_DATETIME: true, pb.WireType_STRING: true, pb.WireType_JSON: true},
	kindProduct: {pb.WireType_JSON: true, pb.WireType_STRING: true},
	kindTariff:  {pb.WireType_JSON: true, pb.WireType_STRING: true},
}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-102", Label: "IEC 60870-5-102", Operations: []string{"read", "write", "subscribe", "browse", "test"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("an IEC 102 point is one value")
	}
	if !wireTypes[a.kind][it.GetWireType()] {
		return "", fmt.Errorf("%s is not read as %s", a.key(), strings.ToLower(it.GetWireType().String()))
	}
	if _, err := pointOptions(it.GetOptionsJson()); err != nil {
		return "", err
	}
	return a.key(), nil
}

// options are a point's own options (the manifest's tag options).
type options struct {
	totals string // the integrated totals' family; empty: the connection's
	oldest bool   // the oldest period the meter holds, not the newest of the time read
}

func pointOptions(raw string) (options, error) {
	var o options
	if strings.TrimSpace(raw) == "" {
		return o, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return o, fmt.Errorf("the point's options: %w", err)
	}
	if t, _ := m["totals"].(string); t != "" {
		if _, ok := families[t]; !ok {
			return o, fmt.Errorf("no integrated totals %q (operational, reset-operational, accounting or reset-accounting)", t)
		}
		o.totals = t
	}
	switch p, _ := m["period"].(string); p {
	case "", "latest":
	case "oldest":
		o.oldest = true
	default:
		return o, fmt.Errorf("no integration period %q (latest or oldest)", p)
	}
	return o, nil
}

// lines are the devices this driver talks to, by their settings: a browse or test while a connection runs shares it.
var lines iec60870.Lines[*conn]

// shared is a user's handle on a device's connection: Close releases it.
type shared struct {
	*conn
	release func() error
}

func (s shared) Close() error { return s.release() }

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	if cn, release, ok := lines.Join(configJSON, func(c *conn) bool { return c.down.Load() }); ok {
		return shared{cn, release}, nil
	}
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	cfg, err := c.client()
	if err != nil {
		return nil, err
	}
	loc, _ := c.location()
	rw, err := c.Line.Open(ctx)
	if err != nil {
		return nil, err
	}
	cn := &conn{rw: rw, cfg: c, loc: loc, Store: iec60870.NewStore(), read: map[string]time.Time{}, sent: map[string]int64{},
		failed: make(chan error, 1), done: make(chan struct{})}
	cfg.OnState = cn.onState
	cl, err := client.New(rw, cfg)
	if err != nil {
		_ = rw.Close()
		return nil, err
	}
	cn.cl = cl
	ictx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	if err := cl.Init(ictx); err != nil {
		_ = cl.Close()
		return nil, fmt.Errorf("the meter did not answer on its link address %d (%s): %w", c.LinkAddress, c.Line, err)
	}
	cn.ready.Store(true)
	go cn.run()
	return shared{cn, lines.Add(configJSON, cn)}, nil
}

type conn struct {
	*iec60870.Store
	cl  *client.Client
	cfg Config
	// rw is the line (a serial port says what it saw when the link failed).
	rw  io.ReadWriteCloser
	loc *time.Location

	mu   sync.Mutex
	read map[string]time.Time // each request's last answer: a group of totals, a list, the clock...
	sent map[string]int64     // per subscription key, the end of the last period passed on

	ready     atomic.Bool
	down      atomic.Bool // the connection failed
	failed    chan error
	once      sync.Once
	done      chan struct{}
	closeOnce sync.Once
}

func (c *conn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.cl.Close()
}

// Failed: the meter stopped answering (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) fail(err error) {
	c.down.Store(true)
	err = iec60870.Explain(c.rw, err)
	c.once.Do(func() { c.failed <- err })
}

// onState: a link that goes down once up, or closes, has failed (the SDK opens the line again).
func (c *conn) onState(st iec102.State, err error) {
	if st == iec102.StateUp || !c.ready.Load() {
		return
	}
	if err == nil {
		err = errors.New("the meter stopped answering on its link")
	}
	c.fail(err)
}

// run sets the meter's clock as the settings ask (REE profile).
func (c *conn) run() {
	if c.cfg.ClockSync != "connect" && c.cfg.ClockSync != "periodic" {
		return
	}
	_ = c.setClock(time.Now())
	if c.cfg.ClockSync != "periodic" || c.cfg.ClockSyncS <= 0 {
		return
	}
	t := time.NewTicker(time.Duration(c.cfg.ClockSyncS) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			_ = c.setClock(time.Now())
		}
	}
}

// session runs a request; in the REE profile inside a session opened with the access key and finished after it.
func (c *conn) session(ctx context.Context, do func(ctx context.Context) error) error {
	if c.cfg.ree() {
		if err := ree.Login(ctx, c.cl, *c.cfg.AccessKey); err != nil {
			return c.linkError(fmt.Errorf("the meter refused the session (access key): %w", err))
		}
		defer func() { _ = ree.Logout(context.Background(), c.cl) }()
	}
	return c.linkError(do(ctx))
}

// linkError fails the connection on an error of the link (the meter is gone), and passes it on; a refusal of the meter
// is an answer, and leaves the connection up.
func (c *conn) linkError(err error) error {
	if err != nil && !errors.Is(err, iec102.ErrNegative) && !errors.Is(err, context.Canceled) {
		c.fail(fmt.Errorf("the meter stopped answering: %w", err))
	}
	return err
}

// refused says what a meter's refusal means.
func refused(err error) error {
	var r *iec102.RefusedError
	if errors.As(err, &r) {
		switch r.Cause() {
		case iec102.CauseUnknownRecordAddr:
			return errors.New("the meter has no such record address")
		case iec102.CauseUnknownType:
			return errors.New("the meter does not serve this request")
		case iec102.CauseNoObject:
			return errors.New("the meter has no such integrated total address")
		case iec102.CauseNoPeriod:
			return errors.New("the meter has no integration period in the time read")
		}
		return fmt.Errorf("the meter refused it (cause %d)", r.Cause())
	}
	return err
}

// Identity: the link is up and the meter answers a read of its clock.
func (c *conn) Identity(ctx context.Context) (string, error) {
	var t iec102.TimeB
	err := c.session(ctx, func(ctx context.Context) error {
		var err error
		t, err = c.cl.ReadTime(ctx)
		return err
	})
	what := drv.Say("IEC 102 meter at link address {link}, measuring point {point}", "link", c.cfg.LinkAddress, "point", c.cfg.CommonAddress)
	if c.cfg.ree() {
		what = drv.Say("IEC 102 meter at link address {link}, measuring point {point} (REE profile)", "link", c.cfg.LinkAddress, "point", c.cfg.CommonAddress)
	}
	switch {
	case err == nil:
		return drv.Identified(ctx, what, c.cfg.Line.Words(), drv.Say("its clock reads {time}", "time", t)), nil
	case errors.Is(err, iec102.ErrNegative): // a meter that does not tell its time still answers
		return drv.Identified(ctx, what, c.cfg.Line.Words(), drv.Say("it does not read out its clock")), nil
	}
	return "", fmt.Errorf("the meter did not answer: %w", err)
}
