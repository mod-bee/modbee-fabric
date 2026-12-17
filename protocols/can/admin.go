// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/otfabric/go-canbus/socketcan/link"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// admin is how the driver changes a SocketCAN interface it manages (go-canbus's socketcan/link, over netlink; the
// changes need CAP_NET_ADMIN, which the gateway gives its CAN driver alone). The tests record the calls instead.
var admin = struct {
	get       func(name string) (link.Interface, error)
	configure func(name string, cfg link.Config) error
	setMTU    func(name string, mtu int) error
	setUp     func(name string) error
	setDown   func(name string) error
	restart   func(name string) error
}{link.Get, link.Configure, link.SetMTU, link.SetUp, link.SetDown, link.Restart}

// mtuOf is the MTU an interface needs to carry a connection's frames.
var mtuOf = map[string]int{"classic": 16, "fd": 72, "xl": 2060}

// adminError says what stopped a change: most often the permission.
func adminError(name, what string, err error) error {
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		return fmt.Errorf("the gateway may not %s the CAN interface %s: its CAN driver lacks CAP_NET_ADMIN (the gateway's "+
			"systemd unit grants it; a Docker container needs cap_add: NET_ADMIN), or bring it up by hand: %w", what, name, err)
	}
	return fmt.Errorf("could not %s the CAN interface %s: %w", what, name, err)
}

// interfaceChanges is what a managed interface needs to match the connection: bit timing, the CAN FD mode, the
// listen-only mode and restart-ms on a controller, and an MTU that carries its frames (on a virtual interface, the only
// setting it has).
func interfaceChanges(c Config, i link.Interface) (link.Config, int, error) {
	var want link.Config
	if i.Virtual() {
		if c.Bitrate != 0 || c.DataBitrate != 0 || c.SamplePoint != 0 || c.RestartMs != 0 {
			return want, 0, fmt.Errorf("%s is a virtual CAN interface: it has no bitrate, sample point or restart-ms to set (leave them 0)", c.Interface)
		}
		if i.MTU < mtuOf[c.Frames] {
			return want, mtuOf[c.Frames], nil
		}
		return want, 0, nil
	}
	timing := i.BitTiming
	if c.Bitrate != 0 && (timing == nil || timing.Bitrate != uint32(c.Bitrate) || c.SamplePoint != 0 && timing.SamplePoint != uint32(c.SamplePoint)) {
		want.Bitrate, want.SamplePoint = uint32(c.Bitrate), uint32(c.SamplePoint)
	}
	if c.Frames != "classic" {
		if i.CtrlMode&link.ModeFD == 0 {
			want.Set |= link.ModeFD
		}
		data := i.DataBitTiming
		if c.DataBitrate != 0 && (data == nil || data.Bitrate != uint32(c.DataBitrate)) {
			want.DataBitrate = uint32(c.DataBitrate)
		}
	}
	switch on := i.CtrlMode&link.ModeListenOnly != 0; {
	case c.ListenOnly && !on:
		want.Set |= link.ModeListenOnly
	case !c.ListenOnly && on:
		want.Clear |= link.ModeListenOnly
	}
	if c.RestartMs != 0 && (i.RestartMs == nil || *i.RestartMs != uint32(c.RestartMs)) {
		ms := uint32(c.RestartMs)
		want.RestartMs = &ms
	}
	return want, 0, nil
}

// manage brings an interface the connection manages to its settings and up. A change of settings takes the interface
// down for a moment (the kernel takes bit timing only from an interface that is down).
func manage(c Config) error {
	i, err := admin.get(c.Interface)
	if err != nil {
		return fmt.Errorf("this gateway has no CAN interface %s (ip link show; a CAN adapter's driver names it can0): %w", c.Interface, err)
	}
	want, mtu, err := interfaceChanges(c, i)
	if err != nil {
		return err
	}
	if want.Empty() && mtu == 0 {
		if i.Up {
			return nil
		}
		if err := admin.setUp(c.Interface); err != nil {
			return adminError(c.Interface, "bring up", err)
		}
		return nil
	}
	if i.Up {
		if err := admin.setDown(c.Interface); err != nil {
			return adminError(c.Interface, "take down (to change its settings)", err)
		}
	}
	if !want.Empty() {
		if err := admin.configure(c.Interface, want); err != nil {
			_ = admin.setUp(c.Interface)
			return adminError(c.Interface, "set the bitrate and modes of", err)
		}
	}
	if mtu != 0 {
		if err := admin.setMTU(c.Interface, mtu); err != nil {
			_ = admin.setUp(c.Interface)
			return adminError(c.Interface, fmt.Sprintf("set an MTU of %d (for %s frames) on", mtu, c.Frames), err)
		}
	}
	if err := admin.setUp(c.Interface); err != nil {
		return adminError(c.Interface, "bring up", err)
	}
	return nil
}

// recoverBusOff restarts a managed controller that is bus-off when the kernel does not (no restart-ms set).
func recoverBusOff(c Config) error {
	if !c.ManageInterface || c.Transport != "socketcan" || c.RestartMs != 0 {
		return nil
	}
	state, _, _, ok := canlink.Controller(c.Interface)
	if !ok || state != "bus-off" {
		return nil
	}
	if err := admin.restart(c.Interface); err != nil {
		return adminError(c.Interface, "restart (bus-off)", err)
	}
	return nil
}

// Managed is how a gateway server role on a CAN bus (the CANopen node, the CAN transmitter) holds a SocketCAN interface
// it manages, as a CAN connection does: Manage brings it to the link's bitrate (and its sample point and restart after
// bus-off) and up; without Manage the operating system's settings stand.
type Managed struct {
	Manage      bool `json:"manageInterface"`
	SamplePoint int  `json:"samplePoint"`
	RestartMs   int  `json:"restartMs"`
}

func (m Managed) config(l canlink.Link, frames string) Config {
	return Config{Link: l, Frames: frames, SamplePoint: m.SamplePoint, RestartMs: m.RestartMs, ManageInterface: m.Manage}
}

// ManageInterface brings the link's SocketCAN interface to its settings and up when m manages it (the role's
// CAP_NET_ADMIN, from the agent's table).
func ManageInterface(l canlink.Link, frames string, m Managed) error {
	if !m.Manage || !l.SocketCAN() {
		return nil
	}
	return manage(m.config(l, frames))
}

// RecoverBusOff restarts a managed controller that is bus-off when the kernel does not.
func RecoverBusOff(l canlink.Link, frames string, m Managed) error {
	return recoverBusOff(m.config(l, frames))
}
