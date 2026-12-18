// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/ua"
)

func TestValidateTakesTheCatalogsNodeIDsAndRefusesPlainText(t *testing.T) {
	for _, a := range []string{"ns=3;s=Pump1.Speed", " ns=2;i=1042 ", "i=2258", "ns=1;g=09087e75-8e5e-499b-954f-f2a9603db28a"} {
		if _, err := (&Protocol{}).Validate(&pb.Item{Address: a}); err != nil {
			t.Errorf("%q refused: %v", a, err)
		}
	}
	for _, a := range []string{"not a node", "Pump1.Speed", "ns=x;s=a", ""} {
		if _, err := (&Protocol{}).Validate(&pb.Item{Address: a}); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
}

// A connection lost is told as lost and back while the client recovers it (Recoverer), each change once; only a client
// that gave up (Closed) is a failed connection, once, and never its own close.
func TestTheWatchTellsALossAndAFailure(t *testing.T) {
	w := newWatch()
	w.state(opcua.Connecting) // while dialling: nothing
	w.state(opcua.Connected)
	w.up.Store(true)
	w.state(opcua.Connected)
	if len(w.failed) != 0 || len(w.recov) != 0 {
		t.Fatal("told something while connected")
	}
	w.state(opcua.Disconnected)
	w.state(opcua.Reconnecting)
	if err := <-w.recov; err == nil || !strings.Contains(err.Error(), "lost") {
		t.Fatalf("want a loss, got %v", err)
	}
	if len(w.recov) != 0 || len(w.failed) != 0 {
		t.Fatal("a loss told twice, or as a failure")
	}
	w.state(opcua.Connected)
	if err := <-w.recov; err != nil {
		t.Fatalf("want back, got %v", err)
	}
	w.state(opcua.Reconnecting)
	w.state(opcua.Connected) // lost and back before anyone looked: only the latest waits
	if err := <-w.recov; err != nil || len(w.recov) != 0 {
		t.Fatalf("the latest is back, got %v", err)
	}
	w.state(opcua.Closed)
	w.state(opcua.Closed)
	if err := <-w.failed; err == nil {
		t.Fatal("want a failure")
	}
	if len(w.failed) != 0 {
		t.Fatal("failed twice")
	}
	c := newWatch()
	c.up.Store(true)
	c.closing.Store(true)
	c.state(opcua.Closed)
	if len(c.failed) != 0 {
		t.Fatal("its own close was reported as a failure")
	}
}

func TestAKeyIsReadAsOpenSSLWritesIt(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p8, _ := x509.MarshalPKCS8PrivateKey(k)
	for name, der := range map[string][]byte{"PKCS#1": x509.MarshalPKCS1PrivateKey(k), "PKCS#8": p8} {
		got, err := parseRSAKey(der)
		if err != nil || !got.Equal(k) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := parseRSAKey([]byte("nonsense")); err == nil {
		t.Error("nonsense was read as a key")
	}
}

func TestASecurityPolicyWithoutSigningIsRefused(t *testing.T) {
	_, err := New("").Dial(context.Background(), `{"endpointUrl":"opc.tcp://127.0.0.1:1","securityPolicy":"Basic256Sha256","securityMode":"None"}`)
	if err == nil || !strings.Contains(err.Error(), "needs mode Sign") {
		t.Fatalf("got %v", err)
	}
}

func TestADateTimeIsWrittenFromISOTextOrMilliseconds(t *testing.T) {
	want := time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)
	for _, v := range []any{"2026-10-27T10:00:00Z", float64(want.UnixMilli())} {
		got, err := timeOf(v)
		if err != nil || !got.Equal(want) {
			t.Errorf("%v: %v, %v", v, got, err)
		}
	}
	if _, err := timeOf("yesterday"); err == nil {
		t.Error("yesterday was written as a date-time")
	}
}

// A connection asks for an endpoint and a sign-in the server offers; when it does not, the message says what it does
// offer (sent anyway, the server only answers "the user identity token is not valid").
func TestTheEndpointAndSignInAreOnesTheServerOffers(t *testing.T) {
	eps := []*ua.EndpointDescription{
		{SecurityPolicyURI: "http://opcfoundation.org/UA/SecurityPolicy#None", SecurityMode: ua.MessageSecurityModeNone,
			UserIdentityTokens: []*ua.UserTokenPolicy{{TokenType: ua.UserTokenTypeAnonymous}}},
		{SecurityPolicyURI: "http://opcfoundation.org/UA/SecurityPolicy#Basic256Sha256", SecurityMode: ua.MessageSecurityModeSignAndEncrypt,
			UserIdentityTokens: []*ua.UserTokenPolicy{{TokenType: ua.UserTokenTypeAnonymous}, {TokenType: ua.UserTokenTypeCertificate}}},
	}
	ep := endpointFor(eps, "Basic256Sha256", "SignAndEncrypt", ua.TransportProfileUATCP)
	if ep == nil || endpointFor(eps, "Basic256Sha256", "Sign", ua.TransportProfileUATCP) != nil {
		t.Fatal("the endpoint by policy and mode")
	}
	if offersToken(ep, ua.UserTokenTypeUserName) || !offersToken(ep, ua.UserTokenTypeCertificate) {
		t.Fatal("the sign-ins an endpoint offers")
	}
	if got := offeredEndpoints(eps); got != "None / None, Basic256Sha256 / SignAndEncrypt" {
		t.Errorf("offered endpoints: %q", got)
	}
	if got := offeredTokens(ep); got != "anonymous, certificate" {
		t.Errorf("offered sign-ins: %q", got)
	}
}

// A structure go-opcua cannot decode (no Go type registered for it) keeps its encoding id and binary body.
func TestAnUnknownStructureKeepsItsBody(t *testing.T) {
	eo := &ua.ExtensionObject{TypeID: ua.NewNumericExpandedNodeID(3, 5001), RawBody: []byte{1, 2, 3}}
	got, _ := goValue(eo).(map[string]any)
	if got["typeId"] != "ns=3;i=5001" || got["body"] != "AQID" {
		t.Fatalf("got %v", goValue(eo))
	}
	if g := goValue(&ua.ExtensionObject{Value: &ua.Argument{Name: "x"}}); g.(*ua.Argument).Name != "x" {
		t.Fatalf("a known structure: %v", g)
	}
}

func TestValueTextsOf(t *testing.T) {
	lt := func(locale, text string) *ua.LocalizedText { return &ua.LocalizedText{Locale: locale, Text: text} }
	// A MultiStateDiscrete: EnumStrings, index → text, the locale as the text's language.
	got := valueTextsOf(map[string]*ua.Variant{"EnumStrings": ua.MustVariant([]*ua.LocalizedText{lt("", "Stopped"), lt("de", "Läuft")})})
	if got.GetMode() != "value" || len(got.GetEntries()) != 2 || got.GetEntries()[0].GetValue() != "0" || got.GetEntries()[0].GetText() != "Stopped" ||
		got.GetEntries()[1].GetValue() != "1" || got.GetEntries()[1].GetTexts()["de"] != "Läuft" {
		t.Fatalf("EnumStrings: %v", got)
	}
	// A MultiStateValueDiscrete: EnumValues, value → display name (codes need not run from 0).
	ev := []*ua.ExtensionObject{
		ua.NewExtensionObject(&ua.EnumValueType{Value: 17, DisplayName: lt("", "Waiting for operator")}),
		ua.NewExtensionObject(&ua.EnumValueType{Value: 21, DisplayName: lt("", "Blocked")}),
	}
	got = valueTextsOf(map[string]*ua.Variant{"EnumValues": ua.MustVariant(ev)})
	if len(got.GetEntries()) != 2 || got.GetEntries()[0].GetValue() != "17" || got.GetEntries()[1].GetText() != "Blocked" {
		t.Fatalf("EnumValues: %v", got)
	}
	// A TwoStateDiscrete: FalseState → 0, TrueState → 1.
	got = valueTextsOf(map[string]*ua.Variant{"TrueState": ua.MustVariant(lt("", "Open")), "FalseState": ua.MustVariant(lt("", "Closed"))})
	if len(got.GetEntries()) != 2 || got.GetEntries()[0].GetText() != "Closed" || got.GetEntries()[1].GetValue() != "1" {
		t.Fatalf("Two-state: %v", got)
	}
	if valueTextsOf(map[string]*ua.Variant{}) != nil {
		t.Fatal("a variable that names no values has no value texts")
	}
}
