// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/client"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	deviceID = "192.0.2.10.1.1"
	aliceID  = "192.0.2.20.1.1"
	bobID    = "192.0.2.21.1.1"
)

var points = []Point{
	{TagID: "speed", Name: "MAIN.fSpeed", Type: "REAL", Writable: true, Comment: "Speed of the pump", Path: "Pump/speed"},
	{TagID: "starts", Name: "MAIN.nStarts", Type: "DINT", Path: "Pump/starts"},
	{TagID: "run", Name: "MAIN.bRun", Type: "BOOL", Writable: true, Path: "Pump/run"},
	{TagID: "word", Name: "MAIN.wState", Type: "WORD", Writable: true, Path: "Pump/state"},
	{TagID: "name", Name: "GVL.sName", Type: "STRING", StringLength: 10, Writable: true, Path: "Pump/name"},
	{TagID: "list", Name: "GVL.aLevels", Type: "INT", Count: 4, Writable: true, Path: "Tank/levels"},
	{TagID: "delay", Name: "GVL.tDelay", Type: "TIME", Writable: true, Path: "Pump/delay"},
}

func q(id string, v any) northbound.Value { return northbound.Value{ID: id, V: v, Q: 192} }

func values() []northbound.Value {
	return []northbound.Value{q("speed", 12.5), q("starts", 42.0), q("run", true), q("word", 258.0), q("name", "north"),
		q("list", []any{1.0, 2.0, 3.0, 4.0}), q("delay", 1500.0)}
}

func config(v int, ps ...Point) Config {
	return Config{Version: v, NetID: deviceID, Name: "Pump station", Points: ps,
		Clients: []Client{{Address: "127.0.0.1", NetID: aliceID}, {Address: "127.0.0.1", NetID: bobID}}}
}

// device is the device behind the server.
type device struct {
	mu    sync.Mutex
	took  []string
	code  adscodec.ReturnCode // a refusal
	back  *northbound.Value   // what it holds after a write
	begun chan string         // told of each write
	hold  chan struct{}       // a write waits for it
	fn    func(id string, v any)
}

func (d *device) Write(ctx context.Context, id string, v any, who string) (*northbound.Value, adscodec.ReturnCode, error) {
	d.mu.Lock()
	begun, hold, fn := d.begun, d.hold, d.fn
	d.mu.Unlock()
	if begun != nil {
		begun <- id
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, adscodec.CodeDeviceError, ctx.Err()
		}
	}
	if fn != nil {
		fn(id, v)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.took = append(d.took, fmt.Sprintf("%s=%v by %s", id, v, who))
	if d.code != adscodec.CodeOK {
		return nil, d.code, errors.New("refused by the device")
	}
	return d.back, adscodec.CodeOK, nil
}

func (d *device) set(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f()
}

func start(t *testing.T, c Config) (*Server, *device, string) {
	t.Helper()
	d := &device{}
	s := New(d, t.Logf)
	if err := s.SetConfig(c); err != nil {
		t.Fatal(err)
	}
	at, err := s.Start(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s, d, at.String()
}

func dial(t *testing.T, at, id string) *client.Client {
	t.Helper()
	c, err := tryDial(t, at, deviceID, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func need[T any](t *testing.T, what string) func(v T, err error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return v
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not within 8 s", what)
		}
	}
}

// tryDial connects as id to a device whose AMS Net ID the client takes to be target.
func tryDial(t *testing.T, at, target, id string) (*client.Client, error) {
	t.Helper()
	me, err := ams.ParseNetID(id)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(t.Context(), at, client.WithLocalAddr(ams.Addr{NetID: me, Port: 32800}))
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, nil
}

func plcOf(c *client.Client) *client.Device {
	id, _ := ams.ParseNetID(deviceID)
	return c.Device(ams.Addr{NetID: id, Port: DefaultAMSPort})
}

func codeOf(err error) adscodec.ReturnCode {
	var code adscodec.ReturnCode
	errors.As(err, &code)
	return code
}

func open(t *testing.T, d *client.Device, name string) *client.Handle {
	t.Helper()
	h, err := d.Open(t.Context(), name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return h
}

// readAny is a variable's value as text, whatever Go type it has.
func readAny(t *testing.T, d *client.Device, name string) string {
	t.Helper()
	v, err := client.Read[any](t.Context(), d, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fmt.Sprint(v)
}

func TestClientsBrowseAndReadTheTags(t *testing.T) {
	s, _, at := start(t, config(1, points...))
	s.SetValues(values())
	d := plcOf(dial(t, at, aliceID))
	for name, want := range map[string]string{
		"MAIN.fSpeed": "12.5", "main.NSTARTS": "42", "MAIN.bRun": "true", "MAIN.wState": "258", "GVL.sName": "north",
		"GVL.aLevels": "[1 2 3 4]", "GVL.aLevels[2]": "3", "GVL.tDelay": "1.5s",
	} {
		if got := readAny(t, d, name); got != want {
			t.Errorf("%s is %s, not %s", name, got, want)
		}
	}
	types, err := d.Types(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]adscodec.Symbol{}
	for _, pattern := range []string{"MAIN.*", "GVL.*"} {
		all, err := types.Find(t.Context(), pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, sym := range all {
			found[sym.Name] = sym
		}
	}
	if sym := found["MAIN.fSpeed"]; sym.Type != "REAL" || sym.Comment != "Speed of the pump" {
		t.Errorf("browsed: %+v", sym)
	}
	if sym := found["GVL.aLevels"]; sym.Type != "ARRAY [0..3] OF INT" {
		t.Errorf("browsed: %+v", sym)
	}
	info, err := d.Info(t.Context())
	if err != nil || info.Name != "Pump station" {
		t.Errorf("the device says %+v, %v", info, err)
	}
	for _, run := range []bool{false, true} {
		s.SetState(run)
		if st, err := d.State(t.Context()); err != nil || st.ADS != stateOf(run).ADS {
			t.Errorf("running %v reads as %+v, %v", run, st, err)
		}
	}
}

func TestAValueThatIsNotGoodIsRefused(t *testing.T) {
	s, _, at := start(t, config(1, points...))
	d := plcOf(dial(t, at, aliceID))
	refused := func(name, why string) {
		t.Helper()
		if v, err := client.Read[any](t.Context(), d, name); codeOf(err) != adscodec.CodeNotReady {
			t.Errorf("%s, %s: %v, %v", name, why, v, err)
		}
	}
	refused("MAIN.fSpeed", "before the first value")
	s.SetValues(values())
	readAny(t, d, "MAIN.fSpeed")
	s.SetValues([]northbound.Value{{ID: "speed", V: 12.5, Q: 0}, q("starts", 1e12), q("name", "longer than ten"), q("list", []any{1.0, 2.0}), {ID: "run", Q: 192}})
	refused("MAIN.fSpeed", "bad")
	refused("MAIN.nStarts", "does not fit")
	refused("GVL.sName", "does not fit")
	refused("GVL.aLevels", "has two values")
	refused("MAIN.bRun", "has none")
	if readAny(t, d, "MAIN.wState") != "258" {
		t.Error("the others are refused too")
	}
	s.SetStale()
	refused("MAIN.wState", "the values stopped")
	s.SetValues([]northbound.Value{q("speed", 13.0)})
	if readAny(t, d, "MAIN.wState") != "258" || readAny(t, d, "MAIN.fSpeed") != "13" {
		t.Error("the values did not come back")
	}
	refused("MAIN.nStarts", "still does not fit")
}

func TestAWriteIsCarriedOutBeforeAnybodyReadsIt(t *testing.T) {
	s, dev, at := start(t, config(1, points...))
	s.SetValues(values())
	alice, bob := plcOf(dial(t, at, aliceID)), plcOf(dial(t, at, bobID))
	seen := make(chan float32, 100)
	v, err := client.Open[float32](t.Context(), bob, "MAIN.fSpeed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Subscribe(t.Context(), client.SubscribeRequest{Cycle: 10 * time.Millisecond}, func(x client.TypedSample[float32]) {
		if x.Err == nil {
			seen <- x.Value
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-seen; got != 12.5 {
		t.Fatalf("the first sample is %v", got)
	}

	dev.set(func() { dev.code = adscodec.CodeInvalidData })
	if err := client.Write(t.Context(), alice, "MAIN.fSpeed", float32(99)); codeOf(err) != adscodec.CodeInvalidData {
		t.Errorf("a refused write: %v", err)
	}
	if readAny(t, alice, "MAIN.fSpeed") != "12.5" || readAny(t, bob, "MAIN.fSpeed") != "12.5" {
		t.Error("a refused write changed the value")
	}

	// While the device has not answered, everybody reads the value of before; then what the device holds.
	hold, begun := make(chan struct{}), make(chan string, 1)
	back := q("", 50.0)
	dev.set(func() { dev.code, dev.hold, dev.begun, dev.back = adscodec.CodeOK, hold, begun, &back })
	done := make(chan error, 1)
	go func() { done <- client.Write(t.Context(), alice, "MAIN.fSpeed", float32(60)) }()
	<-begun
	if readAny(t, bob, "MAIN.fSpeed") != "12.5" {
		t.Error("a write is read before the device took it")
	}
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := readAny(t, bob, "MAIN.fSpeed"); got != "50" {
		t.Errorf("after the write it is %v, not what the device holds", got)
	}
	if got := <-seen; got != 50 {
		t.Errorf("the subscriber was told %v", got)
	}
	want := []string{"speed=99 by 127.0.0.1, AMS " + aliceID, "speed=60 by 127.0.0.1, AMS " + aliceID}
	if !reflect.DeepEqual(dev.took, want) {
		t.Errorf("the device was asked for %q", dev.took)
	}

	// What it holds afterwards may be no good.
	bad := northbound.Value{V: 1.0, Q: 0}
	dev.set(func() { dev.hold, dev.begun, dev.back = nil, nil, &bad })
	if err := client.Write(t.Context(), alice, "MAIN.fSpeed", float32(1)); err != nil {
		t.Error(err)
	}
	if _, err := client.Read[float32](t.Context(), bob, "MAIN.fSpeed"); codeOf(err) != adscodec.CodeNotReady {
		t.Errorf("a bad read-back reads as %v", err)
	}
}

func TestWritesOfAPart(t *testing.T) {
	s, dev, at := start(t, config(1, points...))
	s.SetValues(values())
	d := plcOf(dial(t, at, aliceID))
	last := func() string {
		dev.mu.Lock()
		defer dev.mu.Unlock()
		if len(dev.took) == 0 {
			return ""
		}
		got, _, _ := strings.Cut(dev.took[len(dev.took)-1], " by ")
		return got
	}
	if err := client.Write(t.Context(), d, "GVL.aLevels[1]", int16(20)); err != nil || last() != "list=[1 20 3 4]" {
		t.Errorf("an element: %v, %s", err, last())
	}
	if err := client.Write(t.Context(), d, "GVL.aLevels", []int16{5, 6, 7, 8}); err != nil || last() != "list=[5 6 7 8]" {
		t.Errorf("all of the array: %v, %s", err, last())
	}
	if err := client.Write(t.Context(), d, "GVL.sName", "south"); err != nil || last() != "name=south" {
		t.Errorf("a text: %v, %s", err, last())
	}
	sym := func(name string) adscodec.Symbol { return open(t, d, name).Symbol() }
	// TwinCAT's own library sends a text only up to its end.
	name := sym("GVL.sName")
	if err := d.Write(t.Context(), name.Group, name.Offset, []byte("up\x00")); err != nil || last() != "name=up" {
		t.Errorf("a short text: %v, %s", err, last())
	}
	n := len(dev.took)
	for what, w := range map[string]struct {
		name string
		at   uint32
		data []byte
	}{
		"half a REAL": {"MAIN.fSpeed", 0, []byte{1, 2}}, "a text without its end": {"GVL.sName", 0, []byte("up")},
		"across two elements": {"GVL.aLevels", 1, []byte{1, 2}}, "one and a half elements": {"GVL.aLevels", 0, []byte{1, 2, 3}},
	} {
		at := sym(w.name)
		if err := d.Write(t.Context(), at.Group, at.Offset+w.at, w.data); codeOf(err) != adscodec.CodeInvalidSize {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := client.Write(t.Context(), d, "MAIN.nStarts", int32(1)); err == nil {
		t.Error("a variable that is not writable was written")
	}
	if len(dev.took) != n {
		t.Errorf("the device was asked for %q", dev.took[n:])
	}
	// The rest of a list that is not known cannot be sent with one element.
	s.SetValues([]northbound.Value{{ID: "list", Q: 0}})
	at2 := sym("GVL.aLevels")
	if err := d.Write(t.Context(), at2.Group, at2.Offset, []byte{9, 0}); codeOf(err) != adscodec.CodeNotReady {
		t.Errorf("an element of a list that is not good: %v", err)
	}
	if err := client.Write(t.Context(), d, "GVL.aLevels", []int16{1, 1, 1, 1}); err != nil || readAny(t, d, "GVL.aLevels[0]") != "1" {
		t.Errorf("all of a list that is not good: %v", err)
	}
}

func TestTwoClientsWriteElementsAtOnce(t *testing.T) {
	s, dev, at := start(t, config(1, points...))
	s.SetValues(values())
	dev.set(func() { dev.fn = func(string, any) { time.Sleep(time.Millisecond) } })
	alice, bob := plcOf(dial(t, at, aliceID)), plcOf(dial(t, at, bobID))
	var wg sync.WaitGroup
	for i, d := range []*client.Device{alice, bob} {
		wg.Go(func() {
			for n := range 50 {
				if err := client.Write(t.Context(), d, fmt.Sprintf("GVL.aLevels[%d]", i), int16(100*(i+1)+n)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got := readAny(t, alice, "GVL.aLevels"); got != "[149 249 3 4]" {
		t.Errorf("after both it is %v", got)
	}
	if last := dev.took[len(dev.took)-1]; !strings.HasPrefix(last, "list=[149 249 3 4]") {
		t.Errorf("the device holds %s", last)
	}
}

func TestANewMapIsTakenWhileClientsAreConnected(t *testing.T) {
	s, dev, at := start(t, config(1, points...))
	s.SetValues(append(values(), q("later", 7.0)))
	c := dial(t, at, aliceID)
	d := plcOf(c)
	watch := func(name string) (*client.Handle, chan int) {
		h, ch := open(t, d, name), make(chan int, 100)
		if _, err := h.Subscribe(t.Context(), client.SubscribeRequest{Length: 4, Cycle: 10 * time.Millisecond}, func(x client.Sample) { ch <- len(x.Data) }); err != nil {
			t.Fatal(err)
		}
		if n := <-ch; n != 4 {
			t.Fatalf("%s: the first sample has %d octets", name, n)
		}
		return h, ch
	}
	kept, keptSamples := watch("MAIN.fSpeed")
	gone, goneSamples := watch("MAIN.nStarts")
	count := func() string { return readAny(t, d, changeCount) }
	if count() != "0" {
		t.Errorf("%v changes at the start", count())
	}

	next := append([]Point{{TagID: "later", Name: "GVL.nLater", Type: "UINT"}, {TagID: "unknown", Name: "GVL.nUnknown", Type: "UINT"}}, points[0], points[2])
	if err := s.SetConfig(config(2, next...)); err != nil {
		t.Fatal(err)
	}
	if s.Version() != 2 || count() != "1" {
		t.Errorf("version %d, %v changes", s.Version(), count())
	}
	if _, err := kept.Read(t.Context()); err != nil {
		t.Errorf("the handle of a variable that stays: %v", err)
	}
	s.SetValues([]northbound.Value{q("speed", 77.0)})
	if n := <-keptSamples; n != 4 {
		t.Errorf("the subscription of a variable that stays: a sample of %d octets", n)
	}
	if _, err := gone.Read(t.Context()); err == nil {
		t.Error("the handle of a variable that went still reads")
	}
	if n := <-goneSamples; n != 0 {
		t.Errorf("the subscription of a variable that went: a sample of %d octets, not its end", n)
	}
	if got := readAny(t, d, "GVL.nLater"); got != "7" {
		t.Errorf("a new variable whose value was held: %v", got)
	}
	if _, err := client.Read[any](t.Context(), d, "GVL.nUnknown"); codeOf(err) != adscodec.CodeNotReady {
		t.Errorf("a new variable without a value: %v", err)
	}

	// A config that is refused leaves the one before.
	broken := config(3, Point{TagID: "speed", Name: "fSpeed", Type: "REAL", Path: "Pump/speed"})
	if err := s.SetConfig(broken); err == nil || !strings.Contains(err.Error(), "Pump/speed") || s.Version() != 2 {
		t.Errorf("a broken config: %v, version %d", err, s.Version())
	}
	readAny(t, d, "MAIN.fSpeed")

	// A new config waits for a write that runs.
	hold, begun := make(chan struct{}), make(chan string, 1)
	dev.set(func() { dev.hold, dev.begun = hold, begun })
	wrote, taken := make(chan error, 1), make(chan error, 1)
	go func() { wrote <- client.Write(t.Context(), d, "MAIN.fSpeed", float32(5)) }()
	<-begun
	go func() { taken <- s.SetConfig(config(4, points...)) }()
	select {
	case err := <-taken:
		t.Errorf("the config was taken during a write: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(hold)
	if err := errors.Join(<-wrote, <-taken); err != nil {
		t.Error(err)
	}
	if got := readAny(t, d, "MAIN.fSpeed"); got != "5" {
		t.Errorf("after both it is %v", got)
	}

	// Another name of the device starts the server again, on the same port and with its values.
	other := config(5, points...)
	other.Name = "Another"
	if err := s.SetConfig(other); err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	if d := plcOf(dial(t, at, aliceID)); readAny(t, d, "MAIN.fSpeed") != "5" {
		t.Error("the values are lost")
	}
}

func TestOnlyTheClientsOfTheConfigAreLetIn(t *testing.T) {
	c := config(1, points...)
	c.Clients = []Client{{Address: "127.0.0.1", NetID: aliceID}, {Address: "192.0.2.21", NetID: bobID}}
	s, _, at := start(t, c)
	s.SetValues(values())
	readAny(t, plcOf(dial(t, at, aliceID)), "MAIN.fSpeed")
	if s.Status().TurnedAway != nil {
		t.Errorf("turned away: %+v", s.Status().TurnedAway)
	}
	try := func(id string) {
		t.Helper()
		if c, err := tryDial(t, at, deviceID, id); err == nil {
			if _, err := client.Read[any](t.Context(), plcOf(c), "MAIN.fSpeed"); err == nil {
				t.Errorf("%s was let in", id)
			}
		}
		eventually(t, "it is said who was turned away", func() bool {
			at := s.Status().TurnedAway
			return at != nil && at.Address == "127.0.0.1" && at.Why != "" && at.NetID == id
		})
	}
	try("192.0.2.99.1.1") // the right address with another Net ID
	try(bobID)            // the right Net ID from another address
	if n := s.Status().Refused; n != 2 {
		t.Errorf("%d refused", n)
	}
}

func TestTheStatusAndEndingAConnection(t *testing.T) {
	s, _, at := start(t, config(1, points...))
	s.SetValues(values())
	alice, bob := dial(t, at, aliceID), dial(t, at, bobID)
	readAny(t, plcOf(alice), "MAIN.fSpeed")
	readAny(t, plcOf(bob), "MAIN.fSpeed")
	st := s.Status()
	if len(st.Clients) != 2 || st.Requests == 0 {
		t.Fatalf("the status is %+v", st)
	}
	for _, c := range st.Clients {
		if c.NetID == aliceID {
			if err := s.Disconnect(c.ID); err != nil {
				t.Error(err)
			}
		}
	}
	select {
	case <-alice.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not ended")
	}
	readAny(t, plcOf(bob), "MAIN.fSpeed")
	eventually(t, "one client", func() bool { return len(s.Status().Clients) == 1 })
	if err := s.Disconnect("999"); !errors.Is(err, northbound.ErrNotFound) {
		t.Errorf("a client that is not there: %v", err)
	}
	readAny(t, plcOf(dial(t, at, aliceID)), "MAIN.fSpeed")
}

func TestStopDuringAWrite(t *testing.T) {
	s, dev, at := start(t, config(1, points...))
	s.SetValues(values())
	hold, begun := make(chan struct{}), make(chan string, 1)
	dev.set(func() { dev.hold, dev.begun = hold, begun })
	d := plcOf(dial(t, at, aliceID))
	go func() { _ = client.Write(t.Context(), d, "MAIN.fSpeed", float32(5)) }()
	<-begun
	done := make(chan struct{})
	go func() { s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("Stop waits for a write")
	}
	close(hold)
}

func TestATakenPortIsSaid(t *testing.T) {
	_, _, at := start(t, config(1, points...))
	s := New(&device{}, t.Logf)
	if err := s.SetConfig(config(1, points...)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(t.Context(), at); err == nil || !strings.Contains(err.Error(), "taken") {
		t.Errorf("a taken port: %v", err)
	}
	if s.Version() != 0 {
		t.Error("a server without a port says it serves its config")
	}
}

func TestAConfigIsRefusedWithAllThatIsWrong(t *testing.T) {
	for want, change := range map[string]func(*Config){
		"no AMS Net ID":                  func(c *Config) { c.NetID = "" },
		"six numbers":                    func(c *Config) { c.NetID = "1.2.3" },
		"not an IP address":              func(c *Config) { c.Clients[0].Address = "plc" },
		"each needs its own":             func(c *Config) { c.Clients[0].NetID = deviceID },
		"AMS port 70000":                 func(c *Config) { c.AMSPort = 70000 },
		"that of Pump/speed already":     func(c *Config) { c.Points = append(c.Points, Point{TagID: "x", Name: "main.FSPEED", Type: "REAL"}) },
		"would be a part of MAIN.fSpeed": func(c *Config) { c.Points = append(c.Points, Point{TagID: "x", Name: "MAIN.fSpeed.x", Type: "REAL"}) },
		"belongs to the device itself": func(c *Config) {
			c.Points = append(c.Points, Point{TagID: "x", Name: "TwinCAT_SystemInfoVarList.x", Type: "REAL"})
		},
		`"FLOAT" is not a type`: func(c *Config) { c.Points = append(c.Points, Point{TagID: "x", Name: "MAIN.x", Type: "FLOAT"}) },
		"1 to 4096 characters": func(c *Config) {
			c.Points = append(c.Points, Point{TagID: "x", Name: "MAIN.x", Type: "STRING", StringLength: 5000})
		},
		"2 to 10000 values": func(c *Config) {
			c.Points = append(c.Points, Point{TagID: "x", Name: "MAIN.x", Type: "INT", Count: 10001})
		},
	} {
		c := config(1, append([]Point(nil), points...)...)
		change(&c)
		if _, err := compile(c); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q: %v", want, err)
		}
	}
	c := config(1, Point{TagID: "a", Name: "a", Type: "REAL"}, Point{TagID: "b", Name: "b", Type: "REAL"})
	if _, err := compile(c); err == nil || !strings.Contains(err.Error(), "a: ") || !strings.Contains(err.Error(), "b: ") {
		t.Errorf("not all of it is said: %v", err)
	}
}

// ── as the gateway runs it ─────────────────────────────────────────────────────────────────────────────────────────

func TestRunServesWhatCoreSays(t *testing.T) {
	var mu sync.Mutex
	var wrote map[string]any
	var reported Status
	cfg, live := config(1, points...), make(chan []northbound.Value, 4)
	commands, answers := make(chan string, 1), make(chan string, 1)
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	const base = "/api/v1/ads-server/internal"
	mux.HandleFunc("GET "+base+"/config", func(w http.ResponseWriter, _ *http.Request) { mu.Lock(); defer mu.Unlock(); reply(w, cfg) })
	mux.HandleFunc("GET "+base+"/version", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply(w, map[string]int{"version": cfg.Version})
	})
	mux.HandleFunc("POST "+base+"/status", func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&reported)
	})
	mux.HandleFunc("GET "+base+"/commands", func(w http.ResponseWriter, r *http.Request) {
		select {
		case id := <-commands:
			reply(w, map[string]any{"commands": []any{map[string]any{"id": "c1", "kind": "disconnect", "args": map[string]any{"id": json.Number(id)}}}})
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST "+base+"/commands/c1", func(_ http.ResponseWriter, r *http.Request) {
		var a struct{ OK bool }
		_ = json.NewDecoder(r.Body).Decode(&a)
		answers <- fmt.Sprint(a.OK)
	})
	mux.HandleFunc("POST "+base+"/write", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&wrote)
		if wrote["tagId"] == "run" {
			reply(w, map[string]any{"ok": false, "code": uint32(adscodec.CodeInvalidAccess), "error": "read only"})
			return
		}
		reply(w, map[string]any{"ok": true, "value": 33, "quality": 192})
	})
	mux.HandleFunc("/api/v1/live", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			select {
			case <-r.Context().Done():
				return
			case vals := <-live:
				b, _ := json.Marshal(map[string]any{"type": "values", "values": vals})
				_ = ws.Write(r.Context(), websocket.MessageText, b)
			}
		}
	})
	hs := httptest.NewServer(mux)
	defer hs.Close()
	ln := httptest.NewServer(nil) // a port that is free after it
	port := ln.Listener.Addr().String()
	ln.Close()
	var n int
	_, _ = fmt.Sscanf(port, "127.0.0.1:%d", &n)
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	core := &northbound.Core{URL: hs.URL, Token: "secret", Name: "ads-server", HTTP: &http.Client{Timeout: 5 * time.Second}}
	go func() { ended <- Run(ctx, core, "test", n, t.Logf) }()
	live <- values()
	var c *client.Client
	eventually(t, "it serves the values", func() bool {
		var err error
		if c == nil {
			if c, err = tryDial(t, port, deviceID, aliceID); err != nil {
				c = nil
				return false
			}
		}
		v, err := client.Read[any](t.Context(), plcOf(c), "MAIN.fSpeed")
		return err == nil && fmt.Sprint(v) == "12.5"
	})
	d := plcOf(c)
	if err := client.Write(t.Context(), d, "MAIN.fSpeed", float32(30)); err != nil || readAny(t, d, "MAIN.fSpeed") != "33" {
		t.Errorf("a write through core: %v", err)
	}
	mu.Lock()
	if wrote["tagId"] != "speed" || wrote["value"] != 30.0 || wrote["client"] != "127.0.0.1, AMS "+aliceID {
		t.Errorf("core was asked %v", wrote)
	}
	cfg = config(2, points[:3]...)
	mu.Unlock()
	if err := client.Write(t.Context(), d, "MAIN.bRun", false); codeOf(err) != adscodec.CodeInvalidAccess {
		t.Errorf("a write that core refuses: %v", err)
	}
	eventually(t, "the new config", func() bool { // a read during the change fails: its types are no longer those
		v, err := client.Read[any](t.Context(), d, changeCount)
		return err == nil && fmt.Sprint(v) == "1"
	})
	var id string
	eventually(t, "the status with the client", func() bool {
		mu.Lock()
		defer mu.Unlock()
		if len(reported.Clients) == 1 && reported.Clients[0].NetID == aliceID {
			id = reported.Clients[0].ID
		}
		return id != ""
	})
	commands <- id
	if ok := <-answers; ok != "true" {
		t.Error("the command was not carried out")
	}
	<-c.Done()
	cancel()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}
