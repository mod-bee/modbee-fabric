// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// tap stands before the controller: it notes the reads and writes that pass, and can hold each back a while.
type tap struct {
	mu    sync.Mutex
	jobs  []string
	slow  time.Duration
	taken int
}

func (p *tap) pass(from, to net.Conn) {
	defer to.Close()
	for {
		head := make([]byte, 4)
		if _, err := io.ReadFull(from, head); err != nil {
			return
		}
		f := append(head, make([]byte, int(head[2])<<8+int(head[3])-4)...)
		if _, err := io.ReadFull(from, f[4:]); err != nil {
			return
		}
		p.mu.Lock()
		slow := time.Duration(0)
		if len(f) > 22 && f[7] == 0x32 && f[8] == 1 && (f[17] == 4 || f[17] == 5) {
			size := "bytes"
			if f[22] == 1 {
				size = "a bit"
			}
			p.jobs = append(p.jobs, map[byte]string{4: "read ", 5: "write "}[f[17]]+size)
			slow = p.slow
		}
		p.mu.Unlock()
		time.Sleep(slow)
		if _, err := to.Write(f); err != nil {
			return
		}
	}
}

func (p *tap) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs
	p.jobs = nil
	return j
}

// behindTap: a controller behind a tap, and where the tap is.
func behindTap(t *testing.T) (*tap, net.Addr) {
	t.Helper()
	_, plc := startServer(t, 240)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	p := &tap{}
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", plc.String())
			if err != nil {
				_ = a.Close()
				return
			}
			p.mu.Lock()
			p.taken++
			p.mu.Unlock()
			go p.pass(a, b)
			go func() { _, _ = io.Copy(a, b); _ = a.Close() }()
		}
	}()
	return p, ln.Addr()
}

// tapped: a connection through the driver host, as the gateway has one, to a controller behind a tap.
func tapped(t *testing.T) (*drv.Host, *tap) {
	t.Helper()
	p, addr := behindTap(t)
	h := drv.NewHost("s7", "test", New())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	up := &links{ctx: ctx, ch: make(chan *pb.LinkEvent, 16)}
	go func() {
		_ = h.Open(&pb.ConnectionSpec{ConnectionId: "plc1", Type: New().Info().GetType(), ConfigJson: configOf(addr)}, up)
	}()
	for deadline := time.After(5 * time.Second); ; {
		select {
		case ev := <-up.ch:
			if ev.GetState() == pb.LinkState_UP {
				p.seen()
				return h, p
			}
		case <-deadline:
			t.Fatal("the connection did not come up")
		}
	}
}

type links struct {
	ctx context.Context
	ch  chan *pb.LinkEvent
}

func (l *links) Context() context.Context { return l.ctx }
func (l *links) Send(e *pb.LinkEvent) error {
	select {
	case l.ch <- e:
	default:
	}
	return nil
}

func value(t *testing.T, h *drv.Host, x *pb.Item) any {
	t.Helper()
	res, err := h.Read(context.Background(), &pb.ReadBatch{ConnectionId: "plc1", Items: []*pb.Item{x}, TimeoutMs: 5000})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := drv.FromValue(res.GetValues()[0])
	return v
}

func put(ctx context.Context, h *drv.Host, x *pb.Item, v any, alone bool) error {
	w := &pb.WriteItem{Item: x, Value: drv.ToValue(x.GetItemId(), v, 0), Alone: alone}
	res, err := h.Write(ctx, &pb.WriteBatch{ConnectionId: "plc1", Items: []*pb.WriteItem{w}, TimeoutMs: 5000})
	if err == nil && !res.GetItems()[0].GetOk() {
		err = fmt.Errorf("%s", res.GetItems()[0].GetError())
	}
	return err
}

// Every bit of an integer, and of a byte named by a bit address, goes to the controller as one bit: never read before,
// never with the bits beside it.
func TestABitOfAWordIsWrittenAlone(t *testing.T) {
	h, p := tapped(t)
	ctx := context.Background()
	for _, c := range []struct {
		addr string
		wire pb.WireType
		bits int32
	}{{"%DB1.DBW20", pb.WireType_INT16, 16}, {"%DB1.DBD24", pb.WireType_UINT32, 32}, {"%MW4", pb.WireType_INT16, 16}} {
		whole := it(1, c.addr, map[bool]pb.WireType{true: pb.WireType_UINT32, false: pb.WireType_UINT16}[c.bits == 32])
		for n := range c.bits {
			if err := put(ctx, h, whole, uint64(0), false); err != nil {
				t.Fatal(err)
			}
			p.seen()
			bit := it(2, c.addr, c.wire)
			bit.BitIndex = n
			if err := put(ctx, h, bit, true, true); err != nil {
				t.Fatalf("%s bit %d: %v", c.addr, n, err)
			}
			if j := p.seen(); !reflect.DeepEqual(j, []string{"write a bit"}) {
				t.Fatalf("%s bit %d: the controller was asked %v", c.addr, n, j)
			}
			if v := value(t, h, whole); fmt.Sprint(v) != fmt.Sprint(uint64(1)<<n) {
				t.Fatalf("%s bit %d: the word is %v", c.addr, n, v)
			}
		}
	}
	p.seen()
	if err := put(ctx, h, it(3, "%DB1.DBX30.5", pb.WireType_BOOL), true, true); err != nil {
		t.Fatal(err)
	}
	if j := p.seen(); !reflect.DeepEqual(j, []string{"write a bit"}) {
		t.Fatalf("%%DB1.DBX30.5: the controller was asked %v", j)
	}
}

// A write called off while it waits for the controller never reaches it, and the connection stays.
func TestAWaitingWriteThatIsCalledOffIsNeverSent(t *testing.T) {
	h, p := tapped(t)
	p.mu.Lock()
	p.slow = 400 * time.Millisecond
	p.mu.Unlock()
	word := it(1, "%DB1.DBW50", pb.WireType_INT16)
	bit := it(2, "%DB1.DBW50", pb.WireType_INT16)
	bit.BitIndex = 2
	busy := make(chan struct{})
	go func() {
		defer close(busy)
		_, _ = h.Read(context.Background(), &pb.ReadBatch{ConnectionId: "plc1", Items: []*pb.Item{it(9, "%DB1.DBW0", pb.WireType_INT16)}, TimeoutMs: 5000})
	}()
	time.Sleep(100 * time.Millisecond)
	for _, w := range []struct {
		it *pb.Item
		v  any
	}{{word, int64(7)}, {bit, true}} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- put(ctx, h, w.it, w.v, false) }()
		time.Sleep(50 * time.Millisecond)
		cancel()
		if _, err := h.Settle(context.Background(), &pb.ConnectionRef{ConnectionId: "plc1"}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a write that was called off went")
			}
		case <-time.After(20 * time.Millisecond):
			t.Fatal("Settle answered with the write still under way")
		}
	}
	<-busy
	time.Sleep(500 * time.Millisecond)
	if j := p.seen(); !reflect.DeepEqual(j, []string{"read bytes"}) {
		t.Fatalf("the controller was asked %v", j)
	}
	p.mu.Lock()
	taken := p.taken
	p.mu.Unlock()
	if v := value(t, h, word); fmt.Sprint(v) != "0" || taken != 1 {
		t.Fatalf("the word is %v, on %d connections", v, taken)
	}
	// Called off once it has left, it may still act: it is under way until its time is up.
	ctx, cancel := context.WithCancel(context.Background())
	began := time.Now()
	go func() {
		w := &pb.WriteItem{Item: word, Value: drv.ToValue(1, int64(8), 0)}
		_, _ = h.Write(ctx, &pb.WriteBatch{ConnectionId: "plc1", Items: []*pb.WriteItem{w}, TimeoutMs: 700})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if _, err := h.Settle(context.Background(), &pb.ConnectionRef{ConnectionId: "plc1"}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < 650*time.Millisecond || took > 900*time.Millisecond {
		t.Fatalf("a write called off on its way was over after %s", took)
	}
}

// dialled: a connection of its own to a controller behind a tap, that holds each read and write back a while.
func dialled(t *testing.T, slow time.Duration) (drv.Conn, *tap) {
	t.Helper()
	p, addr := behindTap(t)
	c, err := New().Dial(context.Background(), configOf(addr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	p.seen()
	p.mu.Lock()
	p.slow = slow
	p.mu.Unlock()
	return c, p
}

// oneWent: a request of several writes of which the first ones went out is not told as one that was never sent, and each
// write has its own answer: want of them done, the others called off.
func oneWent(t *testing.T, out []*pb.WriteStatus, err error, want int) {
	t.Helper()
	if err != nil {
		t.Fatalf("the request has one answer for all (%T: %v), never sent: %v", err, err, reflect.TypeOf(err) == reflect.TypeOf(drv.NeverSent(err)))
	}
	for i, s := range out {
		if s.GetOk() != (i < want) || !s.GetOk() && !strings.Contains(s.GetError(), context.Canceled.Error()) {
			t.Fatalf("write %d of %d, of which %d went: %v", i+1, len(out), want, s)
		}
	}
}

// A bit and a word in one request, called off while the word waits for its turn behind a read.
func TestAWriteCalledOffAfterOneThatWentIsNotNeverSent(t *testing.T) {
	c, p := dialled(t, 200*time.Millisecond)
	bit := it(1, "%DB1.DBX50.2", pb.WireType_BOOL)
	word := it(2, "%DB1.DBW60", pb.WireType_INT16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(100 * time.Millisecond) // the bit is on its way
		go func() { _, _ = c.Read(context.Background(), []*pb.Item{it(9, "%DB1.DBW0", pb.WireType_INT16)}) }()
		time.Sleep(200 * time.Millisecond) // the read is on its way
		cancel()
	}()
	out, err := c.Write(ctx, []*pb.WriteItem{
		{Item: bit, Value: drv.ToValue(1, true, 0)}, {Item: word, Value: drv.ToValue(2, int64(7), 0)},
	})
	if j := p.seen(); !reflect.DeepEqual(j, []string{"write a bit", "read bytes"}) {
		t.Fatalf("the controller was asked %v", j)
	}
	oneWent(t, out, err, 1)
}

// overOnce is a context that is over from the moment its condition holds: it ends between two telegrams, not in one.
type overOnce struct {
	context.Context
	holds func() bool
}

func (c overOnce) Err() error {
	if c.holds() {
		return context.Canceled
	}
	return nil
}

// More writes in one request than one telegram takes, called off after the first telegram: those in it are done.
func TestABatchCalledOffBetweenItsTelegramsAnswersEachWrite(t *testing.T) {
	c, p := dialled(t, 0)
	var items []*pb.WriteItem
	for n := range uint32(40) {
		items = append(items, &pb.WriteItem{Item: it(n+1, fmt.Sprintf("%%DB1.DBW%d", 4*n), pb.WireType_INT16), Value: drv.ToValue(n+1, int64(n+1), 0)})
	}
	out, err := c.Write(overOnce{context.Background(), func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.jobs) > 0
	}}, items)
	if j := p.seen(); !reflect.DeepEqual(j, []string{"write bytes"}) {
		t.Fatalf("the controller was asked %v", j)
	}
	went := 0
	for _, w := range items {
		res, err := c.Read(context.Background(), []*pb.Item{w.GetItem()})
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := drv.FromValue(res[0]); fmt.Sprint(v) != "0" {
			went++
		}
	}
	if went == 0 || went == len(items) {
		t.Fatalf("%d of %d writes reached the controller", went, len(items))
	}
	oneWent(t, out, err, went)
}
