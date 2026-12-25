// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	// pullWait is how long the camera holds a pull open while nothing happens; the first asks for what there is at once.
	pullWait = 10 * time.Second
	// subscribeFor is how long a subscription lasts unless it is renewed.
	subscribeFor = time.Minute
	pullLimit    = 100 // messages asked for in one pull
	// maxTopics and maxSources bound what is kept of a camera's events.
	maxTopics  = 512
	maxSources = 64
)

// The paces of the event loop (variables: a test shortens them).
var (
	// pulseHold is how long an event that only tells it happened, never that it ended, reads true.
	pulseHold = 10 * time.Second
	// pullPace is the least time between two pulls a camera answers at once with nothing.
	pullPace = time.Second
	// remakeBase and remakeCap bound the wait before a lost subscription is made again.
	remakeBase, remakeCap = time.Second, 30 * time.Second
	// rightsWait is the wait where the camera's user may not read its events.
	rightsWait = 5 * time.Minute
)

// item is one named value of an event.
type item struct{ name, value string }

// event is one message of the camera's.
type event struct {
	topic     string // without its prefixes
	at        string
	operation string // Initialized, Changed, Deleted; "" where the topic is no property
	source    []item
	data      []item
	when      time.Time // when it happened, by the gateway's clock
}

// lateBy is how far from its arrival a change may say it happened.
const lateBy = 5 * time.Minute

// happened is when an event came about, by the gateway's clock: `offset` is the camera's clock less the gateway's.
// Some cameras write their local time as UTC here, hours from the clock they tell: a change is told as it happens, so
// one from another hour, and any from later than now, has the time it arrived.
func (e event) happened(arrived time.Time, offset time.Duration) time.Time {
	at, err := timeOf(e.at)
	if err != nil {
		return arrived
	}
	at = at.Add(-offset)
	if at.After(arrived.Add(lateBy)) || e.operation != "Initialized" && at.Before(arrived.Add(-lateBy)) {
		return arrived
	}
	return at
}

// state is the event's yes or no: the value of the item that says so. ok is false when it holds none.
func (e event) state() (on, ok bool) {
	for _, d := range e.data {
		v := strings.ToLower(d.value)
		if v == "1" || v == "0" {
			// A boolean may be written so, and so may a number: the item's name tells (IsMotion, State).
			if n := strings.ToLower(d.name); !strings.HasPrefix(n, "is") && !strings.HasSuffix(n, "state") {
				continue
			}
		}
		switch v {
		case "true", "active", "1":
			on, ok = true, true
		case "false", "inactive", "0":
			ok = true
		}
	}
	return on, ok
}

func (e event) sourceKey() string {
	parts := make([]string, len(e.source))
	for i, s := range e.source {
		parts[i] = s.name + "=" + s.value
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x00")
}

// topicState is what the camera last told of one topic.
type topicState struct {
	// on: the state by source (a rule, an input); pulse: when a source's true ends by itself
	on    map[string]bool
	pulse map[string]time.Time
	last  *event
	// ends: a false was told, so this topic's events begin and end
	ends bool
}

func (t *topicState) active(now time.Time) bool {
	for k, on := range t.on {
		if until, timed := t.pulse[k]; on && (!timed || now.Before(until)) {
			return true
		}
	}
	return false
}

// topicKind is a topic the camera declares.
type topicKind struct {
	topic    string
	property bool // a state with a beginning and an end
	yesNo    bool // its data holds a true or false
	data     []string
	source   []string
}

// events holds a camera's event subscription and what it told. It runs once somebody reads an event.
type events struct {
	c    *client
	at   *url.URL // the event service; nil: the camera has none
	fail func(error)

	once   sync.Once
	cancel context.CancelFunc
	done   chan struct{}
	ready  chan struct{} // closed when the camera first told its states, or has none to tell

	mu        sync.Mutex
	up        bool // subscribed, and the first pull answered
	none      bool // the camera tells no events
	readyOnce sync.Once
	declared  []topicKind // nil: not known
	topics    map[string]*topicState
	outputs   map[string]bool
	listeners map[int]func()
	next      int
	timer     *time.Timer
}

func newEvents(c *client, at *url.URL, fail func(error)) *events {
	return &events{c: c, at: at, fail: fail, done: make(chan struct{}), ready: make(chan struct{}),
		topics: map[string]*topicState{}, outputs: map[string]bool{}, listeners: map[int]func(){}}
}

// start subscribes, the first time.
func (e *events) start() {
	e.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		e.mu.Lock()
		e.cancel = cancel
		e.mu.Unlock()
		go func() {
			defer close(e.done)
			e.run(ctx)
		}()
	})
}

// stop ends the subscription and waits until the camera is told (within the time of one short request).
func (e *events) stop() {
	e.once.Do(func() { close(e.done) }) // never started, and not to be
	e.mu.Lock()
	cancel := e.cancel
	if e.timer != nil {
		e.timer.Stop()
	}
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	<-e.done
}

func (e *events) listen(f func()) (stop func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := e.next
	e.next++
	e.listeners[id] = f
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.listeners, id)
	}
}

func (e *events) tell() {
	e.mu.Lock()
	fs := make([]func(), 0, len(e.listeners))
	for _, f := range e.listeners {
		fs = append(fs, f)
	}
	e.mu.Unlock()
	for _, f := range fs {
		f()
	}
}

func (e *events) isReady() { e.readyOnce.Do(func() { close(e.ready) }) }

// lost forgets what was told: what happens while nobody listens is not known.
func (e *events) lost(none bool) {
	e.mu.Lock()
	e.up, e.none = false, none
	e.topics, e.outputs = map[string]*topicState{}, map[string]bool{}
	e.mu.Unlock()
	e.tell()
}

// run keeps a subscription until ctx ends: made again after a loss, a little later each time it fails at once.
func (e *events) run(ctx context.Context) {
	defer e.isReady()
	if e.at == nil {
		e.lost(true)
		return
	}
	pause := remakeBase
	for ctx.Err() == nil {
		began := time.Now()
		err := e.session(ctx)
		if ctx.Err() != nil {
			return
		}
		drv.Trace(e.c.conn, "", nil, "events lost: "+err.Error())
		var f *fault
		none := errors.As(err, &f) && f.notServed()
		e.lost(none)
		e.isReady()
		if none {
			return
		}
		d := pause
		var no *refusal
		if errors.As(err, &no) {
			// The password was changed on the camera, or this user may not read events.
			if err := e.c.gate.shut(); err != nil {
				e.fail(err)
				return
			}
			d = rightsWait
		}
		if time.Since(began) > remakeCap {
			pause, d = remakeBase, min(d, remakeBase)
		} else {
			pause = min(2*pause, remakeCap)
		}
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
}

// subscription is a pull point on the camera.
type subscription struct {
	at         *url.URL
	to         string // its address as the camera gave it
	parameters []*node
	until      time.Time
}

// session makes a subscription and pulls its messages until something fails.
func (e *events) session(ctx context.Context) error {
	e.declare(ctx)
	s, err := e.subscribe(ctx)
	if err != nil {
		return err
	}
	defer e.unsubscribe(s)
	wait, first := time.Second, true
	most := pullWait
	for {
		began := time.Now()
		out, err := e.ask(ctx, s, nsEvents+"/PullPointSubscription/PullMessagesRequest", request{op: "PullMessages", wait: wait,
			body: `<t:PullMessages xmlns:t="` + nsEvents + `"><t:Timeout>` + durationText(wait) + `</t:Timeout><t:MessageLimit>` + strconv.Itoa(pullLimit) + `</t:MessageLimit></t:PullMessages>`})
		if err != nil {
			var f *fault
			if errors.As(err, &f) && f.detail != nil {
				if d, ok := durationOf(f.detail.find("MaxTimeout").str()); ok && d >= time.Second && d < wait {
					wait, most = d, d // the camera holds a pull no longer than this
					continue
				}
			}
			return err
		}
		messages := out.all("NotificationMessage")
		if first {
			e.mu.Lock()
			e.up, e.none = true, false
			e.mu.Unlock()
		}
		for _, m := range messages {
			if ev, ok := eventOf(m); ok {
				e.c.mu.Lock()
				ev.when = ev.happened(time.Now(), e.c.offset)
				e.c.mu.Unlock()
				e.take(ev)
				e.tell()
			}
		}
		if first {
			first, wait = false, most
			e.isReady()
			e.tell()
		}
		if left := time.Until(s.until); left < subscribeFor/2 || left < 2*wait {
			e.renew(ctx, s)
		}
		if len(messages) == 0 && time.Since(began) < min(pullPace, wait) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pullPace):
			}
		}
	}
}

// ask sends a request to the subscription's own address.
func (e *events) ask(ctx context.Context, s *subscription, action string, r request) (*node, error) {
	r.at, r.action, r.header = s.at, action, addressed(action, s.to, s.parameters)
	return e.c.call(ctx, r)
}

// declare reads which topics the camera has; without an answer they are not known.
func (e *events) declare(ctx context.Context) {
	list, err := e.c.topics(ctx, e.at)
	if err != nil {
		return
	}
	e.mu.Lock()
	e.declared = list
	e.mu.Unlock()
}

func (e *events) subscribe(ctx context.Context) (*subscription, error) {
	action := nsEvents + "/EventPortType/CreatePullPointSubscriptionRequest"
	create := func(inner string) (*node, error) {
		return e.c.call(ctx, request{op: "CreatePullPointSubscription", at: e.at, action: action, header: addressed(action, e.at.String(), nil),
			body: `<t:CreatePullPointSubscription xmlns:t="` + nsEvents + `">` + inner + `</t:CreatePullPointSubscription>`})
	}
	out, err := create("<t:InitialTerminationTime>" + durationText(subscribeFor) + "</t:InitialTerminationTime>")
	var f *fault
	if errors.As(err, &f) && !f.notServed() {
		out, err = create("") // a camera that takes no time of ours
	}
	if err != nil {
		return nil, err
	}
	ref := out.at("SubscriptionReference")
	s := &subscription{to: ref.str("Address"), until: termOf(out)}
	if s.at = e.c.place(s.to); s.at == nil {
		s.at, s.to = e.at, e.at.String()
	}
	if p := ref.at("ReferenceParameters"); p != nil {
		s.parameters = p.kids
	}
	return s, nil
}

// termOf is when a subscription ends by the gateway's clock: the camera tells it by its own, beside its time.
func termOf(n *node) time.Time {
	now, err1 := timeOf(n.str("CurrentTime"))
	until, err2 := timeOf(n.str("TerminationTime"))
	if err1 != nil || err2 != nil || !until.After(now) {
		return time.Now().Add(subscribeFor)
	}
	return time.Now().Add(min(until.Sub(now), 24*time.Hour))
}

// timeOf reads an xs:dateTime, with or without its zone.
func timeOf(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05.999999999", s)
}

// renew asks for more time. A camera may refuse: a pull renews the subscription too, and one that ends is made again.
func (e *events) renew(ctx context.Context, s *subscription) {
	out, err := e.ask(ctx, s, "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/RenewRequest", request{op: "Renew",
		body: `<n:Renew xmlns:n="` + nsWSNT + `"><n:TerminationTime>` + durationText(subscribeFor) + `</n:TerminationTime></n:Renew>`})
	if err != nil {
		s.until = time.Now().Add(subscribeFor)
		return
	}
	s.until = termOf(out)
	if time.Until(s.until) < subscribeFor/2 {
		s.until = time.Now().Add(subscribeFor) // a camera that keeps to a shorter time is not asked after every pull
	}
}

// unsubscribe ends the subscription on the camera, which has room for a few only. It runs after ctx ended.
func (e *events) unsubscribe(s *subscription) {
	ctx, cancel := context.WithTimeout(context.Background(), min(e.c.cfg.timeout(), 2*time.Second))
	defer cancel()
	_, _ = e.ask(ctx, s, "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/UnsubscribeRequest", request{op: "Unsubscribe",
		body: `<n:Unsubscribe xmlns:n="` + nsWSNT + `"/>`})
}

// eventOf reads a notification.
func eventOf(n *node) (event, bool) {
	m := n.at("Message", "Message")
	e := event{topic: topicPath(n.str("Topic")), at: m.attr("UtcTime"), operation: m.attr("PropertyOperation")}
	if m == nil || !topicForm.MatchString(e.topic) || len(e.topic) > maxTopic {
		return e, false
	}
	items := func(from string) (out []item) {
		for _, i := range m.at(from).all("SimpleItem") {
			if len(out) < 64 {
				out = append(out, item{name: tidy(i.attr("Name")), value: tidy(i.attr("Value"))})
			}
		}
		return out
	}
	e.source = append(items("Source"), items("Key")...)
	e.data = items("Data")
	return e, true
}

// take keeps what an event says.
func (e *events) take(ev event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.topics[ev.topic]
	if t == nil {
		if len(e.topics) >= maxTopics {
			return
		}
		t = &topicState{on: map[string]bool{}, pulse: map[string]time.Time{}}
		e.topics[ev.topic] = t
	}
	k := ev.sourceKey()
	if ev.operation == "Deleted" {
		delete(t.on, k)
		delete(t.pulse, k)
		return
	}
	t.last = &ev
	on, told := ev.state()
	if _, known := t.on[k]; !known && len(t.on) >= maxSources {
		k = "" // sources without end (an object's number each time) share one
	}
	if told && !on {
		t.ends = true
	}
	delete(t.pulse, k)
	t.on[k] = on || !told
	if t.on[k] && (!told || !t.ends && ev.operation == "" && !e.isProperty(ev.topic)) {
		t.pulse[k] = time.Now().Add(pulseHold)
		if e.timer != nil {
			e.timer.Stop()
		}
		e.timer = time.AfterFunc(pulseHold+10*time.Millisecond, e.tell)
	}
	if ev.topic == "Device/Trigger/Relay" && told {
		for _, s := range ev.source {
			if s.name == "RelayToken" && len(e.outputs) < maxOutputs {
				e.outputs[s.value] = on
			}
		}
	}
}

// knows are the topics the camera declared when its events were opened; known is false before that.
func (e *events) knows() (list []topicKind, known bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.declared, e.declared != nil
}

// isProperty: the camera declares the topic as a state. Under e.mu.
func (e *events) isProperty(topic string) bool {
	for _, d := range e.declared {
		if d.topic == topic {
			return d.property
		}
	}
	return false
}

// tells: the camera has a topic like this, or does not say which it has. Under e.mu.
func (e *events) tells(is func(string) bool) bool {
	if e.declared == nil {
		return true
	}
	for _, d := range e.declared {
		if is(d.topic) {
			return true
		}
	}
	return false
}

// value is an event point's value now: bad while the events are not known.
func (e *events) value(it *pb.Item, a address) *pb.Value {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	id, ms := it.GetItemId(), now.UnixMilli()
	bad := drv.Bad(id, drv.QualityBad, ms)
	if !e.up {
		return bad
	}
	if a.kind == kindMotion {
		on, seen := false, false
		for topic, t := range e.topics {
			if !isMotion(topic) || len(t.on) == 0 {
				continue
			}
			seen, on = true, on || t.active(now)
		}
		if !seen && !e.tells(isMotion) {
			return bad
		}
		return drv.ToValue(id, on, ms)
	}
	t := e.topics[a.name]
	if it.GetWireType() == pb.WireType_BOOL {
		if t == nil && !e.tells(func(s string) bool { return s == a.name }) {
			return bad
		}
		return drv.ToValue(id, t != nil && t.active(now), ms)
	}
	if t == nil || t.last == nil {
		return bad
	}
	ms = t.last.when.UnixMilli()
	switch it.GetWireType() {
	case pb.WireType_STRING:
		if len(t.last.data) == 1 {
			return drv.ToValue(id, t.last.data[0].value, ms)
		}
		raw, _ := json.Marshal(t.last.structure())
		return drv.ToValue(id, string(raw), ms)
	case pb.WireType_JSON:
		return drv.ToValue(id, t.last.structure(), ms)
	}
	for _, d := range t.last.data {
		if f, err := strconv.ParseFloat(d.value, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return drv.ToValue(id, f, ms)
		}
	}
	return bad
}

// output is an output's state as the camera last told it.
func (e *events) output(token string) (on, known bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	on, known = e.outputs[token]
	return on, known
}

// structure is an event as a structure: its topic, time, source and data.
func (e event) structure() map[string]any {
	source, data := map[string]any{}, map[string]any{}
	for _, s := range e.source {
		source[s.name] = s.value
	}
	for _, d := range e.data {
		data[d.name] = plain(d.value)
	}
	return map[string]any{"topic": e.topic, "time": e.at, "source": source, "data": data}
}

// plain is a value as JSON has it: true, false, a number or text.
func plain(s string) any {
	switch s {
	case "true":
		return true
	case "false":
		return false
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && strconv.FormatFloat(f, 'f', -1, 64) == s {
		return f
	}
	return s
}

// marked: the camera calls it a topic. Some mark the folders of their topics too, which nothing is ever told of.
func marked(n *node) bool {
	return strings.EqualFold(n.attr("topic"), "true") || n.attr("topic") == "1"
}

// topics are the event topics the camera declares.
func (c *client) topics(ctx context.Context, at *url.URL) ([]topicKind, error) {
	action := nsEvents + "/EventPortType/GetEventPropertiesRequest"
	out, err := c.call(ctx, request{op: "GetEventProperties", at: at, action: action, header: addressed(action, at.String(), nil),
		body: `<t:GetEventProperties xmlns:t="` + nsEvents + `"/>`})
	if err != nil {
		return nil, err
	}
	return topicsIn(out.at("TopicSet")), nil
}

// topicsIn are the topics of a topic set.
func topicsIn(set *node) []topicKind {
	list := []topicKind{}
	var walk func(n *node, path string)
	walk = func(n *node, path string) {
		for _, k := range n.kids {
			if k.name == "MessageDescription" || len(list) >= maxTopics {
				continue
			}
			p := k.name
			if path != "" {
				p = path + "/" + k.name
			}
			d := k.at("MessageDescription")
			if d != nil || marked(k) && !slices.ContainsFunc(k.kids, func(n *node) bool { return marked(n) || n.at("MessageDescription") != nil }) {
				t := topicKind{topic: p, property: strings.EqualFold(d.attr("IsProperty"), "true") || d.attr("IsProperty") == "1"}
				for _, i := range d.at("Data").all("SimpleItemDescription") {
					t.data = append(t.data, tidy(i.attr("Name")))
					kind := i.attr("Type")
					kind = kind[strings.LastIndex(kind, ":")+1:]
					t.yesNo = t.yesNo || kind == "boolean" || kind == "RelayLogicalState"
				}
				for _, i := range d.at("Source").all("SimpleItemDescription") {
					t.source = append(t.source, tidy(i.attr("Name")))
				}
				if topicForm.MatchString(p) && len(p) <= maxTopic {
					list = append(list, t)
				}
			}
			walk(k, p)
		}
	}
	if set != nil {
		walk(set, "")
	}
	return list
}
