// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// lateStation answers as the go-iec60870-5 clients can on a busy machine: a request returns with its answers at the
// station's termination, while the same reports reach the handler (OnASDU) through its queue only later. It refuses a
// counter interrogation while one is under way (an identical request pending), as a station may.
type lateStation struct {
	c        *Conn
	late     time.Duration
	mu       sync.Mutex
	counting bool
	sent     []asdu.InformationObject
}

func (s *lateStation) report(a *asdu.ASDU) []*asdu.ASDU {
	go func() { time.Sleep(s.late); s.c.OnASDU(a) }()
	return []*asdu.ASDU{a}
}

func (s *lateStation) Interrogate(context.Context, asdu.CommonAddr, asdu.QOI) ([]*asdu.ASDU, error) {
	return s.report(asdu.New(asdu.CauseInterrogatedStation, 47, asdu.DoublePoint{IOA: 13, Value: asdu.DoubleOn})), nil
}

func (s *lateStation) CounterInterrogate(context.Context, asdu.CommonAddr, uint8, uint8) ([]*asdu.ASDU, error) {
	s.mu.Lock()
	if s.counting {
		s.mu.Unlock()
		return nil, errors.New("refused: an identical request is pending")
	}
	s.counting = true
	s.mu.Unlock()
	time.Sleep(s.late)
	s.mu.Lock()
	s.counting = false
	s.mu.Unlock()
	return s.report(asdu.New(asdu.CauseCounterGeneral, 47, asdu.IntegratedTotal{IOA: 40, Value: 1000})), nil
}

func (s *lateStation) Command(_ context.Context, _ asdu.CommonAddr, o asdu.InformationObject) error {
	s.mu.Lock()
	s.sent = append(s.sent, o)
	s.mu.Unlock()
	return nil
}

func (s *lateStation) Read(context.Context, asdu.CommonAddr, asdu.IOA) (*asdu.ASDU, error) {
	return nil, errors.New("no read")
}
func (s *lateStation) ClockSync(context.Context, asdu.CommonAddr, time.Time) error { return nil }
func (s *lateStation) Deactivate(context.Context, asdu.CommonAddr, asdu.InformationObject) error {
	return nil
}
func (s *lateStation) Parameter(context.Context, asdu.CommonAddr, asdu.InformationObject) error {
	return nil
}
func (s *lateStation) TestCommand(context.Context, asdu.CommonAddr) error         { return nil }
func (s *lateStation) ResetProcess(context.Context, asdu.CommonAddr, uint8) error { return nil }
func (s *lateStation) Close() error                                               { return nil }

func startLate(t *testing.T) (*Conn, *lateStation) {
	t.Helper()
	c := NewConn(App{}, Options{})
	st := &lateStation{c: c, late: 300 * time.Millisecond}
	c.Attach(st)
	c.Start()
	t.Cleanup(func() { _ = c.Close() })
	return c, st
}

// A write just after connecting waits for the station's reports of its first interrogation, however late the handler
// has them: a double point gets a double command, not the single command a BOOL suggests.
func TestAWriteAfterConnectingKnowsThePointsReportedType(t *testing.T) {
	c, st := startLate(t)
	res, err := c.Write(context.Background(), []*pb.WriteItem{{Item: &pb.Item{ItemId: 1, Address: "47/13", WireType: pb.WireType_BOOL, BitIndex: -1},
		Value: &pb.Value{V: &pb.Value_B{B: false}}}})
	if err != nil || !res[0].GetOk() {
		t.Fatalf("%v %v", err, res)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sent) != 1 {
		t.Fatalf("sent %v", st.sent)
	}
	if _, ok := st.sent[0].(asdu.DoubleCommand); !ok {
		t.Fatalf("sent a %T to a double point", st.sent[0])
	}
}

// A browse just after connecting waits for the counters read on connecting: its own counter interrogation is not
// refused as a second one pending, and the station's counter is listed.
func TestABrowseAfterConnectingListsTheCounters(t *testing.T) {
	c, _ := startLate(t)
	nodes := map[string]*pb.BrowseNode{}
	if err := c.Browse(context.Background(), &pb.BrowseRequest{Depth: 2}, func(n *pb.BrowseNode) error {
		nodes[n.GetAddress()] = n
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"47/13", "47/40"} {
		if nodes[a] == nil {
			t.Errorf("%s not listed: %v", a, nodes)
		}
	}
}
