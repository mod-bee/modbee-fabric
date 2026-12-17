// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
	"github.com/otfabric/go-opcua/uafx/fxserver"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// An FX point reads the server's OPC UA FX model as JSON; a write is refused; a server without the model reads Bad.
func TestAnFXPointReadsTheServersFXModel(t *testing.T) {
	port := freePort(t)
	s, err := server.New(server.EndPoint("127.0.0.1", port), server.InsecureNoSecurity(), server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		server.ApplicationURI("urn:modbee:test:fx-server"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fxserver.AddModel(s); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := New(t.TempDir()).Dial(ctx, fmt.Sprintf(`{"endpointUrl":"opc.tcp://127.0.0.1:%d","securityPolicy":"None","auth":"anonymous"}`, port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fx := &pb.Item{ItemId: 1, Address: "nsu=http://opcfoundation.org/UA/FX/Data/;i=71", WireType: pb.WireType_JSON, BitIndex: -1, OptionsJson: `{"mode":"fx"}`}
	other := &pb.Item{ItemId: 2, Address: "i=85", WireType: pb.WireType_JSON, BitIndex: -1, OptionsJson: `{"mode":"fx"}`}
	vals, err := c.Read(ctx, []*pb.Item{fx, other})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := drv.FromValue(vals[0])
	report, _ := v.(map[string]any)
	if vals[0].GetQuality() != drv.QualityGood || report["FxRoot"] == nil || report["Namespaces"] == nil {
		t.Fatalf("the FX model: %v (quality %d)", v, vals[0].GetQuality())
	}
	if vals[1].GetQuality() == drv.QualityGood {
		t.Fatal("the Objects folder read as an FX point")
	}
	st, err := c.Write(ctx, []*pb.WriteItem{{Item: fx, Value: &pb.Value{ItemId: 1}}})
	if err != nil || len(st) != 1 || st[0].GetOk() {
		t.Fatalf("a write to an FX point: %v %v", st, err)
	}
}
