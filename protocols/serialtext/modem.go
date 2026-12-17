// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-serial"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// readModem fills the modem points of a read: an input from one status read of the port, an output as last set.
// A port that cannot report its lines (a pseudo-terminal, a TCP line) reads its inputs bad, never false.
func (c *conn) readModem(items []*pb.Item, pts []*point, out []*pb.Value) {
	var (
		st     serial.ModemStatus
		stErr  error
		stAt   time.Time
		asked  bool
		inputs = func(s serial.ModemStatus) map[string]bool {
			return map[string]bool{"cts": s.CTS, "dsr": s.DSR, "ri": s.RI, "dcd": s.DCD}
		}
	)
	for i, p := range pts {
		if p == nil || p.modem == "" {
			continue
		}
		id := items[i].GetItemId()
		if modemLines[p.modem] {
			c.mu.Lock()
			s, ok := c.output[p.modem]
			c.mu.Unlock()
			if !ok {
				out[i] = drv.Bad(id, drv.QualityBad, time.Now().UnixMilli())
				continue
			}
			out[i] = drv.ToValue(id, s.text == "1", s.at.UnixMilli())
			continue
		}
		if !asked {
			asked, stAt = true, time.Now()
			if c.lines == nil {
				stErr = errors.New("no modem lines")
			} else {
				st, stErr = c.lines.ModemStatus()
			}
		}
		if stErr != nil {
			out[i] = drv.Bad(id, drv.QualityBad, stAt.UnixMilli())
			continue
		}
		out[i] = drv.ToValue(id, inputs(st)[p.modem], stAt.UnixMilli())
	}
}

// lineState is the state a value written to a modem output asks for.
func lineState(v *pb.Value) (bool, error) {
	x, err := drv.FromValue(v)
	if err != nil {
		return false, err
	}
	switch t := x.(type) {
	case bool:
		return t, nil
	case float64:
		if t == 0 || t == 1 {
			return t == 1, nil
		}
	case int64:
		if t == 0 || t == 1 {
			return t == 1, nil
		}
	case uint64:
		if t == 0 || t == 1 {
			return t == 1, nil
		}
	}
	return false, fmt.Errorf("%v: a modem line is set with true or false", x)
}

// writeModem sets a modem output (dtr or rts) and keeps its state for reads.
func (c *conn) writeModem(p *point, v *pb.Value) error {
	name := strings.ToUpper(p.modem)
	if !modemLines[p.modem] {
		return fmt.Errorf("%s is an input of the port: it is read, not written (DTR and RTS are written)", name)
	}
	on, err := lineState(v)
	if err != nil {
		return err
	}
	return c.setLine(p.modem, on)
}

// setLine drives DTR or RTS and records the state it was set to.
func (c *conn) setLine(line string, on bool) error {
	name := strings.ToUpper(line)
	if c.lines == nil {
		return fmt.Errorf("%s is a serial port's modem line; a TCP line has none", name)
	}
	set := c.lines.SetDTR
	if line == "rts" {
		set = c.lines.SetRTS
	}
	if err := set(on); err != nil {
		if errors.Is(err, serial.ErrLineInUse) {
			return fmt.Errorf("%s is driven by the connection's flow control or RS-485 mode: %w", name, err)
		}
		return fmt.Errorf("cannot set %s on %s (does the port have modem lines?): %w", name, c.s.where(), err)
	}
	text := "0"
	if on {
		text = "1"
	}
	c.mu.Lock()
	c.output[line] = sentValue{text, time.Now()}
	c.mu.Unlock()
	return nil
}

// setLinesOnOpen sets DTR and RTS as the connection asks once the port is open.
func (c *conn) setLinesOnOpen() error {
	for _, l := range []struct{ line, want string }{{"dtr", c.s.DTROnOpen}, {"rts", c.s.RTSOnOpen}} {
		if l.want == "" || l.want == "keep" {
			continue
		}
		if err := c.setLine(l.line, l.want == "on"); err != nil {
			return err
		}
	}
	return nil
}
