// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305server

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/client"
	"github.com/otfabric/go-ieee20305/security"
	"github.com/otfabric/go-ieee20305/tlsccm"
)

type fakeCore struct {
	mu     sync.Mutex
	writes []map[string]any
}

func (f *fakeCore) Config(context.Context) (Config, error) { return Config{}, nil }

func (f *fakeCore) Write(_ context.Context, tagID string, v any, who string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, map[string]any{"tagId": tagID, "value": v, "client": who})
	return nil
}

func (f *fakeCore) written(tag string) (any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.writes) - 1; i >= 0; i-- {
		if f.writes[i]["tagId"] == tag {
			return f.writes[i]["value"], true
		}
	}
	return nil, false
}

func pemOf(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

type pki struct {
	caPem, certPem, keyPem string
	roots                  *x509.CertPool
	device, stranger       tls.Certificate
	lfdi, strangerLFDI     security.LFDI
}

func newPKI(t *testing.T) pki {
	t.Helper()
	ca, caKey, err := security.TestCA("test CA")
	if err != nil {
		t.Fatal(err)
	}
	srv, srvKey, err := security.TestServerCert(ca, caKey, []string{"127.0.0.1", "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalPKCS8PrivateKey(srvKey)
	dev := func(name string) (tls.Certificate, security.LFDI) {
		c, key, err := security.TestDeviceCert(ca, caKey, name)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{c.Raw}, PrivateKey: key, Leaf: c}, security.CertificateLFDI(c)
	}
	p := pki{caPem: pemOf("CERTIFICATE", ca.Raw), certPem: pemOf("CERTIFICATE", srv.Raw), keyPem: pemOf("PRIVATE KEY", k), roots: x509.NewCertPool()}
	p.roots.AddCert(ca)
	p.device, p.lfdi = dev("device")
	p.stranger, p.strangerLFDI = dev("stranger")
	var _ *ecdsa.PrivateKey = caKey
	return p
}

var lastStatus func() map[string]any

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	defer func() {
		if t.Failed() && lastStatus != nil {
			t.Logf("status: %v", lastStatus()["lastError"])
		}
	}()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("%s: not within 5 s", what)
}

func TestServerPublishesProgramsAndTakesReports(t *testing.T) {
	p := newPKI(t)
	core := &fakeCore{}
	s := New(core, slog.Default(), t.TempDir())
	cfg := Config{Version: 1, CertPem: p.certPem, KeyPem: p.keyPem, DeviceCaPem: p.caPem, Edition: "2018",
		Devices: []Device{{LFDI: p.lfdi.String(), Name: "inverter", PIN: 111115}},
		Programs: []Program{
			{Kind: "der", Name: "Site limit", Primacy: 1, Duration: 600, Values: []Value{{Element: "default/opModExpLimW", TagID: "limit"}, {Element: "opModMaxLimW", TagID: "max"}},
				Controls: []Control{{Description: "Connect", Duration: 3600, Values: []Value{{Element: "opModConnect", Fixed: true}}}}},
			{Kind: "pricing", Name: "Tariff", Primacy: 1, Currency: 36, PriceMultiplier: -4, Values: []Value{{Element: "price", TagID: "price"}}},
			{Kind: "messaging", Name: "Notices", Primacy: 1, Values: []Value{{Element: "textMessage", TagID: "text"}}},
			{Kind: "drlc", Name: "Load", Primacy: 1, Values: []Value{{Element: "dutyCycle/normalValue", Fixed: 50}}},
		},
		Reports: []Report{{Address: "der/status/operationalModeStatus", TagID: "mode"}, {Address: "mirror/Real power", TagID: "power"}, {Device: "00", Address: "der/settings/setMaxW", TagID: "never"}},
	}
	s.SetValues([]northbound.Value{{ID: "limit", V: 1500.0, Q: 192}, {ID: "max", V: 80.0, Q: 192}, {ID: "price", V: 2500.0, Q: 192}, {ID: "text", V: "Storm tonight", Q: 192}})
	if err := s.Start("127.0.0.1:0", cfg); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	lastStatus = s.Status
	ctx := context.Background()
	all := client.ListOptions{Limit: 20}
	hc := tlsccm.NewHTTPClient(p.device, p.roots, tlsccm.Options{})
	c, err := client.New(client.Config{Server: "https://" + s.Addr(), HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	dcap, err := c.DeviceCapability(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ed, err := c.FindEndDevice(ctx, dcap.EndDeviceListLink.Href, client.IdentityOf(p.device.Leaf))
	if err != nil || ed == nil {
		t.Fatalf("its EndDevice: %v", err)
	}
	reg, err := c.Registration(ctx, ed)
	if err != nil || client.CheckPIN(reg, 111115) != nil {
		t.Fatalf("its registration: %v", err)
	}
	var fsas sep.FunctionSetAssignmentsList
	if err := c.GetList(ctx, ed.FunctionSetAssignmentsListLink.Href, all, &fsas); err != nil || len(fsas.FunctionSetAssignments) != 1 {
		t.Fatalf("its FunctionSetAssignments: %v %d", err, len(fsas.FunctionSetAssignments))
	}
	fsa := fsas.FunctionSetAssignments[0]
	var progs sep.DERProgramList
	if err := c.GetList(ctx, fsa.DERProgramListLink.Href, all, &progs); err != nil || len(progs.DERProgram) != 1 {
		t.Fatalf("its DER programs: %v", err)
	}
	prog := progs.DERProgram[0]
	var def sep.DefaultDERControl
	if err := c.Get(ctx, prog.DefaultDERControlLink.Href, &def); err != nil {
		t.Fatal(err)
	}
	// opModExpLimW is CSIP-AUS's; under the CSIP profile the default control holds the IEEE 2030.5 elements only.
	var ctls sep.DERControlList
	eventually(t, "a live control and the scheduled one", func() bool {
		ctls = sep.DERControlList{}
		return c.GetList(ctx, prog.DERControlListLink.Href, all, &ctls) == nil && len(ctls.DERControl) == 2
	})
	var maxLim, connect bool
	for _, x := range ctls.DERControl {
		maxLim = maxLim || x.DERControlBase.OpModMaxLimW != nil && x.DERControlBase.OpModMaxLimW.Value == 8000 && x.Interval.Duration == 600
		connect = connect || x.DERControlBase.OpModConnect != nil && *x.DERControlBase.OpModConnect && x.Interval.Duration == 3600
	}
	if !maxLim || !connect {
		t.Fatalf("controls: live 80%% %v, scheduled connect %v", maxLim, connect)
	}

	// A value changes: a new live control replaces the one published.
	s.SetValues([]northbound.Value{{ID: "max", V: 60.0, Q: 192}})
	eventually(t, "the changed limit", func() bool {
		var l sep.DERControlList
		if c.GetList(ctx, prog.DERControlListLink.Href, all, &l) != nil {
			return false
		}
		for _, x := range l.DERControl {
			if x.DERControlBase.OpModMaxLimW != nil && x.DERControlBase.OpModMaxLimW.Value == 6000 {
				return true
			}
		}
		return false
	})

	var tps sep.TariffProfileList
	if err := c.GetList(ctx, fsa.TariffProfileListLink.Href, all, &tps); err != nil || len(tps.TariffProfile) != 1 || *tps.TariffProfile[0].Currency != 36 {
		t.Fatalf("tariffs: %v", err)
	}
	var rcs sep.RateComponentList
	if err := c.GetList(ctx, tps.TariffProfile[0].RateComponentListLink.Href, all, &rcs); err != nil || len(rcs.RateComponent) != 1 {
		t.Fatalf("rate components: %v", err)
	}
	var ttis sep.TimeTariffIntervalList
	if err := c.GetList(ctx, rcs.RateComponent[0].TimeTariffIntervalListLink.Href, all, &ttis); err != nil || len(ttis.TimeTariffInterval) != 1 {
		t.Fatalf("intervals: %v", err)
	}
	var ctis sep.ConsumptionTariffIntervalList
	if err := c.GetList(ctx, ttis.TimeTariffInterval[0].ConsumptionTariffIntervalListLink.Href, all, &ctis); err != nil || len(ctis.ConsumptionTariffInterval) != 1 || *ctis.ConsumptionTariffInterval[0].Price != 2500 {
		t.Fatalf("price: %v", err)
	}
	var msgs sep.MessagingProgramList
	if err := c.GetList(ctx, fsa.MessagingProgramListLink.Href, all, &msgs); err != nil || len(msgs.MessagingProgram) != 1 {
		t.Fatalf("messaging: %v", err)
	}
	var txt sep.TextMessageList
	if err := c.GetList(ctx, msgs.MessagingProgram[0].TextMessageListLink.Href, all, &txt); err != nil || len(txt.TextMessage) != 1 || txt.TextMessage[0].TextMessage != "Storm tonight" {
		t.Fatalf("text: %v", err)
	}
	var drs sep.DemandResponseProgramList
	if err := c.GetList(ctx, fsa.DemandResponseProgramListLink.Href, all, &drs); err != nil || len(drs.DemandResponseProgram) != 1 {
		t.Fatalf("DRLC: %v", err)
	}
	var edcs sep.EndDeviceControlList
	if err := c.GetList(ctx, drs.DemandResponseProgram[0].EndDeviceControlListLink.Href, all, &edcs); err != nil || len(edcs.EndDeviceControl) != 1 || edcs.EndDeviceControl[0].DutyCycle == nil || edcs.EndDeviceControl[0].DutyCycle.NormalValue != 50 {
		t.Fatalf("load control: %v", err)
	}

	// The device reports its DER's status and mirrors a reading: both reach core.
	var ders sep.DERList
	if err := c.GetList(ctx, ed.DERListLink.Href, all, &ders); err != nil || len(ders.DER) != 1 {
		t.Fatalf("its DER: %v", err)
	}
	mode := sep.OperationalModeStatusType{Value: 2}
	if err := c.Put(ctx, ders.DER[0].DERStatusLink.Href, &sep.DERStatus{OperationalModeStatus: &mode}); err != nil {
		t.Fatal(err)
	}
	mup := &sep.MirrorUsagePoint{DeviceLFDI: sep.HexBinary160(p.lfdi[:])}
	mup.MRID, mup.RoleFlags = mrid("mup"), sep.RoleFlagsType{0, 0x49}
	val, mult := sep.Int48(50), sep.PowerOfTenMultiplierType(2)
	mmr := sep.MirrorMeterReading{ReadingType: &sep.ReadingType{PowerOfTenMultiplier: &mult}, Reading: &sep.Reading{}}
	mmr.MRID, mmr.Description, mmr.Reading.Value = mrid("mmr"), str32("Real power"), &val
	mup.MirrorMeterReading = []sep.MirrorMeterReading{mmr}
	if _, err := c.Post(ctx, dcap.MirrorUsagePointListLink.Href, mup); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the reports written", func() bool {
		m, ok1 := core.written("mode")
		w, ok2 := core.written("power")
		return ok1 && ok2 && m == 2.0 && w == 5000.0
	})
	if _, ok := core.written("never"); ok {
		t.Fatal("a report of another device was written")
	}

	// A device not on the list is refused, and shown.
	sc, err := client.New(client.Config{Server: "https://" + s.Addr(), HTTPClient: tlsccm.NewHTTPClient(p.stranger, p.roots, tlsccm.Options{})})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.DeviceCapability(ctx); err == nil {
		t.Fatal("a device not on the list was served")
	}
	if u := s.Status()["unknown"].([]Unknown); len(u) != 1 || u[0].LFDI != p.strangerLFDI.String() {
		t.Fatalf("unknown devices: %v", u)
	}

	// A value that is not Good ends the live event: no active TextMessage then.
	s.SetValues([]northbound.Value{{ID: "text", V: "Storm tonight", Q: 522}})
	eventually(t, "the message cancelled", func() bool {
		var l sep.TextMessageList
		return c.GetList(ctx, msgs.MessagingProgram[0].ActiveTextMessageListLink.Href, all, &l) == nil && len(l.TextMessage) == 0
	})
}
