// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-opcua/pubsub"
	"github.com/otfabric/go-opcua/pubsub/transport"
	"github.com/otfabric/go-opcua/ua"
)

// The controller as an OPC UA PubSub publisher (protocol opcua-publisher, Part 14): the program's variables of its
// list, one DataSet sent every interval by one DataSetWriter of one WriterGroup, over UDP (UADP, unicast or
// multicast) or to an MQTT or AMQP 1.0 broker (UADP or JSON), as otfabric's go-opcua PubSub runtime sends them. Each
// field has its variable's OPC UA type (a TIME: a Double of milliseconds); its value is the newest the runtime handed
// over. The other way, the program taking what others publish, is the opcua-pubsub protocol.
func init() {
	registerServer("opcua-publisher", serverKind{start: pubStart, again: pubAgain, sendOnly: true})
}

type pubSettings struct {
	Address         string `json:"address"`
	Interface       string `json:"interface"`
	Mapping         string `json:"mapping"` // a broker's: uadp, json
	Topic           string `json:"topic"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	PublisherID     string `json:"publisherId"`
	WriterGroupID   int    `json:"writerGroupId"`
	DataSetWriterID int    `json:"dataSetWriterId"`
	DataSetName     string `json:"dataSetName"`
	IntervalMs      int    `json:"intervalMs"`
}

type pubRow struct {
	Name string `json:"name"`
}

// pubField is a field of the DataSet: its variable's tag, its node in the data source and its type.
type pubField struct {
	name string
	node *ua.NodeID
	typ  plc.Type
}

type pubServing struct {
	ps     *pubsub.PubSub
	values *pubsub.MemoryDataSource
	key    string
	set    pubSettings

	mu       sync.Mutex
	fields   map[string]pubField // by tag id
	sendErrs uint64
}

// pubTransport is the transport an address names: udp, mqtt or amqp.
func pubTransport(addr string) string {
	switch {
	case strings.HasPrefix(addr, "opc.udp://"):
		return "udp"
	case strings.HasPrefix(addr, "mqtt://"), strings.HasPrefix(addr, "mqtts://"):
		return "mqtt"
	case strings.HasPrefix(addr, "amqp://"), strings.HasPrefix(addr, "amqps://"):
		return "amqp"
	}
	return ""
}

// pubPublisherID is the PublisherId as the settings give it: a number (0..65535 a UInt16, else a UInt64) or text.
func pubPublisherID(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return uint16(1)
	}
	if n, err := strconv.ParseUint(s, 10, 64); err == nil {
		if n <= 0xFFFF {
			return uint16(n)
		}
		return n
	}
	return s
}

func pubConfig(n *plc.Node) (pubSettings, []pubField, []plc.Var, map[string]bool, error) {
	set := pubSettings{Mapping: "uadp", WriterGroupID: 1, DataSetWriterID: 1, DataSetName: "PLC", IntervalMs: 1000}
	if err := n.SettingsInto(&set); err != nil {
		return set, nil, nil, nil, err
	}
	set.Address = strings.TrimSpace(set.Address)
	switch pubTransport(set.Address) {
	case "":
		return set, nil, nil, nil, fmt.Errorf("%q is not an address to publish to (opc.udp://, mqtt(s)://, amqp(s)://)", set.Address)
	case "mqtt", "amqp":
		if strings.TrimSpace(set.Topic) == "" {
			return set, nil, nil, nil, fmt.Errorf("a broker needs the topic (MQTT) or address (AMQP) to publish to")
		}
	}
	if set.Mapping != "uadp" && set.Mapping != "json" {
		return set, nil, nil, nil, fmt.Errorf("%q is not a message mapping (uadp, json)", set.Mapping)
	}
	if set.WriterGroupID < 1 || set.WriterGroupID > 0xFFFF || set.DataSetWriterID < 1 || set.DataSetWriterID > 0xFFFF {
		return set, nil, nil, nil, fmt.Errorf("the WriterGroupId and DataSetWriterId are 1 to 65535")
	}
	if set.IntervalMs < 10 {
		set.IntervalMs = 10
	}
	if strings.TrimSpace(set.DataSetName) == "" {
		set.DataSetName = "PLC"
	}
	rows, base, err := rowsOf[pubRow](n, "fields")
	if err != nil {
		return set, nil, nil, nil, err
	}
	var fields []pubField
	seen := map[string]bool{}
	for i, r := range rows {
		v := base[i].Variable
		if uaTypeOf(v.Type) == 0 {
			return set, nil, nil, nil, fmt.Errorf("%s: a %s is not published", v.Name, v.Type)
		}
		name := strings.TrimSpace(r.Name)
		if name == "" {
			name = v.Name
		}
		if seen[name] {
			return set, nil, nil, nil, fmt.Errorf("two fields are called %s", name)
		}
		seen[name] = true
		fields = append(fields, pubField{name: name, node: ua.NewStringNodeID(1, v.Name), typ: v.Type})
		base[i].Access = "read" // the program's values out, nothing in
	}
	if len(fields) == 0 {
		return set, nil, nil, nil, fmt.Errorf("no fields: the list has no variables")
	}
	vars, w := served(base)
	return set, fields, vars, w, nil
}

// pubKey is what makes a publisher: a change of it starts the publisher again.
func pubKey(set pubSettings, fields []pubField) string {
	type f struct{ Name, Node, Type string }
	fs := make([]f, len(fields))
	for i, x := range fields {
		fs[i] = f{x.name, x.node.String(), string(x.typ)}
	}
	b, _ := json.Marshal(struct {
		S pubSettings
		F []f
	}{set, fs})
	return string(b)
}

func pubStart(ctx context.Context, n *plc.Node, _ *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, fields, vars, w, err := pubConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	values := pubsub.NewMemoryDataSource()
	published := make([]pubsub.PublishedField, 0, len(fields))
	byTag := map[string]pubField{}
	for i, f := range fields {
		published = append(published, pubsub.Var(f.name, f.node, ua.TypeID(uaTypeOf(f.typ))))
		byTag[vars[i].Name] = f
	}
	interval := time.Duration(set.IntervalMs) * time.Millisecond
	pid := pubPublisherID(set.PublisherID)
	writer := pubsub.DataSetWriter(set.DataSetName, uint16(set.DataSetWriterID), set.DataSetName)
	const name = "ModBee PLC"
	var conn *ua.PubSubConnectionDataType
	var group *ua.WriterGroupDataType
	useJSON := set.Mapping == "json"
	switch pubTransport(set.Address) {
	case "udp":
		conn, group = pubsub.UDPConnection(name, set.Address, pid), pubsub.WriterGroup(name, uint16(set.WriterGroupID), interval, writer)
		if set.Interface != "" {
			if a, ok := conn.Address.Value.(*ua.NetworkAddressURLDataType); ok {
				a.NetworkInterface = set.Interface
			}
		}
	case "mqtt":
		mapping := pubsub.MappingUADP
		if useJSON {
			mapping = pubsub.MappingJSON
		}
		conn = pubsub.MQTTConnection(name, set.Address, pid, mapping)
	case "amqp":
		mapping := pubsub.MappingUADP
		if useJSON {
			mapping = pubsub.MappingJSON
		}
		conn = pubsub.AMQPConnection(name, set.Address, pid, mapping)
	}
	if group == nil { // a broker's: the topic is the writer group's queue (JSON) or the writer's (UADP)
		if useJSON {
			group = pubsub.JSONWriterGroup(name, uint16(set.WriterGroupID), interval, set.Topic, writer)
		} else {
			group = pubsub.WriterGroup(name, uint16(set.WriterGroupID), interval, writer)
			pubsub.SetWriterQueue(writer, set.Topic, "")
		}
	}
	cfg := pubsub.NewConfiguration([]*ua.PublishedDataSetDataType{pubsub.PublishedDataItems(set.DataSetName, published...)}, pubsub.AttachWriterGroups(conn, group))
	ps, err := pubsub.New(cfg, pubsub.WithDataSource(values), pubsub.WithTransportConfig(func(_ *ua.PubSubConnectionDataType, c *transport.Config) {
		c.MQTTVersion = "BestAvailable" // MQTT 5 where the broker takes it: a refusal is then said, not dropped
		if set.Username != "" {
			c.Username, c.Password = set.Username, set.Password
		}
	}))
	if err != nil {
		return nil, nil, nil, err
	}
	if err := ps.Start(context.WithoutCancel(ctx)); err != nil {
		_ = ps.Close()
		return nil, nil, nil, err
	}
	logf("PubSub publisher on %s: publisher %v, group %d, writer %d, %d fields every %d ms", set.Address, pid, set.WriterGroupID, set.DataSetWriterID, len(fields), set.IntervalMs)
	return &pubServing{ps: ps, values: values, key: pubKey(set, fields), set: set, fields: byTag}, vars, w, nil
}

// pubAgain keeps the publisher running when nothing that makes it changed; otherwise it is made again.
func pubAgain(s serving, n *plc.Node, _ *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*pubServing)
	set, fields, vars, w, err := pubConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	if pubKey(set, fields) != cur.key {
		return false, nil, nil, nil
	}
	return true, vars, w, nil
}

// SetValues puts the program's values into the DataSet's fields.
func (p *pubServing) SetValues(vals []northbound.Value) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range vals {
		f, ok := p.fields[v.ID]
		if !ok {
			continue
		}
		x := v.V
		if f.typ == plc.TIME { // a TIME comes as milliseconds: published as a Duration (a Double of milliseconds)
			if ms, ok := x.(int64); ok {
				x = time.Duration(ms) * time.Millisecond
			}
		}
		if vt := uaVariantOf(f.typ, x); vt != nil {
			_ = p.values.Set(f.node, &ua.DataValue{Value: vt, SourceTimestamp: time.Now()})
		}
	}
}

func (p *pubServing) Stop() { _ = p.ps.Close() }

// pubView is the publisher's status for the IDE: its state (starting, publishing, failing), why it fails, and the
// messages it has sent.
type pubView struct {
	State   string `json:"state"`
	Error   string `json:"lastError,omitempty"`
	Sent    uint64 `json:"sent"`
	Address string `json:"address"`
	Fields  int    `json:"fields"`
}

func (p *pubServing) view() any {
	p.mu.Lock()
	out := pubView{Address: p.set.Address, Fields: len(p.fields)}
	p.mu.Unlock()
	st, err := p.ps.Status(pubsub.Root)
	if err != nil {
		out.State, out.Error = "failing", err.Error()
		return out
	}
	out.Sent = st.Counters.NetworkMessagesSent
	p.mu.Lock()
	failedSince := st.Counters.SendErrors > p.sendErrs // a send that failed since the last look
	p.sendErrs = st.Counters.SendErrors
	p.mu.Unlock()
	// The parts' states: the connection fails on its own (a broker that refuses the login or cannot be reached), and
	// its writer group waits (Paused) until it is up.
	var failed error
	waiting := false
	if st.State == ua.PubSubStateError {
		failed = st.LastError
		if failed == nil {
			failed = fmt.Errorf("the publisher failed")
		}
	}
	for _, c := range p.ps.Components() {
		cs, err := p.ps.Status(c.ID)
		if err != nil {
			continue
		}
		switch cs.State {
		case ua.PubSubStateError:
			if failed == nil {
				failed = cs.LastError
				if failed == nil {
					failed = fmt.Errorf("%s failed", c.Name)
				}
			}
		case ua.PubSubStateOperational:
		default:
			waiting = true
		}
	}
	switch {
	case failed != nil:
		out.State, out.Error = "failing", failed.Error()
	case failedSince:
		out.State, out.Error = "failing", "the transport refused what was sent"
	case waiting || st.State != ua.PubSubStateOperational:
		out.State = "starting"
	default:
		out.State = "publishing"
	}
	return out
}
