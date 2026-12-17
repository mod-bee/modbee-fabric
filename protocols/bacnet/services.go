// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/apdu"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/bvlc"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/service"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// gatewayProcess is the process identifier the gateway names itself by in a recipient list, an acknowledgement and a
// life safety operation.
const gatewayProcess uint32 = 4207

// gatewaySource is who the gateway says it is in an acknowledgement, a life safety operation and a text message.
const gatewaySource = "ModBee gateway"

// tagOptions are a point's own options (the catalog's tagOptions for 'bacnet').
type tagOptions struct {
	// ListWrite is how a write to a list property applies: "replace" (the default), "add" (AddListElement) or
	// "remove" (RemoveListElement).
	ListWrite string `json:"listWrite"`
	// Subscribe is "connection" (the default), "cov" or "poll".
	Subscribe string `json:"subscribe"`
	// CovIncrement is the change that makes the device report a value (SubscribeCOVProperty's COV increment).
	CovIncrement *float64 `json:"covIncrement"`
	// Since and Until bound a log's records by time: a date and time, or a span back from now (1h, 30m, 2d).
	Since string `json:"since"`
	Until string `json:"until"`
	// FromSequence and ToSequence bound a log's records by sequence number.
	FromSequence *float64 `json:"fromSequence"`
	ToSequence   *float64 `json:"toSequence"`
	// Backfill reports every record of a trend log read as its value since the last one reported, each at its own
	// time, so the history has what the device logged while the gateway could not read it.
	Backfill bool `json:"backfill"`
}

// logWindow is the records a log-buffer point reads: from a time (until another), or a range of sequence numbers.
type logWindow struct {
	since, until string // a date and time or a span back from now, as the options give them
	from, to     uint32
	bySequence   bool
}

func (o tagOptions) window() (*logWindow, error) {
	byTime := o.Since != "" || o.Until != ""
	bySeq := o.FromSequence != nil || o.ToSequence != nil
	switch {
	case byTime && bySeq:
		return nil, errors.New("a log's records are bounded by time or by sequence number, not both")
	case byTime:
		if o.Since == "" {
			return nil, errors.New("a time window needs since (until alone has no start)")
		}
		for _, s := range []string{o.Since, o.Until} {
			if s != "" {
				if _, err := pointInTime(s, time.Now()); err != nil {
					return nil, err
				}
			}
		}
		return &logWindow{since: o.Since, until: o.Until}, nil
	case bySeq:
		w := &logWindow{bySequence: true, from: 1, to: math.MaxUint32}
		for _, b := range []struct {
			v   *float64
			dst *uint32
		}{{o.FromSequence, &w.from}, {o.ToSequence, &w.to}} {
			if b.v != nil {
				if *b.v < 1 || *b.v > math.MaxUint32 || *b.v != math.Trunc(*b.v) {
					return nil, errors.New("a sequence number is a whole number from 1")
				}
				*b.dst = uint32(*b.v)
			}
		}
		if w.to < w.from {
			return nil, errors.New("the sequence range ends before it starts")
		}
		return w, nil
	}
	return nil, nil
}

// pointInTime is a date and time (ISO) or a span back from now: 90s, 30m, 1h, 2d, 1w, "last 1h".
func pointInTime(s string, now time.Time) (time.Time, error) {
	t := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "last ")
	unit := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}
	if n := len(t); n > 1 {
		if u, ok := unit[t[n-1]]; ok {
			if f, err := strconv.ParseFloat(t[:n-1], 64); err == nil && f >= 0 {
				return now.Add(-time.Duration(f * float64(u))), nil
			}
		}
	}
	at, err := timeOf(strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not a time (2026-11-19T08:00:00Z) or a span back from now (1h, 30m, 2d)", s)
	}
	return at, nil
}

func optionsOf(it *pb.Item) (tagOptions, error) {
	var o tagOptions
	if s := strings.TrimSpace(it.GetOptionsJson()); s != "" && s != "{}" {
		if err := json.Unmarshal([]byte(s), &o); err != nil {
			return o, fmt.Errorf("the point's options: %w", err)
		}
	}
	switch o.ListWrite {
	case "", "replace", "add", "remove":
	default:
		return o, fmt.Errorf("list write is replace, add or remove (%q)", o.ListWrite)
	}
	switch o.Subscribe {
	case "", "connection", "cov", "poll":
	default:
		return o, fmt.Errorf("subscribe is connection, cov or poll (%q)", o.Subscribe)
	}
	return o, nil
}

// listEdit is "add" or "remove" for a point whose writes add elements to a list or take them out, else "".
func listEdit(it *pb.Item) string {
	o, _ := optionsOf(it)
	if o.ListWrite == "add" || o.ListWrite == "remove" {
		return o.ListWrite
	}
	return ""
}

// linkError: an error that says the device did not answer, as opposed to one that refused the request or a value the
// gateway would not send.
func linkError(err error) bool {
	return err != nil && !refused(err) && !isUsage(err) && !errors.Is(err, gobacnet.ErrDeviceManagementDisabled)
}

// readSpecial reads a point that is not a plain property: a log's records or a service point. An error is the link's.
func (c *conn) readSpecial(ctx context.Context, p point, it *pb.Item) (*pb.Value, error) {
	if p.asValue {
		v, err := c.logValue(ctx, p, it)
		if err != nil && !linkError(err) {
			return drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli()), nil
		}
		return v, err
	}
	now := time.Now().UnixMilli()
	x, err := c.special(ctx, p, it)
	switch {
	case linkError(err) && !tableError(p, err):
		return nil, err
	case err != nil:
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	case x == nil && it.GetWireType() != pb.WireType_JSON:
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil // a command point the gateway has sent nothing to
	}
	return drv.ToValue(it.GetItemId(), x, now), nil
}

// tableError: a BBMD table read that failed — the host may be no BBMD (some devices do not answer the BVLC request
// at all): the point is bad, not the link.
func tableError(p point, err error) bool {
	return err != nil && (p.service == "bdt" || p.service == "fdt")
}

func (c *conn) special(ctx context.Context, p point, it *pb.Item) (any, error) {
	if p.isLog() {
		return c.readLog(ctx, p)
	}
	switch p.service {
	case "exists":
		_, err := c.cl.ReadProperty(ctx, c.target, p.object, gobacnet.PropertyReference{Identifier: gobacnet.PropertyObjectIdentifier})
		var e *gobacnet.ErrorResponse
		if errors.As(err, &e) && e.Code == gobacnet.ErrorCodeUnknownObject {
			return false, nil
		}
		return err == nil, err
	case "acknowledge":
		v, err := c.cl.ReadProperty(ctx, c.target, p.object, gobacnet.PropertyReference{Identifier: gobacnet.PropertyAckedTransitions})
		if err != nil {
			return nil, err
		}
		return namedFlags(v.BitString, flagNames[gobacnet.PropertyAckedTransitions]), nil
	case "events", "audit":
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.events[p.key()], nil
	case "contents":
		return c.readFile(ctx, p.object, it.GetWireType())
	case "time-sync", "utc-time-sync":
		return c.clock(ctx, p.service == "utc-time-sync", it.GetWireType())
	case "alarm-summary":
		ack, err := c.cl.GetAlarmSummary(ctx, c.target)
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, a := range ack.Entries {
			out = append(out, map[string]any{"object": objectText(a.Object), "state": eventState(a.AlarmState),
				"acked": namedFlags(a.AckedTransitions, flagNames[gobacnet.PropertyAckedTransitions])})
		}
		return out, nil
	case "event-information":
		return c.eventInformation(ctx)
	case "enrollment-summary":
		ack, err := c.cl.GetEnrollmentSummary(ctx, c.target, service.GetEnrollmentSummaryRequest{AcknowledgmentFilter: service.AcknowledgmentFilterAll})
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, e := range ack.Entries {
			m := map[string]any{"object": objectText(e.Object), "eventType": e.EventType, "state": eventState(e.EventState), "priority": e.Priority}
			if !e.NotificationClassAbsent {
				m["notificationClass"] = e.NotificationClass
			}
			out = append(out, m)
		}
		return out, nil
	case "routers":
		return c.routers(ctx)
	case "who-am-i":
		return c.whoAsked(), nil
	case "bdt":
		bdt, err := c.cl.ReadBroadcastDistributionTable(ctx, c.target.Endpoint)
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, e := range bdt {
			out = append(out, map[string]any{"address": e.Endpoint.Addr.String(), "mask": e.Mask.Addr().String()})
		}
		return out, nil
	case "fdt":
		fdt, err := c.cl.ReadForeignDeviceTable(ctx, c.target.Endpoint)
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, e := range fdt {
			out = append(out, map[string]any{"address": e.Address.Addr.String(), "ttl": e.TTL, "remaining": e.Remaining})
		}
		return out, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent[p.key()], nil
}

// writeSpecial writes a point that is not a plain property write: a list edit or a service point.
func (c *conn) writeSpecial(ctx context.Context, p point, it *pb.Item, v any) error {
	if edit := listEdit(it); edit != "" && p.plain() {
		els, err := listElements(p, v)
		if err != nil {
			return usage{err}
		}
		req := service.ListElementRequest{Object: p.object, Property: p.prop, Elements: els}
		if edit == "add" {
			return c.cl.AddListElement(ctx, c.target, req)
		}
		return c.cl.RemoveListElement(ctx, c.target, req)
	}
	if p.isLog() {
		return usage{errors.New("a log's records are read, not written")}
	}
	if s := services[p.service]; !s.write {
		return usage{fmt.Errorf("@%s is read, not written", p.service)}
	}
	sent, err := c.command(ctx, p, it, v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.sent[p.key()] = sent
	c.mu.Unlock()
	return nil
}

// command carries out a service point's write; what it returns is what the point reads back.
func (c *conn) command(ctx context.Context, p point, it *pb.Item, v any) (any, error) {
	switch p.service {
	case "exists":
		return c.existence(ctx, p, v)
	case "acknowledge":
		return v, c.acknowledge(ctx, p.object, v)
	case "contents":
		return nil, c.writeFile(ctx, p.object, v)
	case "operation":
		op, err := enumOf(v, lifeSafetyOperations, "a life safety operation")
		if err != nil {
			return nil, usage{err}
		}
		req := service.LifeSafetyOperationRequest{RequestingProcessIdentifier: gatewayProcess, RequestingSource: gatewaySource, Request: op}
		if p.object.Type != gobacnet.ObjectTypeDevice {
			obj := p.object
			req.Object = &obj
		}
		return v, c.cl.LifeSafetyOperation(ctx, c.target, req)
	case "time-sync", "utc-time-sync":
		return c.syncClock(ctx, p.service == "utc-time-sync", v)
	case "communication-control":
		return v, c.communicationControl(ctx, v)
	case "reinitialize":
		if !c.cfg.DeviceManagement {
			return nil, usage{errors.New("reinitializing the device needs the connection's device management on")}
		}
		st, err := enumOf(v, reinitializeStates, "a reinitialize state")
		if err != nil {
			return nil, usage{err}
		}
		return v, c.cl.ReinitializeDevice(ctx, c.target, service.ReinitializeDeviceRequest{State: service.ReinitializedStateOfDevice(st), Password: c.password()})
	case "text-message":
		return v, c.textMessage(ctx, v)
	case "private-transfer":
		return v, c.privateTransfer(ctx, v)
	case "write-group":
		return v, c.writeGroup(ctx, v)
	case "create-object":
		return c.createObject(ctx, v)
	case "you-are":
		return v, c.youAre(ctx, v)
	case "bdt", "fdt":
		if !c.cfg.NetworkManagement {
			return nil, usage{errors.New("changing the BBMD's tables needs the connection's BBMD table changes on")}
		}
		if p.service == "bdt" {
			return v, c.writeBDT(ctx, v)
		}
		s, _ := v.(string)
		ep, err := bbmdEndpoint(s, 47808)
		if err != nil {
			return nil, usage{err}
		}
		return v, c.cl.DeleteForeignDeviceTableEntry(ctx, c.target.Endpoint, ep)
	}
	return nil, usage{fmt.Errorf("@%s is not written", p.service)}
}

func (c *conn) password() *gobacnet.CharacterString {
	if c.cfg.Password == "" {
		return nil
	}
	return &gobacnet.CharacterString{Encoding: gobacnet.CharacterEncodingUTF8, Value: c.cfg.Password}
}

// enumOf is a written enumeration: its name (as listed) or its number.
func enumOf(v any, names []string, what string) (uint32, error) {
	switch x := v.(type) {
	case string:
		if i := indexOf(names, strings.ToLower(strings.TrimSpace(x))); i >= 0 {
			return uint32(i), nil
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(x), 10, 32); err == nil {
			return uint32(n), nil
		}
	default:
		if f, err := number(v); err == nil && f >= 0 && f == math.Trunc(f) && f <= math.MaxUint32 {
			return uint32(f), nil
		}
	}
	return 0, fmt.Errorf("%v is not %s (%s, or its number)", v, what, strings.Join(names, ", "))
}

var (
	eventStates          = []string{"normal", "fault", "offnormal", "high-limit", "low-limit", "life-safety-alarm"}
	reinitializeStates   = []string{"coldstart", "warmstart", "start-backup", "end-backup", "start-restore", "end-restore", "abort-restore", "activate-changes"}
	communicationStates  = []string{"enable", "disable", "disable-initiation"}
	lifeSafetyOperations = []string{"none", "silence", "silence-audible", "silence-visual", "reset", "reset-alarm", "reset-fault", "unsilence",
		"unsilence-audible", "unsilence-visual"}
)

func eventState(n uint32) any {
	if int(n) < len(eventStates) {
		return eventStates[n]
	}
	return n
}

// existence creates the object (true, or its initial property values as {name: value}) or deletes it (false).
func (c *conn) existence(ctx context.Context, p point, v any) (any, error) {
	if b, ok := v.(bool); ok && !b {
		return false, c.cl.DeleteObject(ctx, c.target, service.DeleteObjectRequest{Object: p.object})
	}
	initial, err := initialValues(v)
	if err != nil {
		return nil, usage{err}
	}
	obj := p.object
	_, err = c.cl.CreateObject(ctx, c.target, service.CreateObjectRequest{ObjectIdentifier: &obj, InitialValues: initial})
	return true, err
}

// createObject creates an object of a type, its instance the device's choice: "analog-value", or {type, properties}.
// The point reads back the object created.
func (c *conn) createObject(ctx context.Context, v any) (any, error) {
	var typ string
	var props any
	switch x := v.(type) {
	case string:
		typ = x
	case map[string]any:
		typ, _ = x["type"].(string)
		props = x["properties"]
	}
	t, err := objectType(strings.ToLower(strings.TrimSpace(typ)))
	if err != nil {
		return nil, usage{fmt.Errorf("@create-object takes an object type, or {type, properties}: %w", err)}
	}
	initial, err := initialValues(props)
	if err != nil {
		return nil, usage{err}
	}
	ack, err := c.cl.CreateObject(ctx, c.target, service.CreateObjectRequest{ObjectType: &t, InitialValues: initial})
	if err != nil {
		return nil, err
	}
	return objectText(ack.Object), nil
}

// initialValues is {property: value} (values in the typed form) as a CreateObject's initial values.
func initialValues(v any) ([]service.PropertyValue, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, nil
	}
	var out []service.PropertyValue
	for name, x := range m {
		id, err := property(strings.ToLower(strings.TrimSpace(name)))
		if err != nil {
			return nil, err
		}
		val, err := valueFromTyped(x)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, service.PropertyValue{Property: gobacnet.PropertyReference{Identifier: id}, Value: val})
	}
	return out, nil
}

// acknowledge acknowledges the object's alarm in the event state written (offnormal, fault, normal, high-limit …):
// the transition's own time stamp, read from the object's event-time-stamps.
func (c *conn) acknowledge(ctx context.Context, obj gobacnet.ObjectIdentifier, v any) error {
	state, err := enumOf(v, eventStates, "an event state")
	if err != nil {
		return usage{err}
	}
	stamps, err := c.cl.ReadProperty(ctx, c.target, obj, gobacnet.PropertyReference{Identifier: gobacnet.PropertyEventTimeStamps})
	if err != nil {
		return err
	}
	transition := 0 // to-offnormal: every off-normal state
	switch state {
	case 1:
		transition = 1
	case 0:
		transition = 2
	}
	if transition >= len(stamps.Elements) {
		return usage{errors.New("the object has no event time stamps")}
	}
	ts, err := service.DecodeTimeStamp(stamps.Elements[transition])
	if err != nil {
		return err
	}
	now := dateTimeOf(time.Now())
	return c.cl.AcknowledgeAlarm(ctx, c.target, service.AcknowledgeAlarmRequest{
		ProcessIdentifier: gatewayProcess, EventObject: obj, EventStateAcked: state, TimeStamp: ts,
		AcknowledgmentSource: gobacnet.CharacterString{Encoding: gobacnet.CharacterEncodingUTF8, Value: gatewaySource},
		TimeOfAcknowledgment: service.TimeStamp{Choice: service.TimeStampDateTime, DateTime: service.DateTime{Date: now.Date, Time: now.Time}},
	})
}

// eventInformation is GetEventInformation, every page of it: each object with an active event state or an
// unacknowledged transition.
func (c *conn) eventInformation(ctx context.Context) (any, error) {
	out := []any{}
	var last *gobacnet.ObjectIdentifier
	for page := 0; page < 64; page++ {
		ack, err := c.cl.GetEventInformation(ctx, c.target, service.GetEventInformationRequest{LastReceived: last})
		if err != nil {
			return nil, err
		}
		for _, s := range ack.Summaries {
			m := map[string]any{"object": objectText(s.Object), "state": eventState(s.EventState), "notifyType": notifyType(s.NotifyType),
				"acked":   namedFlags(s.AcknowledgedTransitions, flagNames[gobacnet.PropertyAckedTransitions]),
				"enabled": namedFlags(s.EventEnable, flagNames[gobacnet.PropertyEventEnable])}
			if stamps, err := jsonOf(point{prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyEventTimeStamps}}, s.EventTimeStamps); err == nil {
				m["timeStamps"] = stamps
			}
			m["priorities"] = typedOf(s.EventPriorities)
			out = append(out, m)
			obj := s.Object
			last = &obj
		}
		if !ack.MoreEvents || len(ack.Summaries) == 0 {
			break
		}
	}
	return out, nil
}

func notifyType(n uint32) any {
	switch n {
	case 0:
		return "alarm"
	case 1:
		return "event"
	case 2:
		return "ack-notification"
	}
	return n
}

// clock reads the device's local-date and local-time: as the device's wall clock, or as UTC by its utc-offset.
func (c *conn) clock(ctx context.Context, utc bool, w pb.WireType) (any, error) {
	dev := c.device()
	pts := []point{
		{object: dev, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyLocalDate}},
		{object: dev, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyLocalTime}},
		{object: dev, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyUTCOffset}},
	}
	res, err := c.batch(ctx, pts)
	if err != nil {
		return nil, err
	}
	if res[0].err != nil || res[1].err != nil {
		return nil, usage{errors.New("the device does not give its date and time")}
	}
	dt := gobacnet.DateTime{Date: res[0].v.Date, Time: res[1].v.Time}
	if !utc {
		if w == pb.WireType_STRING {
			return dateText(dt.Date) + " " + timeText(dt.Time), nil
		}
		t, err := timeOfDateTime(dt, time.Local)
		if err != nil {
			return nil, usage{err}
		}
		return t.Format(time.RFC3339Nano), nil
	}
	t, err := timeOfDateTime(dt, time.UTC)
	if err != nil {
		return nil, usage{err}
	}
	// utc-offset: the minutes local time is behind UTC (UTC = local + offset).
	if res[2].err == nil && res[2].v.Kind == gobacnet.ValueSigned {
		t = t.Add(time.Duration(res[2].v.Signed) * time.Minute)
	}
	if w == pb.WireType_STRING {
		return t.Format("2006-01-02 15:04:05"), nil
	}
	return t.Format(time.RFC3339Nano), nil
}

// syncClock sets the device's clock (TimeSynchronization, or UTCTimeSynchronization): to the time written, or the
// gateway's own now for true, "now" or null. The device gets the request even behind a router.
func (c *conn) syncClock(ctx context.Context, utc bool, v any) (any, error) {
	t := time.Now()
	switch x := v.(type) {
	case nil, bool:
	case string:
		if !strings.EqualFold(strings.TrimSpace(x), "now") {
			var err error
			if t, err = timeOf(x); err != nil {
				return nil, usage{err}
			}
		}
	default:
		var err error
		if t, err = timeOf(v); err != nil {
			return nil, usage{err}
		}
	}
	choice := uint8(apdu.ServiceTimeSynchronization)
	if utc {
		t, choice = t.UTC(), apdu.ServiceUTCTimeSynchronization
	} else {
		t = t.In(time.Local)
	}
	dt := dateTimeOf(t)
	payload, err := service.EncodeTimeSynchronization(service.TimeSynchronization{Date: dt.Date, Time: dt.Time})
	if err != nil {
		return nil, usage{err}
	}
	return t.Format(time.RFC3339Nano), c.cl.InvokeUnconfirmed(ctx, c.target, choice, payload)
}

// communicationControl is DeviceCommunicationControl: "enable", "disable", "disable-initiation", or {state, minutes}.
func (c *conn) communicationControl(ctx context.Context, v any) error {
	if !c.cfg.DeviceManagement {
		return usage{errors.New("communication control needs the connection's device management on")}
	}
	state, minutes := v, any(nil)
	if m, ok := v.(map[string]any); ok {
		state, minutes = m["state"], m["minutes"]
	}
	st, err := enumOf(state, communicationStates, "a communication state")
	if err != nil {
		return usage{err}
	}
	req := service.DeviceCommunicationControlRequest{EnableDisable: service.EnableDisable(st), Password: c.password()}
	if minutes != nil {
		f, err := number(minutes)
		if err != nil || f < 1 || f > math.MaxUint16 {
			return usage{errors.New("minutes is 1 to 65535")}
		}
		n := uint16(f)
		req.TimeDuration = &n
	}
	return c.cl.DeviceCommunicationControl(ctx, c.target, req)
}

// textMessage is a text message to the device: its text, or {message, class, urgent, confirmed}.
func (c *conn) textMessage(ctx context.Context, v any) error {
	msg := service.TextMessage{TextMessageSourceDevice: gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: gobacnet.MaxObjectInstance},
		MessageEncoding: gobacnet.CharacterEncodingUTF8}
	confirmed := true
	switch x := v.(type) {
	case string:
		msg.Message = x
	case map[string]any:
		msg.Message, _ = x["message"].(string)
		if f, ok := x["class"].(float64); ok {
			n := uint32(f)
			msg.MessageClass = &n
		}
		if u, _ := x["urgent"].(bool); u {
			msg.MessagePriority = 1
		}
		if b, ok := x["confirmed"].(bool); ok {
			confirmed = b
		}
	default:
		return usage{errors.New("a text message is its text, or {message, class, urgent, confirmed}")}
	}
	if confirmed {
		return c.cl.ConfirmedTextMessage(ctx, c.target, msg)
	}
	payload, err := service.EncodeTextMessage(msg)
	if err != nil {
		return usage{err}
	}
	return c.cl.InvokeUnconfirmed(ctx, c.target, apdu.ServiceUnconfirmedTextMessage, payload)
}

// privateTransfer is a vendor's own service: {vendorId, service, parameters, confirmed}, the parameters as hex of
// their encoding or in the typed form.
func (c *conn) privateTransfer(ctx context.Context, v any) error {
	m, ok := v.(map[string]any)
	vendor, ok1 := m["vendorId"].(float64)
	number, ok2 := m["service"].(float64)
	if !ok || !ok1 || !ok2 {
		return usage{errors.New("a private transfer is {vendorId, service, parameters, confirmed}")}
	}
	req := service.PrivateTransfer{VendorID: uint16(vendor), ServiceNumber: uint32(number)}
	switch x := m["parameters"].(type) {
	case nil:
	case string:
		b, err := hex.DecodeString(x)
		if err != nil {
			return usage{fmt.Errorf("parameters: %w", err)}
		}
		els, _, err := gobacnet.ParseSequence(b, gobacnet.DefaultDecodeLimits(), -1)
		if err != nil {
			return usage{fmt.Errorf("parameters: %w", err)}
		}
		req.ServiceParameters = els
	default:
		val, err := valueFromTyped(x)
		if err != nil {
			return usage{fmt.Errorf("parameters: %w", err)}
		}
		req.ServiceParameters = constructed(val).Elements
	}
	if b, ok := m["confirmed"].(bool); ok && !b {
		payload, err := service.EncodePrivateTransfer(req)
		if err != nil {
			return usage{err}
		}
		return c.cl.InvokeUnconfirmed(ctx, c.target, apdu.ServiceUnconfirmedPrivateTransfer, payload)
	}
	return c.cl.ConfirmedPrivateTransfer(ctx, c.target, req)
}

// writeGroup is a WriteGroup to the device's channels: {group, priority, changes: [{channel, value, priority}],
// inhibitDelay}, each value in the typed form.
func (c *conn) writeGroup(ctx context.Context, v any) error {
	m, _ := v.(map[string]any)
	group, ok1 := m["group"].(float64)
	changes, ok2 := m["changes"].([]any)
	if !ok1 || !ok2 || group < 1 {
		return usage{errors.New("a write group is {group, priority, changes: [{channel, value}]}")}
	}
	w := service.WriteGroup{GroupNumber: uint32(group), WritePriority: 8}
	if p, ok := m["priority"].(float64); ok {
		w.WritePriority = uint8(p)
	}
	if b, ok := m["inhibitDelay"].(bool); ok {
		w.InhibitDelay = &b
	}
	for i, ch := range changes {
		cm, _ := ch.(map[string]any)
		channel, ok := cm["channel"].(float64)
		if !ok {
			return usage{fmt.Errorf("change %d has no channel", i+1)}
		}
		val, err := valueFromTyped(cm["value"])
		if err != nil {
			return usage{fmt.Errorf("change %d: %w", i+1, err)}
		}
		w.ChangeList = append(w.ChangeList, gobacnet.Element{Context: true, TagNumber: 0, Value: gobacnet.UnsignedValue(uint64(channel))})
		if p, ok := cm["priority"].(float64); ok {
			w.ChangeList = append(w.ChangeList, gobacnet.Element{Context: true, TagNumber: 1, Value: gobacnet.UnsignedValue(uint64(p))})
		}
		w.ChangeList = append(w.ChangeList, gobacnet.Element{Value: val})
	}
	payload, err := service.EncodeWriteGroup(w)
	if err != nil {
		return usage{err}
	}
	return c.cl.InvokeUnconfirmed(ctx, c.target, apdu.ServiceWriteGroup, payload)
}

// writeBDT replaces a BBMD's broadcast distribution table: [{address, mask}].
func (c *conn) writeBDT(ctx context.Context, v any) error {
	list, ok := v.([]any)
	if !ok {
		return usage{errors.New("a broadcast distribution table is a list of {address, mask}")}
	}
	var entries []bvlc.BDTEntry
	for i, e := range list {
		m, _ := e.(map[string]any)
		a, _ := m["address"].(string)
		mask, _ := m["mask"].(string)
		ep, err := bbmdEndpoint(a, 47808)
		if err != nil {
			return usage{fmt.Errorf("entry %d: %w", i+1, err)}
		}
		if mask == "" {
			mask = "255.255.255.255"
		}
		ma, err := netip.ParseAddr(mask)
		if err != nil || !ma.Is4() {
			return usage{fmt.Errorf("entry %d: %q is not a mask", i+1, mask)}
		}
		entry, err := bvlc.NewBDTEntry(ep, bvlc.IPv4Mask(ma.As4()))
		if err != nil {
			return usage{fmt.Errorf("entry %d: %w", i+1, err)}
		}
		entries = append(entries, entry)
	}
	return c.cl.WriteBroadcastDistributionTable(ctx, c.target.Endpoint, entries)
}

// ── files ────────────────────────────────────────────────────────────────────────────────────────────────────────

func (c *conn) fileAccess(ctx context.Context, file gobacnet.ObjectIdentifier) (service.FileAccessMethod, error) {
	v, err := c.cl.ReadProperty(ctx, c.target, file, gobacnet.PropertyReference{Identifier: gobacnet.PropertyFileAccessMethod})
	if err != nil {
		return 0, err
	}
	if v.Enumerated == 1 {
		return service.FileAccessStream, nil
	}
	return service.FileAccessRecord, nil
}

// readFile reads a file whole: a stream file as bytes or text, a record file as its records (hex) in json.
func (c *conn) readFile(ctx context.Context, file gobacnet.ObjectIdentifier, w pb.WireType) (any, error) {
	access, err := c.fileAccess(ctx, file)
	if err != nil {
		return nil, err
	}
	if access == service.FileAccessRecord {
		recs, err := c.cl.ReadFileRecords(ctx, c.target, file, 0, client.FileReadOptions{})
		if err != nil {
			return nil, err
		}
		out := make([]any, len(recs))
		for i, r := range recs {
			out[i] = hex.EncodeToString(r)
		}
		if w != pb.WireType_JSON {
			return nil, usage{errors.New("a record file reads as json")}
		}
		return out, nil
	}
	b, err := c.cl.ReadFileStream(ctx, c.target, file, client.FileReadOptions{})
	if err != nil {
		return nil, err
	}
	switch w {
	case pb.WireType_STRING:
		return string(b), nil
	case pb.WireType_JSON:
		return hex.EncodeToString(b), nil
	}
	return b, nil
}

// writeFile replaces a file's contents: a stream file from bytes or text (then its file-size set to the length), a
// record file from a list of records (hex).
func (c *conn) writeFile(ctx context.Context, file gobacnet.ObjectIdentifier, v any) error {
	access, err := c.fileAccess(ctx, file)
	if err != nil {
		return err
	}
	if access == service.FileAccessRecord {
		list, ok := v.([]any)
		if !ok {
			return usage{errors.New("a record file is written as a list of records (hex)")}
		}
		recs := make([][]byte, len(list))
		for i, r := range list {
			s, _ := r.(string)
			if recs[i], err = hex.DecodeString(s); err != nil {
				return usage{fmt.Errorf("record %d: %w", i+1, err)}
			}
		}
		_, err := c.cl.AtomicWriteFile(ctx, c.target, service.AtomicWriteFileRequest{File: file, Access: service.FileAccessRecord, Records: recs})
		return err
	}
	var data []byte
	switch x := v.(type) {
	case []byte:
		data = x
	case string:
		data = []byte(x)
	default:
		return usage{errors.New("a stream file is written as bytes or text")}
	}
	outcomes, err := c.cl.WriteFileStream(ctx, c.target, file, 0, data, client.FileWriteOptions{})
	if err != nil {
		return err
	}
	for _, o := range outcomes {
		if o.Err != nil {
			return o.Err
		}
	}
	size := gobacnet.UnsignedValue(uint64(len(data)))
	if err := c.cl.WriteProperty(ctx, c.target, file, gobacnet.PropertyReference{Identifier: gobacnet.PropertyFileSize}, size, nil); err != nil && !refused(err) {
		return err
	}
	return nil
}

// ── logs ─────────────────────────────────────────────────────────────────────────────────────────────────────────

// logCap: the most records one read of a log gives.
const logCap = 10000

// readLog reads a log's records, oldest first: its newest (one as an object, the count's newest as a list), or the
// window its options set (a list).
func (c *conn) readLog(ctx context.Context, p point) (any, error) {
	var recs []any
	if p.object.Type == objectTypeAuditLog {
		var err error
		if recs, err = c.auditRecords(ctx, p); err != nil {
			return nil, err
		}
	} else {
		entries, err := c.logEntries(ctx, p)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			recs = append(recs, e.json)
		}
	}
	if recs == nil {
		recs = []any{}
	}
	if p.records == 1 && p.window == nil {
		if len(recs) == 0 {
			return nil, nil
		}
		return recs[len(recs)-1], nil
	}
	return recs, nil
}

// logEntry is one log record: as json, its time, and for a trend log's value record the value.
type logEntry struct {
	json  map[string]any
	at    time.Time
	datum *gobacnet.ApplicationValue
}

// logEntries reads a log's records: the window of the point's options, else its newest.
func (c *conn) logEntries(ctx context.Context, p point) ([]logEntry, error) {
	w := p.window
	switch {
	case w == nil:
		return c.newestEntries(ctx, p, p.records)
	case w.bySequence:
		return c.entriesFrom(ctx, p, w.from, int(min(uint64(w.to)-uint64(w.from)+1, logCap)))
	}
	now := time.Now()
	since, _ := pointInTime(w.since, now)
	until := now
	if w.until != "" {
		until, _ = pointInTime(w.until, now)
	}
	// ReadRange by time gives the records newer than its reference time (a hundredth before since, so a record at
	// since is one) and the sequence number of the first; the rest follow by sequence number.
	dt := dateTimeOf(since.Add(-10 * time.Millisecond).In(time.Local))
	ack, err := c.cl.ReadRange(ctx, c.target, service.ReadRangeRequest{Object: p.object, Property: p.prop, By: service.ReadRangeByTime,
		ReferenceTime: service.DateTime{Date: dt.Date, Time: dt.Time}, Count: 50})
	if err != nil {
		return nil, err
	}
	out := entriesOf(ack.LogRecords, ack.LogMultipleRecords, ack.EventLogRecords)
	// Not the log's last record yet (or the answer was cut short): the rest, by sequence number.
	if (ack.MoreItems() || !ack.LastItem()) && ack.FirstSequence != nil && len(out) > 0 {
		more, err := c.entriesFrom(ctx, p, *ack.FirstSequence+uint32(len(out)), logCap-len(out))
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	for i, e := range out {
		if !e.at.IsZero() && e.at.After(until) {
			return out[:i], nil
		}
	}
	return out, nil
}

// newestEntries: ReadRange by position from the newest records' first, paged to the last.
func (c *conn) newestEntries(ctx context.Context, p point, n int) ([]logEntry, error) {
	count, err := c.cl.ReadProperty(ctx, c.target, p.object, gobacnet.PropertyReference{Identifier: gobacnet.PropertyRecordCount})
	if err != nil {
		return nil, err
	}
	if count.Unsigned == 0 {
		return nil, nil
	}
	want := min(n, int(count.Unsigned))
	res, err := c.cl.ReadRangeAll(ctx, c.target, service.ReadRangeRequest{Object: p.object, Property: p.prop, By: service.ReadRangeByPosition,
		ReferenceIndex: uint32(int(count.Unsigned) - want + 1), Count: int32(min(want, 50))}, client.ReadRangePageOptions{PageCount: int32(min(want, 50)), MaxItems: want})
	if err != nil {
		return nil, err
	}
	return entriesOf(res.LogRecords, res.LogMultipleRecords, res.EventLogRecords), nil
}

// entriesFrom: ReadRange by sequence number from the record numbered from, at most n records, paged.
func (c *conn) entriesFrom(ctx context.Context, p point, from uint32, n int) ([]logEntry, error) {
	if n <= 0 {
		return nil, nil
	}
	res, err := c.cl.ReadRangeAll(ctx, c.target, service.ReadRangeRequest{Object: p.object, Property: p.prop, By: service.ReadRangeBySequenceNumber,
		ReferenceIndex: from, Count: int32(min(n, 50))}, client.ReadRangePageOptions{PageCount: int32(min(n, 50)), MaxItems: n})
	if err != nil {
		return nil, err
	}
	return entriesOf(res.LogRecords, res.LogMultipleRecords, res.EventLogRecords), nil
}

// entriesOf is a ReadRange's records, whichever kind of log answered.
func entriesOf(logs []service.LogRecord, multi []service.LogMultipleRecord, events []service.EventLogRecord) []logEntry {
	var out []logEntry
	for _, r := range logs {
		e := logEntry{json: logRecordOf(r), at: stampTime(r.Timestamp)}
		switch r.DatumChoice {
		case service.LogDatumLogStatus, service.LogDatumFailure, service.LogDatumTimeChange, service.LogDatumAnyValue:
		default:
			d := r.Datum
			e.datum = &d
		}
		out = append(out, e)
	}
	for _, r := range multi {
		m := map[string]any{"time": stampText(r.Timestamp)}
		switch r.Choice {
		case service.LogDataValues:
			vals := make([]any, len(r.Values))
			for i, v := range r.Values {
				vals[i] = plainOf(v.Value)
			}
			m["values"] = vals
		case service.LogDataTimeChange:
			m["timeChange"] = r.TimeChange
		default:
			m["logStatus"] = bitsOf(r.LogStatus)
		}
		out = append(out, logEntry{json: m, at: stampTime(r.Timestamp)})
	}
	for _, r := range events {
		m := map[string]any{"time": stampText(r.Timestamp)}
		switch {
		case r.Notification != nil:
			m["event"] = eventOf(*r.Notification)
		case r.Choice == service.LogDataTimeChange:
			m["timeChange"] = r.TimeChange
		default:
			m["logStatus"] = bitsOf(r.LogStatus)
		}
		out = append(out, logEntry{json: m, at: stampTime(r.Timestamp)})
	}
	return out
}

func stampTime(dt service.DateTime) time.Time {
	t, _ := timeOfDateTime(gobacnet.DateTime{Date: dt.Date, Time: dt.Time}, time.Local)
	return t
}

// logValue reads a trend log read as its value: its newest value record, at the record's time.
func (c *conn) logValue(ctx context.Context, p point, it *pb.Item) (*pb.Value, error) {
	entries, err := c.newestEntries(ctx, p, 1)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	if len(entries) == 0 || entries[0].datum == nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	return entryValue(p, it, entries[0]), nil
}

// entryValue is a value record as the item's value, at the record's time.
func entryValue(p point, it *pb.Item, e logEntry) *pb.Value {
	ts := e.at.UnixMilli()
	if e.at.IsZero() {
		ts = time.Now().UnixMilli()
	}
	v, ok := valueOf(p, *e.datum, it.GetWireType())
	if !ok {
		return drv.Bad(it.GetItemId(), drv.QualityBad, ts)
	}
	return drv.ToValue(it.GetItemId(), v, ts)
}

// backfilled: for each backfilled trend log (by device and point), the sequence number of the last record reported.
// It outlives a connection, so the records logged while the device could not be read follow a reconnect.
var backfilled sync.Map

func (c *conn) backfillKey(p point) string {
	inst := -1
	if c.cfg.DeviceInstance != nil {
		inst = *c.cfg.DeviceInstance
	}
	return fmt.Sprintf("%s:%d/%d/%s/%d/%s", c.cfg.Host, c.cfg.Port, c.cfg.Network, c.cfg.DeviceAddress, inst, p.key())
}

// backfill reads a backfilled trend log: the first time its newest record; then every record since the last one
// reported (total-record-count is the newest record's sequence number), each at its own time, oldest first.
func (c *conn) backfill(ctx context.Context, p point, it *pb.Item) ([]*pb.Value, error) {
	total, err := c.cl.ReadProperty(ctx, c.target, p.object, gobacnet.PropertyReference{Identifier: gobacnet.PropertyTotalRecordCount})
	if err != nil {
		if refused(err) {
			return []*pb.Value{drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())}, nil
		}
		return nil, err
	}
	key := c.backfillKey(p)
	newest := uint32(total.Unsigned)
	last, seen := backfilled.Load(key)
	if !seen || newest < last.(uint32) {
		v, err := c.logValue(ctx, p, it)
		if err != nil {
			return nil, err
		}
		backfilled.Store(key, newest)
		return []*pb.Value{v}, nil
	}
	if newest == last.(uint32) {
		return nil, nil
	}
	entries, err := c.entriesFrom(ctx, p, last.(uint32)+1, int(min(newest-last.(uint32), logCap)))
	if err != nil {
		if refused(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*pb.Value
	for _, e := range entries {
		if e.datum != nil {
			out = append(out, entryValue(p, it, e))
		}
	}
	backfilled.Store(key, newest)
	return out, nil
}

func logRecordOf(r service.LogRecord) map[string]any {
	m := map[string]any{"time": stampText(r.Timestamp)}
	switch r.DatumChoice {
	case service.LogDatumLogStatus:
		m["logStatus"] = bitsOf(r.Datum.BitString)
	case service.LogDatumFailure:
		m["failure"] = typedOf(r.Datum)
	case service.LogDatumTimeChange:
		m["timeChange"] = plainOf(r.Datum)
	default:
		m["value"] = plainOf(r.Datum)
	}
	if r.StatusFlags != nil {
		m["statusFlags"] = namedFlags(*r.StatusFlags, flagNames[gobacnet.PropertyStatusFlags])
	}
	return m
}

func stampText(dt service.DateTime) any {
	t, err := timeOfDateTime(gobacnet.DateTime{Date: dt.Date, Time: dt.Time}, time.Local)
	if err != nil {
		return dateText(dt.Date) + " " + timeText(dt.Time)
	}
	return t.Format(time.RFC3339Nano)
}

// auditRecords: AuditLogQuery of the records about the connection's device, back from the newest.
func (c *conn) auditRecords(ctx context.Context, p point) ([]any, error) {
	total, err := c.cl.ReadProperty(ctx, c.target, p.object, gobacnet.PropertyReference{Identifier: gobacnet.PropertyTotalRecordCount})
	if err != nil {
		return nil, err
	}
	start, count := uint64(1), uint64(p.records)
	if total.Unsigned > count {
		start = total.Unsigned - count + 1
	}
	if w := p.window; w != nil {
		if !w.bySequence {
			return nil, usage{errors.New("an audit log's records are bounded by sequence number (AuditLogQuery), not by time")}
		}
		start, count = uint64(w.from), uint64(w.to)-uint64(w.from)+1
	}
	ack, err := c.cl.AuditLogQuery(ctx, c.target, service.AuditLogQueryRequest{AuditLog: p.object, ByTarget: &service.AuditQueryByTarget{TargetDevice: c.device()},
		StartAtSequenceNumber: &start, RequestedCount: uint16(min(count, math.MaxUint16))})
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, r := range ack.Records {
		m := map[string]any{"sequence": r.SequenceNumber, "time": stampText(r.Timestamp)}
		switch {
		case r.Notification != nil:
			m["audit"] = auditOf(*r.Notification)
		case r.TimeChange != nil:
			m["timeChange"] = *r.TimeChange
		case r.LogStatus != nil:
			m["logStatus"] = bitsOf(*r.LogStatus)
		}
		out = append(out, m)
	}
	return out, nil
}

// ── notifications ────────────────────────────────────────────────────────────────────────────────────────────────

// eventOf is an event notification as json.
func eventOf(n service.EventNotification) map[string]any {
	m := map[string]any{
		"object": objectText(n.EventObject), "device": objectText(n.InitiatingDevice), "time": timeStampOf(n.TimeStamp),
		"notificationClass": n.NotificationClass, "priority": n.Priority, "eventType": n.EventType,
		"to": eventState(n.ToState), "notifyType": notifyType(n.NotifyType),
	}
	if n.FromState != nil {
		m["from"] = eventState(*n.FromState)
	}
	if n.MessageText != nil {
		m["message"], _ = text(gobacnet.ApplicationValue{Kind: gobacnet.ValueCharacterString, Character: *n.MessageText})
	}
	if n.AckRequired != nil {
		m["ackRequired"] = *n.AckRequired
	}
	if n.NotificationParams != nil {
		m["parameters"] = typedOf(*n.NotificationParams)
	}
	return m
}

// auditOf is an audit notification as json.
func auditOf(n service.AuditNotification) map[string]any {
	m := map[string]any{"operation": n.Operation}
	if n.SourceDevice.Device != nil {
		m["sourceDevice"] = objectText(*n.SourceDevice.Device)
	}
	if n.TargetDevice.Device != nil {
		m["targetDevice"] = objectText(*n.TargetDevice.Device)
	}
	if n.SourceObject != nil {
		m["sourceObject"] = objectText(*n.SourceObject)
	}
	if n.TargetObject != nil {
		m["targetObject"] = objectText(*n.TargetObject)
	}
	if n.TargetProperty != nil {
		m["targetProperty"] = propName(n.TargetProperty.Identifier)
	}
	if n.TargetPriority != nil {
		m["targetPriority"] = *n.TargetPriority
	}
	if n.SourceTimestamp != nil {
		m["sourceTime"] = timeStampOf(*n.SourceTimestamp)
	}
	if n.SourceComment != nil {
		m["sourceComment"] = *n.SourceComment
	}
	if n.TargetComment != nil {
		m["targetComment"] = *n.TargetComment
	}
	return m
}

// listener is a subscription's interest in notifications: called with the point key and its new value.
type listener struct{ fn func(key string, x any) }

func (c *conn) listen(fn func(key string, x any)) func() {
	l := &listener{fn: fn}
	c.mu.Lock()
	c.listeners[l] = struct{}{}
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.listeners, l)
		c.mu.Unlock()
	}
}

// publish stores a notification under its points and hands it to the subscriptions.
func (c *conn) publish(x any, keys ...string) {
	c.mu.Lock()
	ls := make([]*listener, 0, len(c.listeners))
	for _, k := range keys {
		c.events[k] = x
	}
	for l := range c.listeners {
		ls = append(ls, l)
	}
	c.mu.Unlock()
	for _, l := range ls {
		for _, k := range keys {
			l.fn(k, x)
		}
	}
}

// ours: a notification from the connection's device (any device when the connection names none).
func (c *conn) ours(dev gobacnet.ObjectIdentifier) bool {
	return c.cfg.DeviceInstance == nil || dev.Instance == uint32(*c.cfg.DeviceInstance)
}

// onEvent takes an event notification the device sent the gateway: the newest of its object (@events on it) and of
// the device (@events on the device object).
func (c *conn) onEvent(d client.EventNotificationDelivery) {
	n := d.Notification
	if !c.ours(n.InitiatingDevice) {
		return
	}
	x := eventOf(n)
	obj := point{object: n.EventObject, service: "events"}.key()
	dev := point{object: c.device(), service: "events"}.key()
	if obj == dev {
		c.publish(x, obj)
		return
	}
	c.publish(x, obj, dev)
}

// readAudits takes the audit notifications the device sends the gateway (@audit on the device object).
func (c *conn) readAudits() {
	key := point{object: c.device(), service: "audit"}.key()
	for {
		select {
		case <-c.done:
			return
		case ev, ok := <-c.audits.Events():
			if !ok || ev.Closed {
				return
			}
			if ev.Notification.SourceDevice.Device != nil && !c.ours(*ev.Notification.SourceDevice.Device) &&
				(ev.Notification.TargetDevice.Device == nil || !c.ours(*ev.Notification.TargetDevice.Device)) {
				continue
			}
			c.publish(auditOf(ev.Notification), key)
		}
	}
}

// ── the gateway as a recipient ───────────────────────────────────────────────────────────────────────────────────

// registration is the gateway's entry in a notification class's recipient list.
type registration struct {
	class gobacnet.ObjectIdentifier
	els   []gobacnet.Element
}

func recipientListOf(class gobacnet.ObjectIdentifier) point {
	return point{object: class, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyRecipientList}}
}

// register adds the gateway (its address and port) to each notification class's recipient list, first taking out
// an entry of its own from an earlier connection (the same address, another port).
func (c *conn) register(ctx context.Context, classes []uint32) error {
	if len(classes) == 0 {
		return nil
	}
	if _, routed, _ := c.cfg.route(); routed {
		return errors.New("the gateway receives events of a device behind a router only when the device's notification classes name it: leave notification classes empty and add it there")
	}
	ip, err := localIP(c.target.Endpoint)
	if err != nil {
		return err
	}
	port := c.cl.LocalEndpoint().Addr.Port()
	me := recipient{days: []bool{true, true, true, true, true, true, true}, to: gobacnet.Time{Hour: 23, Minute: 59, Second: 59, Hundredths: 99},
		mac: append(ip.AsSlice(), byte(port>>8), byte(port)), process: gatewayProcess, confirmed: c.cfg.CovConfirmed, transitions: []bool{true, true, true}}
	for _, n := range classes {
		class := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeNotificationClass, Instance: n}
		lp := recipientListOf(class)
		v, err := c.cl.ReadProperty(ctx, c.target, class, lp.prop)
		if err != nil {
			return fmt.Errorf("reading notification class %d's recipients: %w", n, err)
		}
		if els := constructed(v).Elements; len(els)%7 == 0 {
			for i := 0; i < len(els); i += 7 {
				got, err := recipientsOf(els[i : i+7])
				if err != nil {
					continue
				}
				if m := got.([]any)[0].(map[string]any); sameStation(m, ip, gatewayProcess) {
					_ = c.cl.RemoveListElement(ctx, c.target, service.ListElementRequest{Object: class, Property: lp.prop, Elements: els[i : i+7]})
				}
			}
		}
		req := service.ListElementRequest{Object: class, Property: lp.prop, Elements: me.elements()}
		if err := c.cl.AddListElement(ctx, c.target, req); err != nil {
			return fmt.Errorf("adding the gateway to notification class %d: %w", n, err)
		}
		c.registered = append(c.registered, registration{class: class, els: req.Elements})
	}
	return nil
}

func (c *conn) unregister(ctx context.Context) {
	for _, r := range c.registered {
		_ = c.cl.RemoveListElement(ctx, c.target, service.ListElementRequest{Object: r.class, Property: recipientListOf(r.class).prop, Elements: r.els})
	}
	c.registered = nil
}

// localIP is the address this machine reaches the device from.
func localIP(to bip.Endpoint) (netip.Addr, error) {
	ip, err := outboundIP(to.Addr)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("finding the gateway's own address towards %s: %w", to.Addr, err)
	}
	return ip, nil
}

// ── routers ──────────────────────────────────────────────────────────────────────────────────────────────────────

// routersWait: how long the gateway listens for I-Am-Router-To-Network answers.
const routersWait = time.Second

// routers asks for the BACnet routers (Who-Is-Router-To-Network, to the connection's host and as a broadcast) and
// gives each with the networks it serves: [{router, networks}].
func (c *conn) routers(ctx context.Context) (any, error) {
	if err := c.cl.WhoIsRouterToNetworkAt(ctx, c.target.Endpoint, false, nil); err != nil {
		return nil, err
	}
	_ = c.cl.WhoIsRouterToNetwork(ctx, nil) // the broadcast may not leave (a foreign device not registered): the host still answers
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(routersWait):
	}
	return routerList(c.cl.AllRoutes()), nil
}

// routerList is the routes the client knows, by router: [{router, networks}], routers and networks in order.
func routerList(routes []client.Route) []any {
	by := map[string][]any{}
	var order []string
	for _, r := range routes {
		k := r.NextHop.String()
		if _, ok := by[k]; !ok {
			order = append(order, k)
		}
		by[k] = append(by[k], r.Network)
	}
	sort.Strings(order)
	out := []any{}
	for _, k := range order {
		nets := by[k]
		sort.Slice(nets, func(i, j int) bool { return nets[i].(uint16) < nets[j].(uint16) })
		out = append(out, map[string]any{"router": k, "networks": nets})
	}
	return out
}

// ── commissioning: Who-Am-I, You-Are ─────────────────────────────────────────────────────────────────────────────

// asker is a device that sent a Who-Am-I: a device without an identity asking to be given one.
type asker struct {
	req     service.WhoAmI
	address gobacnet.Address
	via     bip.Endpoint
	at      time.Time
}

func askerKey(vendor uint16, model, serial string) string {
	return fmt.Sprintf("%d/%s/%s", vendor, model, serial)
}

// onWhoAmI keeps a Who-Am-I and hands the list to the @who-am-i points.
func (c *conn) onWhoAmI(d client.WhoAmIDelivery) {
	via := d.Immediate
	if !via.IsValid() {
		via = d.Origin
	}
	c.mu.Lock()
	c.asking[askerKey(d.Request.VendorID, d.Request.ModelName, d.Request.SerialNumber)] = asker{req: d.Request, address: d.Address, via: via, at: time.Now()}
	c.mu.Unlock()
	c.publish(c.whoAsked(), point{object: c.device(), service: "who-am-i"}.key())
}

// whoAsked is the devices that sent a Who-Am-I, the newest first: [{vendorId, model, serial, address, network, at}].
func (c *conn) whoAsked() []any {
	c.mu.Lock()
	list := make([]asker, 0, len(c.asking))
	for _, a := range c.asking {
		list = append(list, a)
	}
	c.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].at.After(list[j].at) })
	out := []any{}
	for _, a := range list {
		m := map[string]any{"vendorId": a.req.VendorID, "model": a.req.ModelName, "serial": a.req.SerialNumber,
			"address": addressText(a.address.MAC().Bytes()), "at": a.at.Format(time.RFC3339)}
		if n := a.address.Network(); n != 0 {
			m["network"] = n
		}
		out = append(out, m)
	}
	return out
}

// youAre gives a device that asked (by its vendor, model and serial number) its identity: {vendorId, model, serial,
// device, mac}. It goes to where the Who-Am-I came from, or as a local broadcast for a device the gateway has not
// heard.
func (c *conn) youAre(ctx context.Context, v any) error {
	m, _ := v.(map[string]any)
	vendor, ok1 := m["vendorId"].(float64)
	model, _ := m["model"].(string)
	serial, ok2 := m["serial"].(string)
	if m == nil || !ok1 || !ok2 {
		return usage{errors.New("a You-Are is {vendorId, model, serial, device, mac}: the asking device and the identity it gets")}
	}
	y := service.YouAre{VendorID: uint16(vendor), ModelName: model, SerialNumber: serial,
		ModelNameEncoding: gobacnet.CharacterEncodingUTF8, SerialNumberEncoding: gobacnet.CharacterEncodingUTF8}
	switch d := m["device"].(type) {
	case nil:
	case float64:
		if d < 0 || d >= gobacnet.MaxObjectInstance || d != math.Trunc(d) {
			return usage{fmt.Errorf("device %v is not a device instance (0 to %d)", d, gobacnet.MaxObjectInstance-1)}
		}
		y.Device = gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: uint32(d)}
	case string:
		id, err := parseObject(d)
		if err != nil || id.Type != gobacnet.ObjectTypeDevice {
			return usage{fmt.Errorf("%q is not a device (device,2042)", d)}
		}
		y.Device = id
	}
	if mac, ok := m["mac"].(string); ok && mac != "" {
		r, err := recipientFrom(map[string]any{"address": mac})
		if err != nil {
			return usage{err}
		}
		y.MAC = r.mac
	}
	if y.Device == (gobacnet.ObjectIdentifier{}) && y.MAC == nil {
		return usage{errors.New("a You-Are gives a device instance, a MAC address, or both")}
	}
	c.mu.Lock()
	a, heard := c.asking[askerKey(y.VendorID, y.ModelName, y.SerialNumber)]
	c.mu.Unlock()
	if !heard {
		return c.cl.YouAre(ctx, bip.Endpoint{}, true, y)
	}
	payload, err := service.EncodeYouAre(y)
	if err != nil {
		return usage{err}
	}
	return c.cl.InvokeUnconfirmed(ctx, client.Target{Address: a.address, Endpoint: a.via}, apdu.ServiceYouAre, payload)
}
