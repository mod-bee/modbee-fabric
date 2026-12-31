// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	adsclient "github.com/otfabric/go-ads/client"

	"github.com/mod-bee/modbee-fabric/plc"
)

func adsServerNode(port int, clients []string, rows ...json.RawMessage) *plc.Node {
	n := &plc.Node{ID: "as", Name: "Plant", Kind: "protocol", Type: "ads-server",
		Settings: json.RawMessage(fmt.Sprintf(`{"port":%d,"netId":"127.0.0.1.1.1","amsPort":851}`, port)),
		Lists:    map[string][]json.RawMessage{"points": rows}}
	for _, c := range clients {
		n.Lists["clients"] = append(n.Lists["clients"], json.RawMessage(fmt.Sprintf(`{"address":"127.0.0.1","netId":%q}`, c)))
	}
	return n
}

func adsServed(v int, name, typ, more string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"variable":{"v":%d,"name":%q,"type":%q,"length":20,"addr":0}%s}`, v, name, typ, more))
}

func freeTCP(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// The controller as an ADS server, read and written by the ADS client of another one: names, types, times in both sizes,
// what may be written and what not, and the program's Run and Stop.
func TestADSServerServesTheProgram(t *testing.T) {
	port := freeTCP(t)
	env := &clientEnv{knxEnv{t: t, values: map[int]any{1: 12.5, 2: int64(7), 3: 1500 * time.Millisecond, 4: 1500*time.Millisecond + 7*time.Nanosecond, 5: "Pump", 6: uint64(65535)}, wrote: map[int]any{}}}
	k := serverKinds["ads-server"]
	s := &srvRole{env: env, kind: k, tags: newTags(env), run: true}
	t.Cleanup(s.Close)
	me := []string{"127.0.0.1.2.2", "127.0.0.1.3.3"}
	rows := []json.RawMessage{
		adsServed(1, "Main.Speed", "REAL", ""),
		adsServed(2, "Setpoint", "INT", `,"access":"readwrite"`),
		adsServed(3, "Main.Delay", "TIME", ""),
		adsServed(4, "Main.Exact", "TIME", `,"adsType":"LTIME","access":"readwrite"`),
		adsServed(5, "Main.Title", "STRING", `,"name":"MAIN.sTitle"`),
		adsServed(6, "Main.Flags", "WORD", ""),
	}
	s.Running(false)
	if err := s.Apply(t.Context(), adsServerNode(port, me, rows...)); err != nil {
		t.Fatal(err)
	}
	dial := func(id string) (*adsclient.Device, func()) {
		local, _ := ams.ParseNetID(id)
		cl, err := adsclient.Dial(t.Context(), fmt.Sprintf("127.0.0.1:%d", port), adsclient.WithLocalAddr(ams.Addr{NetID: local, Port: 33000}), adsclient.WithRequestTimeout(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return cl.Device(ams.Addr{NetID: ams.NetID{127, 0, 0, 1, 1, 1}, Port: 851}), func() { _ = cl.Close() }
	}
	dev, done := dial("127.0.0.1.2.2")
	defer done()
	state := func(want adscodec.State) func() bool {
		return func() bool {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			st, err := dev.State(ctx)
			return err == nil && st.ADS == want
		}
	}
	waitFor(t, "Stop", 5*time.Second, state(adscodec.StateStop))
	s.Running(true)
	waitFor(t, "Run", 5*time.Second, state(adscodec.StateRun))

	// one who is not on the list
	other, gone := dial("127.0.0.1.9.9")
	defer gone()
	if _, err := other.State(t.Context()); err == nil {
		t.Fatal("a client that is not on the list was let in")
	}
	st, _ := json.Marshal(s.Status())
	if !strings.Contains(string(st), "127.0.0.1.9.9") {
		t.Fatalf("who was turned away is not said: %s", st)
	}

	// the other controller
	theirs := &clientEnv{knxEnv{t: t, values: map[int]any{12: int64(42), 14: 3 * time.Second}, wrote: map[int]any{}}}
	c := newClient(theirs, "ads")
	t.Cleanup(c.Close)
	peer := &plc.Node{ID: "bd", Name: "Plant", Kind: "device", Type: "generic",
		Settings: json.RawMessage(fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"targetAmsNetId":"127.0.0.1.1.1","sourceAmsNetId":"127.0.0.1.3.3","timeoutMs":2000,"scanMs":100}`, port)),
		Lists: map[string][]json.RawMessage{"points": {
			adsRow(11, "Speed", "REAL", "Main.Speed", "read"),
			adsRow(12, "Setpoint", "INT", "GVL.Setpoint", "write"),
			adsRow(13, "Delay", "UDINT", "Main.Delay", "read"),
			adsRow(15, "Title", "STRING", "MAIN.sTitle", "read"),
			adsRow(16, "Flags", "WORD", "Main.Flags", "read"),
			adsRow(17, "Exact", "LINT", "Main.Exact", "read"),
		}}}
	if err := c.Apply(t.Context(), &plc.Node{ID: "b", Name: "ADS", Kind: "protocol", Type: "ads-client", Children: []*plc.Node{peer}}); err != nil {
		t.Fatal(err)
	}
	for v, want := range map[int]any{11: 12.5, 13: uint64(1500), 15: "Pump", 16: uint64(65535), 17: int64(1500000007)} {
		waitFor(t, fmt.Sprintf("variable %d is %v", v, want), 10*time.Second, func() bool { got, _ := theirs.written(v); return got == want })
	}
	waitFor(t, "the set point in the program", 5*time.Second, func() bool { got, _ := env.written(2); return fmt.Sprint(got) == "42" })

	// a write to one that is read only, and one in nanoseconds
	if err := adsclient.Write(t.Context(), dev, "Main.Speed", float32(1)); err == nil {
		t.Fatal("a read-only variable was written")
	}
	if err := adsclient.Write(t.Context(), dev, "Main.Exact", 2500000001*time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the time in the program", 5*time.Second, func() bool { got, _ := env.written(4); return got == 2500000001*time.Nanosecond })
	if _, ok := env.written(1); ok {
		t.Fatal("a refused write reached the program")
	}

	// an online change with the client there: a variable more, the others stay
	env.set(7, true)
	if err := s.Apply(t.Context(), adsServerNode(port, me, append(rows, adsServed(7, "Main.Ready", "BOOL", ""))...)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new variable", 5*time.Second, func() bool {
		b, err := adsclient.Read[bool](t.Context(), dev, "Main.Ready")
		return err == nil && b
	})
	if s, _ := c.state("bd"); s != "UP" {
		t.Fatalf("the other controller lost its connection: %s", s)
	}
}

func TestADSServerSaysWhatIsWrong(t *testing.T) {
	for want, n := range map[string]*plc.Node{
		"AMS Net ID":  {ID: "a", Name: "P", Settings: json.RawMessage(`{"port":1}`)},
		"only a TIME": adsServerNode(freeTCP(t), nil, adsServed(1, "Main.Speed", "REAL", `,"adsType":"LTIME"`)),
		"Main.Speed":  adsServerNode(freeTCP(t), nil, adsServed(1, "Main.Speed", "REAL", `,"name":"no name"`)),
	} {
		env := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
		s := &srvRole{env: env, kind: serverKinds["ads-server"], tags: newTags(env), run: true}
		err := s.Apply(t.Context(), n)
		s.Close()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q wanted, got %v", want, err)
		}
	}
}
