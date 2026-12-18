// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-iec61850/l2"
	"github.com/otfabric/go-iec61850/rsession"
	"github.com/otfabric/go-iec61850/sv"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// SV is the Sampled Values subscriber (connection type iec-61850-sv): merging units' streams, 9-2LE (four currents in
// amperes, four voltages in volts) or laid out by the SCL file's data sets. A point is `<svID>#<channel>` (MU01#IA, or
// #3 for the layout's fourth value) and reads the channel over one nominal period (its RMS unless the point says
// otherwise) with the channel's quality, or the stream's state (#smpCnt, #rate, #lost, #status…). A stream that stops
// reads as not connected.
type SV struct {
	open opener // the bus (tests: an in-memory segment)
}

func NewSV() *SV { return &SV{} }

func (SV) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-61850-sv", Label: "IEC 61850 Sampled Values", Operations: []string{"read", "subscribe", "browse", "test"}}
}

// The 9-2LE channels, in data set order.
var leChannels = []string{"IA", "IB", "IC", "IN", "VA", "VB", "VC", "VN"}

var (
	svForm = regexp.MustCompile(`^([^#\s]{1,129})#(?:(IA|IB|IC|IN|VA|VB|VC|VN)|(\d{1,4})|(smpCnt|rate|lost|status|smpSynch|confRev|asdus|simulation))$`)
	svWire = map[string][]pb.WireType{
		"smpCnt": {pb.WireType_UINT16, pb.WireType_UINT32}, "rate": {pb.WireType_FLOAT64, pb.WireType_FLOAT32}, "lost": {pb.WireType_UINT64, pb.WireType_UINT32},
		"status": {pb.WireType_STRING}, "smpSynch": {pb.WireType_UINT8}, "confRev": {pb.WireType_UINT32}, "asdus": {pb.WireType_UINT64, pb.WireType_UINT32},
		"simulation": {pb.WireType_BOOL},
	}
	svNumbers = []pb.WireType{pb.WireType_FLOAT64, pb.WireType_FLOAT32, pb.WireType_INT32, pb.WireType_INT64, pb.WireType_BOOL, pb.WireType_UINT32, pb.WireType_JSON, pb.WireType_DATETIME}
)

const svAddressFor = "a Sampled Values stream's channel (<svID>#IA … #VN for 9-2LE, or #<n> for the SCL layout's value) or its state (#smpCnt, #rate, #lost, #status, #smpSynch, #confRev, #asdus, #simulation)"

type svPoint struct {
	svID    string
	channel int // 9-2LE channel or the layout's value; -1 for a stream field
	field   string
}

func parseSV(s string) (svPoint, error) {
	m := svForm.FindStringSubmatch(s)
	if m == nil {
		return svPoint{}, fmt.Errorf("%q is not %s", s, svAddressFor)
	}
	p := svPoint{svID: m[1], channel: -1, field: m[4]}
	if m[2] != "" {
		p.channel = slices.Index(leChannels, m[2])
	} else if m[3] != "" {
		p.channel, _ = strconv.Atoi(m[3])
		p.field = "#"
	}
	return p, nil
}

func (SV) Validate(it *pb.Item) (string, error) {
	p, err := parseSV(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("a Sampled Values point is one value")
	}
	wires := svNumbers
	if p.field != "" && p.field != "#" {
		wires = svWire[p.field]
	}
	if !slices.Contains(wires, it.GetWireType()) {
		return "", fmt.Errorf("%s is not read as %s", it.GetAddress(), wireName(it.GetWireType()))
	}
	if _, err := streamOptionsOf(it.GetOptionsJson()); err != nil {
		return "", err
	}
	return it.GetAddress(), nil
}

// svConfig is an SV connection's settings: the bus, and how its streams are laid out.
type svConfig struct {
	busConfig
	Profile          string  `json:"profile"`          // 9-2LE, scl
	NominalFrequency float64 `json:"nominalFrequency"` // Hz: 50 unless set
	StreamTimeoutMs  int     `json:"streamTimeoutMs"`  // a stream silent this long has stopped (0: 100 ms)
}

func svConfigOf(configJSON string) (svConfig, error) {
	var c svConfig
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	if err := c.check(); err != nil {
		return c, err
	}
	switch c.Profile {
	case "", "9-2LE":
	case "scl":
		if strings.TrimSpace(c.SCL) == "" {
			return c, errors.New("streams laid out by an SCL file need the file")
		}
	default:
		return c, fmt.Errorf("profile %q is not 9-2LE or scl", c.Profile)
	}
	if c.NominalFrequency == 0 {
		c.NominalFrequency = 50
	}
	if c.NominalFrequency < 1 || c.NominalFrequency > 1000 || c.StreamTimeoutMs < 0 {
		return c, errors.New("the nominal frequency is 1 to 1000 Hz and the stream timeout 0 or more milliseconds")
	}
	return c, nil
}

func (p SV) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	c, err := svConfigOf(configJSON)
	if err != nil {
		return nil, err
	}
	appIDs, _ := c.appIDs()
	var cbs []sv.ControlBlock
	var groups []l2.MAC
	if c.Profile == "scl" {
		doc, err := sclOf(c.SCL)
		if err != nil {
			return nil, err
		}
		if cbs, err = sv.ControlBlocksFromSCL(doc); err != nil {
			return nil, fmt.Errorf("the Sampled Values control blocks of the SCL file: %w", err)
		}
		if len(cbs) == 0 {
			return nil, errors.New("the SCL file has no Sampled Values control block")
		}
		for _, cb := range cbs {
			if cb.HasAddress && !cb.Dst.IsZero() {
				groups = append(groups, cb.Dst)
			}
		}
	}
	t, err := p.open.or(c.busConfig)(rsession.SISV, l2.EtherTypeSV, groups)
	if err != nil {
		return nil, err
	}
	s := &svConn{cfg: c, streams: map[string]*svStream{}, listeners: map[int]func(string){}, layouts: map[string]*sv.ControlBlock{}, hearing: newHearing()}
	sub, err := sv.NewSubscriber(t, sv.SubscriberConfig{AcceptSimulation: c.AcceptSimulation})
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	s.sub = sub
	timeout := time.Duration(c.StreamTimeoutMs) * time.Millisecond
	if len(cbs) > 0 {
		for i := range cbs {
			cb := &cbs[i]
			s.layouts[cb.SvID] = cb
			sc := cb.SubscriptionConfig()
			if len(appIDs) > 0 && len(sc.AppIDs) > 0 && !slices.Contains(appIDs, sc.AppIDs[0]) {
				continue
			}
			sc.NominalFrequency, sc.Timeout, sc.OnASDU = c.NominalFrequency, timeout, s.onSample
			ss, err := sub.Subscribe(sc)
			if err != nil {
				_ = sub.Close()
				return nil, fmt.Errorf("control block %s: %w", cb.SvCBRef, err)
			}
			s.subs = append(s.subs, ss)
		}
	} else {
		ss, err := sub.Subscribe(sv.SubscriptionConfig{AppIDs: appIDs, Layout: sv.LELayout, SampleSize: sv.LESampleSize, NominalFrequency: c.NominalFrequency, Timeout: timeout, OnASDU: s.onSample})
		if err != nil {
			_ = sub.Close()
			return nil, err
		}
		s.subs = append(s.subs, ss)
	}
	rctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	for _, ss := range s.subs {
		go s.watch(rctx, ss)
	}
	go func() {
		err := sub.Run(rctx)
		if rctx.Err() == nil {
			if err == nil {
				err = errors.New("the network interface stopped delivering frames")
			}
			s.fail(err)
		}
	}()
	where := " on " + c.Interface
	if c.Transport == "udp" {
		where = " over UDP"
	}
	if err := s.waitFirst(ctx, c.silence(svSilence), "from Sampled Values publishers"+where); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// svSilence: a link with no sample for this long is down (merging units send thousands a second).
const svSilence = 2 * time.Second

// svStream is one stream's last period of samples per channel, and its counters.
type svStream struct {
	window   int         // samples in one nominal period
	rings    [][]float64 // per channel, the last window samples
	quals    []sv.Quality
	next     int
	filled   int
	last     time.Time
	smpCnt   uint16
	smpSynch uint8
	confRev  uint32
	sim      bool
	members  []string
}

type svConn struct {
	cfg     svConfig
	sub     *sv.Subscriber
	subs    []*sv.Subscription
	cancel  context.CancelFunc
	layouts map[string]*sv.ControlBlock // by svID, from the SCL file

	mu        sync.Mutex
	streams   map[string]*svStream
	listeners map[int]func(svID string)
	next      int

	*hearing
}

// Failed: the interface or the UDP socket failed, or no sample was heard for the silence (drv.Watcher).
func (s *svConn) Failed() <-chan error { return s.failed }

func (s *svConn) Close() error {
	s.stop()
	s.cancel()
	return s.sub.Close()
}

func (s *svConn) Identity(ctx context.Context) (string, error) {
	s.mu.Lock()
	n := len(s.streams)
	s.mu.Unlock()
	if s.cfg.Transport == "udp" {
		return drv.Identified(ctx, drv.Say("Sampled Values subscriber over UDP (R-SV), streams heard so far: {n}", "n", n)), nil
	}
	return drv.Identified(ctx, drv.Say("Sampled Values subscriber on {interface}, streams heard so far: {n}", "interface", s.cfg.Interface, "n", n)), nil
}

// samplesPerPeriod: how many samples one nominal period holds, from the ASDU's smpRate and smpMod, else from 9-2LE's
// sample counter (it wraps at the samples per second).
func samplesPerPeriod(a *sv.ASDU, perSecond int, f float64) int {
	if a.HasSmpRate && a.SmpRate > 0 {
		switch {
		case !a.HasSmpMod || a.SmpMod == sv.SmpPerPeriod:
			return int(a.SmpRate)
		case a.SmpMod == sv.SmpPerSec:
			return max(1, int(math.Round(float64(a.SmpRate)/f)))
		}
		return 1
	}
	if perSecond > 0 {
		return max(1, int(math.Round(float64(perSecond)/f)))
	}
	return sv.LESmpRateProtection
}

// onSample keeps a sample of every channel.
func (s *svConn) onSample(smp *sv.Sample) {
	s.hear(time.Now())
	a := smp.ASDU
	var vals []float64
	var quals []sv.Quality
	var members []string
	if cb, ok := s.layouts[a.SvID]; ok {
		decoded, err := cb.Layout.Decode(a.Sample)
		if err != nil {
			return
		}
		for i, v := range decoded {
			f, q := 0.0, sv.QualityGood
			if cb.Layout[i] == sv.KindQuality {
				qq, _ := sv.QualityFromValue(v)
				q = qq
				f = float64(qq)
			} else if x, _, _, _, err := number(goValue(v, nil, "")); err == nil {
				f = x
			}
			vals, quals = append(vals, f), append(quals, q)
		}
		members = layoutNames(cb)
	} else {
		var le sv.LESample
		if err := sv.DecodeLE(a.Sample, &le); err != nil {
			return
		}
		for i := 0; i < 4; i++ {
			vals, quals = append(vals, sv.Amps(le.Current[i].Value)), append(quals, le.Current[i].Q)
		}
		for i := 0; i < 4; i++ {
			vals, quals = append(vals, sv.Volts(le.Voltage[i].Value)), append(quals, le.Voltage[i].Q)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streams[a.SvID]
	wrap := 0
	if st != nil && a.SmpCnt < st.smpCnt && st.smpCnt > 0 {
		wrap = int(st.smpCnt) + 1
	}
	w := samplesPerPeriod(a, wrap, s.cfg.NominalFrequency)
	if st == nil || len(st.rings) != len(vals) || (wrap > 0 && st.window != w) {
		if st != nil && wrap == 0 {
			w = st.window
		}
		st = &svStream{window: w, rings: make([][]float64, len(vals))}
		for i := range st.rings {
			st.rings[i] = make([]float64, w)
		}
		s.streams[a.SvID] = st
	}
	for i, v := range vals {
		st.rings[i][st.next] = v
	}
	st.next = (st.next + 1) % st.window
	st.filled = min(st.filled+1, st.window)
	st.quals, st.members = quals, members
	st.last, st.smpCnt, st.smpSynch, st.confRev, st.sim = smp.Received, a.SmpCnt, a.SmpSynch, a.ConfRev, smp.Frame != nil && smp.Frame.Simulation
}

// layoutNames: each value of an SCL layout named by its data set member.
func layoutNames(cb *sv.ControlBlock) []string {
	var out []string
	for _, m := range cb.Members {
		for k := range m.Kinds {
			n := m.Ref + " [" + m.FC + "]"
			if len(m.Kinds) > 1 {
				n += fmt.Sprintf(" (%d)", k)
			}
			out = append(out, n)
		}
	}
	return out
}

func svQuality(q sv.Quality) uint32 {
	switch {
	case q.Validity() == sv.QualityInvalid || q&sv.QualityTest != 0:
		return drv.QualityBad
	case q&(sv.QualityOldData|sv.QualityOperatorBlocked) != 0:
		return drv.QualityStale
	case q.Validity() == sv.QualityQuestionable || q&sv.QualitySubstituted != 0:
		return drv.QualityLastKnown
	}
	return drv.QualityGood
}

// stopped: a stream silent past the stream timeout (100 ms unless set) has stopped.
func (s *svConn) stopped(st *svStream) bool {
	timeout := time.Duration(s.cfg.StreamTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = sv.DefaultTimeout
	}
	return time.Since(st.last) > timeout
}

func (s *svConn) stats(svID string) (sv.Stats, bool) {
	for _, sub := range s.subs {
		for _, st := range sub.Stats() {
			if st.Stream.SvID == svID {
				return st, true
			}
		}
	}
	return sv.Stats{}, false
}

func (s *svConn) value(it *pb.Item, p svPoint) *pb.Value {
	s.mu.Lock()
	st := s.streams[p.svID]
	var snap svStream
	if st != nil {
		snap = *st
		snap.rings = make([][]float64, len(st.rings))
		for i := range st.rings {
			snap.rings[i] = slices.Clone(st.rings[i])
		}
	}
	s.mu.Unlock()
	if st == nil {
		return drv.Bad(it.GetItemId(), drv.QualityNotConnected, nowMs())
	}
	stats, _ := s.stats(p.svID)
	down := s.stopped(&snap) || stats.Status == sv.StatusTimeout
	if p.field != "" && p.field != "#" {
		status := stats.Status.String()
		if down {
			status = sv.StatusTimeout.String()
		}
		v := map[string]any{"smpCnt": uint64(snap.smpCnt), "rate": stats.Rate, "lost": stats.Lost, "status": status, "smpSynch": uint64(snap.smpSynch),
			"confRev": uint64(snap.confRev), "asdus": stats.ASDUs, "simulation": snap.sim}[p.field]
		q := uint32(drv.QualityGood)
		if down && p.field != "status" {
			q = drv.QualityNotConnected
		}
		return pointValue(it, v, q, snap.last)
	}
	if p.channel < 0 || p.channel >= len(snap.rings) {
		return drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
	}
	if down {
		return drv.Bad(it.GetItemId(), drv.QualityNotConnected, snap.last.UnixMilli())
	}
	o, _ := streamOptionsOf(it.GetOptionsJson())
	ring := snap.rings[p.channel][:snap.filled]
	if snap.filled == snap.window {
		ring = snap.rings[p.channel]
	}
	var v float64
	switch o.Value {
	case "instantaneous":
		v = snap.rings[p.channel][(snap.next-1+snap.window)%snap.window]
	case "peak":
		for _, x := range ring {
			v = math.Max(v, math.Abs(x))
		}
	case "mean":
		for _, x := range ring {
			v += x
		}
		v /= float64(max(len(ring), 1))
	default:
		for _, x := range ring {
			v += x * x
		}
		v = math.Sqrt(v / float64(max(len(ring), 1)))
	}
	q := svQuality(snap.quals[p.channel])
	if o.QualityMember != "" {
		var qi int
		qi, _ = strconv.Atoi(o.QualityMember)
		if qi >= 0 && qi < len(snap.quals) {
			q = svQuality(snap.quals[qi])
		}
	}
	return pointValue(it, v, q, snap.last)
}

func (s *svConn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	deadline := time.Now().Add(time.Second)
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		p, err := parseSV(it.GetAddress())
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
			continue
		}
		for {
			s.mu.Lock()
			st := s.streams[p.svID]
			full := st != nil && st.filled == st.window
			s.mu.Unlock()
			if full && p.field == "rate" {
				stats, _ := s.stats(p.svID)
				full = stats.Rate > 0
			}
			if full || time.Now().After(deadline) || ctx.Err() != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		out[i] = s.value(it, p)
	}
	return out, nil
}

// watch tells the subscriptions of a stream's events that change what its points read: it timed out or came back,
// its smpSynch or confRev changed, an ASDU was refused.
func (s *svConn) watch(ctx context.Context, ss *sv.Subscription) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ss.Events():
			if !ok {
				return
			}
			switch ev.Kind {
			case sv.EventTimeout, sv.EventRestored, sv.EventSynch, sv.EventConfRev, sv.EventInvalid:
				s.mu.Lock()
				ls := make([]func(string), 0, len(s.listeners))
				for _, l := range s.listeners {
					ls = append(ls, l)
				}
				s.mu.Unlock()
				for _, l := range ls {
					l(ev.Stream.SvID)
				}
			}
		}
	}
}

// Subscribe reports the streams' points at the period (a stream is a continuous waveform: each period's value), and
// a stream's points at once when it times out, comes back, or its smpSynch or confRev changes.
func (s *svConn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	type sub struct {
		it *pb.Item
		p  svPoint
	}
	var all []sub
	bySV := map[string][]sub{}
	for _, it := range items {
		p, err := parseSV(it.GetAddress())
		if err != nil {
			report([]*pb.Value{drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())})
			continue
		}
		all = append(all, sub{it, p})
		bySV[p.svID] = append(bySV[p.svID], sub{it, p})
	}
	// values: a channel over less than a period of a stream just heard waits for the next report.
	values := func(subs []sub) {
		out := make([]*pb.Value, 0, len(subs))
		for _, x := range subs {
			if x.p.field == "" || x.p.field == "#" {
				s.mu.Lock()
				st := s.streams[x.p.svID]
				part := st != nil && st.filled < st.window
				s.mu.Unlock()
				if part {
					continue
				}
			}
			out = append(out, s.value(x.it, x.p))
		}
		if len(out) > 0 {
			report(out)
		}
	}
	sctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	id := s.next
	s.next++
	s.listeners[id] = func(svID string) {
		if sctx.Err() == nil {
			values(bySV[svID])
		}
	}
	s.mu.Unlock()
	go func() {
		t := time.NewTicker(time.Duration(max(periodMs, 100)) * time.Millisecond)
		defer t.Stop()
		for {
			values(all)
			select {
			case <-sctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() {
		cancel()
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}, nil
}

func (s *svConn) Write(_ context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	return refuseWrites(items, "a Sampled Values point is read only: the merging unit owns it"), nil
}

// Browse lists the streams heard (or the SCL file's), each with its channels and state.
func (s *svConn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if req.GetFrom() == "" {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	s.mu.Lock()
	heard := map[string]int{}
	for k, st := range s.streams {
		heard[k] = len(st.rings)
	}
	s.mu.Unlock()
	return browseSV(req, send, s.layouts, heard)
}

// BrowseModel lists the SCL file's streams without opening the interface (drv.ModelBrowser).
func (SV) BrowseModel(ctx context.Context, configJSON string, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) (bool, error) {
	var c svConfig
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil || c.Profile != "scl" || strings.TrimSpace(c.SCL) == "" {
		return false, nil
	}
	doc, err := sclOf(c.SCL)
	if err != nil {
		return true, err
	}
	cbs, err := sv.ControlBlocksFromSCL(doc)
	if err != nil {
		return true, err
	}
	layouts := map[string]*sv.ControlBlock{}
	for i := range cbs {
		layouts[cbs[i].SvID] = &cbs[i]
	}
	return true, browseSV(req, send, layouts, nil)
}

func browseSV(req *pb.BrowseRequest, send func(*pb.BrowseNode) error, layouts map[string]*sv.ControlBlock, heard map[string]int) error {
	from := req.GetFrom()
	if from == "" {
		ids := map[string]bool{}
		for k := range layouts {
			ids[k] = true
		}
		for k := range heard {
			ids[k] = true
		}
		keys := make([]string, 0, len(ids))
		for k := range ids {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			desc := "9-2LE stream"
			if cb, ok := layouts[k]; ok {
				desc = fmt.Sprintf("%s, data set %s, %d samples (%s)", cb.SvCBRef, cb.DatSet, cb.SmpRate, cb.SmpMod)
			}
			if err := send(&pb.BrowseNode{Address: k, Name: k, HasChildren: true, Description: desc}); err != nil {
				return err
			}
		}
		return nil
	}
	if cb, ok := layouts[from]; ok {
		for i, n := range layoutNames(cb) {
			w := pb.WireType_FLOAT64
			if cb.Layout[i] == sv.KindQuality {
				w = pb.WireType_JSON
			}
			if err := send(&pb.BrowseNode{Address: fmt.Sprintf("%s#%d", from, i), Name: n, Parent: from, Readable: true, WireType: w, Count: 1,
				Description: cb.Layout[i].String()}); err != nil {
				return err
			}
		}
	} else if _, ok := heard[from]; ok {
		for i, ch := range leChannels {
			unit := "A"
			if i >= 4 {
				unit = "V"
			}
			if err := send(drv.Described(&pb.BrowseNode{Address: from + "#" + ch, Name: ch, Parent: from, Readable: true, WireType: pb.WireType_FLOAT64, Count: 1}, drv.Say("RMS over one period, {unit}", "unit", unit))); err != nil {
				return err
			}
		}
	} else {
		return fmt.Errorf("no Sampled Values stream %s has been heard (nor is it in the SCL file)", from)
	}
	for _, f := range []struct{ name, desc string }{{"smpCnt", "Sample counter"}, {"rate", "Samples per second received"}, {"lost", "Samples lost"},
		{"status", "ok, timeout, invalid"}, {"smpSynch", "Synchronisation (0 none, 1 local, 2 global)"}, {"confRev", "Configuration revision"},
		{"asdus", "Samples received"}, {"simulation", "Simulated stream"}} {
		if err := send(&pb.BrowseNode{Address: from + "#" + f.name, Name: f.name, Parent: from, Readable: true, WireType: svWire[f.name][0], Count: 1, Description: f.desc}); err != nil {
			return err
		}
	}
	return nil
}
