// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/otfabric/go-canbus/socketcan/link"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// fakeLink plays socketcan/link for one interface, recording what the driver asks of it.
type fakeLink struct {
	iface link.Interface
	calls []string
	fail  map[string]error
}

func (f *fakeLink) install(t *testing.T) {
	t.Helper()
	saved := admin
	t.Cleanup(func() { admin = saved })
	call := func(name string) error {
		f.calls = append(f.calls, name)
		return f.fail[name]
	}
	admin.get = func(string) (link.Interface, error) { return f.iface, nil }
	admin.configure = func(_ string, cfg link.Config) error {
		rm := "nil"
		if cfg.RestartMs != nil {
			rm = fmt.Sprint(*cfg.RestartMs)
		}
		return call(fmt.Sprintf("configure bitrate=%d sample=%d data=%d set=%#x clear=%#x restartMs=%s",
			cfg.Bitrate, cfg.SamplePoint, cfg.DataBitrate, uint32(cfg.Set), uint32(cfg.Clear), rm))
	}
	admin.setMTU = func(_ string, mtu int) error { return call(fmt.Sprintf("mtu %d", mtu)) }
	admin.setUp = func(string) error { return call("up") }
	admin.setDown = func(string) error { return call("down") }
	admin.restart = func(string) error { return call("restart") }
}

func controllerAt(bitrate uint32, up bool, modes link.CtrlMode) link.Interface {
	ms := uint32(0)
	return link.Interface{Name: "can0", Kind: "can", Up: up, MTU: 16, BitTiming: &link.BitTiming{Bitrate: bitrate, SamplePoint: 875},
		CtrlMode: modes, RestartMs: &ms}
}

func TestAManagedInterfaceIsSetAsTheConnectionSays(t *testing.T) {
	cases := []struct {
		name  string
		cfg   Config
		iface link.Interface
		want  []string
	}{
		{"a controller at another bitrate, to CAN FD, listen-only, restart-ms",
			Config{Link: canlink.Link{Bitrate: 500000, DataBitrate: 2000000}, SamplePoint: 800, Frames: "fd", ListenOnly: true, RestartMs: 100},
			controllerAt(250000, true, 0),
			[]string{"down", "configure bitrate=500000 sample=800 data=2000000 set=0x22 clear=0x0 restartMs=100", "up"}},
		{"a controller as the connection wants it, up: left alone",
			Config{Link: canlink.Link{Bitrate: 250000}, Frames: "classic"}, controllerAt(250000, true, 0), nil},
		{"a controller as the connection wants it, down: brought up",
			Config{Link: canlink.Link{Bitrate: 250000}, Frames: "classic"}, controllerAt(250000, false, 0), []string{"up"}},
		{"a controller left listen-only by someone else, down: listen-only cleared",
			Config{Frames: "classic"}, controllerAt(250000, false, link.ModeListenOnly),
			[]string{"configure bitrate=0 sample=0 data=0 set=0x0 clear=0x2 restartMs=nil", "up"}},
		{"a virtual interface too small for CAN XL frames, up",
			Config{Frames: "xl"}, link.Interface{Name: "vcan0", Kind: "vcan", Up: true, MTU: 72},
			[]string{"down", "mtu 2060", "up"}},
		{"a virtual interface big enough, down",
			Config{Frames: "fd"}, link.Interface{Name: "vcan0", Kind: "vcan", MTU: 2060}, []string{"up"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeLink{iface: c.iface}
			f.install(t)
			c.cfg.Interface, c.cfg.ManageInterface, c.cfg.Transport = c.iface.Name, true, "socketcan"
			if err := manage(c.cfg); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(f.calls, c.want) {
				t.Errorf("calls %q, want %q", f.calls, c.want)
			}
		})
	}
}

// The request the driver hands go-canbus is the one its netlink encoding takes: only the fields that change.
func TestTheBitrateRequestCarriesOnlyWhatChanges(t *testing.T) {
	want, mtu, err := interfaceChanges(Config{Link: canlink.Link{Interface: "can0", Bitrate: 125000}, Frames: "classic"}, controllerAt(250000, true, 0))
	if err != nil || mtu != 0 || want.Empty() || want.Bitrate != 125000 || want.SamplePoint != 0 || want.DataBitrate != 0 ||
		want.Set != 0 || want.Clear != 0 || want.RestartMs != nil {
		t.Errorf("%+v, mtu %d, %v", want, mtu, err)
	}
	if want, _, _ := interfaceChanges(Config{Link: canlink.Link{Interface: "can0"}, Frames: "fd"}, controllerAt(250000, true, link.ModeFD)); !want.Empty() {
		t.Errorf("a controller already in CAN FD mode is changed: %+v", want)
	}
}

func TestAManagedInterfaceSaysWhatStopsIt(t *testing.T) {
	f := &fakeLink{iface: link.Interface{Name: "vcan0", Kind: "vcan", MTU: 72}}
	f.install(t)
	err := manage(Config{Link: canlink.Link{Interface: "vcan0", Transport: "socketcan", Bitrate: 250000}, ManageInterface: true, Frames: "classic"})
	if err == nil || !strings.Contains(err.Error(), "virtual CAN interface") || len(f.calls) != 0 {
		t.Errorf("a bitrate on vcan0: %v, %q", err, f.calls)
	}
	f.fail = map[string]error{"up": fmt.Errorf("link: %w (CAP_NET_ADMIN needed)", syscall.EPERM)}
	err = manage(Config{Link: canlink.Link{Interface: "vcan0", Transport: "socketcan"}, ManageInterface: true, Frames: "classic"})
	if err == nil || !strings.Contains(err.Error(), "lacks CAP_NET_ADMIN") || !strings.Contains(err.Error(), "cap_add: NET_ADMIN") {
		t.Errorf("no permission: %v", err)
	}
	for _, bad := range []string{`{"interface":"can0","bitrate":250000}`, `{"interface":"can0","manageInterface":true,"samplePoint":1000}`,
		`{"transport":"tcp","host":"gw","port":4001,"manageInterface":true}`, `{"interface":"can0","manageInterface":true,"restartMs":-1}`} {
		if _, err := (Protocol{}).Dial(context.Background(), bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestABusOffControllerIsRestartedWhenTheKernelDoesNot(t *testing.T) {
	f := &fakeLink{}
	f.install(t)
	saved := canlink.Controller
	t.Cleanup(func() { canlink.Controller = saved })
	canlink.Controller = func(string) (string, int, int, bool) { return "bus-off", 255, 0, true }
	cfg := Config{Link: canlink.Link{Interface: "can0", Transport: "socketcan"}, ManageInterface: true}
	if err := recoverBusOff(cfg); err != nil || !reflect.DeepEqual(f.calls, []string{"restart"}) {
		t.Errorf("bus-off: %v, %q", err, f.calls)
	}
	f.calls = nil
	cfg.RestartMs = 100
	_ = recoverBusOff(cfg)
	cfg.RestartMs, cfg.ManageInterface = 0, false
	_ = recoverBusOff(cfg)
	canlink.Controller = func(string) (string, int, int, bool) { return "active", 0, 0, true }
	cfg.ManageInterface = true
	_ = recoverBusOff(cfg)
	if len(f.calls) != 0 {
		t.Errorf("restarted with restart-ms set, unmanaged or active: %q", f.calls)
	}
}
