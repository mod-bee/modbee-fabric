// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/security"
	"github.com/otfabric/go-ieee20305/server"
)

func pemOf(typ string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
}

type rig struct {
	url, certPem, keyPem, caPem string
	lfdi                        security.LFDI
	admin                       *server.Admin
	der                         string
	mu                          sync.Mutex
	done                        []string // "METHOD path status" of each request the server answered
	responses                   int
}

func (r *rig) count(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, d := range r.done {
		if strings.HasPrefix(d, prefix) {
			n++
		}
	}
	return n
}

// startServer runs go-ieee20305's own server with one device provisioned (PIN 111115), a DER program of primacy 1
// whose default control limits to 80 % and whose control, active now for an hour, to 50 %, and a DER for the device;
// control, if given, changes the control.
func startServer(t *testing.T, control ...func(*sep.DERControl)) *rig {
	t.Helper()
	ctx := context.Background()
	ca, caKey, err := security.TestCA("rig CA")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	srvCert, srvKey, err := security.TestServerCert(ca, caKey, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	devCert, devKey, err := security.TestDeviceCert(ca, caKey, "gateway-1")
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(devKey)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{certPem: pemOf("CERTIFICATE", devCert.Raw), keyPem: pemOf("PRIVATE KEY", keyDER), caPem: pemOf("CERTIFICATE", ca.Raw), lfdi: security.CertificateLFDI(devCert)}
	srv, err := server.New(server.Config{
		OnResponse: func(context.Context, string, any) { r.mu.Lock(); r.responses++; r.mu.Unlock() },
		OnRequestDone: func(q server.RequestReport) {
			r.mu.Lock()
			r.done = append(r.done, fmt.Sprintf("%s %s %d", q.Method, q.Path, q.Status))
			r.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	a := srv.Admin()
	r.admin = a
	for _, root := range []struct{ resource, href string }{{"DERProgramList", "/derp"}, {"ResponseSetList", "/rsps"}, {"MirrorUsagePointList", "/mup"}} {
		if err := a.Root(ctx, root.resource, root.href, a.Document(root.resource)); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := a.Create(ctx, "/rsps", &sep.ResponseSet{}, "")
	if err != nil {
		t.Fatal(err)
	}
	ed, err := a.ProvisionDevice(ctx, server.DeviceSpec{LFDI: r.lfdi, Register: true, PIN: 111115})
	if err != nil {
		t.Fatal(err)
	}
	if r.der, err = a.Create(ctx, ed+"/der", &sep.DER{}, r.lfdi.String()); err != nil {
		t.Fatal(err)
	}
	fsa, err := a.AssignFSA(ctx, r.lfdi, &sep.FunctionSetAssignments{MRID: sep.MRIDType{0x01}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.NewList(ctx, "DERProgramList", fsa+"/derp", fsa, "DERProgramListLink", r.lfdi.String()); err != nil {
		t.Fatal(err)
	}
	prog := &sep.DERProgram{Primacy: 1}
	prog.MRID = sep.MRIDType{0x02}
	program, err := a.Create(ctx, "/derp", prog, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.AddMember(ctx, fsa+"/derp", program); err != nil {
		t.Fatal(err)
	}
	def := &sep.DefaultDERControl{DERControlBase: sep.DERControlBase{OpModMaxLimW: &sep.PerCentControlType{Value: 8000}}}
	def.MRID = sep.MRIDType{0x04}
	pn, err := a.Get(ctx, program)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Put(ctx, &server.Node{Href: pn.Value.(*sep.DERProgram).DefaultDERControlLink.Href, Resource: "DefaultDERControl", Value: def}); err != nil {
		t.Fatal(err)
	}
	now := a.Now()
	replyTo, flags := rs+"/rsp", sep.HexBinary8{0x03}
	desc := sep.String32("half power")
	ctl := &sep.DERControl{DERControlBase: sep.DERControlBase{OpModMaxLimW: &sep.PerCentControlType{Value: 5000}, OpModConnect: ptr(true)}}
	ctl.MRID, ctl.Description = sep.MRIDType{0x03}, &desc
	ctl.CreationTime = sep.TimeType(now.Unix())
	ctl.Interval = sep.DateTimeInterval{Start: sep.TimeType(now.Unix()), Duration: 3600}
	ctl.ReplyTo, ctl.ResponseRequired = &replyTo, &flags
	for _, f := range control {
		f(ctl)
	}
	if _, err := a.Create(ctx, program+"/derc", ctl, ""); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: security.ServerTLSConfig(tls.Certificate{Certificate: [][]byte{srvCert.Raw}, PrivateKey: srvKey}, roots)}
	go func() { _ = hs.ServeTLS(l, "", "") }()
	t.Cleanup(func() { _ = hs.Close() })
	r.url = "https://" + l.Addr().String() + "/dcap"
	return r
}

func item(id uint32, address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: w}
}

func read(t *testing.T, c *conn, it *pb.Item) any {
	t.Helper()
	vs, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	if vs[0].GetQuality() != drv.QualityGood {
		return nil
	}
	v, _ := drv.FromValue(vs[0])
	return v
}

func TestClientOnTheLibrarysServer(t *testing.T) {
	r := startServer(t)
	cfg := Config{URL: r.url, CertPem: r.certPem, KeyPem: r.keyPem, CaPem: r.caPem, PIN: 111115, MirrorSeconds: 1, TimeoutMs: 5000}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	c, err := dial(context.Background(), cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if v := read(t, c, item(1, "device/registered", pb.WireType_BOOL)); v != true {
		t.Errorf("registered = %v", v)
	}
	if v := read(t, c, item(2, "device/lfdi", pb.WireType_STRING)); v != r.lfdi.String() {
		t.Errorf("lfdi = %v, want %s", v, r.lfdi)
	}
	// The control becomes active once the agent has polled it.
	deadline := time.Now().Add(10 * time.Second)
	for read(t, c, item(3, "der/active", pb.WireType_BOOL)) != true {
		if time.Now().After(deadline) {
			t.Fatal("the control did not become active")
		}
		time.Sleep(100 * time.Millisecond)
	}
	for addr, want := range map[string]any{"der/opModMaxLimW": 50.0, "der/default/opModMaxLimW": 80.0, "der/opModConnect": 1.0} {
		if v := read(t, c, item(4, addr, pb.WireType_FLOAT64)); v != want {
			t.Errorf("%s = %v, want %v", addr, v, want)
		}
	}
	if v := read(t, c, item(5, "der/event", pb.WireType_STRING)); v != "half power" {
		t.Errorf("event = %v", v)
	}
	if v := read(t, c, item(6, "der/opModFixedW", pb.WireType_FLOAT64)); v != nil {
		t.Errorf("an element no control sets = %v, want no value", v)
	}
	// The agent answered the control (received, started).
	for r.mu.Lock(); r.responses == 0; r.mu.Lock() {
		r.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("no Response")
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.mu.Unlock()

	posted := r.count("POST /mup/")
	// Writes: the DER's status and settings, PUT to the device's DER; a mirror reading, posted at the post rate.
	ws, _ := c.Write(context.Background(), []*pb.WriteItem{
		{Item: item(10, "der/status/genConnectStatus", pb.WireType_INT32), Value: drv.ToValue(10, int64(1), 0)},
		{Item: item(11, "der/status/stateOfChargeStatus", pb.WireType_FLOAT64), Value: drv.ToValue(11, 64.5, 0)},
		{Item: item(12, "der/settings/setMaxW", pb.WireType_FLOAT64), Value: drv.ToValue(12, 5000.0, 0)},
		{Item: item(13, "mirror/power", pb.WireType_FLOAT64), Value: drv.ToValue(13, 1234.0, 0)},
		{Item: item(14, "der/opModMaxLimW", pb.WireType_FLOAT64), Value: drv.ToValue(14, 1.0, 0)},
	})
	for i, w := range ws[:4] {
		if !w.GetOk() {
			t.Errorf("write %d: %s", i, w.GetError())
		}
	}
	if ws[4].GetOk() {
		t.Error("a control's point was written")
	}
	dn, err := r.admin.Get(context.Background(), r.der)
	if err != nil {
		t.Fatal(err)
	}
	sn, err := r.admin.Get(context.Background(), dn.Value.(*sep.DER).DERStatusLink.Href)
	if err != nil || sn.Value == nil {
		t.Fatalf("the DER's status: %v (%v)", err, r.done)
	}
	if st := sn.Value.(*sep.DERStatus); st.GenConnectStatus == nil || st.StateOfChargeStatus == nil || st.StateOfChargeStatus.Value != 6450 {
		t.Errorf("DERStatus = %+v", st)
	}
	// The mirror is made at registration; the reading written is posted to it at the post rate.
	for r.count("POST /mup/") <= posted {
		if time.Now().After(deadline.Add(5 * time.Second)) {
			t.Fatalf("no mirror posted: %v", r.done)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if v := read(t, c, item(15, "mirror/power", pb.WireType_FLOAT64)); v != 1234.0 {
		t.Errorf("mirror/power = %v", v)
	}
}

func TestDialRefusals(t *testing.T) {
	r := startServer(t)
	cfg := Config{URL: r.url, CertPem: r.certPem, KeyPem: r.keyPem, CaPem: r.caPem, PIN: 222220, TimeoutMs: 3000}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	if _, err := dial(context.Background(), cfg, slog.Default()); err == nil || !strings.Contains(err.Error(), "PIN") {
		t.Errorf("a wrong PIN: %v", err)
	}
	for _, bad := range []Config{{URL: "http://x/dcap", CertPem: r.certPem, KeyPem: r.keyPem}, {URL: r.url}, {URL: r.url, CertPem: r.certPem, KeyPem: r.keyPem, Notifications: "subscribe"}} {
		if err := bad.check(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestAddresses(t *testing.T) {
	for _, a := range []string{"der/opModExpLimW", "der/default/opModMaxLimW", "der/active", "drlc/event", "drlc/dutyCycle", "pricing/price",
		"pricing/touTier", "message/text", "device/sfdi", "der/status/genConnectStatus", "der/settings/setMaxW", "der/capability/rtgMaxW",
		"der/availability/statWAvail", "mirror/energy-import"} {
		p, err := parse(a)
		if err != nil || p.address() != a {
			t.Errorf("%s: %+v %v", a, p, err)
		}
	}
	for _, a := range []string{"der/nothing", "der/status/readingTime", "mirror/x", "pricing", "device/name", ""} {
		if _, err := parse(a); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
}
