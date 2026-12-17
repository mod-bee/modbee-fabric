// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"math"
	"strconv"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/server"
)

// The gateway's qualities (OPC DA codes, as core keeps them).
const (
	qualityGood         = 192
	qualityLastKnown    = 257
	qualityStale        = 516
	qualityNotConnected = 522
)

// octetMax is the longest octet string DNP3 carries.
const octetMax = 255

// flagsOf is a tag's quality as DNP3 flags. Good: ONLINE. The last value of a device the gateway lost: ONLINE and
// COMM_LOST. Stale (not read lately): ONLINE and RESTART, as a value not updated since. Not connected or bad:
// COMM_LOST without ONLINE. No value yet: RESTART only.
func flagsOf(q int, have bool) app.Flags {
	switch {
	case !have:
		return app.FlagRestart
	case q == qualityGood || q == 2:
		return app.FlagOnline
	case q == qualityLastKnown:
		return app.FlagOnline | app.FlagCommLost
	case q == qualityStale:
		return app.FlagOnline | app.FlagRestart
	}
	return app.FlagCommLost
}

// number is a live value as a number: a bool is 0 or 1, text a number it spells. Core's values are JSON's (float64);
// a value handed over in-process may be any of Go's numbers.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		return number(float64(x))
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case int:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint32:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

// valueOf is a tag's live value as the point's DNP3 object, stamped ts (0: the outstation stamps it). A value that has
// no form of the point's (text in a counter, a double-bit state past 3) keeps ONLINE off.
func valueOf(t server.PointType, v any, q int, have bool, ts app.Timestamp) app.Value {
	f := flagsOf(q, have)
	n, isNum := number(v)
	if have && !isNum && t != server.OctetString && v != nil {
		f = f&^app.FlagOnline | app.FlagCommLost
	}
	switch t {
	case server.BinaryInput, server.BinaryOutput:
		return app.Binary{Value: isNum && n != 0, Flags: f, Time: ts}
	case server.DoubleBitInput:
		d := app.DoubleBitIndeterminate
		if isNum && n >= 0 && n <= 3 && n == math.Trunc(n) {
			d = app.DoubleBit(n)
		} else if have {
			f = f&^app.FlagOnline | app.FlagCommLost
		}
		return app.DoubleBitBinary{Value: d, Flags: f, Time: ts}
	case server.Counter:
		c := uint32(0)
		switch r := math.Round(n); {
		case r < 0:
			f |= app.FlagDiscontinuity
		case r > math.MaxUint32:
			c, f = math.MaxUint32, f|app.FlagDiscontinuity
		default:
			c = uint32(r)
		}
		return app.Counter{Value: c, Flags: f, Time: ts}
	case server.AnalogInput, server.AnalogOutput:
		return app.Analog{Value: n, Flags: f, Time: ts}
	case server.OctetString:
		var b []byte
		switch x := v.(type) {
		case string:
			b = []byte(x)
		case nil:
		default:
			if isNum {
				b = []byte(strconv.FormatFloat(n, 'g', -1, 64))
			}
		}
		if len(b) > octetMax {
			b = b[:octetMax]
		}
		if len(b) == 0 {
			b = []byte{0}
		}
		return app.OctetString{Data: b}
	}
	return nil
}
