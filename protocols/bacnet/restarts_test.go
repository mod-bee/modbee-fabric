// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build unix

package bacnet

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"syscall"
	"testing"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/apdu"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/bvlc"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/npdu"
	"github.com/otfabric/go-bacnet/service"

	"github.com/mod-bee/modbee-fabric/protocols/bacnetserver"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The restart listeners take the port at the broadcast addresses beside a socket of the program on every address of
// it (the BACnet server, a connection from the BACnet port), hear a restart notification broadcast to it, and close
// with the last connection that uses them.
func TestTheRestartListenersHearABroadcast(t *testing.T) {
	port := freePort(t)
	every, err := client.New(client.WithLocalAddr(fmt.Sprintf("0.0.0.0:%d", port)), client.WithReuseAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = every.Close() }()

	heard := make(chan client.UnsubscribedCOVDelivery, 4)
	restartHeard = func(p int, d client.UnsubscribedCOVDelivery) {
		if p == port {
			heard <- d
		}
	}
	defer func() { restartHeard = nil }()
	a, b := &conn{runs: map[*covRun]struct{}{}}, &conn{runs: map[*covRun]struct{}{}}
	stopA, err := hearRestarts(port, a)
	if err != nil {
		t.Fatalf("beside a socket on every address: %v", err)
	}
	stopB, _ := hearRestarts(port, b)
	restartMu.Lock()
	n := len(restartOn[port].clients)
	restartMu.Unlock()
	if n != len(broadcastAddrs()) {
		t.Fatalf("%d listeners for %d broadcast addresses %v", n, len(broadcastAddrs()), broadcastAddrs())
	}

	dev := broadcastRestart(t, port, 77)
	select {
	case d := <-heard:
		if !d.Restart() || d.Notification.InitiatingDevice != dev {
			t.Fatalf("heard %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the broadcast restart notification was not heard")
	}

	stopA()
	restartMu.Lock()
	open := restartOn[port] != nil
	restartMu.Unlock()
	if !open {
		t.Fatal("closed while b still uses them")
	}
	stopB()
	restartMu.Lock()
	open = restartOn[port] != nil
	restartMu.Unlock()
	if open {
		t.Fatal("open after the last connection stopped")
	}
}

// broadcastRestart broadcasts a restart notification of device instance to the port at the first interface's
// broadcast address, and is the device it sends for; it skips the test where there is no such address.
func broadcastRestart(t *testing.T, port int, instance uint32) gobacnet.ObjectIdentifier {
	t.Helper()
	dev := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: instance}
	payload := must(service.EncodeCOVNotification(service.COVNotification{InitiatingDevice: dev, MonitoredObject: dev,
		Values: []service.PropertyValue{{Property: gobacnet.PropertyReference{Identifier: gobacnet.PropertySystemStatus}, Value: gobacnet.EnumValue(0)}}}))
	ap := apdu.AppendUnconfirmedRequest(nil, apdu.UnconfirmedRequest{ServiceChoice: apdu.ServiceUnconfirmedCOV, Payload: payload})
	nb := must(npdu.Append(nil, npdu.NPDU{Version: npdu.Version1, APDU: ap}))
	frame := must(bvlc.Append(nil, bvlc.Message{Function: bvlc.FunctionOriginalBroadcastNPDU, Payload: nb}))
	addrs := broadcastAddrs()
	if len(addrs) < 2 {
		t.Skip("no network with a broadcast address here")
	}
	to := &net.UDPAddr{IP: net.ParseIP(addrs[1]), Port: port}
	u, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u.Close() }()
	if err := setBroadcast(u); err != nil {
		t.Fatal(err)
	}
	if _, err := u.WriteToUDP(frame, to); err != nil {
		t.Skipf("broadcast to %v: %v", to, err)
	}
	return dev
}

// The restart listeners and the program's BACnet server share the BACnet port, whichever opens first: the
// listeners hear a restart notification broadcast to it and the server still answers a request sent to it.
func TestTheRestartListenersBesideTheBACnetServer(t *testing.T) {
	for _, serverFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "server first", false: "listeners first"}[serverFirst], func(t *testing.T) {
			port := freePort(t)
			heard := make(chan client.UnsubscribedCOVDelivery, 4)
			restartHeard = func(p int, d client.UnsubscribedCOVDelivery) {
				if p == port {
					heard <- d
				}
			}
			defer func() { restartHeard = nil }()

			hs := httptest.NewServer(http.NotFoundHandler())
			defer hs.Close()
			srv := bacnetserver.New(&northbound.Core{URL: hs.URL, Token: "tok", Name: "bacnet-server", HTTP: hs.Client()}, port, "", "test", t.Logf)
			defer srv.Close()
			startServer := func() {
				if err := srv.Apply(bacnetserver.Config{Version: 1, Device: bacnetserver.Device{Instance: 7002, Name: "beside"}}); err != nil {
					t.Fatalf("the server beside the listeners: %v", err)
				}
			}
			if serverFirst {
				startServer()
			}
			stop, err := hearRestarts(port, &conn{runs: map[*covRun]struct{}{}})
			if err != nil {
				t.Fatalf("the listeners beside the server: %v", err)
			}
			defer stop()
			if !serverFirst {
				startServer()
			}

			dev := broadcastRestart(t, port, 78)
			select {
			case d := <-heard:
				if !d.Restart() || d.Notification.InitiatingDevice != dev {
					t.Fatalf("heard %+v", d)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the broadcast restart notification was not heard")
			}

			cli, err := client.New(client.WithLocalAddr("127.0.0.1:0"), client.WithTransactionOptions(2*time.Second, 1, 2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cli.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			self := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: 7002}
			v, err := cli.ReadProperty(ctx, client.Target{Endpoint: bip.NewEndpoint(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)))}, self,
				gobacnet.PropertyReference{Identifier: gobacnet.PropertyObjectName})
			if err != nil {
				t.Fatalf("the server's object-name: %v", err)
			}
			if v.Character.Value != "beside" {
				t.Fatalf("the server's object-name %#v", v)
			}
		})
	}
}

// setBroadcast lets u send to a broadcast address.
func setBroadcast(u *net.UDPConn) error {
	rc, err := u.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1) }); err != nil {
		return err
	}
	return serr
}
