// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"context"
	"encoding/binary"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

func item(id uint32, address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: w, BitIndex: -1}
}

func TestAddressesAreCanopenPoints(t *testing.T) {
	for in, want := range map[string]string{
		"SDO:5:0x1018/1:UNSIGNED32":     "SDO:5:0x1018/1:UNSIGNED32",
		" SDO:5:4120/0x01:UNSIGNED32 ":  "SDO:5:0x1018/1:UNSIGNED32",
		"SDO:5/6:0x2000/0:INTEGER16":    "SDO:5/6:0x2000/0:INTEGER16",
		"SDO:5/5:0x2000/0:INTEGER16":    "SDO:5:0x2000/0:INTEGER16",
		"SDO:127:0xffff/255:REAL64":     "SDO:127:0xFFFF/255:REAL64",
		"TRANSMIT_PDO_1:5:UNSIGNED16":   "TRANSMIT_PDO_1:5:UNSIGNED16",
		"RECEIVE_PDO_4:5:UNSIGNED16[2]": "RECEIVE_PDO_4:5:UNSIGNED16[2]",
		"HEARTBEAT":                     "HEARTBEAT",
		"HEARTBEAT:0":                   "HEARTBEAT",
		"NMT:12":                        "NMT:12",
	} {
		w := pb.WireType_UINT32
		switch {
		case strings.Contains(in, "REAL64"):
			w = pb.WireType_FLOAT64
		case strings.HasPrefix(in, "HEARTBEAT") || strings.HasPrefix(in, "NMT"):
			w = pb.WireType_JSON
		}
		got, err := (Protocol{}).Validate(item(1, in, w))
		if err != nil || got != want {
			t.Errorf("%q: %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, in := range []string{
		"SDO:0:0x1018/1:UNSIGNED32", "SDO:128:0x1018/1:UNSIGNED32", "SDO:5:0x10000/1:UNSIGNED32", "SDO:5:0x1018/256:UNSIGNED8",
		"SDO:5:0x1018/1:unsigned32", "SDO:5:0x1018:UNSIGNED32",
		"PDO:5:UNSIGNED8", "NMT:128", "HEARTBEAT:", "SDO:5:0x1018/1:UNSIGNED32[0]", "SDO:5:0x1018/1:UNSIGNED32[10]", "0x185:0",
	} {
		if _, err := tagOf(item(1, in, pb.WireType_UINT32)); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
	// What the wire type cannot be for the data.
	for _, it := range []*pb.Item{
		item(1, "SDO:5:0x1008/0:VISIBLE_STRING", pb.WireType_UINT8),
		item(1, "SDO:5:0x2000/0:INTEGER16", pb.WireType_STRING),
		item(1, "SDO:5:0x2000/0:RECORD", pb.WireType_UINT8),
		item(1, "HEARTBEAT:5", pb.WireType_FLOAT32),
		{Address: "SDO:5:0x2000/0:INTEGER16[2]", WireType: pb.WireType_INT16, Count: 3, BitIndex: -1},
	} {
		if _, err := tagOf(it); err == nil {
			t.Errorf("%s as %s was accepted", it.Address, it.WireType)
		}
	}
	// A count is the address's [n].
	if a, err := (Protocol{}).Validate(&pb.Item{Address: "TRANSMIT_PDO_2:5:INTEGER16", WireType: pb.WireType_INT16, Count: 3, BitIndex: -1}); err != nil || a != "TRANSMIT_PDO_2:5:INTEGER16[3]" {
		t.Errorf("count: %q, %v", a, err)
	}
}

func TestTheConfigSaysWhatIsWrong(t *testing.T) {
	for _, bag := range []string{`{}`, `{"interface":"can 0"}`, `{"interface":"vcan0","nodeId":128}`, `{"interface":"vcan0","heartbeat":true}`, `{"interface":"vcan0","staleMs":-1}`} {
		if _, err := (Protocol{}).Dial(context.Background(), bag); err == nil {
			t.Errorf("%s was accepted", bag)
		}
	}
}

// node is a CANopen node on the virtual bus, from CiA 301 alone (7.2.4.3 SDO, 7.2.8.3.2 heartbeat): it answers SDO
// expedited and segmented uploads and downloads over its object dictionary and aborts what it cannot do.
type node struct {
	t        *testing.T
	id       uint16
	endpoint *virtual.Port

	mu       sync.Mutex
	od       map[[2]int][]byte
	readOnly map[[2]int]bool
	upload   []byte
	toggle   byte
	download *[3]int // index, sub, size
	got      []byte
	heard    chan [2]any // frames that were not SDO requests: {cobId, data}
}

func newNode(t *testing.T, vb *virtual.Bus, id uint16) *node {
	ep, err := vb.Open()
	if err != nil {
		t.Fatal(err)
	}
	n := &node{t: t, id: id, endpoint: ep, od: map[[2]int][]byte{}, readOnly: map[[2]int]bool{}, heard: make(chan [2]any, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { n.serve(ctx) })
	t.Cleanup(func() { cancel(); wg.Wait(); _ = ep.Close() })
	return n
}

func (n *node) send(cobID uint16, data ...byte) {
	f, err := canbus.NewStandard(canbus.ID(cobID), data)
	if err != nil {
		n.t.Fatal(err)
	}
	if err := n.endpoint.Send(context.Background(), &f); err != nil {
		n.t.Error(err)
	}
}

func (n *node) serve(ctx context.Context) {
	for ctx.Err() == nil {
		var f canbus.Frame
		if err := n.endpoint.Receive(ctx, &f); err != nil {
			continue
		}
		cob, data := uint16(f.ID), f.Data[:f.Len]
		if cob == 0x600+n.id && len(data) == 8 {
			n.sdo(data)
			continue
		}
		n.heard <- [2]any{cob, append([]byte(nil), data...)}
	}
}

func (n *node) answer(b [8]byte) { n.send(0x580+n.id, b[:]...) }

func (n *node) abort(k [2]int, code uint32) {
	b := [8]byte{0x80, byte(k[0]), byte(k[0] >> 8), byte(k[1])}
	binary.LittleEndian.PutUint32(b[4:], code)
	n.answer(b)
}

func (n *node) sdo(r []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := [2]int{int(binary.LittleEndian.Uint16(r[1:])), int(r[3])}
	switch r[0] >> 5 {
	case 2: // initiate upload
		data, ok := n.od[k]
		if !ok {
			n.abort(k, 0x06020000)
			return
		}
		b := [8]byte{0, r[1], r[2], r[3]}
		if len(data) <= 4 {
			b[0] = 0x43 | byte(4-len(data))<<2
			copy(b[4:], data)
		} else {
			b[0] = 0x41
			binary.LittleEndian.PutUint32(b[4:], uint32(len(data)))
			n.upload, n.toggle = data, 0
		}
		n.answer(b)
	case 3: // upload segment
		seg := n.upload[:min(7, len(n.upload))]
		n.upload = n.upload[len(seg):]
		b := [8]byte{n.toggle<<4 | byte(7-len(seg))<<1}
		if len(n.upload) == 0 {
			b[0] |= 1
		}
		copy(b[1:], seg)
		n.toggle ^= 1
		n.answer(b)
	case 1: // initiate download
		if n.readOnly[k] {
			n.abort(k, 0x06010002)
			return
		}
		if r[0]&0x02 != 0 {
			n.od[k] = append([]byte(nil), r[4:8-int(r[0]>>2&3)]...)
		} else {
			n.download, n.got = &[3]int{k[0], k[1], int(binary.LittleEndian.Uint32(r[4:]))}, nil
		}
		n.answer([8]byte{0x60, r[1], r[2], r[3]})
	case 0: // download segment
		n.got = append(n.got, r[1:8-int(r[0]>>1&7)]...)
		n.answer([8]byte{0x20 | r[0]&0x10})
		if r[0]&1 == 1 && n.download != nil {
			n.od[[2]int{n.download[0], n.download[1]}] = n.got
			n.download = nil
		}
	}
}

func rig(t *testing.T, name string) (*conn, *node) {
	t.Helper()
	vb := virtual.New(virtual.Config{Name: name})
	t.Cleanup(func() { _ = vb.Close() })
	saved := canlink.Transports
	canlink.Transports.SocketCAN = func(string, string) (canbus.Transport, error) { return vb.Open() }
	canlink.Transports.Up = func(string) error { return nil }
	t.Cleanup(func() { canlink.Transports = saved })
	n := newNode(t, vb, 5)
	n.od[[2]int{0x1018, 1}] = []byte{0xD2, 0x04, 0, 0}
	n.od[[2]int{0x1008, 0}] = []byte("ModBee CANopen test node")
	n.od[[2]int{0x2000, 0}] = []byte{0x2E, 0xFB}
	n.od[[2]int{0x2001, 0}] = binary.LittleEndian.AppendUint32(nil, math.Float32bits(12.5))
	n.readOnly[[2]int{0x1018, 1}] = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, `{"interface":"`+name+`","timeoutMs":500,"nodeId":100}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn), n
}

func read(t *testing.T, c *conn, items ...*pb.Item) []any {
	t.Helper()
	vals, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]any, len(vals))
	for i, v := range vals {
		if v.GetQuality() != drv.QualityGood {
			out[i] = v.GetQuality()
			continue
		}
		out[i], _ = drv.FromValue(v)
	}
	return out
}

func TestSdoPointsAreReadAndWritten(t *testing.T) {
	c, _ := rig(t, "canopen-sdo")
	got := read(t, c,
		item(1, "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32),
		item(2, "SDO:5:0x1008/0:VISIBLE_STRING", pb.WireType_STRING),
		item(3, "SDO:5:0x2000/0:INTEGER16", pb.WireType_INT16),
		item(4, "SDO:5:0x2001/0:REAL32", pb.WireType_FLOAT32),
		item(5, "SDO:5:0x2002/0:UNSIGNED8", pb.WireType_UINT8), // no such object: abort 0x06020000
	)
	want := []any{uint64(1234), "ModBee CANopen test node", int64(-1234), 12.5, uint32(drv.QualityBad)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read %v, want %v", got, want)
	}

	text := "written in segments, seven bytes each"
	st, err := c.Write(context.Background(), []*pb.WriteItem{
		{Item: item(1, "SDO:5:0x2000/0:INTEGER16", pb.WireType_INT16), Value: drv.ToValue(1, int64(-300), 0)},
		{Item: item(2, "SDO:5:0x1008/0:VISIBLE_STRING", pb.WireType_STRING), Value: drv.ToValue(2, text, 0)},
		{Item: item(3, "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32), Value: drv.ToValue(3, uint64(1), 0)}, // read-only
		{Item: item(4, "HEARTBEAT:5", pb.WireType_JSON), Value: drv.ToValue(4, map[string]any{"state": 5}, 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !st[0].Ok || !st[1].Ok || st[2].Ok || st[3].Ok {
		t.Fatalf("write statuses %v", st)
	}
	if got := read(t, c, item(1, "SDO:5:0x2000/0:INTEGER16", pb.WireType_INT16), item(2, "SDO:5:0x1008/0:VISIBLE_STRING", pb.WireType_STRING)); !reflect.DeepEqual(got, []any{int64(-300), text}) {
		t.Fatalf("read back %v", got)
	}
}

// A node that does not answer is that point's bad quality; the connection (the bus) stays.
func TestASilentNodeIsABadPointNotADeadLink(t *testing.T) {
	c, _ := rig(t, "canopen-silent")
	got := read(t, c, item(1, "SDO:9:0x1018/1:UNSIGNED32", pb.WireType_UINT32), item(2, "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32))
	if !reflect.DeepEqual(got, []any{uint32(drv.QualityBad), uint64(1234)}) {
		t.Fatalf("read %v", got)
	}
}

func TestPdoHeartbeatAndNmtFollowTheBus(t *testing.T) {
	c, n := rig(t, "canopen-events")
	stopSending := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			n.send(0x185, 0x34, 0x12, 0x2E, 0xFB) // TPDO1: 0x1234, -1234
			n.send(0x705, 0x05)                   // heartbeat: OPERATIONAL
			select {
			case <-stopSending:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	defer func() { close(stopSending); wg.Wait() }()

	got := read(t, c,
		item(1, "TRANSMIT_PDO_1:5:UNSIGNED16", pb.WireType_UINT16),
		item(2, "TRANSMIT_PDO_1:5:INTEGER16[2]", pb.WireType_INT16),
		item(3, "HEARTBEAT:5", pb.WireType_JSON),
		item(4, "HEARTBEAT:5", pb.WireType_STRING),
		item(5, "HEARTBEAT", pb.WireType_UINT8),
	)
	want := []any{uint64(0x1234), []any{float64(0x1234), float64(-1234)}, map[string]any{"state": float64(5), "node": float64(5)}, "OPERATIONAL", uint64(5)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read %v, want %v", got, want)
	}

	// Subscriptions: an event point as the bus carries it, an SDO point polled.
	vals := make(chan *pb.Value, 64)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{
		item(1, "TRANSMIT_PDO_1:5:UNSIGNED16", pb.WireType_UINT16),
		item(2, "SDO:5:0x2000/0:INTEGER16", pb.WireType_INT16),
	}, 50, func(v []*pb.Value) {
		for _, x := range v {
			vals <- x
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint32]any{}
	for deadline := time.After(3 * time.Second); len(seen) < 2; {
		select {
		case v := <-vals:
			seen[v.GetItemId()], _ = drv.FromValue(v)
		case <-deadline:
			t.Fatalf("subscription saw %v", seen)
		}
	}
	stop()
	if !reflect.DeepEqual(seen, map[uint32]any{1: uint64(0x1234), 2: int64(-1234)}) {
		t.Fatalf("subscription saw %v", seen)
	}

	// Writing an RPDO sends it; an NMT command goes to COB-ID 0; both read back as sent.
	st, err := c.Write(context.Background(), []*pb.WriteItem{
		{Item: item(1, "RECEIVE_PDO_1:5:UNSIGNED16", pb.WireType_UINT16), Value: drv.ToValue(1, uint64(4242), 0)},
		{Item: item(2, "NMT:5", pb.WireType_STRING), Value: drv.ToValue(2, "stop", 0)},
	})
	if err != nil || !st[0].Ok || !st[1].Ok {
		t.Fatalf("write %v, %v", st, err)
	}
	frames := map[uint16][]byte{}
	for deadline := time.After(2 * time.Second); len(frames) < 2; {
		select {
		case f := <-n.heard:
			frames[f[0].(uint16)] = f[1].([]byte)
		case <-deadline:
			t.Fatalf("the node heard %v", frames)
		}
	}
	if !reflect.DeepEqual(frames, map[uint16][]byte{0x205: {0x92, 0x10}, 0x000: {0x02, 0x05}}) {
		t.Fatalf("the node heard %v", frames)
	}
	if got := read(t, c, item(1, "RECEIVE_PDO_1:5:UNSIGNED16", pb.WireType_UINT16), item(2, "NMT:5", pb.WireType_STRING)); !reflect.DeepEqual(got, []any{uint64(4242), "STOP"}) {
		t.Fatalf("read back %v", got)
	}
}

// A PDO maps several objects: a point names the byte (and a BOOLEAN the bit) its value starts at.
func TestPositionedPdoPoints(t *testing.T) {
	for in, want := range map[string]string{
		"TRANSMIT_PDO_1:5:2:INTEGER16": "TRANSMIT_PDO_1:5:2:INTEGER16",
		"TRANSMIT_PDO_1:5:4.3:BOOLEAN": "TRANSMIT_PDO_1:5:4.3:BOOLEAN",
		"TRANSMIT_PDO_1:5:4.0:BOOLEAN": "TRANSMIT_PDO_1:5:4:BOOLEAN",
		"RECEIVE_PDO_1:5:0:UNSIGNED8":  "RECEIVE_PDO_1:5:0:UNSIGNED8",
	} {
		w := pb.WireType_INT32
		if strings.Contains(in, "BOOLEAN") {
			w = pb.WireType_BOOL
		}
		if got, err := (Protocol{}).Validate(item(1, in, w)); err != nil || got != want {
			t.Errorf("%q: %q, %v (want %q)", in, got, err, want)
		}
	}
	// [n] from a byte: the pattern cannot count, the driver does (a CANopen FD PDO's 64 bytes).
	if _, err := tagOf(item(1, "TRANSMIT_PDO_1:5:60:INTEGER16[3]", pb.WireType_INT16)); err == nil {
		t.Error("three INTEGER16 from byte 60 were accepted")
	}

	c, n := rig(t, "canopen-pos")
	stopSending := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			n.send(0x185, 0x34, 0x12, 0x2E, 0xFB, 0xA5, 0x60, 0x79, 0xFE) // 0x1234, -1234, 0xA5, INTEGER24 -100000
			select {
			case <-stopSending:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	got := read(t, c,
		item(1, "TRANSMIT_PDO_1:5:2:INTEGER16", pb.WireType_INT16),
		item(2, "TRANSMIT_PDO_1:5:4:UNSIGNED8", pb.WireType_UINT8),
		item(3, "TRANSMIT_PDO_1:5:4.2:BOOLEAN", pb.WireType_BOOL),
		item(4, "TRANSMIT_PDO_1:5:4.1:BOOLEAN", pb.WireType_BOOL),
		item(5, "TRANSMIT_PDO_1:5:5:INTEGER24", pb.WireType_INT32),
	)
	close(stopSending)
	wg.Wait()
	if want := []any{int64(-1234), uint64(0xA5), true, false, int64(-100000)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("read %v, want %v", got, want)
	}
	// A PDO too short for a point: the point reads bad, never its last value.
	_ = read(t, c, item(1, "TRANSMIT_PDO_1:5:UNSIGNED16", pb.WireType_UINT16)) // followed from now on
	n.send(0x185, 0x34, 0x12)
	waitBad := time.Now().Add(2 * time.Second)
	for read(t, c, item(2, "TRANSMIT_PDO_1:5:4:UNSIGNED8", pb.WireType_UINT8))[0] != uint32(drv.QualityBad) {
		if time.Now().After(waitBad) {
			t.Fatal("byte 4 of a two-byte PDO still reads a value")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := read(t, c, item(1, "TRANSMIT_PDO_1:5:UNSIGNED16", pb.WireType_UINT16))[0]; got != uint64(0x1234) {
		t.Fatalf("bytes 0-1 of the short PDO read %v", got)
	}
	// Past a classical PDO's 8 bytes: not written.
	if st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "RECEIVE_PDO_1:5:4:INTEGER16[3]", pb.WireType_INT16),
		Value: drv.ToValue(1, []any{1.0, 2.0, 3.0}, 0)}}); st[0].Ok || !strings.Contains(st[0].Error, "8 bytes") {
		t.Fatalf("three INTEGER16 from byte 4 of a classical PDO: %v", st)
	}

	// A PDO carries all its values: one that may not take the others with it is not sent.
	if st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "RECEIVE_PDO_1:5:2:UNSIGNED8", pb.WireType_UINT8), Value: drv.ToValue(1, uint64(9), 0), Alone: true}}); st[0].GetCause().GetCode() != drv.CauseShared {
		t.Fatalf("written alone: %v", st)
	}

	// A positioned write changes only its own bytes (bits) of the PDO.
	for _, step := range []struct {
		address string
		w       pb.WireType
		x       any
		want    []byte
	}{
		{"RECEIVE_PDO_1:5:2:UNSIGNED8", pb.WireType_UINT8, uint64(7), []byte{0, 0, 7}},
		{"RECEIVE_PDO_1:5:0:UNSIGNED16", pb.WireType_UINT16, uint64(0x1234), []byte{0x34, 0x12, 7}},
		{"RECEIVE_PDO_1:5:2.7:BOOLEAN", pb.WireType_BOOL, true, []byte{0x34, 0x12, 0x87}},
	} {
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, step.address, step.w), Value: drv.ToValue(1, step.x, 0)}})
		if err != nil || !st[0].Ok {
			t.Fatalf("%s: %v, %v", step.address, st, err)
		}
		select {
		case f := <-n.heard:
			if f[0].(uint16) != 0x205 || !reflect.DeepEqual(f[1].([]byte), step.want) {
				t.Fatalf("%s sent %v", step.address, f)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: nothing came", step.address)
		}
	}
}

// A PDO whose configuration cannot be read when it is subscribed (the node not configured yet, or silent) does not hold
// up the subscription: it is reported bad at once and followed once it can be, here after the node's boot-up.
func TestAPdoNotYetReadableIsBadThenFollowed(t *testing.T) {
	c, n := rig(t, "canopen-later")
	vals := make(chan *pb.Value, 64)
	begun := time.Now()
	stop, err := c.Subscribe(context.Background(), []*pb.Item{
		item(1, "TRANSMIT_PDO_5:5:UNSIGNED16", pb.WireType_UINT16), // node 5 has no 0x1804 yet
		item(2, "TRANSMIT_PDO_5:9:UNSIGNED16", pb.WireType_UINT16), // node 9 is silent: its SDO times out (500 ms)
	}, 50, func(v []*pb.Value) {
		for _, x := range v {
			vals <- x
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if d := time.Since(begun); d > 200*time.Millisecond {
		t.Fatalf("Subscribe took %v: it waited for the PDO configurations", d)
	}
	next := func(id uint32, what string) *pb.Value {
		t.Helper()
		for deadline := time.After(3 * time.Second); ; {
			select {
			case v := <-vals:
				if v.GetItemId() == id {
					return v
				}
			case <-deadline:
				t.Fatalf("no report of item %d (%s)", id, what)
			}
		}
	}
	if v := next(1, "bad"); v.GetQuality() != drv.QualityBad {
		t.Fatalf("first report %v, want bad", v)
	}

	n.mu.Lock()
	n.od[[2]int{0x1804, 1}] = []byte{0x95, 0x01, 0, 0} // COB-ID 0x195
	n.od[[2]int{0x1804, 2}] = []byte{0xFF}
	n.od[[2]int{0x1A04, 0}] = []byte{1}
	n.od[[2]int{0x1A04, 1}] = []byte{0x10, 0x00, 0x00, 0x20} // 0x2000/0, 16 bits
	n.mu.Unlock()
	n.send(0x705, 0x00) // boot-up
	sent := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			n.send(0x195, 0x34, 0x12)
			select {
			case <-sent:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	defer func() { close(sent); wg.Wait() }()
	for deadline := time.After(800 * time.Millisecond); ; { // before the 1 s retry: the boot-up tried it again
		select {
		case v := <-vals:
			if v.GetItemId() != 1 || v.GetQuality() != drv.QualityGood {
				continue
			}
			if got, _ := drv.FromValue(v); got != uint64(0x1234) {
				t.Fatalf("followed PDO read %v", got)
			}
			return
		case <-deadline:
			t.Fatal("the PDO was not followed after the node's boot-up")
		}
	}
}
