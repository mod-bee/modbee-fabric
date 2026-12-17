// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// A SocketCAN interface the connection manages, on a virtual interface of the test's own (vcan has no bitrate or
// restart: what it has - up, down and its MTU - is changed for real). It needs CAP_NET_ADMIN as the gateway's CAN driver
// has it: a user given the capability as an ambient one, as edge/rig/can/README.md runs it.
package can

import (
	"context"
	"errors"
	"strings"
	"testing"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/socketcan/link"
)

func TestRigManagedInterface(t *testing.T) {
	const name = "vcanadm0"
	_ = link.Delete(name)
	if err := link.AddVCAN(name, false); err != nil {
		t.Skipf("no CAP_NET_ADMIN to make %s (see edge/rig/can/README.md): %v", name, err)
	}
	t.Cleanup(func() { _ = link.Delete(name) })
	state := func() link.Interface {
		t.Helper()
		i, err := link.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	if i := state(); i.Up || i.MTU != 16 {
		t.Fatalf("made %+v", i)
	}

	// Down and too small for CAN XL: the connection raises its MTU and brings it up.
	c := rigDialWith(t, `{"interface":"`+name+`","manageInterface":true,"frames":"xl","timeoutMs":500}`)
	if i := state(); !i.Up || i.MTU != 2060 {
		t.Errorf("managed for CAN XL: up %v, MTU %d", i.Up, i.MTU)
	}
	if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "CAN XL bus on "+name) {
		t.Errorf("identity %q, %v", id, err)
	}
	_ = c.Close()

	// Taken down by someone else: the next connection brings it up again, its MTU left as it is.
	if err := link.SetDown(name); err != nil {
		t.Fatal(err)
	}
	c = rigDialWith(t, `{"interface":"`+name+`","manageInterface":true,"timeoutMs":500}`)
	if i := state(); !i.Up || i.MTU != 2060 {
		t.Errorf("brought up: up %v, MTU %d", i.Up, i.MTU)
	}
	_ = c.Close()

	// What a virtual interface does not have is refused, and the kernel is asked for a restart it cannot do.
	if _, err := (Protocol{}).Dial(context.Background(), `{"interface":"`+name+`","manageInterface":true,"bitrate":250000}`); err == nil ||
		!strings.Contains(err.Error(), "virtual CAN interface") {
		t.Errorf("a bitrate on a vcan: %v", err)
	}
	if err := admin.restart(name); !errors.Is(err, canbus.ErrUnsupported) {
		t.Errorf("a restart of a vcan: %v (want the kernel's not supported, not a permission error)", err)
	}
}
