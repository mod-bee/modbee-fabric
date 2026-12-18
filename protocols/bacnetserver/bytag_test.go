package bacnetserver

import (
	"fmt"
	"testing"

	"github.com/otfabric/go-bacnet"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// A tag served as two objects: a value of it reaches both.
func TestATagServedTwiceShowsInBoth(t *testing.T) {
	cfg := plant()
	cfg.Points = append(cfg.Points, Point{TagID: "temp", Path: "AHU 1/temp again", DataType: "float", ObjectType: "analog-input", Instance: 5, Units: 62})
	r := newRig(t, cfg)
	r.srv.SetValues([]northbound.Value{{ID: "temp", V: 23.5, Q: 192}})
	again := oid(bacnet.ObjectTypeAnalogInput, 5)
	for _, o := range []bacnet.ObjectIdentifier{temp, again} {
		if got := r.read(t, o, bacnet.PropertyPresentValue); got.Real != 23.5 {
			t.Errorf("%v: present value %+v, want 23.5", o, got)
		}
	}
}

// BenchmarkSetValues is one tag's change among two thousand served.
func BenchmarkSetValues(b *testing.B) {
	cfg := plant()
	cfg.Points = nil
	for i := range 2000 {
		cfg.Points = append(cfg.Points, Point{TagID: fmt.Sprint("t", i), Path: fmt.Sprint("p", i), DataType: "float", ObjectType: "analog-value", Instance: uint32(i + 1)})
	}
	r := newRig(b, cfg)
	vals := []northbound.Value{{ID: "t7", Q: 192}}
	b.ResetTimer()
	for i := range b.N {
		vals[0].V = float64(i)
		r.srv.SetValues(vals)
	}
}
