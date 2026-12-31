// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec101 is the gateway's IEC 60870-5-101 driver, the controlling station of a telecontrol station or
// substation RTU on a serial line, on otfabric's go-iec60870-5. IEC 101 carries the ASDUs of IEC 104, so what the
// gateway does with a station - points with their quality flags and time tags, commands, set points and parameters,
// interrogations, counters, clock synchronisation with the delay acquisition, browse - is the IEC 60870-5 family's
// controlling station (internal/iec60870). This package brings the serial link: a port on the gateway or a serial
// server, FT 1.2 frames, unbalanced transmission (the gateway polls the station's class 1 and 2 data) or balanced
// transmission (both ends send, the line tested when idle), and the field sizes the station is set to.
package iec101

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// features: IEC 101 has the delay acquisition; it has no files over this library, and no redundancy groups.
var features = iec60870.Features{Delay: true}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-101", Label: "IEC 60870-5-101", Operations: []string{"read", "write", "subscribe", "browse", "test", "select"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) { return iec60870.Validate(it, features) }

// Command: how a write acts (driver.Commander; iec60870.Command).
func (Protocol) Command(it *pb.Item) drv.Command { return iec60870.Command(it) }

// key is an address as reports name it ("1/0.0.100" is folded to "1/100").
func key(address string) (string, error) { return iec60870.Check(address, features) }

// lines are the stations this driver talks to, by their settings: a browse or test while a connection runs shares it.
var lines iec60870.Lines[*iec60870.Conn]

// shared is a user's handle on a station's connection: Close releases it.
type shared struct {
	*iec60870.Conn
	release func() error
}

func (s shared) Close() error { return s.release() }

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	if cn, release, ok := lines.Join(configJSON, (*iec60870.Conn).Down); ok {
		return shared{cn, release}, nil
	}
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	p, err := c.params()
	if err != nil {
		return nil, err
	}
	rw, err := c.Line.Open(ctx)
	if err != nil {
		return nil, err
	}
	l := &station{cfg: c, rw: rw}
	cn := iec60870.NewConn(c.App, iec60870.Options{Originator: uint8(c.Originator), Features: features, Params: p.ASDU, Live: l.silent, Identity: l.identity})
	l.conn = cn
	cfg := c.client(p)
	cfg.Handler = cn.OnASDU
	cfg.OnState = l.onState
	cl, err := client.New(rw, cfg)
	if err != nil {
		_ = rw.Close()
		return nil, err
	}
	l.cl = cl
	cn.Attach(cl)
	wctx, cancel := context.WithTimeout(ctx, c.Timeout())
	defer cancel()
	if err := cl.WaitUp(wctx); err != nil {
		_ = cl.Close()
		return nil, fmt.Errorf("the station did not answer on its link address %d (%s): %w", c.LinkAddress, c.Line, err)
	}
	cn.Start()
	go l.watch()
	return shared{cn, lines.Add(configJSON, cn)}, nil
}

// station is the connection's serial link to the station.
type station struct {
	cfg  Config
	conn *iec60870.Conn
	cl   *client.Client
	rw   io.ReadWriteCloser
}

// onState: a link that goes down once up has failed (the SDK opens the line again).
func (s *station) onState(st iec101.State, err error) {
	if st == iec101.StateUp || !s.conn.Ready() {
		return // up, or still coming up: Dial says how that ends
	}
	if err == nil {
		err = errors.New("the station stopped answering on its link")
	}
	s.conn.Fail(iec60870.Explain(s.rw, err))
}

// watch: the line itself failed (the port went away, the serial server closed the connection).
func (s *station) watch() {
	<-s.cl.Done()
	if err := s.cl.Err(); err != nil {
		s.conn.Fail(iec60870.Explain(s.rw, fmt.Errorf("the line failed: %w", err)))
	}
}

// silent is why the station counts as gone, or nil.
func (s *station) silent() error {
	if s.cl == nil || s.cl.State() != iec101.StateUp {
		return errors.New("the station stopped answering on its link")
	}
	return nil
}

// identity: the station's link is up (polled all the time in unbalanced transmission, tested when idle in balanced).
func (s *station) identity(ctx context.Context) (string, error) {
	if err := s.silent(); err != nil {
		return "", err
	}
	first := drv.Say("IEC 101 station at link address {link} (link up, unbalanced)", "link", s.cfg.LinkAddress)
	if s.cfg.LinkMode == "balanced" {
		first = drv.Say("IEC 101 station at link address {link} (link up, balanced)", "link", s.cfg.LinkAddress)
	}
	return drv.Identified(ctx, first, s.cfg.Line.Words()), nil
}
