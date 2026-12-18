package modbus

import (
	"context"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Each value is stamped when the answer that held it came, not when the whole read ended.
func TestAValueHasItsAnswersTime(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	d.mu.Lock()
	d.slow = 150 * time.Millisecond
	d.mu.Unlock()
	c := dialTo(t, TCP(), hostPort(addr))
	began := time.Now().UnixMilli()
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "holding-register:1", pb.WireType_UINT16), item(2, "holding-register:500", pb.WireType_UINT16)})
	if err != nil {
		t.Fatal(err)
	}
	if r := d.requests(); len(r) != 2 {
		t.Fatalf("requests %v, want two", r)
	}
	a, b := vals[0].GetSourceTsMs(), vals[1].GetSourceTsMs()
	if a < began+100 || b-a < 100 {
		t.Fatalf("stamped %d and %d ms after the read began, want about 150 and 300", a-began, b-began)
	}
}
