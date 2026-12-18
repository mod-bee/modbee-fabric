package snmp

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A read ends with the host's context, not after the client's own timeout and retries.
func TestAReadEndsWithItsContext(t *testing.T) {
	silent, err := net.ListenPacket("udp", "127.0.0.1:0") // an agent that never answers
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	g := &gosnmp.GoSNMP{Target: "127.0.0.1", Port: uint16(silent.LocalAddr().(*net.UDPAddr).Port), Community: "public",
		Version: gosnmp.Version2c, Timeout: 5 * time.Second, Retries: 2, Context: context.Background()}
	if err := g.Connect(); err != nil {
		t.Fatal(err)
	}
	c := &conn{g: g}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, _ = c.Read(ctx, []*pb.Item{{ItemId: 1, Address: "1.3.6.1.2.1.1.5.0", WireType: pb.WireType_STRING}})
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("the read took %v with a context of 200 ms", d)
	}
}
