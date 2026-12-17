// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/service"
)

// The standard properties a json point reads in a shape of its own (the rest read in the typed form, typedOf), and
// writes back in that shape where the property is writable: a schedule's weekly and exception schedules and its
// effective period, a calendar's date list, a notification class's recipient list, the flag sets, the priority array.

// flagNames: the bit strings read as named flags.
var flagNames = map[gobacnet.PropertyIdentifier][]string{
	gobacnet.PropertyStatusFlags:      {"inAlarm", "fault", "overridden", "outOfService"},
	gobacnet.PropertyEventEnable:      {"toOffnormal", "toFault", "toNormal"},
	gobacnet.PropertyAckedTransitions: {"toOffnormal", "toFault", "toNormal"},
	gobacnet.PropertyAckRequired:      {"toOffnormal", "toFault", "toNormal"},
	gobacnet.PropertyLimitEnable:      {"lowLimit", "highLimit"},
}

// jsonOf is a value read as a json point.
func jsonOf(p point, v gobacnet.ApplicationValue) (any, error) {
	if p.prop.ArrayIndex != nil && *p.prop.ArrayIndex == 0 {
		return plainOf(v), nil // an array's length
	}
	switch id := p.prop.Identifier; {
	case flagNames[id] != nil && v.Kind == gobacnet.ValueBitString:
		return namedFlags(v.BitString, flagNames[id]), nil
	case id == gobacnet.PropertyPriorityArray && p.prop.ArrayIndex == nil:
		out := make([]any, len(v.Elements))
		for i, el := range v.Elements {
			out[i] = plainOf(el.Value)
		}
		return out, nil
	case id == gobacnet.PropertyWeeklySchedule && p.prop.ArrayIndex == nil:
		w, err := gobacnet.DecodeWeeklySchedule(v)
		if err != nil {
			return nil, err
		}
		out := make([]any, 7)
		for i, d := range w {
			out[i] = timeValuesOf(d.DaySchedule)
		}
		return out, nil
	case id == gobacnet.PropertyExceptionSchedule && p.prop.ArrayIndex == nil:
		exc, err := gobacnet.DecodeExceptionSchedule(constructed(v))
		if err != nil {
			return nil, err
		}
		out := make([]any, len(exc.SpecialEvents))
		for i, e := range exc.SpecialEvents {
			ev := map[string]any{"values": timeValuesOf(e.ListOfTimeValues), "priority": e.EventPriority}
			if e.PeriodObject != nil {
				ev["calendar"] = objectText(*e.PeriodObject)
			} else {
				for k, x := range calendarEntryOf(e.CalendarEntry) {
					ev[k] = x
				}
			}
			out[i] = ev
		}
		return out, nil
	case id == gobacnet.PropertyDateList:
		var out []any
		for _, el := range constructed(v).Elements {
			e, err := gobacnet.DecodeCalendarEntry(gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed, Elements: []gobacnet.Element{el}})
			if err != nil {
				return nil, err
			}
			out = append(out, calendarEntryOf(e))
		}
		return orEmpty(out), nil
	case id == gobacnet.PropertyEffectivePeriod:
		dr, err := gobacnet.DecodeDateRange(v)
		if err != nil {
			return nil, err
		}
		return map[string]any{"from": dateText(dr.Start), "to": dateText(dr.End)}, nil
	case id == gobacnet.PropertyEventTimeStamps && p.prop.ArrayIndex == nil:
		out := make([]any, len(v.Elements))
		for i, el := range v.Elements {
			ts, err := service.DecodeTimeStamp(el)
			if err != nil {
				return nil, err
			}
			out[i] = timeStampOf(ts)
		}
		return out, nil
	case id == gobacnet.PropertyRecipientList:
		return recipientsOf(constructed(v).Elements)
	case id == gobacnet.PropertyObjectList || id == propertyStructuredObjectList:
		out := []any{}
		for _, el := range constructed(v).Elements {
			out = append(out, plainOf(el.Value))
		}
		return out, nil
	case id == gobacnet.PropertyPropertyList:
		out := []any{}
		for _, el := range constructed(v).Elements {
			out = append(out, propName(gobacnet.PropertyIdentifier(el.Value.Enumerated)))
		}
		return out, nil
	}
	if v.Kind != gobacnet.ValueConstructed {
		return plainOf(v), nil
	}
	return typedOf(v), nil
}

// fromJSON is a json point's written value, in the shape it reads.
func fromJSON(p point, x any, kind gobacnet.ValueKind, known bool) (gobacnet.ApplicationValue, error) {
	switch id := p.prop.Identifier; {
	case flagNames[id] != nil:
		if m, ok := x.(map[string]any); ok {
			return gobacnet.ApplicationValue{Kind: gobacnet.ValueBitString, BitString: flagsBits(m, flagNames[id])}, nil
		}
	case id == gobacnet.PropertyWeeklySchedule && p.prop.ArrayIndex == nil:
		days, ok := x.([]any)
		if !ok || len(days) != 7 {
			return gobacnet.ApplicationValue{}, errors.New("a weekly schedule is seven days (Monday first), each a list of {time, value}")
		}
		var w gobacnet.WeeklySchedule
		for i, d := range days {
			tvs, err := timeValuesFrom(d, kind, known)
			if err != nil {
				return gobacnet.ApplicationValue{}, fmt.Errorf("day %d: %w", i+1, err)
			}
			w[i].DaySchedule = tvs
		}
		return gobacnet.EncodeWeeklySchedule(w), nil
	case id == gobacnet.PropertyExceptionSchedule && p.prop.ArrayIndex == nil:
		list, ok := x.([]any)
		if !ok {
			return gobacnet.ApplicationValue{}, errors.New("an exception schedule is a list of {date | from, to | weekNDay | calendar, values, priority}")
		}
		var exc gobacnet.ExceptionSchedule
		for i, e := range list {
			ev, err := specialEventFrom(e, kind, known)
			if err != nil {
				return gobacnet.ApplicationValue{}, fmt.Errorf("exception %d: %w", i+1, err)
			}
			exc.SpecialEvents = append(exc.SpecialEvents, ev)
		}
		return gobacnet.EncodeExceptionSchedule(exc)
	case id == gobacnet.PropertyDateList:
		list, ok := x.([]any)
		if !ok {
			return gobacnet.ApplicationValue{}, errors.New("a date list is a list of {date} | {from, to} | {weekNDay}")
		}
		els := make([]gobacnet.Element, 0, len(list))
		for i, e := range list {
			m, _ := e.(map[string]any)
			ce, err := calendarEntryFrom(m)
			if err != nil {
				return gobacnet.ApplicationValue{}, fmt.Errorf("entry %d: %w", i+1, err)
			}
			v, err := gobacnet.EncodeCalendarEntry(ce)
			if err != nil {
				return gobacnet.ApplicationValue{}, err
			}
			els = append(els, v.Elements...)
		}
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed, Elements: els}, nil
	case id == gobacnet.PropertyEffectivePeriod:
		m, _ := x.(map[string]any)
		ce, err := calendarEntryFrom(m)
		if err != nil || ce.Choice != gobacnet.CalendarEntryDateRange {
			return gobacnet.ApplicationValue{}, errors.New("an effective period is {from, to} (2026-01-01, *-*-* for always)")
		}
		return gobacnet.EncodeDateRange(ce.DateRange), nil
	case id == gobacnet.PropertyRecipientList:
		els, err := recipientsFrom(x)
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed, Elements: els}, err
	}
	return valueFromTyped(x)
}

// listElements is a json value written to a list (AddListElement, RemoveListElement): its elements, in the shape the
// list reads.
func listElements(p point, x any) ([]gobacnet.Element, error) {
	if p.prop.Identifier == gobacnet.PropertyRecipientList {
		return recipientsFrom(x)
	}
	v, err := fromJSON(p, x, 0, false)
	if err != nil {
		return nil, err
	}
	if v.Kind == gobacnet.ValueConstructed {
		return v.Elements, nil
	}
	return []gobacnet.Element{{Value: v}}, nil
}

// constructed is a list as a constructed value: an empty one may come back as no value at all, a list of one as the
// value itself.
func constructed(v gobacnet.ApplicationValue) gobacnet.ApplicationValue {
	switch v.Kind {
	case gobacnet.ValueConstructed:
		return v
	case gobacnet.ValueNull:
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed}
	}
	return gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed, Elements: []gobacnet.Element{{Value: v}}}
}

func orEmpty(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}

func namedFlags(b gobacnet.BitString, names []string) map[string]any {
	bits := bitsOf(b)
	out := map[string]any{}
	for i, n := range names {
		out[n] = i < len(bits) && bits[i]
	}
	return out
}

func flagsBits(m map[string]any, names []string) gobacnet.BitString {
	bits := make([]bool, len(names))
	for i, n := range names {
		bits[i], _ = m[n].(bool)
	}
	return bitString(bits)
}

func timeValuesOf(tvs []gobacnet.ScheduledTimeValue) []any {
	out := make([]any, len(tvs))
	for i, tv := range tvs {
		out[i] = map[string]any{"time": timeText(tv.Time), "value": plainOf(tv.Value)}
	}
	return out
}

// timeValuesFrom is a list of {time, value}: each value as the schedule's own datatype (kind), or typed.
func timeValuesFrom(x any, kind gobacnet.ValueKind, known bool) ([]gobacnet.ScheduledTimeValue, error) {
	list, ok := x.([]any)
	if !ok {
		return nil, errors.New("a day is a list of {time, value}")
	}
	out := make([]gobacnet.ScheduledTimeValue, 0, len(list))
	for _, e := range list {
		m, ok := e.(map[string]any)
		ts, _ := m["time"].(string)
		if !ok || ts == "" {
			return nil, errors.New("a time value is {time: 08:00, value}")
		}
		t, err := parseTime(ts)
		if err != nil {
			return nil, err
		}
		var v gobacnet.ApplicationValue
		switch raw := m["value"].(type) {
		case map[string]any:
			v, err = valueFromTyped(raw)
		default:
			if known {
				v, err = plainValue(raw, kind)
			} else {
				v, err = valueFromTyped(raw)
			}
		}
		if err != nil {
			return nil, err
		}
		out = append(out, gobacnet.ScheduledTimeValue{Time: t, Value: v})
	}
	return out, nil
}

func calendarEntryOf(e gobacnet.CalendarEntry) map[string]any {
	switch e.Choice {
	case gobacnet.CalendarEntryDateRange:
		return map[string]any{"from": dateText(e.DateRange.Start), "to": dateText(e.DateRange.End)}
	case gobacnet.CalendarEntryWeekNDay:
		w := e.WeekNDay
		return map[string]any{"weekNDay": map[string]any{"month": anyOf(w.Month), "week": anyOf(w.WeekOfMonth), "day": anyOf(w.DayOfWeek)}}
	}
	return map[string]any{"date": dateText(e.Date)}
}

// anyOf is a WeekNDay field: its number, or "*" for any.
func anyOf(n uint8) any {
	if n == unspecified {
		return "*"
	}
	return n
}

func calendarEntryFrom(m map[string]any) (gobacnet.CalendarEntry, error) {
	bad := errors.New("a calendar entry is {date}, {from, to} or {weekNDay: {month, week, day}}")
	if m == nil {
		return gobacnet.CalendarEntry{}, bad
	}
	if s, ok := m["date"].(string); ok {
		d, err := parseDate(s)
		return gobacnet.CalendarEntry{Choice: gobacnet.CalendarEntryDate, Date: d}, err
	}
	from, ok1 := m["from"].(string)
	to, ok2 := m["to"].(string)
	if ok1 && ok2 {
		a, err := parseDate(from)
		if err != nil {
			return gobacnet.CalendarEntry{}, err
		}
		b, err := parseDate(to)
		return gobacnet.CalendarEntry{Choice: gobacnet.CalendarEntryDateRange, DateRange: gobacnet.DateRange{Start: a, End: b}}, err
	}
	if w, ok := m["weekNDay"].(map[string]any); ok {
		field := func(k string) (uint8, error) {
			switch x := w[k].(type) {
			case nil:
				return unspecified, nil
			case string:
				if x == "*" {
					return unspecified, nil
				}
			case float64:
				if x >= 1 && x <= 255 {
					return uint8(x), nil
				}
			}
			return 0, fmt.Errorf("weekNDay %s is a number or *", k)
		}
		var wn gobacnet.WeekNDay
		var err error
		if wn.Month, err = field("month"); err != nil {
			return gobacnet.CalendarEntry{}, err
		}
		if wn.WeekOfMonth, err = field("week"); err != nil {
			return gobacnet.CalendarEntry{}, err
		}
		if wn.DayOfWeek, err = field("day"); err != nil {
			return gobacnet.CalendarEntry{}, err
		}
		return gobacnet.CalendarEntry{Choice: gobacnet.CalendarEntryWeekNDay, WeekNDay: wn}, nil
	}
	return gobacnet.CalendarEntry{}, bad
}

func specialEventFrom(x any, kind gobacnet.ValueKind, known bool) (gobacnet.SpecialEvent, error) {
	m, ok := x.(map[string]any)
	if !ok {
		return gobacnet.SpecialEvent{}, errors.New("an exception is {date | from, to | weekNDay | calendar, values, priority}")
	}
	var e gobacnet.SpecialEvent
	if c, ok := m["calendar"].(string); ok {
		id, err := parseObject(c)
		if err != nil {
			return e, err
		}
		e.PeriodObject = &id
	} else {
		ce, err := calendarEntryFrom(m)
		if err != nil {
			return e, err
		}
		e.CalendarEntry = ce
	}
	tvs, err := timeValuesFrom(orList(m["values"]), kind, known)
	if err != nil {
		return e, err
	}
	e.ListOfTimeValues = tvs
	prio, _ := m["priority"].(float64)
	if prio < 1 || prio > 16 || prio != float64(int(prio)) {
		return e, errors.New("an exception's priority is 1 to 16 (1 highest)")
	}
	e.EventPriority = uint8(prio)
	return e, nil
}

func orList(x any) any {
	if x == nil {
		return []any{}
	}
	return x
}

func timeStampOf(ts service.TimeStamp) any {
	switch ts.Choice {
	case service.TimeStampSequence:
		return map[string]any{"sequence": ts.Sequence}
	case service.TimeStampTime:
		return map[string]any{"time": timeText(ts.Time)}
	}
	t, err := timeOfDateTime(gobacnet.DateTime{Date: ts.DateTime.Date, Time: ts.DateTime.Time}, time.Local)
	if err != nil {
		return nil // an unspecified time stamp: the transition has not happened
	}
	return t.Format(time.RFC3339Nano)
}

// ── a notification class's recipients ────────────────────────────────────────────────────────────────────────────

// recipient is one BACnetDestination of a recipient list.
type recipient struct {
	days        []bool // Monday first
	from, to    gobacnet.Time
	device      *gobacnet.ObjectIdentifier
	network     uint16
	mac         []byte
	process     uint32
	confirmed   bool
	transitions []bool // to-offnormal, to-fault, to-normal
}

func (r recipient) elements() []gobacnet.Element {
	var who gobacnet.Element
	if r.device != nil {
		who = gobacnet.Element{Context: true, TagNumber: 0, Value: gobacnet.ObjectIDValue(*r.device)}
	} else {
		who = gobacnet.Element{Context: true, TagNumber: 1, Value: gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed, Elements: []gobacnet.Element{
			{Value: gobacnet.UnsignedValue(uint64(r.network))}, {Value: gobacnet.ApplicationValue{Kind: gobacnet.ValueOctetString, OctetString: r.mac}},
		}}}
	}
	return []gobacnet.Element{
		{Value: gobacnet.ApplicationValue{Kind: gobacnet.ValueBitString, BitString: bitString(r.days)}},
		{Value: gobacnet.TimeValue(r.from)}, {Value: gobacnet.TimeValue(r.to)}, who,
		{Value: gobacnet.UnsignedValue(uint64(r.process))}, {Value: gobacnet.BoolValue(r.confirmed)},
		{Value: gobacnet.ApplicationValue{Kind: gobacnet.ValueBitString, BitString: bitString(r.transitions)}},
	}
}

// addressText is a recipient's address: ip:port for a BACnet/IP station, its MAC in hex otherwise.
func addressText(mac []byte) string {
	if len(mac) == 6 {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(mac[:4])), uint16(mac[4])<<8|uint16(mac[5])).String()
	}
	return hex.EncodeToString(mac)
}

func recipientsOf(els []gobacnet.Element) (any, error) {
	if len(els)%7 != 0 {
		return nil, errors.New("a recipient list is groups of seven elements")
	}
	out := []any{}
	for i := 0; i < len(els); i += 7 {
		e := els[i : i+7]
		r := map[string]any{
			"days": weekdayFlags(bitsOf(e[0].Value.BitString)), "from": timeText(e[1].Value.Time), "to": timeText(e[2].Value.Time),
			"process": e[4].Value.Unsigned, "confirmed": e[5].Value.Boolean,
			"transitions": namedFlags(e[6].Value.BitString, flagNames[gobacnet.PropertyEventEnable]),
		}
		who := e[3]
		switch {
		case who.TagNumber == 0 && !gobacnet.IsContextConstructed(who):
			id, err := gobacnet.ContextObjectID(who)
			if who.Value.Kind == gobacnet.ValueObjectID {
				id, err = who.Value.ObjectID, nil
			}
			if err != nil {
				return nil, err
			}
			r["device"] = objectText(id)
		case who.TagNumber == 1 && len(who.Value.Elements) == 2:
			r["network"] = who.Value.Elements[0].Value.Unsigned
			r["address"] = addressText(who.Value.Elements[1].Value.OctetString)
		default:
			return nil, errors.New("a recipient is a device or an address")
		}
		out = append(out, r)
	}
	return out, nil
}

func weekdayFlags(bits []bool) map[string]any {
	out := map[string]any{}
	for i, d := range weekdays[1:] {
		out[d] = i < len(bits) && bits[i]
	}
	return out
}

// recipientsFrom is a recipient list written in the shape it reads: each {device | network, address, process,
// confirmed, transitions, days, from, to}; left out, every day, all day, every transition, unconfirmed.
func recipientsFrom(x any) ([]gobacnet.Element, error) {
	list, ok := x.([]any)
	if !ok {
		if m, isMap := x.(map[string]any); isMap {
			list = []any{m}
		} else {
			return nil, errors.New("a recipient list is a list of {device | network, address, process, …}")
		}
	}
	var out []gobacnet.Element
	for i, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("recipient %d is not an object", i+1)
		}
		r, err := recipientFrom(m)
		if err != nil {
			return nil, fmt.Errorf("recipient %d: %w", i+1, err)
		}
		out = append(out, r.elements()...)
	}
	return out, nil
}

func recipientFrom(m map[string]any) (recipient, error) {
	r := recipient{days: []bool{true, true, true, true, true, true, true}, to: gobacnet.Time{Hour: 23, Minute: 59, Second: 59, Hundredths: 99},
		transitions: []bool{true, true, true}}
	if d, ok := m["device"].(string); ok {
		id, err := parseObject(d)
		if err != nil {
			return r, err
		}
		r.device = &id
	} else if a, ok := m["address"].(string); ok {
		n, _ := m["network"].(float64)
		r.network = uint16(n)
		if ap, err := netip.ParseAddrPort(a); err == nil && ap.Addr().Is4() {
			ip := ap.Addr().As4()
			r.mac = append(ip[:], byte(ap.Port()>>8), byte(ap.Port()))
		} else if b, err := hex.DecodeString(a); err == nil && len(b) > 0 {
			r.mac = b
		} else {
			return r, fmt.Errorf("%q is not an address (ip:port, or the MAC in hex)", a)
		}
	} else {
		return r, errors.New("a recipient names a device (device,5) or an address (ip:port)")
	}
	p, _ := m["process"].(float64)
	r.process = uint32(p)
	r.confirmed, _ = m["confirmed"].(bool)
	if t, ok := m["transitions"].(map[string]any); ok {
		r.transitions = bitsOf(flagsBits(t, flagNames[gobacnet.PropertyEventEnable]))[:3]
	}
	if d, ok := m["days"].(map[string]any); ok {
		for i, n := range weekdays[1:] {
			r.days[i], _ = d[n].(bool)
		}
	}
	for k, dst := range map[string]*gobacnet.Time{"from": &r.from, "to": &r.to} {
		if s, ok := m[k].(string); ok {
			t, err := parseTime(s)
			if err != nil {
				return r, err
			}
			*dst = t
		}
	}
	return r, nil
}

// sameStation: a recipient whose address is this ip (any port) and process — the gateway's own, from an earlier run.
func sameStation(m map[string]any, ip netip.Addr, process uint32) bool {
	a, _ := m["address"].(string)
	ap, err := netip.ParseAddrPort(a)
	pr, _ := m["process"].(uint64)
	return err == nil && ap.Addr() == ip && uint32(pr) == process && strings.TrimSpace(a) != ""
}
