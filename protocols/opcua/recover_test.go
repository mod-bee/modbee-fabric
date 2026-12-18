// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// proxy carries TCP to the server. cut closes the connections it carries and keeps listening, as a network that drops
// a connection; silence stops carrying them without closing them, as a cable pulled; new connections are carried.
type proxy struct {
	l     net.Listener
	mu    sync.Mutex
	conns []net.Conn
	quiet []*atomic.Bool
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{l: l}
	pipe := func(dst, src net.Conn, quiet *atomic.Bool) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 && !quiet.Load() {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		_ = dst.Close()
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			quiet := &atomic.Bool{}
			p.mu.Lock()
			p.conns, p.quiet = append(p.conns, in, out), append(p.quiet, quiet)
			p.mu.Unlock()
			go pipe(out, in, quiet)
			go pipe(in, out, quiet)
		}
	}()
	t.Cleanup(func() { _ = l.Close(); p.cut() })
	return p
}

func (p *proxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns, p.quiet = nil, nil
}

func (p *proxy) silence() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, q := range p.quiet {
		q.Store(true)
	}
}

// A dropped connection is the client's to recover: the connection says it is lost and back (drv.Recoverer) and never
// fails, and its subscription goes on, with the change made meanwhile.
func TestALostConnectionIsRecoveredWithItsSubscription(t *testing.T) {
	r := newRig(t)
	p := newProxy(t, strings.TrimPrefix(r.url, "opc.tcp://"))
	c := dialT(t, New(""), map[string]any{"endpointUrl": "opc.tcp://" + p.l.Addr().String(), "securityPolicy": "None", "publishingIntervalMs": 50})
	var _ drv.Recoverer = c
	got := make(chan *pb.Value, 64)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, r.id("Speed"), pb.WireType_FLOAT64, map[string]any{"samplingIntervalMs": 20})}, 50,
		func(vs []*pb.Value) {
			for _, v := range vs {
				got <- v
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if v := <-got; v.GetD() != 1.5 {
		t.Fatalf("first value %v", v)
	}

	p.cut()
	select {
	case err := <-c.Recovering():
		if err == nil {
			t.Fatal("back before it was lost")
		}
	case err := <-c.Failed():
		t.Fatalf("failed: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the loss was not told")
	}
	speed := ua.MustParseNodeID(r.id("Speed"))
	if err := r.ns.Node(speed).SetAttribute(ua.AttributeIDValue, server.DataValueFromValue(7.5)); err != nil {
		t.Fatal(err)
	}
	r.srv.ChangeNotification(speed)
	select {
	case err := <-c.Recovering():
		if err != nil {
			t.Fatalf("lost again: %v", err)
		}
	case err := <-c.Failed():
		t.Fatalf("failed: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("not back")
	}
	for deadline := time.After(10 * time.Second); ; {
		select {
		case v := <-got:
			if v.GetQuality() == drv.QualityGood && v.GetD() == 7.5 {
				if c.c.State() != opcua.Connected {
					t.Fatalf("state %v", c.c.State())
				}
				return
			}
		case <-deadline:
			t.Fatal("the change made while the connection was lost did not come")
		}
	}
}

// The server ending a subscription (a bad StatusChangeNotification) makes its points bad until the client has made it
// again; a good status (Good_SubscriptionTransferred) changes nothing.
func TestAnEndedSubscriptionsPointsAreBad(t *testing.T) {
	c := &conn{local: newLocalValues()}
	ch := make(chan *opcua.PublishNotificationData, 2)
	got := make(chan []*pb.Value, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.notifications(ctx, ch, map[uint32]monitored{1: {itemID: 10}, 2: {itemID: 20}}, func(v []*pb.Value) { got <- v })
	ch <- &opcua.PublishNotificationData{Value: &ua.StatusChangeNotification{Status: ua.StatusGoodSubscriptionTransferred}}
	ch <- &opcua.PublishNotificationData{Value: &ua.StatusChangeNotification{Status: ua.StatusBadTimeout}}
	select {
	case vs := <-got:
		if len(vs) != 2 || vs[0].GetQuality() != drv.QualityBad || vs[1].GetQuality() != drv.QualityBad {
			t.Fatalf("reported %v", vs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ended subscription's points were not reported")
	}
	if len(got) != 0 {
		t.Fatalf("the transferred subscription was reported: %v", <-got)
	}
}

// A value without its source's time has the server's (Part 4 7.11), not the gateway's.
func TestAValueWithoutASourceTimestampHasTheServers(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	v := toValue(1, &ua.DataValue{Value: ua.MustVariant(2.5), ServerTimestamp: at})
	if v.GetSourceTsMs() != at.UnixMilli() {
		t.Fatalf("time %d, want the server's %d", v.GetSourceTsMs(), at.UnixMilli())
	}
}

// A server gone silent without closing the connection (a cable pulled) is noticed within the server-state read's
// period and timeout, not minutes later, and recovered once it answers again.
func TestASilentServerIsNoticedAndRecovered(t *testing.T) {
	r := newRig(t)
	p := newProxy(t, strings.TrimPrefix(r.url, "opc.tcp://"))
	c := dialT(t, New(""), map[string]any{"endpointUrl": "opc.tcp://" + p.l.Addr().String(), "securityPolicy": "None", "publishingIntervalMs": 50, "timeoutMs": 2000})
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, r.id("Speed"), pb.WireType_FLOAT64, nil)}, 50, func([]*pb.Value) {})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	began := time.Now()
	p.silence()
	select {
	case err := <-c.Recovering():
		if err == nil {
			t.Fatal("back before it was lost")
		}
		t.Logf("noticed after %v", time.Since(began).Round(time.Millisecond))
	case err := <-c.Failed():
		t.Fatalf("failed: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("a silent server was not noticed within 15 s")
	}
	select {
	case err := <-c.Recovering():
		if err != nil {
			t.Fatalf("lost again: %v", err)
		}
	case err := <-c.Failed():
		t.Fatalf("failed: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("not back")
	}
}
