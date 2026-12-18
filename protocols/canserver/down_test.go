// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canserver

import (
	"context"
	"fmt"
	"github.com/mod-bee/modbee-fabric/protocols/can"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// dying is a transport that, once ended, says the interface is down at every receive, as an slcan adapter whose
// stream ended does.
type dying struct {
	canbus.Transport
	ended atomic.Bool
}

func (d *dying) Receive(ctx context.Context, f *canbus.Frame) error {
	if d.ended.Load() {
		return fmt.Errorf("%w: slcan: EOF", canbus.ErrInterfaceDown)
	}
	return d.Transport.Receive(ctx, f)
}

// A bus whose transport says it is down is gone: closed, to be opened again.
func TestABusItsTransportSaysIsDownIsGone(t *testing.T) {
	vb := virtual.New(virtual.Config{Name: "vdown"})
	t.Cleanup(func() { _ = vb.Close() })
	tr := &dying{}
	s := New(&fakeWriter{}, t.Logf)
	s.open = func(context.Context, canlink.Link, string) (canbus.Transport, error) {
		p, err := vb.Open()
		tr.Transport = p
		return tr, err
	}
	s.up = func(canlink.Link) error { return nil }
	s.manage = func(canlink.Link, string, can.Managed) error { return nil }
	if err := s.SetConfig(testConfig()); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if !s.Up() {
		t.Fatal("the bus is not up")
	}
	tr.ended.Store(true)
	// a receive under way returns at its next frame
	p, _ := vb.Open()
	peer, _ := canbus.NewBus(p)
	t.Cleanup(func() { _ = peer.Close() })
	_ = peer.Send(t.Context(), &canbus.Frame{ID: 0x7FF})
	for end := time.Now().Add(2 * time.Second); s.Up(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the bus its transport says is down is still up")
		}
	}
}
