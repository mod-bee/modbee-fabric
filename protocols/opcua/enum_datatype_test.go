// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/server/attrs"
	"github.com/otfabric/go-opcua/ua"
)

// enumServer is an OPC UA server whose variables are of enumeration DataTypes that name their values on the DataType
// node only (EnumStrings on one, EnumValues on the other), as a PLC's own type system does; and a plain Double beside.
func enumServer(t *testing.T) (endpoint string, ns uint16) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	// The server signs its endpoint list with its own certificate, None policy or not.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	uri, _ := url.Parse("urn:modbee:test:enum-server")
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "enum-server"}, URIs: []*url.URL{uri},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(server.EndPoint("127.0.0.1", port), server.InsecureNoSecurity(),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous), server.PrivateKey(key), server.Certificate(der))
	if err != nil {
		t.Fatal(err)
	}
	space := server.NewNodeNameSpace(s, "Plant")
	ns = space.ID()

	dataType := func(n uint32, name string) *server.Node {
		node := server.NewNode(ua.NewNumericNodeID(ns, n), map[ua.AttributeID]*ua.DataValue{
			ua.AttributeIDNodeClass:   server.DataValueFromValue(uint32(ua.NodeClassDataType)),
			ua.AttributeIDBrowseName:  server.DataValueFromValue(attrs.BrowseName(name)),
			ua.AttributeIDDisplayName: server.DataValueFromValue(attrs.DisplayName(name, name)),
		}, nil, nil)
		return space.AddNode(node)
	}
	property := func(owner *server.Node, n uint32, name string, value any) {
		p := space.AddNode(server.NewVariableNode(ua.NewNumericNodeID(ns, n), name, value))
		owner.AddRef(p, server.RefType(id.HasProperty), true)
	}
	variable := func(n uint32, name string, dt *ua.NodeID, value any) {
		v := server.NewVariableNode(ua.NewNumericNodeID(ns, n), name, value)
		_ = v.SetAttribute(ua.AttributeIDDataType, server.DataValueFromValue(dt))
		space.AddNode(v)
		space.Objects().AddRef(v, server.RefTypeIDOrganizes, true)
	}

	// A LocalizedText goes on the wire with the parts its mask names.
	lt := func(locale, text string) *ua.LocalizedText {
		l := &ua.LocalizedText{Locale: locale, Text: text}
		l.UpdateMask()
		return l
	}
	state := dataType(3001, "PumpState")
	property(state, 3002, "EnumStrings", []*ua.LocalizedText{lt("", "Stopped"), lt("", "Running"), lt("de", "Störung")})
	reason := dataType(3011, "StopReason")
	property(reason, 3012, "EnumValues", []*ua.ExtensionObject{
		ua.NewExtensionObject(&ua.EnumValueType{Value: 10, DisplayName: lt("", "Starved"), Description: lt("", "")}),
		ua.NewExtensionObject(&ua.EnumValueType{Value: 20, DisplayName: lt("", "Blocked"), Description: lt("", "")}),
	})
	variable(3101, "Pump1.State", state.ID(), int32(1))
	variable(3102, "Pump2.State", state.ID(), int32(0))
	variable(3103, "Line.StopReason", reason.ID(), int32(20))
	variable(3104, "Pump1.Speed", ua.NewNumericNodeID(0, id.Double), 12.5)
	// A numeric id in our namespace that equals a built-in type's (i=6 is Int32 in namespace 0) is not that type.
	variable(3105, "Odd", ua.NewNumericNodeID(ns, id.Int32), int32(3))

	// The server serves for as long as its context lives: the test's.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), ns
}

// A variable of an enumeration DataType gets its values' words from the DataType node (its EnumStrings, or its
// EnumValues), read once for every variable of that type, and reads as the Int32 its codes travel as.
func TestBrowseReadsAnEnumerationDataTypesTexts(t *testing.T) {
	endpoint, ns := enumServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := New(t.TempDir()).Dial(ctx, fmt.Sprintf(`{"endpointUrl":%q,"securityPolicy":"None","auth":"anonymous"}`, endpoint))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	got := map[string]*pb.BrowseNode{}
	err = c.(*conn).Browse(ctx, &pb.BrowseRequest{From: fmt.Sprintf("ns=%d;i=85", ns)}, func(n *pb.BrowseNode) error {
		got[n.GetName()] = n
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	texts := func(n *pb.BrowseNode) string {
		if n == nil || n.GetValueTexts() == nil {
			return "none"
		}
		out := n.GetValueTexts().GetMode()
		for _, e := range n.GetValueTexts().GetEntries() {
			out += fmt.Sprintf(" %s=%s%v", e.GetValue(), e.GetText(), e.GetTexts())
		}
		return out
	}
	for name, want := range map[string]string{
		"Pump1.State":     "value 0=Stoppedmap[] 1=Runningmap[] 2=Störungmap[de:Störung]",
		"Pump2.State":     "value 0=Stoppedmap[] 1=Runningmap[] 2=Störungmap[de:Störung]",
		"Line.StopReason": "value 10=Starvedmap[] 20=Blockedmap[]",
		"Pump1.Speed":     "none",
		"Odd":             "none",
	} {
		if s := texts(got[name]); s != want {
			t.Errorf("%s: value texts %q, want %q", name, s, want)
		}
	}
	for name, want := range map[string]pb.WireType{"Pump1.State": pb.WireType_INT32, "Line.StopReason": pb.WireType_INT32, "Pump1.Speed": pb.WireType_FLOAT64, "Odd": pb.WireType_WIRE_UNSPECIFIED} {
		if got[name] == nil || got[name].GetWireType() != want {
			t.Errorf("%s: wire type %v, want %v", name, got[name].GetWireType(), want)
		}
	}
}
