package iec61850

import (
	"testing"
	"time"

	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const testGocb = "IEDLD1/LLN0$GO$gcb01"

// gooseEvents is a subscriber fed the library's events by hand, with a subscription to member 0 and #ndsCom.
func gooseEvents(t *testing.T) (*gooseConn, func() []*pb.Value) {
	g := &gooseConn{streams: map[string]*gooseStream{}, listeners: map[int]func([]string){}, hearing: newHearing()}
	var got []*pb.Value
	items := []*pb.Item{{ItemId: 1, Address: testGocb + "#0", WireType: pb.WireType_BOOL}, {ItemId: 2, Address: testGocb + "#ndsCom", WireType: pb.WireType_BOOL}}
	stop, err := g.Subscribe(t.Context(), items, 0, func(v []*pb.Value) { got = append(got, v...) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return g, func() []*pb.Value { v := got; got = nil; return v }
}

func message(stNum, sqNum uint32, trip, newState bool, lost uint64) goose.Event {
	f := &goose.Frame{PDU: goose.PDU{GocbRef: testGocb, StNum: stNum, SqNum: sqNum, T: time.Unix(1700000000, 0), AllData: []*mms.Value{mms.NewBoolean(trip)}}}
	return goose.Event{Kind: goose.EventMessage, Received: time.Now(), Frame: f, NewState: newState, LostBefore: lost}
}

// A state change the library's queue dropped is reported with the next message, a retransmission of that state.
func TestALostStateChangeIsReportedWithTheNextMessage(t *testing.T) {
	g, got := gooseEvents(t)
	g.onEvent(message(1, 0, false, true, 0))
	got()
	// stNum 2 (trip) was dropped; its retransmission comes with LostBefore 1 and NewState false.
	g.onEvent(message(2, 1, true, false, 1))
	v := got()
	if len(v) == 0 || !v[0].GetB() {
		t.Fatalf("after the lost state change: %v, want the trip reported", v)
	}
}

// A publisher whose messages say ndsCom: the library refuses them; the held members read uncertain and #ndsCom true.
func TestNdsComHoldsTheValuesUncertain(t *testing.T) {
	g, got := gooseEvents(t)
	g.onEvent(message(1, 0, true, true, 0))
	got()
	f := &goose.Frame{PDU: goose.PDU{GocbRef: testGocb, StNum: 2, NdsCom: true}}
	g.onEvent(goose.Event{Kind: goose.EventInvalid, Frame: f, Err: goose.ErrNeedsCommissioning, State: goose.Supervision{NdsCom: true, Status: goose.StatusOK}})
	g.onEvent(goose.Event{Kind: goose.EventSupervision, Frame: f, State: goose.Supervision{NdsCom: true, Status: goose.StatusNeedsCommissioning}})
	vals := map[uint32]*pb.Value{}
	for _, it := range []*pb.Item{{ItemId: 1, Address: testGocb + "#0", WireType: pb.WireType_BOOL}, {ItemId: 2, Address: testGocb + "#ndsCom", WireType: pb.WireType_BOOL}} {
		p, _ := parseStreamPoint(it.GetAddress(), gooseForm, gooseAddressFor)
		vals[it.GetItemId()] = g.value(it, p)
	}
	if q := vals[1].GetQuality(); q != drv.QualityLastKnown || !vals[1].GetB() {
		t.Errorf("member 0: %v, want the held true, uncertain", vals[1])
	}
	if !vals[2].GetB() {
		t.Errorf("#ndsCom: %v, want true", vals[2])
	}
	if len(got()) == 0 {
		t.Error("the subscription was not told")
	}
}
