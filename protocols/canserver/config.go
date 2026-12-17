// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canserver

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/otfabric/go-canbus/candb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// Config is what core serves (/api/v1/can-server/internal/config): the bus, its frames, the database and the map.
type Config struct {
	Version int          `json:"version"`
	Link    canlink.Link `json:"link"`
	Managed can.Managed  `json:"managed"`
	// Frames: "classic", "fd" or "xl" (the bus carries CAN FD, or CAN XL, frames as well); BRS: CAN FD frames switch to
	// the data bitrate.
	Frames string `json:"frames"`
	BRS    bool   `json:"brs"`
	// ByteOrder: "little" (Intel, the default) or "big" (Motorola), for a value at a byte that does not say.
	ByteOrder string `json:"byteOrder"`
	// Database is a CAN database (DBC, KCD or ARXML) whose signals the map may name.
	Database string `json:"database"`
	// ISO-TP: frames padded to their full length; messages in CAN FD frames.
	ISOTPPadding bool    `json:"isotpPadding"`
	ISOTPFD      bool    `json:"isotpFD"`
	Points       []Point `json:"points"`
}

// Point is a row of the map: a tag the transmitter lays into frames it sends, or takes from frames it receives.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	// Address is the CAN driver's (0x123:2, 0x18FEF100:3, xl:0x123:4, Message.Signal, isotp:0x7E0/0x7E8), with the
	// wire type a value at a byte is read as, a bool's bit and its byte order ("": the config's).
	Address   string `json:"address"`
	WireType  string `json:"wireType"`
	Bit       int    `json:"bit"`
	ByteOrder string `json:"byteOrder"`
	// Direction: "transmit" (the tag's value onto the bus) or "receive" (the bus's value written to the tag).
	Direction string `json:"direction"`
	// Send (transmit): "change" (when the value changes, and on a remote frame), "cycle" (every PeriodMs; 0: the
	// database's cycle time, and on a remote frame) or "request" (only on a remote frame; an ISO-TP link: when a
	// message arrives on its receive identifier).
	Send     string `json:"send"`
	PeriodMs int    `json:"periodMs"`
}

const (
	dirTransmit = "transmit"
	dirReceive  = "receive"
	sendChange  = "change"
	sendCycle   = "cycle"
	sendRequest = "request"
)

// row is a point checked: how its value lies.
type row struct {
	pt  Point
	srv *can.Served
}

// frameOut is a transmitted frame (or ISO-TP link) and its rows: it sends on a change of any row that sends changes,
// every period (the shortest of its cyclic rows), and on request.
type frameOut struct {
	frame  can.FrameKey
	link   can.TPLink
	isLink bool
	rows   []*row
	change bool
	period time.Duration
	// length is the payload's length at the start (a database message's, else the rows' reach), fd and brs its frames'.
	length  int
	fd, brs bool
}

func (f *frameOut) name() string {
	if f.isLink {
		return f.link.String()
	}
	return f.frame.String()
}

// compiled is a config checked and ready.
type compiled struct {
	cfg  Config
	db   *candb.Database
	outs []*frameOut
	ins  []*row
}

func (c Config) compile() (*compiled, error) {
	if c.Frames == "" {
		c.Frames = "classic"
	}
	if !slices.Contains([]string{"classic", "fd", "xl"}, c.Frames) {
		return nil, fmt.Errorf("frames are classic, fd or xl, not %q", c.Frames)
	}
	if err := c.Link.Check(c.Frames); err != nil {
		return nil, err
	}
	out := &compiled{cfg: c}
	if c.Database != "" {
		db, err := can.Database(c.Database)
		if err != nil {
			return nil, err
		}
		out.db = db
	}
	little := c.ByteOrder != "big"
	byFrame := map[string]*frameOut{}
	received := map[string]string{}
	for _, p := range c.Points {
		order := little
		if p.ByteOrder != "" {
			order = p.ByteOrder != "big"
		}
		s, err := can.Serve(p.Address, p.WireType, p.Bit, order, out.db)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Path, err)
		}
		r := &row{pt: p, srv: s}
		key := ""
		f, isFrame := s.Frame()
		l, _ := s.Link()
		if isFrame {
			key = f.String()
			if f.XL && c.Frames != "xl" {
				return nil, fmt.Errorf("%s: a CAN XL frame needs a bus whose frames are xl", p.Path)
			}
		} else {
			key = l.String()
		}
		switch p.Direction {
		case dirReceive:
			if o := byFrame[key]; o != nil {
				return nil, fmt.Errorf("%s: %s is transmitted by %s: a frame is sent or received, not both", p.Path, key, o.rows[0].pt.Path)
			}
			received[key] = p.Path
			out.ins = append(out.ins, r)
		case dirTransmit:
			if other, ok := received[key]; ok {
				return nil, fmt.Errorf("%s: %s is received by %s: a frame is sent or received, not both", p.Path, key, other)
			}
			o := byFrame[key]
			if o == nil {
				o = &frameOut{frame: f, link: l, isLink: !isFrame}
				byFrame[key] = o
				out.outs = append(out.outs, o)
			}
			o.rows = append(o.rows, r)
			switch p.Send {
			case sendChange:
				o.change = true
			case sendCycle:
				period := time.Duration(p.PeriodMs) * time.Millisecond
				if period == 0 {
					period = s.Cycle()
				}
				if period < 10*time.Millisecond || period > time.Hour {
					return nil, fmt.Errorf("%s: a cyclic row's period is 10 ms to 1 hour (its database message gives none)", p.Path)
				}
				if o.period == 0 || period < o.period {
					o.period = period
				}
			case sendRequest:
			default:
				return nil, fmt.Errorf("%s: a row sends on change, cycle or request, not %q", p.Path, p.Send)
			}
			if m := s.Message(); m != nil {
				o.length = max(o.length, m.Length)
				o.fd, o.brs = o.fd || m.FD, o.brs || m.BRS
			}
		default:
			return nil, fmt.Errorf("%s: a row transmits or receives, not %q", p.Path, p.Direction)
		}
	}
	for _, o := range out.outs {
		if o.isLink {
			continue
		}
		if o.fd && c.Frames == "classic" {
			return nil, fmt.Errorf("%s is a CAN FD frame, and the bus's frames are classical", o.name())
		}
		if !o.fd && !o.frame.XL {
			o.brs = c.BRS
		}
	}
	if len(out.outs) == 0 && len(out.ins) == 0 && len(c.Points) > 0 {
		return nil, errors.New("the map has no row to send or receive")
	}
	return out, nil
}
