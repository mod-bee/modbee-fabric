// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	canbus "github.com/otfabric/go-canbus"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/mpdo"
	"github.com/otfabric/go-canopen/pdo"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func (p point) pdoKey() pdoKey { return pdoKey{p.node, p.transmit, p.pdo} }

// pdoConfig is a node's PDO configuration: as last read or written, else read over SDO now.
func (c *conn) pdoConfig(ctx context.Context, k pdoKey) (pdo.Config, error) {
	c.mu.Lock()
	cfg, ok := c.pdos[k]
	c.mu.Unlock()
	if ok {
		return cfg, nil
	}
	cfg, err := c.m.ReadPDO(ctx, canopen.NodeID(k.node), k.transmit, k.n)
	if err != nil {
		return pdo.Config{}, fmt.Errorf("reading the configuration of %s of node %d: %w", pdoName(k.transmit, k.n), k.node, err)
	}
	c.mu.Lock()
	c.pdos[k] = cfg
	c.mu.Unlock()
	return cfg, nil
}

// cobOf is the COB-ID a PDO point's frames come with: the predefined connection set's for a value positioned by byte
// in PDOs 1 to 4, else the node's own configuration's.
func (c *conn) cobOf(ctx context.Context, p point) (canopen.COBID, error) {
	if p.kind == kindPDO && p.pdo <= 4 {
		if p.transmit {
			return canopen.NewCOBID(canopen.DefaultTPDO(p.pdo, canopen.NodeID(p.node))), nil
		}
		return canopen.NewCOBID(canopen.DefaultRPDO(p.pdo, canopen.NodeID(p.node))), nil
	}
	cfg, err := c.pdoConfig(ctx, p.pdoKey())
	if err != nil {
		return 0, err
	}
	if !cfg.COBID.Valid() {
		return 0, fmt.Errorf("%s of node %d is not in use (its COB-ID is marked invalid)", pdoName(p.transmit, p.pdo), p.node)
	}
	return cfg.COBID, nil
}

// unpack splits a PDO's data into its mapped objects' values.
func (c *conn) unpack(m pdo.Mapping, data []byte) ([][]byte, error) {
	if c.cfg.FD {
		return pdo.UnpackFD(m, data)
	}
	return pdo.Unpack(m, data)
}

func (c *conn) pack(m pdo.Mapping, values [][]byte) ([]byte, error) {
	if c.cfg.FD {
		return pdo.PackFD(m, values)
	}
	return pdo.Pack(m, values)
}

// objectIn is the value of a point's object in a PDO frame: where the node's mapping puts it, or, in an MPDO, when
// the message names it (in source address mode, from the point's node).
func (c *conn) objectIn(p point, data []byte) ([]byte, bool) {
	c.mu.Lock()
	cfg, ok := c.pdos[p.pdoKey()]
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	if cfg.MPDO != 0 {
		m, err := mpdo.ParseMessage(data)
		if err != nil || int(m.Index) != p.index || int(m.SubIndex) != p.subIndex || (!m.DAM && int(m.Node) != p.node) {
			return nil, false
		}
		return slices.Clone(m.Data[:]), true
	}
	values, err := c.unpack(cfg.Mapping, data)
	if err != nil {
		return nil, false
	}
	for i, e := range cfg.Mapping {
		if int(e.Index) == p.index && int(e.SubIndex) == p.subIndex {
			return values[i], true
		}
	}
	return nil, false
}

// maxPDO is how many bytes a PDO carries on this network.
func (c *conn) maxPDO() int {
	if c.cfg.FD {
		return pdoBytesFD
	}
	return pdoBytes
}

// sendPDO puts a PDO frame on the bus (a CAN FD frame on a CANopen FD network); the points following it hear it.
func (c *conn) sendPDO(ctx context.Context, cob canopen.COBID, data []byte) error {
	if len(data) > c.maxPDO() {
		return fmt.Errorf("%d bytes do not fit a PDO (%d at most)", len(data), c.maxPDO())
	}
	var f canbus.Frame
	var err error
	switch {
	case c.cfg.FD:
		f, err = canbus.NewFD(cob.ID(), cob.Extended(), c.cfg.BRS, canbus.PadFD(data, 0))
	case cob.Extended():
		f, err = canbus.NewExtended(cob.ID(), data)
	default:
		f, err = canbus.NewStandard(cob.ID(), data)
	}
	if err != nil {
		return err
	}
	return loopBus{Bus: c.bus, sent: c.sent}.Send(ctx, &f)
}

// writePDO sends a PDO with a value: positioned, laid over the last frame of the PDO (so the rest of it stays);
// unpositioned, the whole PDO.
func (c *conn) writePDO(ctx context.Context, p point, x any) error {
	cob, err := c.cobOf(ctx, p)
	if err != nil {
		return err
	}
	c.follow(ctx, []point{p}) // what the bus carries next keeps the value read back current
	if !p.positioned {
		b, err := encoded(p, x)
		if err != nil {
			return err
		}
		return c.sendPDO(ctx, cob, b)
	}
	if bits := fixedBits(p.dataType) * p.elements; bits > 0 && p.byteOffset*8+p.bitOffset+bits > c.maxPDO()*8 {
		return fmt.Errorf("%d x %s from byte %d runs past the PDO's %d bytes", p.elements, p.dataType, p.byteOffset, c.maxPDO())
	}
	c.mu.Lock()
	payload := slices.Clone(c.frames[frameKey(cob)])
	c.mu.Unlock()
	if p.dataType == "BOOLEAN" {
		on, err := scalarValue(pb.WireType_BOOL, x)
		if err != nil {
			return fmt.Errorf("a BOOLEAN takes true or false: %w", err)
		}
		for len(payload) <= p.byteOffset {
			payload = append(payload, 0)
		}
		if on.(bool) {
			payload[p.byteOffset] |= 1 << p.bitOffset
		} else {
			payload[p.byteOffset] &^= 1 << p.bitOffset
		}
		return c.sendPDO(ctx, cob, payload)
	}
	b, err := encoded(p, x)
	if err != nil {
		return err
	}
	for len(payload) < p.byteOffset+len(b) {
		payload = append(payload, 0)
	}
	copy(payload[p.byteOffset:], b)
	return c.sendPDO(ctx, cob, payload)
}

// writePDOObject sends an object's value in a node's PDO: in an MPDO in destination address mode, as one message to
// the node's object; else packed by the PDO's mapping, the other objects as last sent or heard, else as the node
// holds them.
func (c *conn) writePDOObject(ctx context.Context, p point, x any) error {
	k := p.pdoKey()
	cfg, err := c.pdoConfig(ctx, k)
	if err != nil {
		return err
	}
	if !cfg.COBID.Valid() {
		return fmt.Errorf("%s of node %d is not in use (its COB-ID is marked invalid)", pdoName(p.transmit, p.pdo), p.node)
	}
	b, err := encoded(p, x)
	if err != nil {
		return err
	}
	c.follow(ctx, []point{p})
	switch cfg.MPDO {
	case mpdo.MappingDAM:
		if len(b) > 4 {
			return fmt.Errorf("an MPDO carries 4 bytes, not a %s", p.dataType)
		}
		m := mpdo.Message{DAM: true, Node: canopen.NodeID(p.node), Index: uint16(p.index), SubIndex: uint8(p.subIndex)}
		copy(m.Data[:], b)
		data := m.Bytes()
		return c.sendPDO(ctx, cfg.COBID, data[:])
	case mpdo.MappingSAM:
		return errors.New("an MPDO in source address mode carries its producer's own objects: the node sends it, the gateway reads it")
	}
	at := slices.IndexFunc(cfg.Mapping, func(e pdo.Entry) bool { return int(e.Index) == p.index && int(e.SubIndex) == p.subIndex })
	if at < 0 {
		return fmt.Errorf("%s of node %d does not map 0x%04X/%d", pdoName(p.transmit, p.pdo), p.node, p.index, p.subIndex)
	}
	c.mu.Lock()
	values := slices.Clone(c.rpdo[k])
	if len(values) != len(cfg.Mapping) {
		values, _ = c.unpack(cfg.Mapping, c.frames[frameKey(cfg.COBID)])
	}
	c.mu.Unlock()
	if len(values) != len(cfg.Mapping) {
		values = c.current(ctx, p.node, cfg.Mapping)
	}
	values[at] = b
	data, err := c.pack(cfg.Mapping, values)
	if err != nil {
		return err
	}
	if err := c.sendPDO(ctx, cfg.COBID, data); err != nil {
		return err
	}
	c.mu.Lock()
	c.rpdo[k] = values
	c.mu.Unlock()
	return nil
}

// current is what a node holds for the objects a PDO maps, read over SDO (zeros for one it does not answer): the
// values an RPDO keeps for the objects a write does not name.
func (c *conn) current(ctx context.Context, node int, m pdo.Mapping) [][]byte {
	values := make([][]byte, len(m))
	for i, e := range m {
		if e.IsDummy() {
			continue
		}
		if b, err := c.upload(ctx, node, node, int(e.Index), int(e.SubIndex)); err == nil {
			values[i] = b
		}
	}
	return values
}

// mappingEntry is a mapping entry as a PDO configuration writes it: index/subIndex:bits (0x6000/1:8).
var mappingEntry = regexp.MustCompile(`^(0[xX][0-9A-Fa-f]{1,4}|[0-9]{1,5})/(0[xX][0-9A-Fa-f]{1,2}|[0-9]{1,3}):([0-9]{1,3})$`)

var mpdoModes = map[uint8]string{0: "", mpdo.MappingSAM: "SAM", mpdo.MappingDAM: "DAM"}

// readPDOConfig reads a node's PDO configuration over SDO: {cobId, transmissionType, inhibitTime, eventTimer,
// syncStart, mapping: ["0x6000/1:8"], mpdo: "" | "SAM" | "DAM"}.
func (c *conn) readPDOConfig(ctx context.Context, p point) (any, error) {
	cfg, err := c.m.ReadPDO(ctx, canopen.NodeID(p.node), p.transmit, p.pdo)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.pdos[p.pdoKey()] = cfg
	c.mu.Unlock()
	mapping := make([]string, len(cfg.Mapping))
	for i, e := range cfg.Mapping {
		mapping[i] = fmt.Sprintf("0x%04X/%d:%d", e.Index, e.SubIndex, e.Bits)
	}
	return map[string]any{"cobId": uint32(cfg.COBID), "transmissionType": uint8(cfg.TransmissionType), "inhibitTime": cfg.InhibitTime,
		"eventTimer": cfg.EventTimer, "syncStart": cfg.SyncStart, "mapping": mapping, "mpdo": mpdoModes[cfg.MPDO]}, nil
}

// writePDOConfig writes a node's PDO configuration over SDO in CiA 301's order (invalid, mapping, valid): the fields
// the value gives over the node's current ones.
func (c *conn) writePDOConfig(ctx context.Context, p point, x any) error {
	in, ok := x.(map[string]any)
	if !ok {
		return errors.New("a PDO configuration is written as json: {cobId, transmissionType, inhibitTime, eventTimer, syncStart, mapping, mpdo}")
	}
	cfg, err := c.m.ReadPDO(ctx, canopen.NodeID(p.node), p.transmit, p.pdo)
	if err != nil {
		return err
	}
	num := func(key string, max float64) (uint64, bool, error) {
		v, ok := in[key]
		if !ok {
			return 0, false, nil
		}
		f, isNum := v.(float64)
		if !isNum || f < 0 || f > max || f != float64(uint64(f)) {
			return 0, false, fmt.Errorf("%s is a whole number 0 to %.0f, not %v", key, max, v)
		}
		return uint64(f), true, nil
	}
	for _, field := range []struct {
		key string
		max float64
		set func(uint64)
	}{
		{"cobId", 0xFFFFFFFF, func(v uint64) { cfg.COBID = canopen.COBID(v) }},
		{"transmissionType", 255, func(v uint64) { cfg.TransmissionType = pdo.TransmissionType(v) }},
		{"inhibitTime", 0xFFFF, func(v uint64) { cfg.InhibitTime = uint16(v) }},
		{"eventTimer", 0xFFFF, func(v uint64) { cfg.EventTimer = uint16(v) }},
		{"syncStart", 255, func(v uint64) { cfg.SyncStart = uint8(v) }},
	} {
		v, ok, err := num(field.key, field.max)
		if err != nil {
			return err
		}
		if ok {
			field.set(v)
		}
	}
	if m, ok := in["mpdo"]; ok {
		mode, _ := m.(string)
		found := false
		for code, name := range mpdoModes {
			if name == mode {
				cfg.MPDO, found = code, true
			}
		}
		if !found {
			return fmt.Errorf(`mpdo is "", "SAM" or "DAM", not %v`, m)
		}
	}
	if m, ok := in["mapping"]; ok {
		list, isList := m.([]any)
		if !isList {
			return errors.New(`mapping is a list of "index/subIndex:bits" ("0x6000/1:8")`)
		}
		cfg.Mapping = pdo.Mapping{}
		for _, e := range list {
			s, _ := e.(string)
			f := mappingEntry.FindStringSubmatch(s)
			bits := 0
			if f != nil {
				bits, _ = strconv.Atoi(f[3])
			}
			if f == nil || bits < 1 || bits > 255 {
				return fmt.Errorf(`a mapping entry is "index/subIndex:bits" ("0x6000/1:8"), not %v`, e)
			}
			cfg.Mapping = append(cfg.Mapping, pdo.Entry{Index: uint16(number(f[1], 16)), SubIndex: uint8(number(f[2], 8)), Bits: uint8(bits)})
		}
	}
	if cfg.MPDO != 0 {
		cfg.Mapping = nil
	}
	if err := c.m.ConfigurePDO(ctx, canopen.NodeID(p.node), p.transmit, p.pdo, cfg); err != nil {
		return err
	}
	c.mu.Lock()
	c.pdos[p.pdoKey()] = cfg
	delete(c.rpdo, p.pdoKey())
	c.mu.Unlock()
	return nil
}
