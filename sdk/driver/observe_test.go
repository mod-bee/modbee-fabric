// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A connection's log while a test runs, restored after.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	was := logger
	logger = slog.New(slog.NewTextHandler(&buf, nil))
	logMu.Lock()
	logLast = map[string]time.Time{}
	logMu.Unlock()
	t.Cleanup(func() { logger = was })
	return &buf
}

func TestTheSameMessageIsLoggedOncePerWindow(t *testing.T) {
	buf := captureLog(t)
	for i := 0; i < 5; i++ {
		say(slog.LevelWarn, "plc1", "read failed", "error", "timeout")
	}
	say(slog.LevelWarn, "plc2", "read failed", "error", "timeout")
	if n := strings.Count(buf.String(), "read failed"); n != 2 {
		t.Fatalf("want one line per connection, got %d:\n%s", n, buf)
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "connection=plc1") {
		t.Fatalf("not a structured line: %s", buf)
	}
}

func TestATraceFollowsOnlyWhileItsLeaseIsHeld(t *testing.T) {
	Trace("c9", "tx", []byte{1, 2}, "before") // nobody follows: nothing kept
	if Tracing("c9") {
		t.Fatal("traced with no lease")
	}
	tr, stop := follow("c9", time.Minute)
	Trace("c9", "tx", []byte{0x01, 0x03}, "read holding 40001")
	select {
	case ev := <-tr.ch:
		if ev.GetDirection() != "tx" || ev.GetNote() != "read holding 40001" || len(ev.GetFrame()) != 2 {
			t.Fatalf("got %v", ev)
		}
	default:
		t.Fatal("the frame did not arrive")
	}
	stop()
	if Tracing("c9") {
		t.Fatal("still traced after its stop")
	}
}

// A device with two points: the first answers, the second does not.
type pointsConn struct{}

func (pointsConn) Identity(context.Context) (string, error) { return "", nil }
func (pointsConn) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return []*pb.Value{{ItemId: items[0].GetItemId(), Quality: QualityGood}, Bad(items[1].GetItemId(), QualityBad, 0)}, nil
}
func (pointsConn) Write(context.Context, []*pb.WriteItem) ([]*pb.WriteStatus, error) { return nil, nil }
func (pointsConn) Close() error                                                      { return nil }

type pointsProto struct{}

func (pointsProto) Info() *pb.ProtocolInfo                     { return &pb.ProtocolInfo{Type: "p"} }
func (pointsProto) Validate(*pb.Item) (string, error)          { return "", nil }
func (pointsProto) Dial(context.Context, string) (Conn, error) { return pointsConn{}, nil }

func TestAReadIsTracedAndItsBadPointsLogged(t *testing.T) {
	buf := captureLog(t)
	l := newLink(&pb.ConnectionSpec{ConnectionId: "plc3", Type: "p"}, pointsProto{}, newDialGate(Reconnect{}))
	go l.run()
	defer l.stop()
	for deadline := time.Now().Add(5 * time.Second); l.state() != pb.LinkState_UP; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not up")
		}
	}
	tr, stop := follow("plc3", time.Minute)
	defer stop()
	l.read(context.Background(), []*pb.Item{{ItemId: 1, Address: "holding-register:40001"}, {ItemId: 2, Address: "holding-register:40002"}})
	var notes []string
	for len(notes) < 2 {
		select {
		case ev := <-tr.ch:
			notes = append(notes, ev.GetNote())
		case <-time.After(time.Second):
			t.Fatalf("notes: %v", notes)
		}
	}
	if notes[0] != "read 2: holding-register:40001, holding-register:40002" || notes[1] != "read: 1 good, 1 bad" {
		t.Fatalf("notes: %v", notes)
	}
	if !strings.Contains(buf.String(), `msg="points read bad"`) || !strings.Contains(buf.String(), "first=holding-register:40002") {
		t.Fatalf("log: %s", buf)
	}
}
