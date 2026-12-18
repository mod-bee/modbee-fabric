// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/apdu"
	"github.com/otfabric/go-bacnet/bvlc"
	"github.com/otfabric/go-bacnet/npdu"
	"github.com/otfabric/go-bacnet/server"
	"github.com/otfabric/go-bacnet/server/object"
	"github.com/otfabric/go-bacnet/service"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// restartingDevice is device 1234 with AV1, which can restart: a new server on its port, with none of the COV
// subscriptions of before.
type restartingDevice struct {
	port int
	srv  *server.Server
	av   *object.Point
}

func (d *restartingDevice) start(t *testing.T, value float32) {
	t.Helper()
	dev := must(object.NewDevice(object.DeviceConfig{Instance: 1234, Name: "dev-1234", VendorID: 999}))
	d.av = must(object.NewAnalogValue(object.PointConfig{Instance: 1, Name: "AV1", Units: 62, Value: value}))
	if err := dev.Add(d.av); err != nil {
		t.Fatal(err)
	}
	d.srv = must(server.New(dev, server.WithLocalAddr(fmt.Sprintf("127.0.0.1:%d", d.port))))
}

// notifyRestart sends the device's restart notification (clause 19.3) to the client at to.
func (d *restartingDevice) notifyRestart(t *testing.T, to net.Addr) {
	t.Helper()
	dev := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: 1234}
	payload := must(service.EncodeCOVNotification(service.COVNotification{InitiatingDevice: dev, MonitoredObject: dev,
		Values: []service.PropertyValue{
			{Property: gobacnet.PropertyReference{Identifier: gobacnet.PropertySystemStatus}, Value: gobacnet.EnumValue(0)},
			{Property: gobacnet.PropertyReference{Identifier: gobacnet.PropertyIdentifier(196)}, Value: gobacnet.EnumValue(2)},
		}}))
	a := apdu.AppendUnconfirmedRequest(nil, apdu.UnconfirmedRequest{ServiceChoice: apdu.ServiceUnconfirmedCOV, Payload: payload})
	n := must(npdu.Append(nil, npdu.NPDU{Version: npdu.Version1, APDU: a}))
	frame := must(bvlc.Append(nil, bvlc.Message{Function: bvlc.FunctionOriginalUnicastNPDU, Payload: n}))
	u, err := net.Dial("udp4", to.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u.Close() }()
	if _, err := u.Write(frame); err != nil {
		t.Fatal(err)
	}
}

// A device that restarts forgets the COV subscriptions; its restart notification makes the connection subscribe
// again at once, not at the renewal half a lifetime (here an hour) later, so its points report its values again.
func TestARestartNotificationSubscribesAgain(t *testing.T) {
	d := &restartingDevice{port: freePort(t)}
	d.start(t, 1)
	t.Cleanup(func() { _ = d.srv.Close() })
	ctx := ctxT(t)
	dialed, err := New().Dial(ctx, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"deviceInstance":1234,"timeoutMs":2000,"covLifetimeS":3600}`, d.port))
	if err != nil {
		t.Fatal(err)
	}
	c := dialed.(*conn)
	t.Cleanup(func() { _ = c.Close() })
	pv := pt("analog-value,1/present-value", pb.WireType_FLOAT32)
	var mu sync.Mutex
	var got []float32
	stop, err := c.Subscribe(ctx, []*pb.Item{pv}, 200, func(vs []*pb.Value) {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range vs {
			got = append(got, float32(v.GetD()))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	waitFor := func(what string, v float32, within time.Duration) bool {
		end := time.Now().Add(within)
		for time.Now().Before(end) {
			mu.Lock()
			last := float32(-1)
			if len(got) > 0 {
				last = got[len(got)-1]
			}
			mu.Unlock()
			if last == v {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Logf("%s: not %v within %v (reported %v)", what, v, within, got)
		return false
	}
	if err := d.av.SetPresentValue(gobacnet.RealValue(2)); err != nil {
		t.Fatal(err)
	}
	if !waitFor("a change by COV", 2, 3*time.Second) {
		t.FailNow()
	}

	// The device restarts: its subscriptions are gone, and a change is not notified.
	_ = d.srv.Close()
	d.start(t, 2)
	if err := d.av.SetPresentValue(gobacnet.RealValue(3)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	// Its restart notification: the connection subscribes again, and the point has the device's value.
	d.notifyRestart(t, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(c.cl.LocalEndpoint().Addr.Port())})
	if !waitFor("after the restart notification", 3, 3*time.Second) {
		t.FailNow()
	}
	if err := d.av.SetPresentValue(gobacnet.RealValue(4)); err != nil {
		t.Fatal(err)
	}
	if !waitFor("a change by COV after the restart", 4, 3*time.Second) {
		t.FailNow()
	}
}
