// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/server/object"
	"github.com/otfabric/go-bacnet/service"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The services a BMS uses beyond reads, writes and SubscribeCOV: property subscriptions and the alarm services.

// alarmRig is a rig whose client is a recipient of the Notification Class (process 5), which requires the to-offnormal
// transition acknowledged.
func alarmRig(t *testing.T) *rig {
	t.Helper()
	cfg := plant()
	first := newRig(t, cfg) // its client, to know the recipient's address
	addr := first.cli.LocalEndpoint().String()
	first.srv.Close()
	cfg.Notification.Recipients = []Recipient{{Address: &addr, ProcessID: 5, Transitions: []string{"offnormal", "fault", "normal"}, ValidDays: 127, From: "00:00:00", To: "23:59:59.99"}}
	r := newRig(t, cfg)
	r.cli, r.events = first.cli, first.events
	r.target = client.Target{Endpoint: r.srv.Local()}
	return r
}

func (r *rig) nextEvent(t *testing.T, want func(service.EventNotification) bool) service.EventNotification {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case d := <-r.events:
			if want(d.Notification) {
				return d.Notification
			}
		case <-deadline:
			t.Fatal("no such event notification")
		}
	}
}

func TestServer_SubscribeCOVProperty(t *testing.T) {
	r := newRig(t, plant())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// temp's COV increment is 0.5; the subscription's own increment, 2, decides.
	inc := float32(2)
	sub, err := r.cli.SubscribeCOVProperty(ctx, r.target, temp, prop(bacnet.PropertyPresentValue), client.COVOptions{Lifetime: 120}, &inc)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	got := func() float32 {
		t.Helper()
		for {
			select {
			case ev := <-sub.Events():
				if ev.Notification == nil { // the subscription's state
					continue
				}
				if len(ev.Notification.Values) == 0 || ev.Notification.Values[0].Property.Identifier != bacnet.PropertyPresentValue {
					t.Fatalf("notification %+v", ev)
				}
				return ev.Notification.Values[0].Value.Real
			case <-ctx.Done():
				t.Fatal("no notification")
			}
		}
	}
	if v := got(); v != 21.5 {
		t.Fatalf("first notification %v", v)
	}
	r.srv.SetValues([]northbound.Value{{ID: "temp", V: 22.5, Q: 192}}) // 1 < 2: no notification
	r.srv.SetValues([]northbound.Value{{ID: "temp", V: 24.0, Q: 192}}) // 2.5 from the last sent: notified
	if v := got(); v != 24 {
		t.Fatalf("after a change past the increment %v", v)
	}
	if st := r.srv.Status(ctx); st.COVSubscriptions != 1 {
		t.Fatalf("COV subscriptions %d", st.COVSubscriptions)
	}
}

func TestServer_SubscribeCOVPropertyMultiple(t *testing.T) {
	r := newRig(t, plant())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sub, err := r.cli.SubscribeCOVMultiple(ctx, r.target, []service.COVMultipleSubscription{
		{Object: hours, Properties: []service.COVPropertyReference{{Property: prop(bacnet.PropertyPresentValue)}}},
		{Object: name, Properties: []service.COVPropertyReference{{Property: prop(bacnet.PropertyPresentValue)}, {Property: prop(bacnet.PropertyStatusFlags)}}},
	}, client.COVMultipleOptions{COVOptions: client.COVOptions{Lifetime: 120}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	// Each notification names the objects that changed; every value received is kept until a wait finds it.
	type got struct {
		o bacnet.ObjectIdentifier
		v service.COVNotificationMultipleValue
	}
	var seen []got
	wait := func(o bacnet.ObjectIdentifier, ok func(service.COVNotificationMultipleValue) bool) {
		t.Helper()
		for {
			for i, g := range seen {
				if g.o == o && ok(g.v) {
					seen = append(seen[:i:i], seen[i+1:]...)
					return
				}
			}
			select {
			case ev := <-sub.Events():
				if ev.Multiple == nil {
					continue
				}
				for _, ob := range ev.Multiple.Objects {
					for _, v := range ob.Values {
						seen = append(seen, got{ob.Object, v})
					}
				}
			case <-ctx.Done():
				t.Fatalf("no notification of %v", o)
			}
		}
	}
	isPV := func(want bacnet.ApplicationValue) func(service.COVNotificationMultipleValue) bool {
		return func(v service.COVNotificationMultipleValue) bool {
			return v.Property.Identifier == bacnet.PropertyPresentValue && same(v.Value, want)
		}
	}
	wait(hours, isPV(bacnet.UnsignedValue(1200)))
	r.srv.SetValues([]northbound.Value{{ID: "hours", V: 1300.0, Q: 192}, {ID: "name", V: "East site", Q: 192}})
	wait(hours, isPV(bacnet.UnsignedValue(1300)))
	wait(name, isPV(object.CharString("East site")))
	// The text's tag goes bad: its Status_Flags (a monitored property) carries the fault.
	r.srv.SetValues([]northbound.Value{{ID: "name", V: "East site", Q: 522}})
	wait(name, func(v service.COVNotificationMultipleValue) bool {
		return v.Property.Identifier == bacnet.PropertyStatusFlags && bit(v.Value, 1)
	})
	if st := r.srv.Status(ctx); st.COVSubscriptions != 3 {
		t.Fatalf("COV subscriptions %d (one per monitored property)", st.COVSubscriptions)
	}
}

func TestServer_AcknowledgeAlarmAndSummaries(t *testing.T) {
	r := alarmRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.srv.SetValues([]northbound.Value{{ID: "level", V: 95.0, Q: 192}})
	offnormal := r.nextEvent(t, func(n service.EventNotification) bool {
		return n.EventObject == level && n.ToState == object.EventStateHighLimit
	})
	if offnormal.AckRequired == nil || !*offnormal.AckRequired || offnormal.NotifyType != object.NotifyAlarm {
		t.Fatalf("to-offnormal: ack required %v, notify type %d", offnormal.AckRequired, offnormal.NotifyType)
	}

	// GetAlarmSummary: the object in alarm, its to-offnormal transition not acknowledged.
	sum, err := r.cli.GetAlarmSummary(ctx, r.target)
	if err != nil || len(sum.Entries) != 1 || sum.Entries[0].Object != level || sum.Entries[0].AlarmState != object.EventStateHighLimit {
		t.Fatalf("alarm summary %v %+v", err, sum)
	}
	if bit(bacnet.ApplicationValue{BitString: sum.Entries[0].AckedTransitions}, 0) {
		t.Fatal("to-offnormal acknowledged before the operator did")
	}
	// GetEnrollmentSummary: every enrolled object, then the off-normal ones of class 1 (the alarm), then none in fault or
	// normal.
	all, err := r.cli.GetEnrollmentSummary(ctx, r.target, service.GetEnrollmentSummaryRequest{})
	if err != nil || len(all.Entries) != 1 || all.Entries[0].Object != level || all.Entries[0].NotificationClass != 1 || all.Entries[0].Priority != 10 {
		t.Fatalf("enrollment summary %v %+v", err, all)
	}
	// The request's eventStateFilter is its own enumeration (offnormal 0, fault 1, normal 2, all 3, active 4), not an
	// object's event state.
	toOffnormal, inFault, inNormal, nc := uint32(0), uint32(1), uint32(2), uint32(1)
	if got, err := r.cli.GetEnrollmentSummary(ctx, r.target, service.GetEnrollmentSummaryRequest{EventStateFilter: &toOffnormal, NotificationClassFilter: &nc}); err != nil || len(got.Entries) != 1 {
		t.Fatalf("filtered to offnormal %v %+v", err, got)
	}
	for _, f := range []uint32{inFault, inNormal} {
		if got, err := r.cli.GetEnrollmentSummary(ctx, r.target, service.GetEnrollmentSummaryRequest{EventStateFilter: &f}); err != nil || len(got.Entries) != 0 {
			t.Fatalf("filtered to %d %v %+v", f, err, got)
		}
	}

	// AcknowledgeAlarm: a stale time stamp is refused; the transition's own is taken, and the recipients get the ack.
	ack := service.AcknowledgeAlarmRequest{ProcessIdentifier: 5, EventObject: level, EventStateAcked: object.EventStateHighLimit,
		TimeStamp: object.TimeStampOf(time.Now().Add(-time.Hour)), AcknowledgmentSource: bacnet.CharacterString{Value: "operator"},
		TimeOfAcknowledgment: object.TimeStampOf(time.Now())}
	if cl, code := errorCode(r.cli.AcknowledgeAlarm(ctx, r.target, ack)); cl != bacnet.ErrorClassServices || code != bacnet.ErrorCodeInvalidTimeStamp {
		t.Fatalf("stale time stamp: %d/%d", cl, code)
	}
	ack.TimeStamp = offnormal.TimeStamp
	if err := r.cli.AcknowledgeAlarm(ctx, r.target, ack); err != nil {
		t.Fatal(err)
	}
	r.nextEvent(t, func(n service.EventNotification) bool {
		return n.EventObject == level && n.NotifyType == object.NotifyAckNotification
	})
	sum, err = r.cli.GetAlarmSummary(ctx, r.target)
	if err != nil || len(sum.Entries) != 1 || !bit(bacnet.ApplicationValue{BitString: sum.Entries[0].AckedTransitions}, 0) {
		t.Fatalf("after the ack: %v %+v", err, sum)
	}
	info, err := r.cli.GetEventInformation(ctx, r.target, service.GetEventInformationRequest{})
	if err != nil || len(info.Summaries) != 1 || !bit(bacnet.ApplicationValue{BitString: info.Summaries[0].AcknowledgedTransitions}, 0) {
		t.Fatalf("event information after the ack: %v %+v", err, info)
	}
	// Back to normal: not an alarm any more.
	r.srv.SetValues([]northbound.Value{{ID: "level", V: 50.0, Q: 192}})
	r.nextEvent(t, func(n service.EventNotification) bool {
		return n.EventObject == level && n.ToState == object.EventStateNormal
	})
	if sum, err = r.cli.GetAlarmSummary(ctx, r.target); err != nil || len(sum.Entries) != 0 {
		t.Fatalf("alarm summary after normal: %v %+v", err, sum)
	}
}

// TimeSynchronization and UTCTimeSynchronization are noted for the status, with how far the client's time was from the
// gateway's clock; the clock itself is the system's and is not set.
func TestServer_TimeSynchronization(t *testing.T) {
	r := newRig(t, plant())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	at := time.Now().UTC().Add(90 * time.Second)
	ts := service.TimeSynchronization{
		Date: bacnet.Date{Year: uint8(at.Year() - 1900), Month: uint8(at.Month()), Day: uint8(at.Day()), Weekday: uint8((int(at.Weekday())+6)%7 + 1)},
		Time: bacnet.Time{Hour: uint8(at.Hour()), Minute: uint8(at.Minute()), Second: uint8(at.Second())},
	}
	if err := r.cli.UTCTimeSynchronization(ctx, r.target.Endpoint, false, ts); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st := r.srv.Status(ctx)
		if s := st.LastTimeSync; s != nil {
			if !s.UTC || s.OffsetMs < 85_000 || s.OffsetMs > 91_000 {
				t.Fatalf("time sync %+v", s)
			}
			return
		}
		if time.Now().After(end) {
			t.Fatal("the time synchronization was not noted")
		}
	}
}
