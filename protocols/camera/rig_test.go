// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	testUser     = "viewer"
	testPassword = `s3cret/&"+ü`
)

// TestMain shortens the paces, so that a test waits for what happens and not for its pace.
func TestMain(m *testing.M) {
	pulseHold = 600 * time.Millisecond
	pullPace = 20 * time.Millisecond
	remakeBase, remakeCap = 20*time.Millisecond, 100*time.Millisecond
	beatLeast, beatMost = 100*time.Millisecond, 200*time.Millisecond
	moveFor = time.Second
	os.Exit(m.Run())
}

// rig is a stand-in camera and the settings that reach it.
type rig struct {
	*standin.Camera
	srv *httptest.Server
	p   *Protocol
	cfg map[string]any
}

func newRig(t *testing.T, o standin.Options) *rig {
	t.Helper()
	if o.User == "" && o.SignIn != "none" {
		o.User, o.Password = testUser, testPassword
	}
	c := standin.New(o)
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	return &rig{Camera: c, srv: srv, p: New(), cfg: map[string]any{"host": host, "port": n, "user": o.User, "password": o.Password, "timeoutMs": 2000}}
}

func (r *rig) settings(more ...any) string {
	cfg := map[string]any{}
	for k, v := range r.cfg {
		cfg[k] = v
	}
	for i := 0; i+1 < len(more); i += 2 {
		cfg[more[i].(string)] = more[i+1]
	}
	js, _ := json.Marshal(cfg)
	return string(js)
}

func (r *rig) dial(t *testing.T, more ...any) *conn {
	t.Helper()
	c, err := r.p.Dial(t.Context(), r.settings(more...))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

// refused is a dial that must fail, and its error.
func (r *rig) refused(t *testing.T, more ...any) error {
	t.Helper()
	c, err := r.p.Dial(t.Context(), r.settings(more...))
	if err == nil {
		_ = c.Close()
		t.Fatal("the dial succeeded")
	}
	noSecret(t, err.Error())
	return err
}

func noSecret(t *testing.T, s string) {
	t.Helper()
	for _, p := range []string{testPassword, "s3cret"} {
		if strings.Contains(s, p) {
			t.Errorf("the password is in %q", s)
		}
	}
}

func item1(id uint32, address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: w}
}

func typeOf(address string) pb.WireType {
	a, _ := addressOf(address)
	return a.wireTypes()[0]
}

// read reads one address by its own type.
func read(t *testing.T, c *conn, address string) *pb.Value {
	t.Helper()
	vals, err := c.Read(t.Context(), []*pb.Item{item1(1, address, typeOf(address))})
	if err != nil {
		t.Fatalf("read %s: %v", address, err)
	}
	return vals[0]
}

func write(t *testing.T, c *conn, address string, v any) string {
	t.Helper()
	st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: item1(1, address, typeOf(address)), Value: drv.ToValue(1, v, 0)}})
	if err != nil {
		t.Fatalf("write %s: %v", address, err)
	}
	if st[0].GetOk() != (st[0].GetError() == "") {
		t.Errorf("write %s: ok %v with error %q", address, st[0].GetOk(), st[0].GetError())
	}
	return st[0].GetError()
}

// eventually waits until a condition holds.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if is() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

// watch gathers what a subscription reports, by address.
type watch struct {
	mu   sync.Mutex
	seen map[string][]*pb.Value
}

func subscribe(t *testing.T, c *conn, addresses ...string) *watch {
	t.Helper()
	w := &watch{seen: map[string][]*pb.Value{}}
	var items []*pb.Item
	for i, a := range addresses {
		items = append(items, item1(uint32(i), a, typeOf(a)))
	}
	stop, err := c.Subscribe(t.Context(), items, 200, func(vals []*pb.Value) {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, v := range vals {
			a := addresses[v.GetItemId()]
			if s := w.seen[a]; len(s) == 0 || !drv.SameValue(s[len(s)-1], v) {
				w.seen[a] = append(s, v)
			}
		}
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(stop)
	return w
}

func (w *watch) last(address string) *pb.Value {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.seen[address]
	if len(s) == 0 {
		return nil
	}
	return s[len(s)-1]
}

// is: the address reads this now, in good quality.
func (w *watch) is(address string, want any) func() bool {
	return func() bool {
		v := w.last(address)
		return v.GetQuality() == drv.QualityGood && drv.SameValue(v, drv.ToValue(v.GetItemId(), want, 0))
	}
}

func (w *watch) bad(address string) func() bool {
	return func() bool { v := w.last(address); return v != nil && v.GetQuality() == drv.QualityBad }
}

func browse(t *testing.T, c *conn, from string) map[string]*pb.BrowseNode {
	t.Helper()
	out := map[string]*pb.BrowseNode{}
	if err := c.Browse(t.Context(), &pb.BrowseRequest{From: from}, func(n *pb.BrowseNode) error {
		out[n.GetAddress()] = n
		noSecret(t, n.String())
		if n.GetReadable() || n.GetWritable() {
			if _, err := c.protocolCheck(n); err != nil {
				t.Errorf("browsed %q is no address: %v", n.GetAddress(), err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("browse %q: %v", from, err)
	}
	return out
}

func (*conn) protocolCheck(n *pb.BrowseNode) (string, error) {
	return (&Protocol{}).Validate(&pb.Item{Address: n.GetAddress(), WireType: n.GetWireType()})
}

func short(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}
