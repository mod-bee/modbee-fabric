// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopenserver

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/od"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// Config is what core serves (/api/v1/canopen-server/internal/config): the bus, the node, its PDOs and the map.
type Config struct {
	Version int          `json:"version"`
	Link    canlink.Link `json:"link"`
	// Managed: the gateway sets the SocketCAN interface's bitrate, brings it up and restarts it after bus-off.
	Managed can.Managed `json:"managed"`
	// FD: CANopen FD (CiA 1301: USDO, 64-byte PDOs, FD emergencies) on a CAN FD bus.
	FD bool `json:"fd"`
	// NodeID is the node's ID (1..127); LSS: a master assigns it by LSS (CiA 305), and the node keeps what was stored.
	NodeID int  `json:"nodeId"`
	LSS    bool `json:"lss"`
	// The identity object (0x1018), the device type (0x1000) and the names (0x1008..0x100A).
	DeviceType      uint32 `json:"deviceType"`
	VendorID        uint32 `json:"vendorId"`
	ProductCode     uint32 `json:"productCode"`
	Revision        uint32 `json:"revision"`
	SerialNumber    uint32 `json:"serialNumber"`
	DeviceName      string `json:"deviceName"`
	SoftwareVersion string `json:"softwareVersion"`
	// Maker names what made the node, in its EDS file's name, description and creator; empty: "ModBee gateway".
	Maker string `json:"maker,omitempty"`
	// HeartbeatMs is the heartbeat producer's period (0x1017; 0: none).
	HeartbeatMs int `json:"heartbeatMs"`
	// AutoStart: the node goes Operational on its own after boot-up (no NMT master needed).
	AutoStart bool `json:"autoStart"`
	// Emergency: a mapped tag whose value is not good raises an emergency (EMCY), cleared when it is good again.
	Emergency bool `json:"emergency"`
	// The transmit PDOs' transmission: type (255 event-driven, 254 manufacturer event, 1..240 every nth SYNC, 0 on
	// the SYNC after a change), inhibit time (ms) and event timer (ms, 0: none).
	TPDOType         int `json:"tpdoType"`
	TPDOInhibitMs    int `json:"tpdoInhibitMs"`
	TPDOEventTimerMs int `json:"tpdoEventTimerMs"`
	// SyncWindowUs is the synchronous window (0x1007, µs; 0: none).
	SyncWindowUs int     `json:"syncWindowUs"`
	Points       []Point `json:"points"`
}

// Point is a row of the map: a tag as a sub-object of the node's dictionary.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	Index    int    `json:"index"`
	SubIndex int    `json:"subIndex"`
	// Type is its CANopen data type (CiA 301: BOOLEAN, INTEGER16, UNSIGNED32, REAL32, VISIBLE_STRING…).
	Type string `json:"type"`
	// Writable: a master's SDO download or RPDO reaches the tag through core's write path; otherwise read-only.
	Writable bool `json:"writable"`
	// PDO: "" (SDO only), "T1".."T512" (mapped into that transmit PDO) or "R1".."R512" (into that receive PDO).
	PDO string `json:"pdo"`
}

// placed is a row checked and ready: its data type and its PDO.
type placed struct {
	pt   Point
	t    canopen.DataType
	tpdo int
	rpdo int
}

// compiled is a config checked and ready.
type compiled struct {
	cfg    Config
	points []*placed
	// byIndex: the rows of each object, sub-index order.
	byIndex map[uint16][]*placed
	tpdos   int
	rpdos   int
}

// The data types a row may have: CiA 301's scalars and strings.
var rowTypes = []canopen.DataType{canopen.Boolean, canopen.Integer8, canopen.Integer16, canopen.Integer24, canopen.Integer32,
	canopen.Integer40, canopen.Integer48, canopen.Integer56, canopen.Integer64, canopen.Unsigned8, canopen.Unsigned16,
	canopen.Unsigned24, canopen.Unsigned32, canopen.Unsigned40, canopen.Unsigned48, canopen.Unsigned56, canopen.Unsigned64,
	canopen.Real32, canopen.Real64, canopen.VisibleString}

func (c Config) compile() (*compiled, error) {
	if err := c.Link.Check(c.frames()); err != nil {
		return nil, err
	}
	if !c.LSS && (c.NodeID < 1 || c.NodeID > 127) {
		return nil, fmt.Errorf("the node-ID is 1 to 127, not %d", c.NodeID)
	}
	if c.HeartbeatMs < 0 || c.HeartbeatMs > math.MaxUint16 {
		return nil, fmt.Errorf("the heartbeat is 0 to 65535 ms, not %d", c.HeartbeatMs)
	}
	if c.TPDOType < 0 || (c.TPDOType > 240 && c.TPDOType < 254) || c.TPDOType > 255 {
		return nil, fmt.Errorf("a transmission type is 0, 1 to 240, 254 or 255, not %d", c.TPDOType)
	}
	if c.TPDOInhibitMs < 0 || c.TPDOInhibitMs > 6553 || c.TPDOEventTimerMs < 0 || c.TPDOEventTimerMs > math.MaxUint16 {
		return nil, errors.New("the inhibit time is 0 to 6553 ms and the event timer 0 to 65535 ms")
	}
	out := &compiled{cfg: c, byIndex: map[uint16][]*placed{}}
	pdoBits := map[string]int{}
	limit := 64
	if c.FD {
		limit = 512
	}
	for _, p := range c.Points {
		t, err := canopen.ParseDataType(p.Type)
		if err != nil || !slices.Contains(rowTypes, t) {
			return nil, fmt.Errorf("%s: %q is not a data type a row may have (BOOLEAN, INTEGER32, UNSIGNED16, REAL32, VISIBLE_STRING…)", p.Path, p.Type)
		}
		if p.Index < 0x2000 || p.Index > 0x9FFF {
			return nil, fmt.Errorf("%s: index 0x%04X is outside 0x2000..0x9FFF (manufacturer and profile objects)", p.Path, p.Index)
		}
		if p.SubIndex < 0 || p.SubIndex > 254 {
			return nil, fmt.Errorf("%s: a sub-index is 0 to 254", p.Path)
		}
		pl := &placed{pt: p, t: t}
		for _, o := range out.byIndex[uint16(p.Index)] {
			if o.pt.SubIndex == p.SubIndex {
				return nil, fmt.Errorf("%s: 0x%04X sub %d is %s's already", p.Path, p.Index, p.SubIndex, o.pt.Path)
			}
			if (o.pt.SubIndex == 0) != (p.SubIndex == 0) {
				return nil, fmt.Errorf("%s: 0x%04X is one value (sub-index 0) or a record (sub-indices 1 and up), not both", p.Path, p.Index)
			}
		}
		if p.PDO != "" {
			var n int
			if _, err := fmt.Sscanf(p.PDO[1:], "%d", &n); err != nil || n < 1 || n > 512 || (p.PDO[0] != 'T' && p.PDO[0] != 'R') {
				return nil, fmt.Errorf("%s: %q is not a PDO (T1, R2…)", p.Path, p.PDO)
			}
			if t.IsVariable() {
				return nil, fmt.Errorf("%s: a text is not mapped into a PDO", p.Path)
			}
			if p.PDO[0] == 'T' {
				pl.tpdo, out.tpdos = n, max(out.tpdos, n)
			} else {
				if !p.Writable {
					return nil, fmt.Errorf("%s: a receive PDO writes the tag: the row must be writable", p.Path)
				}
				pl.rpdo, out.rpdos = n, max(out.rpdos, n)
			}
			pdoBits[p.PDO] += t.Bits()
			if pdoBits[p.PDO] > limit {
				return nil, fmt.Errorf("%s: PDO %s carries more than %d bits", p.Path, p.PDO, limit)
			}
		}
		out.byIndex[uint16(p.Index)] = append(out.byIndex[uint16(p.Index)], pl)
		out.points = append(out.points, pl)
	}
	for _, rows := range out.byIndex {
		slices.SortFunc(rows, func(a, b *placed) int { return a.pt.SubIndex - b.pt.SubIndex })
	}
	return out, nil
}

func (c Config) frames() string {
	if c.FD {
		return "fd"
	}
	return "classic"
}

// node is what the node is made with: when it changes the node is made again (a boot-up the master sees).
func (c *compiled) node() string {
	cfg := c.cfg
	cfg.Version, cfg.Points = 0, nil
	return fmt.Sprintf("%+v", cfg)
}

// objects are the dictionary's objects for the map: a VAR for a row at sub-index 0, a RECORD of the rows of one index
// otherwise (its sub-index 0 the highest sub-index).
func (c *compiled) objects() []*od.Object {
	idx := make([]uint16, 0, len(c.byIndex))
	for i := range c.byIndex {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	out := make([]*od.Object, 0, len(idx))
	for _, i := range idx {
		rows := c.byIndex[i]
		if rows[0].pt.SubIndex == 0 {
			o := od.NewVar(i, rows[0].pt.Path, rows[0].t, access(rows[0]), nil)
			o.Subs[0].PDOMappable = !rows[0].t.IsVariable()
			out = append(out, o)
			continue
		}
		subs := []*od.Variable{od.Sub(0, "Highest sub-index supported", canopen.Unsigned8, od.AccessConst, uint8(rows[len(rows)-1].pt.SubIndex))}
		for _, r := range rows {
			v := od.Sub(uint8(r.pt.SubIndex), r.pt.Path, r.t, access(r), nil)
			v.PDOMappable = !r.t.IsVariable()
			subs = append(subs, v)
		}
		out = append(out, od.NewRecord(i, recordName(rows), subs...))
	}
	return out
}

func access(p *placed) od.Access {
	if p.pt.Writable {
		return od.AccessRW
	}
	return od.AccessRO
}

// recordName is a record's name: its rows' common folder, or its first row's path.
func recordName(rows []*placed) string {
	first := rows[0].pt.Path
	if i := strings.LastIndex(first, "/"); i > 0 {
		folder := first[:i]
		if !slices.ContainsFunc(rows, func(r *placed) bool { return !strings.HasPrefix(r.pt.Path, folder+"/") }) {
			return folder
		}
	}
	return first
}

// encode is a tag's value as a sub-object's bytes, or why it does not fit the data type (its range included).
func encode(t canopen.DataType, v any) ([]byte, error) {
	switch x := v.(type) {
	case float64:
		switch {
		case t == canopen.Boolean:
			return canopen.Encode(t, x != 0)
		case t.IsInteger():
			if x != math.Trunc(x) {
				return nil, fmt.Errorf("%v is not a whole number", x)
			}
			if t.IsSigned() {
				return canopen.Encode(t, int64(x))
			}
			if x < 0 {
				return nil, fmt.Errorf("%v is below 0", x)
			}
			return canopen.Encode(t, uint64(x))
		}
	case bool:
		if t.IsInteger() || t.IsFloat() {
			n := 0.0
			if x {
				n = 1
			}
			return encode(t, n)
		}
	case string:
		if t != canopen.VisibleString {
			return nil, fmt.Errorf("text is not a %s", t)
		}
	}
	return canopen.Encode(t, v)
}

// decode is a sub-object's bytes as the tag's value.
func decode(t canopen.DataType, b []byte) (any, error) {
	v, err := canopen.Decode(t, b)
	if f, ok := v.(float32); ok {
		return float64(f), err
	}
	return v, err
}
