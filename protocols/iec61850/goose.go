// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-iec61850/l2"
	"github.com/otfabric/go-iec61850/rsession"
	"github.com/otfabric/go-iec61850/scl"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// GOOSE is the GOOSE subscriber (connection type iec-61850-goose): every publisher heard on the interface (or, with
// an SCL file, the file's control blocks, checked against it). A point is a member of a control block's data set,
// `<gocbRef>#<member>` (InteropIEDInteropLD/LLN0$GO$gcbAll#0, #7.1 inside a structure), or the stream's state
// (#stNum, #status…); it reads the last message and is reported at each new state. A stream past its
// timeAllowedToLive reads as not connected.
type GOOSE struct {
	open opener // the bus (tests: an in-memory segment)
}

func NewGOOSE() *GOOSE { return &GOOSE{} }

func (GOOSE) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-61850-goose", Label: "IEC 61850 GOOSE", Operations: []string{"read", "subscribe", "browse", "test"}}
}

// The stream's own fields a point can read.
var streamFields = map[string][]pb.WireType{
	"stNum": {pb.WireType_UINT32, pb.WireType_UINT64, pb.WireType_FLOAT64}, "sqNum": {pb.WireType_UINT32, pb.WireType_UINT64, pb.WireType_FLOAT64},
	"confRev": {pb.WireType_UINT32, pb.WireType_UINT64}, "timeAllowedToLive": {pb.WireType_UINT32, pb.WireType_UINT64},
	"status": {pb.WireType_STRING}, "test": {pb.WireType_BOOL}, "simulation": {pb.WireType_BOOL}, "ndsCom": {pb.WireType_BOOL},
	"t": {pb.WireType_DATETIME, pb.WireType_STRING}, "goID": {pb.WireType_STRING}, "datSet": {pb.WireType_STRING},
}

var (
	cbRefRe   = `[A-Za-z0-9_]{1,129}/[A-Za-z0-9_$]{1,129}`
	gooseForm = regexp.MustCompile(`^(` + cbRefRe + `)#(?:(\d{1,4}(?:\.\d{1,4})*)|(stNum|sqNum|confRev|timeAllowedToLive|status|test|simulation|ndsCom|t|goID|datSet))$`)
)

// streamPoint is a parsed GOOSE point: the control block and a member path or a stream field.
type streamPoint struct {
	cb    string
	path  []int
	field string
}

func parseStreamPoint(s string, form *regexp.Regexp, what string) (streamPoint, error) {
	m := form.FindStringSubmatch(s)
	if m == nil {
		return streamPoint{}, fmt.Errorf("%q is not %s", s, what)
	}
	p := streamPoint{cb: m[1], field: m[3]}
	if m[2] != "" {
		for _, f := range strings.Split(m[2], ".") {
			n, _ := strconv.Atoi(f)
			p.path = append(p.path, n)
		}
	}
	return p, nil
}

const gooseAddressFor = "a GOOSE control block's member (<gocbRef>#<member>, e.g. IEDLD1/LLN0$GO$gcb01#0 or #7.1 inside a structure) or its state (#stNum, #sqNum, #status, #confRev, #timeAllowedToLive, #test, #simulation, #ndsCom, #t, #goID, #datSet)"

func (GOOSE) Validate(it *pb.Item) (string, error) {
	p, err := parseStreamPoint(it.GetAddress(), gooseForm, gooseAddressFor)
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("a GOOSE point is one value (a structure is read as json)")
	}
	wires := anyData
	if p.field != "" {
		wires = streamFields[p.field]
	}
	if !slices.Contains(wires, it.GetWireType()) {
		return "", fmt.Errorf("%s is not read as %s", it.GetAddress(), wireName(it.GetWireType()))
	}
	if _, err := streamOptionsOf(it.GetOptionsJson()); err != nil {
		return "", err
	}
	return it.GetAddress(), nil
}

// streamOptions are a GOOSE or SV point's own settings.
type streamOptions struct {
	// QualityMember is the member (of the same control block) holding this value's quality ("1", "7.1"); empty: none.
	QualityMember string `json:"qualityMember"`
	// Value is what a Sampled Values channel reads as over one nominal period: rms, instantaneous, peak, mean.
	Value string `json:"value"`
}

func streamOptionsOf(raw string) (streamOptions, error) {
	var o streamOptions
	if strings.TrimSpace(raw) == "" {
		return o, nil
	}
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return o, fmt.Errorf("the point's options: %w", err)
	}
	if o.QualityMember != "" && !regexp.MustCompile(`^\d{1,4}(\.\d{1,4})*$`).MatchString(o.QualityMember) {
		return o, fmt.Errorf("quality member %q is a member number (1, or 7.1 inside a structure)", o.QualityMember)
	}
	switch o.Value {
	case "", "rms", "instantaneous", "peak", "mean":
	default:
		return o, fmt.Errorf("value %q is not rms, instantaneous, peak or mean", o.Value)
	}
	return o, nil
}

func memberPath(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ".") {
		n, _ := strconv.Atoi(f)
		out = append(out, n)
	}
	return out
}

func gooseConfigOf(configJSON string) (busConfig, *scl.SCL, error) {
	var b busConfig
	if err := json.Unmarshal([]byte(configJSON), &b); err != nil {
		return b, nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if err := b.check(); err != nil {
		return b, nil, err
	}
	doc, err := sclOf(b.SCL)
	return b, doc, err
}

func (p GOOSE) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	b, doc, err := gooseConfigOf(configJSON)
	if err != nil {
		return nil, err
	}
	appIDs, _ := b.appIDs()
	var cbs []goose.ControlBlock
	var groups []l2.MAC
	if doc != nil {
		cbs, err = goose.ControlBlocksFromSCL(doc)
		if err != nil {
			return nil, fmt.Errorf("the GOOSE control blocks of the SCL file: %w", err)
		}
		if len(cbs) == 0 {
			return nil, errors.New("the SCL file has no GOOSE control block")
		}
		for _, cb := range cbs {
			if cb.HasAddress && !cb.Dst.IsZero() {
				groups = append(groups, cb.Dst)
			}
		}
	}
	t, err := p.open.or(b)(rsession.SIGOOSE, l2.EtherTypeGOOSE, groups)
	if err != nil {
		return nil, err
	}
	g := &gooseConn{cfg: b, t: t, streams: map[string]*gooseStream{}, cbs: map[string]*goose.ControlBlock{}, hearing: newHearing(),
		listeners: map[int]func([]string){}}
	sub, err := goose.NewSubscriber(t, goose.SubscriberConfig{})
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	g.sub = sub
	if len(cbs) > 0 {
		for i := range cbs {
			cb := &cbs[i]
			g.cbs[cb.GocbRef] = cb
			sc := cb.SubscriptionConfig()
			sc.AcceptSimulation, sc.Handler = b.AcceptSimulation, g.onEvent
			if len(appIDs) > 0 && !slices.Contains(appIDs, sc.AppIDs[0]) {
				continue
			}
			if _, err := sub.Subscribe(sc); err != nil {
				_ = sub.Close()
				return nil, fmt.Errorf("control block %s: %w", cb.GocbRef, err)
			}
		}
	} else if _, err := sub.Subscribe(goose.SubscriptionConfig{AppIDs: appIDs, AcceptSimulation: b.AcceptSimulation, Handler: g.onEvent}); err != nil {
		_ = sub.Close()
		return nil, err
	}
	rctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	go func() {
		err := sub.Run(rctx)
		if rctx.Err() == nil {
			if err == nil {
				err = errors.New("the network interface stopped delivering frames")
			}
			g.fail(err)
		}
	}()
	if err := g.waitFirst(ctx, b.silence(gooseSilence), "from GOOSE publishers"+g.where()); err != nil {
		_ = g.Close()
		return nil, err
	}
	return g, nil
}

// gooseSilence: a link with no GOOSE message for this long is down (publishers repeat every MaxTime, at most seconds).
const gooseSilence = 10 * time.Second

func (g *gooseConn) where() string {
	if g.cfg.Transport == "udp" {
		return " over UDP"
	}
	return " on " + g.cfg.Interface
}

// gooseStream is the last message of one control block, and its supervision.
type gooseStream struct {
	pdu      goose.PDU
	received time.Time
	status   goose.Status
	sim      bool
	from     string
	ndsCom   bool // the last frame's, accepted or not (the library refuses a frame with ndsCom set)
}

type gooseConn struct {
	cfg    busConfig
	t      l2.Transport
	sub    *goose.Subscriber
	cancel context.CancelFunc
	cbs    map[string]*goose.ControlBlock // from the SCL file

	mu        sync.Mutex
	streams   map[string]*gooseStream
	listeners map[int]func(changed []string)
	next      int

	*hearing
}

// Failed: the interface or the UDP socket failed, or no publisher was heard for the silence (drv.Watcher).
func (g *gooseConn) Failed() <-chan error { return g.failed }

func (g *gooseConn) Close() error {
	g.stop()
	g.cancel()
	return g.sub.Close()
}

func (g *gooseConn) Identity(ctx context.Context) (string, error) {
	g.mu.Lock()
	n := len(g.streams)
	g.mu.Unlock()
	if g.cfg.Transport == "udp" {
		return drv.Identified(ctx, drv.Say("GOOSE subscriber over UDP (R-GOOSE), control blocks heard so far: {n}", "n", n)), nil
	}
	return drv.Identified(ctx, drv.Say("GOOSE subscriber on {interface}, control blocks heard so far: {n}", "interface", g.cfg.Interface, "n", n)), nil
}

// onEvent keeps each control block's last message and state, and tells the subscriptions which changed.
func (g *gooseConn) onEvent(ev goose.Event) {
	ref := ev.State.Stream.GocbRef
	if ev.Frame != nil {
		ref = ev.Frame.PDU.GocbRef
	}
	if ref == "" {
		return
	}
	g.mu.Lock()
	s := g.streams[ref]
	if s == nil {
		s = &gooseStream{}
		g.streams[ref] = s
	}
	// A message after events the queue dropped carries the state whose change may be among them.
	tell := ev.LostBefore > 0
	if ev.Frame != nil {
		s.ndsCom = ev.State.NdsCom
	}
	switch ev.Kind {
	case goose.EventMessage:
		g.hear(time.Now())
		tell = tell || ev.NewState || s.status != goose.StatusOK || s.received.IsZero()
		s.pdu, s.received, s.status, s.sim = ev.Frame.PDU, ev.Received, goose.StatusOK, ev.Frame.Simulation
		if ev.Frame.From.IsValid() {
			s.from = ev.Frame.From.String()
		}
	case goose.EventTimeout:
		tell, s.status = tell || s.status != goose.StatusTimeout, goose.StatusTimeout
	case goose.EventInvalid:
		st := goose.StatusInvalid
		if errors.Is(ev.Err, goose.ErrNeedsCommissioning) {
			st = goose.StatusNeedsCommissioning
		}
		tell, s.status = tell || s.status != st, st
	case goose.EventSupervision:
		tell, s.status = tell || s.status != ev.State.Status, ev.State.Status
	}
	var ls []func([]string)
	if tell {
		for _, l := range g.listeners {
			ls = append(ls, l)
		}
	}
	g.mu.Unlock()
	for _, l := range ls {
		l([]string{ref})
	}
}

// firstMessage: how long a read waits for a control block not heard yet (its retransmission reaches MaxTime).
const firstMessage = 2 * time.Second

func (g *gooseConn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	deadline := time.Now().Add(firstMessage)
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		p, err := parseStreamPoint(it.GetAddress(), gooseForm, gooseAddressFor)
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
			continue
		}
		for {
			g.mu.Lock()
			_, heard := g.streams[p.cb]
			g.mu.Unlock()
			if heard || time.Now().After(deadline) || ctx.Err() != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		out[i] = g.value(it, p)
	}
	return out, nil
}

// value: a point's value from its control block's last message.
func (g *gooseConn) value(it *pb.Item, p streamPoint) *pb.Value {
	g.mu.Lock()
	s, ok := g.streams[p.cb]
	var st gooseStream
	if ok {
		st = *s
	}
	g.mu.Unlock()
	if !ok || st.received.IsZero() {
		return drv.Bad(it.GetItemId(), drv.QualityNotConnected, nowMs())
	}
	q := uint32(drv.QualityGood)
	switch {
	case st.status == goose.StatusTimeout:
		q = drv.QualityNotConnected
	case st.status == goose.StatusInvalid || st.pdu.Test:
		q = drv.QualityBad
	case st.status == goose.StatusNeedsCommissioning:
		q = drv.QualityLastKnown // the publisher's messages are refused: the last accepted values are held
	}
	at := st.pdu.T
	if p.field != "" {
		v := map[string]any{"stNum": uint64(st.pdu.StNum), "sqNum": uint64(st.pdu.SqNum), "confRev": uint64(st.pdu.ConfRev),
			"timeAllowedToLive": uint64(st.pdu.TimeAllowedToLive), "status": st.status.String(), "test": st.pdu.Test,
			"simulation": st.sim, "ndsCom": st.ndsCom, "t": st.pdu.T.UTC(), "goID": st.pdu.GoID, "datSet": st.pdu.DatSet}[p.field]
		fq := uint32(drv.QualityGood)
		if p.field != "status" && st.status == goose.StatusTimeout {
			fq = drv.QualityNotConnected
		}
		return pointValue(it, v, fq, st.received)
	}
	v, ts, ok := gooseMember(st.pdu.AllData, g.typesOf(p.cb), p.path)
	if !ok {
		return drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
	}
	if o, _ := streamOptionsOf(it.GetOptionsJson()); o.QualityMember != "" && q == drv.QualityGood {
		if qv, _, ok := gooseMember(st.pdu.AllData, nil, memberPath(o.QualityMember)); ok {
			if qq, err := decodeQuality(qv); err == nil {
				q = quality(qq)
			}
		}
	}
	return pointValue(it, goValue(v, ts, ""), q, at)
}

// typesOf: the members' types from the SCL file (names a structure's members), when the file has the control block.
func (g *gooseConn) typesOf(cb string) []mms.TypeSpec {
	if c, ok := g.cbs[cb]; ok {
		return c.MemberTypes()
	}
	return nil
}

// gooseMember: a member of a data set (and an element inside a structured member) with its type when known.
func gooseMember(all []*mms.Value, types []mms.TypeSpec, path []int) (*mms.Value, *mms.TypeSpec, bool) {
	if len(path) == 0 || path[0] >= len(all) {
		return nil, nil, false
	}
	v := all[path[0]]
	var ts *mms.TypeSpec
	if path[0] < len(types) {
		t := types[path[0]]
		ts = &t
	}
	for _, i := range path[1:] {
		els, ok := v.Structure()
		if !ok {
			els, ok = v.ArrayElements()
		}
		if !ok || i >= len(els) {
			return nil, nil, false
		}
		v = els[i]
		if ts != nil && ts.Type == mms.ValueTypeStructure && i < len(ts.Elements) {
			t := ts.Elements[i].Type
			ts = &t
		} else if ts != nil && ts.Type == mms.ValueTypeArray {
			ts = ts.Element
		} else {
			ts = nil
		}
	}
	return v, ts, true
}

// Cyclic: a GOOSE message's new state (a trip, a breaker position) is reported with that message, so the host sends
// it on at once and not gathered for a while (drv.Cyclic).
func (g *gooseConn) Cyclic() bool { return true }

// Subscribe reports a control block's points at every new state, and when it times out or recovers.
func (g *gooseConn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	byCB := map[string][]*pb.Item{}
	points := map[uint32]streamPoint{}
	for _, it := range items {
		p, err := parseStreamPoint(it.GetAddress(), gooseForm, gooseAddressFor)
		if err != nil {
			report([]*pb.Value{drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())})
			continue
		}
		byCB[p.cb] = append(byCB[p.cb], it)
		points[it.GetItemId()] = p
	}
	send := func(cbs []string) {
		var out []*pb.Value
		for _, cb := range cbs {
			for _, it := range byCB[cb] {
				out = append(out, g.value(it, points[it.GetItemId()]))
			}
		}
		if len(out) > 0 {
			report(out)
		}
	}
	g.mu.Lock()
	id := g.next
	g.next++
	g.listeners[id] = send
	g.mu.Unlock()
	all := make([]string, 0, len(byCB))
	for cb := range byCB {
		all = append(all, cb)
	}
	send(all) // what is known now (not connected until heard)
	return func() {
		g.mu.Lock()
		delete(g.listeners, id)
		g.mu.Unlock()
	}, nil
}

// Browse lists the control blocks heard (or the SCL file's), each with its members and state.
func (g *gooseConn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if req.GetFrom() == "" {
		select { // a fresh connection hears its publishers within a retransmission or two
		case <-ctx.Done():
		case <-time.After(firstMessage):
		}
	}
	g.mu.Lock()
	heard := map[string]goose.PDU{}
	for k, s := range g.streams {
		if !s.received.IsZero() {
			heard[k] = s.pdu
		}
	}
	g.mu.Unlock()
	return browseStreams(req, send, g.cbs, heard)
}

// BrowseModel lists the SCL file's control blocks without opening the interface (drv.ModelBrowser).
func (GOOSE) BrowseModel(ctx context.Context, configJSON string, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) (bool, error) {
	var b busConfig
	if err := json.Unmarshal([]byte(configJSON), &b); err != nil || strings.TrimSpace(b.SCL) == "" {
		return false, nil
	}
	doc, err := sclOf(b.SCL)
	if err != nil {
		return true, err
	}
	cbs, err := goose.ControlBlocksFromSCL(doc)
	if err != nil {
		return true, err
	}
	byRef := map[string]*goose.ControlBlock{}
	for i := range cbs {
		byRef[cbs[i].GocbRef] = &cbs[i]
	}
	return true, browseStreams(req, send, byRef, nil)
}

func browseStreams(req *pb.BrowseRequest, send func(*pb.BrowseNode) error, cbs map[string]*goose.ControlBlock, heard map[string]goose.PDU) error {
	from := req.GetFrom()
	if from == "" {
		refs := map[string]bool{}
		for k := range cbs {
			refs[k] = true
		}
		for k := range heard {
			refs[k] = true
		}
		keys := make([]string, 0, len(refs))
		for k := range refs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			var desc drv.Words
			if cb, ok := cbs[k]; ok {
				desc = drv.Say("GoID {goID}, data set {dataSet}, APPID {appID}, {members} members", "goID", cb.GoID, "dataSet", cb.DatSet, "appID", fmt.Sprintf("0x%04X", cb.AppID), "members", len(cb.Members))
			} else if p, ok := heard[k]; ok {
				desc = drv.Say("GoID {goID}, data set {dataSet}, {members} members", "goID", p.GoID, "dataSet", p.DatSet, "members", len(p.AllData))
			}
			if err := send(drv.Described(&pb.BrowseNode{Address: k, Name: k, HasChildren: true}, desc)); err != nil {
				return err
			}
		}
		return nil
	}
	cb, inSCL := cbs[from]
	p, isHeard := heard[from]
	if !inSCL && !isHeard {
		return fmt.Errorf("no GOOSE control block %s has been heard (nor is it in the SCL file)", from)
	}
	n := len(p.AllData)
	if inSCL {
		n = len(cb.Members)
	}
	for i := 0; i < n; i++ {
		name, desc := fmt.Sprintf("Member %d", i), ""
		w := pb.WireType_JSON
		var texts *pb.ValueTexts
		if inSCL && i < len(cb.Members) {
			m := cb.Members[i]
			name, desc = m.Ref, "["+m.FC+"]"
			mt := m.Type
			w = wireOf(&mt, lastName(m.Ref))
			if lastName(m.Ref) == "stVal" && mt.Type == mms.ValueTypeBitString && (mt.Size == 2 || mt.Size == -2) {
				texts = dbposTexts
			}
		} else if i < len(p.AllData) {
			w = wireOfValue(p.AllData[i])
			if bits, ok := p.AllData[i].BitStringLength(); ok && bits == 2 { // named by nothing: a double point sends 2 bits
				texts = dbposTexts
			}
		}
		if err := send(&pb.BrowseNode{Address: fmt.Sprintf("%s#%d", from, i), Name: name, Parent: from, Readable: true, WireType: w, Count: 1, Description: desc, ValueTexts: texts}); err != nil {
			return err
		}
	}
	for _, f := range []struct{ name, desc string }{{"stNum", "State number (counts state changes)"}, {"sqNum", "Sequence number (counts retransmissions)"},
		{"status", "ok, timeout, invalid, waiting"}, {"confRev", "Configuration revision"}, {"timeAllowedToLive", "Milliseconds the message holds"},
		{"test", "Test flag"}, {"ndsCom", "Needs commissioning"}, {"t", "Time of the last state change"}, {"goID", "GoID"}, {"datSet", "Data set"}} {
		w := streamFields[f.name][0]
		if err := send(&pb.BrowseNode{Address: from + "#" + f.name, Name: f.name, Parent: from, Readable: true, WireType: w, Count: 1, Description: f.desc}); err != nil {
			return err
		}
	}
	return nil
}

func lastName(ref string) string {
	ref = strings.TrimSuffix(ref, "]")
	if i := strings.LastIndexAny(ref, ".$/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// wireOfValue: the wire type a received value reads as (its type unknown but for the value itself).
func wireOfValue(v *mms.Value) pb.WireType {
	switch v.Type() {
	case mms.ValueTypeBoolean:
		return pb.WireType_BOOL
	case mms.ValueTypeInteger:
		return pb.WireType_INT32
	case mms.ValueTypeUnsigned:
		return pb.WireType_UINT32
	case mms.ValueTypeFloat:
		if v.FloatWidth() == 64 {
			return pb.WireType_FLOAT64
		}
		return pb.WireType_FLOAT32
	case mms.ValueTypeBitString:
		if n, _ := v.BitStringLength(); n >= 13 {
			return pb.WireType_JSON
		}
		return pb.WireType_UINT8
	case mms.ValueTypeVisibleString, mms.ValueTypeMmsString:
		return pb.WireType_STRING
	case mms.ValueTypeOctetString:
		return pb.WireType_BYTES
	case mms.ValueTypeUTCTime, mms.ValueTypeBinaryTime:
		return pb.WireType_DATETIME
	}
	return pb.WireType_JSON
}

// Write: a subscriber writes nothing (the publishers own their data sets).
func (g *gooseConn) Write(_ context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	return refuseWrites(items, "a GOOSE point is read only: the publishing IED owns it"), nil
}

func refuseWrites(items []*pb.WriteItem, why string) []*pb.WriteStatus {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Error: why}
	}
	return out
}

// counted is a number of things in words: "1 control block", "3 control blocks".
func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
