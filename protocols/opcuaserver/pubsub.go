// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

// The OPC UA PubSub publisher (Part 14): the tags a person picks, published as one data set every interval, over UDP
// (UADP, multicast or unicast) or to an MQTT or AMQP 1.0 broker (JSON or UADP, with the broker's user name and password),
// as otfabric's go-opcua PubSub runtime sends them.
// The values are the live values the server serves; a change of the publisher's settings starts it anew.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/otfabric/go-opcua/pubsub"
	"github.com/otfabric/go-opcua/pubsub/transport"
	"github.com/otfabric/go-opcua/ua"
)

// PubSub transports.
const (
	pubsubUDP      = "udp"
	pubsubMQTTJSON = "mqtt-json"
	pubsubMQTTUADP = "mqtt-uadp"
	pubsubAMQPJSON = "amqp-json"
	pubsubAMQPUADP = "amqp-uadp"
)

// pubsubSettings are the publisher's settings on the card.
type pubsubSettings struct {
	Enabled   bool   `json:"enabled"`
	Transport string `json:"transport"`
	Address   string `json:"address"`
	Topic     string `json:"topic"`
	// Username and Password sign in to the broker (empty: without).
	Username    string `json:"username"`
	Password    string `json:"password"`
	IntervalMs  int    `json:"intervalMs"`
	PublisherID int    `json:"publisherId"`
	// Tags are the published tags, in the data set's order.
	Tags []pubsubTag `json:"tags"`
}

type pubsubTag struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
}

// publisher is the running PubSub runtime and the data source it publishes.
type publisher struct {
	ps     *pubsub.PubSub
	values *pubsub.MemoryDataSource
	nodes  map[string]*ua.NodeID // tag id → the field's node
	types  map[string]string     // tag id → its data type
	key    string
}

func pubsubKey(p pubsubSettings) string {
	b, _ := json.Marshal(p)
	return string(b)
}

// typeOfTag is the built-in type a tag's field has in the data set.
func typeOfTag(dataType string) ua.TypeID {
	switch dataType {
	case "bool":
		return ua.TypeIDBoolean
	case "int":
		return ua.TypeIDInt64
	case "float":
		return ua.TypeIDDouble
	}
	return ua.TypeIDString
}

// setPublisher starts, restarts or stops the publisher for these settings.
func (s *Server) setPublisher(ctx context.Context, p pubsubSettings) {
	key := pubsubKey(p)
	s.pubMu.Lock()
	old := s.pub
	if old != nil && old.key == key {
		s.pubMu.Unlock()
		return
	}
	s.pub = nil
	s.pubMu.Unlock()
	if old != nil {
		_ = old.ps.Close()
	}
	if !p.Enabled || len(p.Tags) == 0 {
		s.pubMu.Lock()
		s.pubErr = ""
		s.pubMu.Unlock()
		return
	}
	next, err := s.newPublisher(ctx, p, key)
	s.pubMu.Lock()
	if err != nil {
		changed := s.pubErr != err.Error()
		s.pubErr = err.Error()
		s.pubMu.Unlock()
		if changed {
			s.cfg.Logf("the PubSub publisher: %v", err)
		}
		return
	}
	s.pub, s.pubErr = next, ""
	s.pubMu.Unlock()
	s.cfg.Logf("PubSub publisher on %s (%s), %d tags every %d ms", p.Address, p.Transport, len(p.Tags), p.IntervalMs)
}

func (s *Server) newPublisher(ctx context.Context, p pubsubSettings, key string) (*publisher, error) {
	values := pubsub.NewMemoryDataSource()
	pub := &publisher{values: values, nodes: map[string]*ua.NodeID{}, types: map[string]string{}, key: key}
	fields := make([]pubsub.PublishedField, 0, len(p.Tags))
	for _, t := range p.Tags {
		nid := ua.NewStringNodeID(s.ns.ID(), t.Path)
		pub.nodes[t.ID], pub.types[t.ID] = nid, t.DataType
		fields = append(fields, pubsub.Var(t.Path, nid, typeOfTag(t.DataType)))
	}
	interval := time.Duration(max(p.IntervalMs, 10)) * time.Millisecond
	pid := uint16(max(p.PublisherID, 1))
	writer := pubsub.DataSetWriter("Tags", 1, "Gateway")
	var conn *ua.PubSubConnectionDataType
	var group *ua.WriterGroupDataType
	switch p.Transport {
	case pubsubUDP:
		conn, group = pubsub.UDPConnection("Gateway", p.Address, pid), pubsub.WriterGroup("Gateway", 1, interval, writer)
	case pubsubMQTTJSON:
		conn, group = pubsub.MQTTConnection("Gateway", p.Address, fmt.Sprint(pid), pubsub.MappingJSON), pubsub.JSONWriterGroup("Gateway", 1, interval, p.Topic, writer)
	case pubsubMQTTUADP:
		conn, group = pubsub.MQTTConnection("Gateway", p.Address, pid, pubsub.MappingUADP), pubsub.WriterGroup("Gateway", 1, interval, writer)
		pubsub.SetWriterQueue(writer, p.Topic, p.Topic+"/metadata")
	case pubsubAMQPJSON:
		conn, group = pubsub.AMQPConnection("Gateway", p.Address, fmt.Sprint(pid), pubsub.MappingJSON), pubsub.JSONWriterGroup("Gateway", 1, interval, p.Topic, writer)
	case pubsubAMQPUADP:
		conn, group = pubsub.AMQPConnection("Gateway", p.Address, pid, pubsub.MappingUADP), pubsub.WriterGroup("Gateway", 1, interval, writer)
		pubsub.SetWriterQueue(writer, p.Topic, "")
	default:
		return nil, fmt.Errorf("%q is not a transport (udp, mqtt-json, mqtt-uadp, amqp-json, amqp-uadp)", p.Transport)
	}
	cfg := pubsub.NewConfiguration([]*ua.PublishedDataSetDataType{pubsub.PublishedDataItems("Gateway", fields...)}, pubsub.AttachWriterGroups(conn, group))
	ps, err := pubsub.New(cfg, pubsub.WithDataSource(values), pubsub.WithTransportConfig(func(_ *ua.PubSubConnectionDataType, c *transport.Config) {
		// MQTT 5.0 where the broker takes it (Part 14's BestAvailable): a broker that refuses a message says so in its
		// acknowledgement, and the card shows it; 3.1.1 brokers drop it without a word.
		c.MQTTVersion = "BestAvailable"
		if p.Username != "" {
			c.Username, c.Password = p.Username, p.Password
		}
	}))
	if err != nil {
		return nil, err
	}
	pub.ps = ps
	ids := make([]string, 0, len(pub.nodes))
	for id := range pub.nodes {
		ids = append(ids, id)
	}
	pub.set(s.liveOf(ids))
	if err := ps.Start(ctx); err != nil {
		_ = ps.Close()
		return nil, err
	}
	return pub, nil
}

// setField is a tag's live value in the data set: its value of the field's type, its quality as the status.
func setField(values *pubsub.MemoryDataSource, nid *ua.NodeID, dataType string, l *live) {
	if dv := dataValueOf(dataType, l); dv.Value != nil {
		_ = values.Set(nid, dv)
	}
}

// publish gives the publisher the values that changed.
func (s *Server) publish(ids []string) {
	s.pubMu.Lock()
	pub := s.pub
	s.pubMu.Unlock()
	if pub == nil {
		return
	}
	pub.set(s.liveOf(ids))
}

// liveOf is the live value of each of these tags that has one.
func (s *Server) liveOf(ids []string) map[string]*live {
	out := make(map[string]*live, len(ids))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if l := s.values[id]; l != nil {
			out[id] = l
		}
	}
	return out
}

// set gives the data set the values of its tags among these.
func (p *publisher) set(vals map[string]*live) {
	for id, l := range vals {
		if nid := p.nodes[id]; nid != nil {
			setField(p.values, nid, p.types[id], l)
		}
	}
}

// stopPublisher ends the publisher with the server.
func (s *Server) stopPublisher() {
	s.pubMu.Lock()
	pub := s.pub
	s.pub = nil
	s.pubMu.Unlock()
	if pub != nil {
		_ = pub.ps.Close()
	}
}

// PubSubStatus is how the publisher is doing, as the card shows it: off, publishing, or failing with its reason (a
// broker that cannot be reached or refuses the login, a send the transport refused), and the messages it has sent.
type PubSubStatus struct {
	State string `json:"state"` // "off", "starting", "publishing" or "failing"
	Error string `json:"error"`
	Sent  uint64 `json:"sent"`
}

// pubSubStatus is the publisher's state now.
func (s *Server) pubSubStatus() PubSubStatus {
	s.pubMu.Lock()
	pub, startErr := s.pub, s.pubErr
	s.pubMu.Unlock()
	switch {
	case startErr != "":
		return PubSubStatus{State: "failing", Error: startErr}
	case pub == nil:
		return PubSubStatus{State: "off"}
	}
	st, err := pub.ps.Status(pubsub.Root)
	if err != nil {
		return PubSubStatus{State: "failing", Error: err.Error()}
	}
	out := PubSubStatus{Sent: st.Counters.NetworkMessagesSent}
	// A send that failed since the last look counts; one that failed before and has been followed by good ones not.
	s.pubMu.Lock()
	failedSince := st.Counters.SendErrors > s.pubSendErrors
	s.pubSendErrors = st.Counters.SendErrors
	s.pubMu.Unlock()
	switch {
	case st.State == ua.PubSubStateError || (st.State == ua.PubSubStateOperational && failedSince):
		out.State = "failing"
	case st.State == ua.PubSubStateOperational:
		out.State = "publishing"
	default:
		out.State = "starting"
	}
	if out.State == "failing" {
		out.Error = "the transport refused what was sent"
		// The reason is the component's that failed (the connection, the writer group or a writer).
		for _, c := range append([]pubsub.ComponentInfo{{ID: pubsub.Root}}, pub.ps.Components()...) {
			if cs, err := pub.ps.Status(c.ID); err == nil && cs.LastError != nil {
				out.Error = cs.LastError.Error()
				break
			}
		}
	}
	return out
}

// reportPubSub tells core the publisher's state when it changed, and every ten seconds besides (core forgets a state
// no one has repeated).
func (s *Server) reportPubSub(ctx context.Context) {
	now := s.pubSubStatus()
	s.pubMu.Lock()
	due := now.State != s.pubShown.State || now.Error != s.pubShown.Error || time.Since(s.pubShownAt) >= 10*time.Second
	s.pubMu.Unlock()
	if !due {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := s.cfg.Core.Call(cctx, http.MethodPost, "/pubsub-status", now, nil); err != nil {
		return
	}
	s.pubMu.Lock()
	s.pubShown, s.pubShownAt = now, time.Now()
	s.pubMu.Unlock()
}
