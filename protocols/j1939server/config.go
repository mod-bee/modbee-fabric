// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939server

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-canbus/candb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/j1939"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
)

// Config is what core serves (/api/v1/j1939-server/internal/config): the bus, what the gateway is on it, and the map.
type Config struct {
	Version int           `json:"version"`
	Link    canlink.Link  `json:"link"`
	Managed can.Managed   `json:"managed"`
	Station j1939.Station `json:"station"`
	// ByteOrder: "little" (the default) or "big", for a value at a group's byte that does not say.
	ByteOrder string `json:"byteOrder"`
	// Database is a CAN database (DBC, KCD or ARXML) whose signals the map may name.
	Database string  `json:"database"`
	Points   []Point `json:"points"`
}

// Point is a row of the map: a tag the device sends, or takes from what others send.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	// Address is the J1939 driver's: spn:110, Message.Signal, pgn:65280:3 (with its wire type, a bool's bit and its byte
	// order). A row that sends may name the device a group is for (@0), one that takes the device it is from. A row that
	// sends may be a fault: fault:110/0 is reported while its tag is true, and fault:110/0:stop lights that lamp.
	Address   string `json:"address"`
	WireType  string `json:"wireType"`
	Bit       int    `json:"bit"`
	ByteOrder string `json:"byteOrder"`
	// Direction: "transmit" (the tag's value onto the network) or "receive" (the network's value written to the tag).
	Direction string `json:"direction"`
	// Send (transmit): "cycle" (every PeriodMs; 0: as the database says, or else every second), "change" (when the value
	// changes) or "request" (only when it is asked for). Every group answers when it is asked for.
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

// usualCycle is how often a group is sent when nobody says how often, and always the faults.
const usualCycle = time.Second

// row is a point checked: where its value lies, or the fault it is.
type row struct {
	pt    Point
	place *j1939.Place
	fault *fault
}

type fault struct {
	j1939.Fault
	lamp byte
}

// target names a group the device sends, and whom to.
type target struct {
	pgn uint32
	dst uint8
}

func (t target) String() string {
	if t.dst == j1939bus.Broadcast {
		return fmt.Sprintf("group %d", t.pgn)
	}
	return fmt.Sprintf("group %d to address %d", t.pgn, t.dst)
}

// groupOut is a group the device sends and its rows.
type groupOut struct {
	target
	priority uint8
	rows     []*row
	change   bool
	period   time.Duration
}

type compiled struct {
	cfg  Config
	outs map[target]*groupOut
	ins  []*row
}

var faultForm = regexp.MustCompile(`(?i)^fault:(\d{1,6})/(\d{1,2})(?::(protect|warning|stop|malfunction|none))?$`)

func readFault(address string) (*fault, error) {
	m := faultForm.FindStringSubmatch(strings.TrimSpace(address))
	if m == nil {
		return nil, fmt.Errorf("%q is not a fault: fault:110/0 is parameter 110 with failure mode 0, fault:110/0:stop lights the stop lamp too", address)
	}
	spn, _ := strconv.Atoi(m[1])
	fmi, _ := strconv.Atoi(m[2])
	if spn == 0 || spn >= 1<<19 || fmi > 31 {
		return nil, fmt.Errorf("%s: a parameter's number is 1 to %d, a failure mode's 0 to 31", address, 1<<19-1)
	}
	return &fault{Fault: j1939.Fault{SPN: uint32(spn), FMI: uint8(fmi)}, lamp: j1939.Lamps()[cmp.Or(strings.ToLower(m[3]), "warning")]}, nil
}

func (c Config) compile() (*compiled, error) {
	if err := c.Link.Check("classic"); err != nil {
		return nil, err
	}
	if c.Station.ListenOnly {
		return nil, errors.New("a device on the network has an address: it does not only listen")
	}
	if err := c.Station.Check(); err != nil {
		return nil, err
	}
	var db *candb.Database
	if c.Database != "" {
		var err error
		if db, err = can.Database(c.Database); err != nil {
			return nil, err
		}
	}
	out := &compiled{cfg: c, outs: map[target]*groupOut{}}
	for _, p := range c.Points {
		if err := out.add(p, db); err != nil {
			return nil, fmt.Errorf("%s: %w", p.Path, err)
		}
	}
	return out, nil
}

func (c *compiled) add(p Point, db *candb.Database) error {
	r := &row{pt: p}
	t := target{j1939.Faults, j1939bus.Broadcast}
	priority := uint8(6)
	var err error
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(p.Address)), "fault:") {
		if r.fault, err = readFault(p.Address); err != nil {
			return err
		}
		if p.Direction == dirReceive {
			return errors.New("a fault is sent, not received")
		}
		p.Send, p.PeriodMs = sendCycle, 0
	} else {
		order := cmp.Or(p.ByteOrder, c.cfg.ByteOrder)
		if r.place, err = j1939.Serve(p.Address, p.WireType, p.Bit, order != "big", db); err != nil {
			return err
		}
		t.pgn, priority = r.place.PGN(), r.place.Priority()
	}
	switch p.Direction {
	case dirReceive:
		c.ins = append(c.ins, r)
		return nil
	case dirTransmit:
	default:
		return fmt.Errorf("a row transmits or receives, not %q", p.Direction)
	}
	if r.place != nil {
		if to, one := r.place.Device(); one {
			if !j1939bus.ToOne(t.pgn) {
				return fmt.Errorf("group %d goes to everybody: write %s without the device's address", t.pgn, r.place)
			}
			t.dst = to
		}
	}
	g := c.outs[t]
	if g == nil {
		g = &groupOut{target: t, priority: priority}
		c.outs[t] = g
	}
	g.rows = append(g.rows, r)
	switch p.Send {
	case sendChange:
		g.change = true
	case sendCycle:
		period := time.Duration(p.PeriodMs) * time.Millisecond
		if period == 0 && r.place != nil {
			period = r.place.Cycle()
		}
		if period == 0 {
			period = usualCycle
		}
		if period < 10*time.Millisecond || period > time.Hour {
			return errors.New("a row is sent every 10 ms to 1 hour")
		}
		if g.period == 0 || period < g.period {
			g.period = period
		}
	case sendRequest:
	default:
		return fmt.Errorf("a row sends on cycle, change or request, not %q", p.Send)
	}
	return nil
}
