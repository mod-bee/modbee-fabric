package roles

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// stateEnv is clientEnv that takes the states of the nodes' IEC objects.
type stateEnv struct {
	clientEnv
	smu    sync.Mutex
	states map[string]plc.NodeState
}

func (e *stateEnv) State(node string, s plc.NodeState) {
	e.smu.Lock()
	e.states[node] = s
	e.smu.Unlock()
}

func (e *stateEnv) stateOf(t *testing.T, node string, ok func(plc.NodeState) bool) plc.NodeState {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.smu.Lock()
		s, has := e.states[node]
		e.smu.Unlock()
		if has && ok(s) {
			return s
		}
		if time.Now().After(end) {
			t.Fatalf("%s: state %+v (reported %v)", node, s, has)
		}
	}
}

// downProto dials devices whose address is "down" with an error, the others as plain connections.
type downProto struct{}

func (downProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "updown"} }
func (downProto) Validate(*pb.Item) (string, error) { return "", nil }
func (downProto) Dial(_ context.Context, cfg string) (driver.Conn, error) {
	if strings.Contains(cfg, `"down"`) {
		return nil, errors.New("no answer from the device")
	}
	return plainConn{}, nil
}

// Each device's IEC object follows its connection: running and connected while it is up, an error with the reason
// while it cannot be reached, stopped when its node is gone.
func TestEachDeviceReportsItsState(t *testing.T) {
	withDrivers(t, downProto{})
	env := &stateEnv{clientEnv: clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}, states: map[string]plc.NodeState{}}
	c := newClient(env, "updown")
	defer c.Close()
	device := func(id, addr string) *plc.Node {
		return &plc.Node{ID: id, Name: id, Kind: "device", Type: "generic", Settings: json.RawMessage(`{"scanMs":1000,"host":"` + addr + `"}`),
			Lists: map[string][]json.RawMessage{"points": {clientRow(1, "In"+id, "in", "read")}}}
	}
	node := func(devs ...*plc.Node) *plc.Node {
		return &plc.Node{ID: "n", Name: "Proto", Kind: "protocol", Type: "x", Settings: json.RawMessage(`{}`), Children: devs}
	}
	if err := c.Apply(t.Context(), node(device("up", "here"), device("dn", "down"))); err != nil {
		t.Fatal(err)
	}
	env.stateOf(t, "up", func(s plc.NodeState) bool { return s.State == plc.StateRunning && s.Connected != nil && *s.Connected })
	s := env.stateOf(t, "dn", func(s plc.NodeState) bool { return s.State == plc.StateError })
	if !strings.Contains(s.Error, "no answer") || s.Connected == nil || *s.Connected {
		t.Errorf("the device that cannot be reached: %+v", s)
	}
	if err := c.Apply(t.Context(), node(device("dn", "down"))); err != nil {
		t.Fatal(err)
	}
	env.stateOf(t, "up", func(s plc.NodeState) bool { return s.State == plc.StateStopped })
}
