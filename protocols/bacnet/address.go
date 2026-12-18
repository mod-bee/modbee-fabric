// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	gobacnet "github.com/otfabric/go-bacnet"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// form: an object (its type by name or number, its instance), then a property (by name or number, present-value
// when left out) with an optional array index, or one of the services a point stands for (@time-sync). Names take -
// or _ (analog-value, ANALOG_VALUE): they are saved with hyphens.
var form = regexp.MustCompile(`^([a-z][a-z0-9_-]*|\d{1,5}),(\d{1,7})(?:/(?:([a-z][a-z0-9_-]*|\d{1,7})(?:\[(\d{1,5})\])?|@([a-z][a-z_-]*)))?$`)

// readable: the wire types a BACnet value is read as.
var readable = map[pb.WireType]bool{
	pb.WireType_BOOL: true, pb.WireType_UINT32: true, pb.WireType_INT32: true, pb.WireType_UINT64: true, pb.WireType_INT64: true,
	pb.WireType_FLOAT32: true, pb.WireType_FLOAT64: true, pb.WireType_STRING: true, pb.WireType_BYTES: true,
	pb.WireType_DATETIME: true, pb.WireType_JSON: true,
}

// on: which objects a service belongs to.
type on uint8

const (
	anyObject on = iota
	deviceObject
	fileObject
	lifeSafetyObject
)

// serviceSpec is a point that stands for a BACnet service rather than a property: what it reads as (none: it is a
// command, and reads back what the gateway last sent) and whether it takes a write.
type serviceSpec struct {
	on    on
	reads []pb.WireType
	write bool
}

var (
	asJSON  = []pb.WireType{pb.WireType_JSON}
	asClock = []pb.WireType{pb.WireType_DATETIME, pb.WireType_STRING}
)

// services: the @ points, by name.
var services = map[string]serviceSpec{
	// Any object.
	"exists":      {on: anyObject, reads: []pb.WireType{pb.WireType_BOOL}, write: true}, // CreateObject / DeleteObject
	"acknowledge": {on: anyObject, reads: asJSON, write: true},                          // AcknowledgeAlarm
	"events":      {on: anyObject, reads: asJSON},                                       // event notifications received
	// A file object's contents (AtomicReadFile / AtomicWriteFile).
	"contents": {on: fileObject, reads: []pb.WireType{pb.WireType_BYTES, pb.WireType_STRING, pb.WireType_JSON}, write: true},
	// A life safety point or zone (LifeSafetyOperation).
	"operation": {on: lifeSafetyObject, write: true},
	// The device.
	"time-sync":             {on: deviceObject, reads: asClock, write: true},
	"utc-time-sync":         {on: deviceObject, reads: asClock, write: true},
	"communication-control": {on: deviceObject, write: true},
	"reinitialize":          {on: deviceObject, write: true},
	"alarm-summary":         {on: deviceObject, reads: asJSON},
	"event-information":     {on: deviceObject, reads: asJSON},
	"enrollment-summary":    {on: deviceObject, reads: asJSON},
	"audit":                 {on: deviceObject, reads: asJSON},
	"text-message":          {on: deviceObject, write: true},
	"private-transfer":      {on: deviceObject, write: true},
	"write-group":           {on: deviceObject, write: true},
	"create-object":         {on: deviceObject, write: true},
	"routers":               {on: deviceObject, reads: asJSON},
	"who-am-i":              {on: deviceObject, reads: asJSON},
	"you-are":               {on: deviceObject, write: true},
	"bdt":                   {on: deviceObject, reads: asJSON, write: true},
	"fdt":                   {on: deviceObject, reads: asJSON, write: true},
}

// logTypes: the objects whose log-buffer is read as its newest records (ReadRange, or AuditLogQuery for an audit log).
var logTypes = map[gobacnet.ObjectType]bool{
	gobacnet.ObjectTypeTrendLog: true, gobacnet.ObjectTypeTrendLogMultiple: true, gobacnet.ObjectTypeEventLog: true, objectTypeAuditLog: true,
}

// The standard identifiers go-bacnet names but has no constant for.
const (
	objectTypeAuditLog           = gobacnet.ObjectTypeAuditLog
	objectTypeLargeAnalogValue   = gobacnet.ObjectType(46)
	propertyStructuredObjectList = gobacnet.PropertyIdentifier(209)
)

// point is an address taken apart: the object and the property (with its array index), or the service it stands for.
type point struct {
	object  gobacnet.ObjectIdentifier
	prop    gobacnet.PropertyReference
	service string
	// records: how many of a log's newest records a log-buffer point reads.
	records int
	// window: the records a log-buffer point reads instead of the newest (by time or by sequence number).
	window *logWindow
	// asValue: a trend log's log-buffer read as its newest record's value, at the record's time; backfill: after a
	// reconnect (and each poll) every record since the last one reported, in order.
	asValue, backfill bool
}

func (p point) key() string {
	if p.service != "" {
		return fmt.Sprintf("%d,%d/@%s", p.object.Type, p.object.Instance, p.service)
	}
	k := fmt.Sprintf("%d,%d/%d", p.object.Type, p.object.Instance, p.prop.Identifier)
	if p.prop.ArrayIndex != nil {
		k += fmt.Sprintf("[%d]", *p.prop.ArrayIndex)
	}
	return k
}

// isPresentValue: the property a write priority belongs to.
func (p point) isPresentValue() bool {
	return p.service == "" && p.prop.Identifier == gobacnet.PropertyPresentValue && p.prop.ArrayIndex == nil
}

// isLog: a log's records (ReadRange, AuditLogQuery), not a property read.
func (p point) isLog() bool {
	return p.service == "" && p.prop.Identifier == gobacnet.PropertyLogBuffer && logTypes[p.object.Type]
}

// plain: a property read by ReadProperty(Multiple) and written by WriteProperty(Multiple).
func (p point) plain() bool { return p.service == "" && !p.isLog() }

func objectType(s string) (gobacnet.ObjectType, error) {
	if n, err := strconv.Atoi(s); err == nil {
		if n > 1023 {
			return 0, fmt.Errorf("object type %d is out of range (0 to 1023)", n)
		}
		return gobacnet.ObjectType(n), nil
	}
	if t, ok := gobacnet.ParseObjectType(strings.ReplaceAll(s, "_", "-")); ok {
		return t, nil
	}
	return 0, fmt.Errorf("%q is not a BACnet object type (write a proprietary one by its number)", s)
}

func property(s string) (gobacnet.PropertyIdentifier, error) {
	if n, err := strconv.Atoi(s); err == nil {
		return gobacnet.PropertyIdentifier(n), nil
	}
	if p, ok := gobacnet.ParsePropertyIdentifier(strings.ReplaceAll(s, "_", "-")); ok {
		return p, nil
	}
	return 0, fmt.Errorf("%q is not a BACnet property (write a proprietary one by its number)", s)
}

func serviceNames() string {
	names := make([]string, 0, len(services))
	for n := range services {
		names = append(names, "@"+n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// parse takes a point's address apart, and says why when it cannot.
func parse(it *pb.Item) (point, error) {
	a := strings.ToLower(strings.TrimSpace(it.GetAddress()))
	m := form.FindStringSubmatch(a)
	if m == nil {
		return point{}, fmt.Errorf("%q is not an object property (analog-value,1/present-value, 2,1/85 or device,1001/@time-sync)", it.GetAddress())
	}
	w := it.GetWireType()
	if !readable[w] {
		return point{}, fmt.Errorf("a BACnet property is not read as %s", strings.ToLower(w.String()))
	}
	t, err := objectType(m[1])
	if err != nil {
		return point{}, err
	}
	inst, _ := strconv.Atoi(m[2])
	if inst > gobacnet.MaxObjectInstance {
		return point{}, fmt.Errorf("instance %d is out of range (0 to %d)", inst, gobacnet.MaxObjectInstance)
	}
	p := point{object: gobacnet.ObjectIdentifier{Type: t, Instance: uint32(inst)}, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyPresentValue}}
	if m[5] != "" {
		return p, p.asService(strings.ReplaceAll(m[5], "_", "-"), it)
	}
	if m[3] != "" {
		if p.prop.Identifier, err = property(m[3]); err != nil {
			return point{}, err
		}
	}
	if m[4] != "" {
		i, _ := strconv.ParseUint(m[4], 10, 32)
		idx := uint32(i)
		p.prop.ArrayIndex = &idx
	}
	if p.isLog() {
		return p, p.asLog(it)
	}
	if drv.Count(it) > 1 {
		return point{}, errors.New("read one element of an array property at a time (priority-array[8]), or the whole of it as json")
	}
	return p, nil
}

// asLog takes a log-buffer point's form: json reads records (the newest, the count's newest, or the window its
// options set); a trend log's buffer read as a value is its newest record's value, with backfill if asked.
func (p *point) asLog(it *pb.Item) error {
	if p.prop.ArrayIndex != nil {
		return errors.New("a log's buffer is read whole: its records")
	}
	o, err := optionsOf(it)
	if err != nil {
		return err
	}
	if p.window, err = o.window(); err != nil {
		return err
	}
	p.records = max(int(drv.Count(it)), 1)
	if it.GetWireType() == pb.WireType_JSON {
		if o.Backfill {
			return errors.New("backfill is for a log read as its value, not as json records")
		}
		return nil
	}
	if p.object.Type != gobacnet.ObjectTypeTrendLog || p.window != nil || p.records > 1 {
		return errors.New("a log's buffer is read as json (its records); a trend log's also as its newest record's value, one value")
	}
	p.asValue, p.backfill = true, o.Backfill
	return nil
}

// asService makes p the point of a service, checking the object it belongs to and what it reads as.
func (p *point) asService(name string, it *pb.Item) error {
	s, ok := services[name]
	if !ok {
		return fmt.Errorf("@%s is not a BACnet service point (%s)", name, serviceNames())
	}
	switch {
	case s.on == deviceObject && p.object.Type != gobacnet.ObjectTypeDevice:
		return fmt.Errorf("@%s belongs to the device object (device,<instance>/@%s)", name, name)
	case s.on == fileObject && p.object.Type != gobacnet.ObjectTypeFile:
		return fmt.Errorf("@%s belongs to a file object (file,<instance>/@%s)", name, name)
	case s.on == lifeSafetyObject && p.object.Type != gobacnet.ObjectTypeLifeSafetyPoint && p.object.Type != gobacnet.ObjectTypeLifeSafetyZone &&
		p.object.Type != gobacnet.ObjectTypeDevice:
		return fmt.Errorf("@%s belongs to a life safety point or zone, or the device", name)
	}
	if drv.Count(it) > 1 {
		return fmt.Errorf("@%s is one value", name)
	}
	if len(s.reads) > 0 && !wireIn(it.GetWireType(), s.reads) {
		return fmt.Errorf("@%s reads as %s", name, wireNames(s.reads))
	}
	p.service = name
	return nil
}

func wireIn(w pb.WireType, ws []pb.WireType) bool {
	for _, x := range ws {
		if x == w {
			return true
		}
	}
	return false
}

func wireNames(ws []pb.WireType) string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = strings.ToLower(w.String())
	}
	return strings.Join(out, " or ")
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	if _, err := parse(it); err != nil {
		return "", err
	}
	return canonical(it.GetAddress()), nil
}

// canonical is the address as it is saved: lower case, hyphens, the property named (analog-value,1/present-value).
func canonical(address string) string {
	m := form.FindStringSubmatch(strings.ToLower(strings.TrimSpace(address)))
	head := fmt.Sprintf("%s,%s/", strings.ReplaceAll(m[1], "_", "-"), m[2])
	if m[5] != "" {
		return head + "@" + strings.ReplaceAll(m[5], "_", "-")
	}
	prop := m[3]
	if prop == "" {
		prop = "present-value"
	}
	s := head + strings.ReplaceAll(prop, "_", "-")
	if m[4] != "" {
		s += "[" + m[4] + "]"
	}
	return s
}

// commandable: the object types whose present value takes a write priority (ASHRAE 135 clause 19.2): analog, binary
// and multi-state outputs and values.
func commandable(t gobacnet.ObjectType) bool {
	switch t {
	case gobacnet.ObjectTypeAnalogOutput, gobacnet.ObjectTypeAnalogValue, gobacnet.ObjectTypeBinaryOutput,
		gobacnet.ObjectTypeBinaryValue, gobacnet.ObjectTypeMultiStateOutput, gobacnet.ObjectTypeMultiStateValue:
		return true
	}
	return false
}

// binary: the object types whose present value is the inactive/active enumeration.
func binary(t gobacnet.ObjectType) bool {
	return t == gobacnet.ObjectTypeBinaryInput || t == gobacnet.ObjectTypeBinaryOutput || t == gobacnet.ObjectTypeBinaryValue
}

// objectText is an object identifier as an address writes it (analog-value,1; a proprietary type by its number).
func objectText(id gobacnet.ObjectIdentifier) string {
	return fmt.Sprintf("%s,%d", typeName(id.Type), id.Instance)
}

// parseObject is an object identifier written as an address writes it.
func parseObject(s string) (gobacnet.ObjectIdentifier, error) {
	t, inst, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), ",")
	if !ok {
		return gobacnet.ObjectIdentifier{}, fmt.Errorf("%q is not an object (analog-value,1)", s)
	}
	ot, err := objectType(strings.TrimSpace(t))
	if err != nil {
		return gobacnet.ObjectIdentifier{}, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(inst), 10, 32)
	if err != nil || n > gobacnet.MaxObjectInstance {
		return gobacnet.ObjectIdentifier{}, fmt.Errorf("%q is not an object instance (0 to %d)", inst, gobacnet.MaxObjectInstance)
	}
	return gobacnet.ObjectIdentifier{Type: ot, Instance: uint32(n)}, nil
}

// typeName is an object type's standard name (analog-value), or its number when it has none.
func typeName(t gobacnet.ObjectType) string {
	if s := t.String(); !strings.HasPrefix(s, "ObjectType(") {
		return s
	}
	return strconv.Itoa(int(t))
}

// propName is a property's standard name (present-value), or its number when it has none.
func propName(p gobacnet.PropertyIdentifier) string {
	if s := p.String(); !strings.HasPrefix(s, "PropertyIdentifier(") {
		return s
	}
	return strconv.Itoa(int(p))
}

// Command: a service point that takes a write acts on the device (driver.Commander): CreateObject or DeleteObject,
// an acknowledgement, a file's contents, a time synchronization, a restart, communication control, a text message,
// a broadcast table. A property's write sets a value the device keeps.
func (Protocol) Command(it *pb.Item) drv.Command {
	p, err := parse(it)
	if err != nil || p.service == "" || !services[p.service].write {
		return drv.NotCommand
	}
	return drv.Control
}
