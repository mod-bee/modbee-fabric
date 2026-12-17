// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

// Management points (knx.go): what is asked of one device, or of the KNXnet/IP interface, on the scan class's period
// and within readsPerSecond:
//
//	1.1.5:DESCRIPTOR                             the device's descriptor (mask version)
//	1.1.5:PROPERTY/0/11[/start[/count]]          a property (object index, PID) from element start (0: how many it has)
//	INTERFACE:FEATURE/BusConnectionStatus        a feature of the tunnel's interface (tunnelling v2)
//	INTERFACE:PROPERTY/11/1/76[/start[/count]]   a property of the interface's own object (type, instance, PID)
//
// Elements read as the wire type: bytes as they are, text to its first zero, numbers big-endian (an array for several).

import (
	"context"
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/knxnetip"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The management points' forms (the catalog's pattern holds them after the group address's).
const (
	u8Form    = `([0-9]|[1-9][0-9]|1[0-9]{2}|2[0-4][0-9]|25[0-5])`
	pidForm   = `([1-9]|[1-9][0-9]|1[0-9]{2}|2[0-4][0-9]|25[0-5])`
	startForm = `([0-9]|[1-9][0-9]{1,2}|[1-3][0-9]{3}|40[0-8][0-9]|409[0-5])`
	countForm = `([1-9]|1[0-5])`
	u16Form   = `([0-9]|[1-9][0-9]{1,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])`
	iaForm    = `(([0-9]|1[0-5])\.([0-9]|1[0-5])\.` + u8Form + `)`
)

// features: the tunnelling v2 interface features by name.
var features = map[string]knxnetip.FeatureID{
	"SupportedEMIType": knxnetip.FeatureSupportedEMIType, "DeviceDescriptorType0": knxnetip.FeatureDeviceDescriptorType0,
	"BusConnectionStatus": knxnetip.FeatureBusConnectionStatus, "ManufacturerCode": knxnetip.FeatureManufacturerCode,
	"ActiveEMIType": knxnetip.FeatureActiveEMIType, "IndividualAddress": knxnetip.FeatureIndividualAddress,
	"MaxAPDULength": knxnetip.FeatureMaxAPDULength, "InfoServiceEnable": knxnetip.FeatureInfoServiceEnable,
}

const featureNames = `(SupportedEMIType|DeviceDescriptorType0|BusConnectionStatus|ManufacturerCode|ActiveEMIType|IndividualAddress|MaxAPDULength|InfoServiceEnable)`

var (
	deviceForm = regexp.MustCompile(`^` + iaForm + `:(?:(DESCRIPTOR)|PROPERTY/` + u8Form + `/` + pidForm +
		`(?:/` + startForm + `(?:/` + countForm + `)?)?)$`)
	interfaceForm = regexp.MustCompile(`^INTERFACE:(?:FEATURE/` + featureNames + `|PROPERTY/` + u16Form + `/` +
		`([1-9]|[1-9][0-9]|1[0-9]{2}|2[0-4][0-9]|25[0-5])/` + pidForm + `(?:/` + startForm + `(?:/` + countForm + `)?)?)$`)
)

// What a management point asks.
type target int

const (
	targetDescriptor target = iota + 1
	targetProperty          // a device's property
	targetFeature           // the interface's feature
	targetInterface         // the interface's own property
)

// managed is a management point: the device (or the interface), and what is asked of it.
type managed struct {
	target   target
	ia       knx.IndividualAddress
	object   uint8 // a device's interface object index
	objType  uint16
	instance uint8
	pid      uint8
	start    uint16
	count    uint8
	feature  knxnetip.FeatureID
}

func atoi(s string, def int) int {
	if s == "" {
		return def
	}
	n, _ := strconv.Atoi(s)
	return n
}

// managedOf reads a management point's address; false when it is not one.
func managedOf(a string) (*managed, bool) {
	if m := deviceForm.FindStringSubmatch(a); m != nil {
		ia, err := knx.ParseIndividualAddress(m[1])
		if err != nil {
			return nil, false
		}
		if m[5] != "" {
			return &managed{target: targetDescriptor, ia: ia}, true
		}
		return &managed{target: targetProperty, ia: ia, object: uint8(atoi(m[6], 0)), pid: uint8(atoi(m[7], 0)),
			start: uint16(atoi(m[8], 1)), count: uint8(atoi(m[9], 1))}, true
	}
	if m := interfaceForm.FindStringSubmatch(a); m != nil {
		if m[1] != "" {
			return &managed{target: targetFeature, feature: features[m[1]]}, true
		}
		return &managed{target: targetInterface, objType: uint16(atoi(m[2], 0)), instance: uint8(atoi(m[3], 0)),
			pid: uint8(atoi(m[4], 0)), start: uint16(atoi(m[5], 1)), count: uint8(atoi(m[6], 1))}, true
	}
	return nil, false
}

// managedPoint checks a management point's wire type and count.
func managedPoint(it *pb.Item, a string, m *managed) (point, error) {
	w := it.GetWireType()
	switch {
	case m.target == targetDescriptor && (w == pb.WireType_STRING || (numeric(w) && w != pb.WireType_FLOAT32 && w != pb.WireType_FLOAT64)):
	case m.target == targetDescriptor:
		return point{}, fmt.Errorf("a device descriptor is read as a whole number or as text (07B0), not %s", strings.ToLower(w.String()))
	case w == pb.WireType_BYTES || w == pb.WireType_STRING || w == pb.WireType_BOOL || numeric(w):
	default:
		return point{}, fmt.Errorf("%s is read as bytes, text, true/false or numbers, not %s", a, strings.ToLower(w.String()))
	}
	n := drv.Count(it)
	elements := int(m.count)
	if m.target == targetDescriptor || m.target == targetFeature {
		elements = 1
	}
	if w == pb.WireType_BYTES || w == pb.WireType_STRING {
		if n > 1 {
			return point{}, fmt.Errorf("%s is one value: count the elements in its address (…/start/count)", a)
		}
	} else if n != elements {
		return point{}, fmt.Errorf("%s reads %d elements: its count is %d", a, elements, elements)
	}
	return point{tag: a, m: m}, nil
}

// element is one property element as the wire type's value: a number big-endian (a shorter element zero- or
// sign-extended), true when not zero.
func element(w pb.WireType, b []byte) (any, error) {
	size := drv.Size(w)
	switch {
	case w == pb.WireType_BOOL:
		for _, x := range b {
			if x != 0 {
				return true, nil
			}
		}
		return false, nil
	case len(b) == size:
		return drv.DecodeBE(w, b)
	case len(b) < size && w != pb.WireType_FLOAT32 && w != pb.WireType_FLOAT64:
		var u uint64
		for _, x := range b {
			u = u<<8 | uint64(x)
		}
		switch w {
		case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
			shift := 64 - 8*len(b)
			return int64(u<<shift) >> shift, nil
		}
		return u, nil
	}
	return nil, fmt.Errorf("an element of %d bytes is not read as %s", len(b), strings.ToLower(w.String()))
}

// managedValue is what a management point read as its wire type.
func managedValue(p point, w pb.WireType, data []byte) (any, error) {
	m := p.m
	switch {
	case w == pb.WireType_BYTES:
		return data, nil
	case w == pb.WireType_STRING && m.target == targetFeature && m.feature == knxnetip.FeatureIndividualAddress && len(data) == 2:
		return knx.IndividualAddress(binary.BigEndian.Uint16(data)).String(), nil
	case w == pb.WireType_STRING && m.target == targetDescriptor && len(data) == 2:
		return fmt.Sprintf("%04X", binary.BigEndian.Uint16(data)), nil
	case w == pb.WireType_STRING:
		if i := strings.IndexByte(string(data), 0); i >= 0 {
			data = data[:i]
		}
		r := make([]rune, len(data)) // ISO 8859-1, as KNX text is
		for i, c := range data {
			r[i] = rune(c)
		}
		return string(r), nil
	}
	n := 1
	if m.target == targetProperty || m.target == targetInterface {
		n = int(m.count)
	}
	if len(data) == 0 || len(data)%n != 0 {
		return nil, fmt.Errorf("%d bytes are not %d elements", len(data), n)
	}
	size := len(data) / n
	if n == 1 {
		return element(w, data)
	}
	out := make([]any, n)
	for i := range n {
		v, err := element(w, data[i*size:(i+1)*size])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// managedBytes is a written value as a management point's bytes: each element its wire type's size.
func managedBytes(p point, w pb.WireType, v any) ([]byte, error) {
	switch w {
	case pb.WireType_BYTES:
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("%v is not bytes", v)
		}
		return b, nil
	case pb.WireType_STRING:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not text", v)
		}
		if p.m.target == targetFeature && p.m.feature == knxnetip.FeatureIndividualAddress {
			ia, err := knx.ParseIndividualAddress(s)
			if err != nil {
				return nil, err
			}
			return binary.BigEndian.AppendUint16(nil, uint16(ia)), nil
		}
		out := make([]byte, 0, len(s))
		for _, r := range s {
			if r > 0xFF {
				return nil, fmt.Errorf("%q has a character KNX text (ISO 8859-1) does not hold", s)
			}
			out = append(out, byte(r))
		}
		return out, nil
	}
	vals := []any{v}
	if xs, ok := v.([]any); ok {
		vals = xs
	}
	var out []byte
	for _, x := range vals {
		b, err := drv.EncodeBE(w, x)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// ask asks a management point's device or interface, within the rate.
func (c *conn) askManaged(ctx context.Context, m *managed) ([]byte, error) {
	if err := c.slot(ctx); err != nil {
		return nil, err
	}
	switch m.target {
	case targetDescriptor:
		d, err := c.pc.Descriptor(ctx, m.ia)
		if err != nil {
			return nil, err
		}
		return binary.BigEndian.AppendUint16(nil, d), nil
	case targetProperty:
		return c.pc.PropertyRead(ctx, m.ia, m.object, m.pid, m.start, m.count)
	case targetFeature:
		return c.pc.FeatureGet(ctx, m.feature)
	}
	return c.pc.InterfaceRead(ctx, m.objType, m.instance, m.pid, m.start, m.count)
}

// readManaged is a management point's value now; an error only when the link is gone.
func (c *conn) readManaged(ctx context.Context, it *pb.Item, p point) (*pb.Value, error) {
	data, err := c.askManaged(ctx, p.m)
	now := time.Now().UnixMilli()
	if err != nil {
		if gone := c.gone(); gone != nil {
			return nil, gone
		}
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	v, err := managedValue(p, it.GetWireType(), data)
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	return drv.ToValue(it.GetItemId(), v, now), nil
}

// writeManaged writes a management point: a property, or a feature (a descriptor is read only).
func (c *conn) writeManaged(ctx context.Context, w *pb.WriteItem, p point) error {
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return err
	}
	data, err := managedBytes(p, w.GetItem().GetWireType(), v)
	if err != nil {
		return err
	}
	m := p.m
	switch m.target {
	case targetDescriptor:
		return fmt.Errorf("%s is read only", p.tag)
	case targetProperty:
		return c.pc.PropertyWrite(ctx, m.ia, m.object, m.pid, m.start, m.count, data)
	case targetFeature:
		return c.pc.FeatureSet(ctx, m.feature, data)
	}
	return c.pc.InterfaceWrite(ctx, m.objType, m.instance, m.pid, m.start, m.count, data)
}

// pollManaged asks the management points on their scan class's period (at least a second), sending each value, until
// stopped.
func (c *conn) pollManaged(items []*pb.Item, points []point, periodMs uint32, send func([]*pb.Value)) func() {
	ctx, cancel := context.WithCancel(c.ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		period := max(time.Duration(periodMs)*time.Millisecond, time.Second)
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			vals := make([]*pb.Value, 0, len(items))
			for i, it := range items {
				v, err := c.readManaged(ctx, it, points[i])
				if err != nil {
					if ctx.Err() == nil {
						c.fail(err)
					}
					return
				}
				vals = append(vals, v)
			}
			send(vals)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	return func() { cancel(); wg.Wait() }
}
