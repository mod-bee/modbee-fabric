// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/ocpptest"
)

// slow is a station that takes its time to answer GetCompositeSchedule.
type slow struct {
	*ocpptest.Recorder
	wait time.Duration
}

func (s slow) Dispatch(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
	if action == "GetCompositeSchedule" {
		time.Sleep(s.wait)
	}
	return s.Recorder.Dispatch(ctx, p, action, payload)
}

// reports keeps what a subscription reported, by address.
type reports struct {
	mu   sync.Mutex
	byID map[uint32]string
	seen map[string][]*pb.Value
}

func (r *reports) report(vs []*pb.Value) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range vs {
		a := r.byID[v.GetItemId()]
		r.seen[a] = append(r.seen[a], v)
	}
}

// wait waits up to within for address to be reported good with want.
func (r *reports) wait(t *testing.T, address string, want any, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		r.mu.Lock()
		for _, v := range r.seen[address] {
			if got, _ := drv.FromValue(v); v.GetQuality() == drv.QualityGood && got == want {
				r.mu.Unlock()
				return
			}
		}
		if time.Now().After(deadline) {
			defer r.mu.Unlock()
			t.Fatalf("%s was not reported as %v within %v: %v", address, want, within, r.seen[address])
		}
		r.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) subscribe(periodMs uint32, addresses map[string]pb.WireType) *reports {
	h.t.Helper()
	r := &reports{byID: map[uint32]string{}, seen: map[string][]*pb.Value{}}
	var items []*pb.Item
	for a, w := range addresses {
		it := h.item(a, w)
		r.byID[it.ItemId] = a
		items = append(items, it)
	}
	stop, err := h.conn().Subscribe(h.ctx, items, periodMs, r.report)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(stop)
	return r
}

// A subscription's reading, here a limit asked of a station slow to answer, holds up neither that station's messages
// nor another station's: each is answered at once.
func TestAStationsMessageIsAnsweredWhileItsPointsAreRead(t *testing.T) {
	h := start(t, ocpp.V16, "", ocpptest.NewRecorder())
	h.send("BootNotification", `{"chargePointVendor":"Acme","chargePointModel":"AC 22"}`)
	r := h.subscribe(1000, map[string]pb.WireType{"CP2/1/limit/A": pb.WireType_FLOAT64, "CP1/1/status": pb.WireType_STRING, "CP2/1/status": pb.WireType_STRING})

	cp2 := slow{ocpptest.NewRecorder().Answer("GetCompositeSchedule",
		`{"status":"Accepted","connectorId":1,"chargingSchedule":{"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":20}]}}`), 2 * time.Second}
	cl, err := client.New(fmt.Sprintf("ws://127.0.0.1:%d/ocpp/CP2", h.port), client.WithHandler(ocpp.V16, cp2), client.WithInsecureTransport())
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Connect(h.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	var resp json.RawMessage
	if err := cl.Call(h.ctx, "BootNotification", json.RawMessage(`{"chargePointVendor":"Acme","chargePointModel":"AC 7"}`), &resp); err != nil {
		t.Fatal(err)
	}
	cp2.Wait(t, "GetCompositeSchedule") // CP2 is now asked its limit, and answers in 2 s

	began := time.Now()
	h.send("StatusNotification", `{"connectorId":1,"errorCode":"NoError","status":"Charging"}`)
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Errorf("CP1's StatusNotification was answered after %v", took)
	}
	r.wait(t, "CP1/1/status", "Charging", 500*time.Millisecond)
	r.wait(t, "CP2/1/limit/A", 20.0, 3*time.Second)
}

// A device model variable the station says itself (NotifyEvent) is reported at once, not at the next period's read.
func TestAVariableTheStationSaysIsReportedAtOnce(t *testing.T) {
	rec := ocpptest.NewRecorder().
		Answer("GetVariables", `{"getVariableResult":[{"attributeStatus":"Accepted","attributeValue":"false","component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Problem"}}]}`)
	h := start(t, ocpp.V201, "", rec)
	h.send("BootNotification", `{"reason":"PowerUp","chargingStation":{"vendorName":"Acme","model":"DC 50"}}`)
	r := h.subscribe(60000, map[string]pb.WireType{"CP1/variable/EVSE@1/Problem": pb.WireType_STRING})
	r.wait(t, "CP1/variable/EVSE@1/Problem", "false", 2*time.Second)

	h.send("NotifyEvent", `{"generatedAt":"2026-12-09T10:02:00Z","seqNo":0,"eventData":[{"eventId":1,"timestamp":"2026-12-09T10:02:00Z","trigger":"Delta","actualValue":"true","eventNotificationType":"HardWiredNotification","component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Problem"}}]}`)
	r.wait(t, "CP1/variable/EVSE@1/Problem", "true", 500*time.Millisecond)
}
