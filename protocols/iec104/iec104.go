// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec104 is the gateway's IEC 60870-5-104 driver, the controlling station of a substation RTU or telecontrol
// station over TCP, on otfabric's go-iec60870-5. What it does with a station - points with their quality flags and
// time tags, commands, station functions, files, browse - is the IEC 60870-5 family's controlling station
// (internal/iec60870); this package brings the TCP link: supervised by its t3 test frames and t1, over TLS and IEC
// 62351-5 secure authentication when set, and over a redundancy group when the station has more paths.
package iec104

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// features: IEC 104 has files and redundancy groups.
var features = iec60870.Features{Files: true, Switchover: true}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-104", Label: "IEC 60870-5-104", Operations: []string{"read", "write", "subscribe", "browse", "test", "select"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) { return iec60870.Validate(it, features) }

// Command: how a write acts (driver.Commander; iec60870.Command).
func (Protocol) Command(it *pb.Item) drv.Command { return iec60870.Command(it) }

// key is an address as reports name it ("47/1.0.11" is folded to "47/65547").
func key(address string) (string, error) { return iec60870.Check(address, features) }

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if c.Port == 0 {
		c.Port = 2404
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	opts, ap, err := c.options(ctx)
	if err != nil {
		return nil, err
	}
	addrs, err := c.addrs()
	if err != nil {
		return nil, err
	}
	l := &link{cfg: c}
	var group *client.Group
	o := iec60870.Options{Originator: uint8(c.Originator), Features: features, Params: ap, Live: l.silent, Identity: l.identity}
	if len(addrs) > 1 {
		o.Switchover = func(ctx context.Context) error { return group.Switchover(ctx) }
	}
	cn := iec60870.NewConn(c.App, o)
	l.conn = cn
	opts = append(opts, client.WithHandler(client.HandlerFunc(cn.OnASDU)))
	if len(addrs) == 1 {
		cl, err := client.Dial(ctx, addrs[0], append(opts, client.WithStateHandler(l.onState))...)
		if err != nil {
			return nil, err
		}
		cn.Attach(cl)
		l.active = func() *client.Client {
			if cl.State() == iec104.StateStarted {
				return cl
			}
			return nil
		}
	} else {
		g, err := client.NewGroup(addrs, append(opts, client.WithSwitchHandler(l.onSwitch))...)
		if err != nil {
			return nil, err
		}
		if err := g.Connect(ctx); err != nil {
			_ = g.Close()
			return nil, err
		}
		group = g
		cn.Attach(g)
		l.active, l.paths = g.Active, len(addrs)
	}
	cn.Start()
	return cn, nil
}

// link is the connection's TCP side: the connection with data transfer started, or a redundancy group's active path.
type link struct {
	cfg    Config
	conn   *iec60870.Conn
	active func() *client.Client // the connection with data transfer started, or nil
	paths  int                   // a redundancy group's paths (0: one connection)
}

// onState: a connection that leaves data transfer once started has failed (the SDK redials).
func (l *link) onState(st iec104.State, err error) {
	if st == iec104.StateStarted || !l.conn.Ready() {
		return // started, or still connecting: Dial says how that ends
	}
	l.conn.Fail(err)
}

// onSwitch: a redundancy group moved data transfer to another path (the station is interrogated again there), or has
// no path left (the connection has failed).
func (l *link) onSwitch(active *client.Client) {
	if l.conn == nil || !l.conn.Ready() {
		return
	}
	if active == nil {
		l.conn.Fail(errors.New("no path to the station answers (every connection of the redundancy group is down)"))
		return
	}
	l.conn.Reinterrogate()
}

// silent is why the station counts as gone, or nil.
func (l *link) silent() error {
	if l.active() == nil {
		return errors.New("the station stopped answering (no reply to a test frame, or the connection closed)")
	}
	return nil
}

// identity: the station answers a test frame on the connection with data transfer started.
func (l *link) identity(ctx context.Context) (string, error) {
	cl := l.active()
	if cl == nil {
		return "", errors.New("the station did not start data transfer")
	}
	if err := cl.TestLink(ctx); err != nil {
		return "", fmt.Errorf("the station did not answer a test frame: %w", err)
	}
	var how []string
	if l.cfg.TLS {
		how = append(how, "TLS")
	}
	if l.cfg.Secure {
		how = append(how, "secure authentication")
	}
	if l.paths > 0 {
		how = append(how, fmt.Sprintf("redundancy group of %d paths", l.paths))
	}
	s := fmt.Sprintf("IEC 104 station at %s (data transfer started", cl.Addr())
	if len(how) > 0 {
		s += ", " + strings.Join(how, ", ")
	}
	return s + ")", nil
}
