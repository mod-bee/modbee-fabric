// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-mms"
)

// The controller as an IEC 61850 GOOSE publisher (protocol iec61850-goose-publisher, IEC 61850-8-1): the program's
// variables of its list as the data set of one GOOSE control block, sent as Ethernet frames on an interface of the
// controller. otfabric's go-iec61850 publisher sends a new state (stNum+1, sqNum 0) when a value changes, then
// retransmits it after MinTime, doubling to the MaxTime heartbeat (8-1 Annex C). Each member has its variable's MMS
// type (a TIME: an Integer of milliseconds). Raw Ethernet: the fabric program needs CAP_NET_RAW.
func init() {
	registerServer("iec61850-goose-publisher", serverKind{start: goStart, again: goAgain, sendOnly: true})
}

// gooseOpen opens the interface's raw Ethernet transport (a test's: an in-memory hub).
var gooseOpen = goose.Open

type goSettings struct {
	Interface    string `json:"interface"`
	Destination  string `json:"destination"`
	AppID        string `json:"appId"` // hexadecimal, as SCL writes it
	VLANID       *int   `json:"vlanId"`
	VLANPriority int    `json:"vlanPriority"`
	GocbRef      string `json:"gocbRef"`
	DataSet      string `json:"dataSet"`
	GoID         string `json:"goId"`
	ConfRev      int64  `json:"confRev"`
	MinTimeMs    int    `json:"minTimeMs"`
	MaxTimeMs    int    `json:"maxTimeMs"`
}

// goMember is a member of the data set: its variable's tag and type.
type goMember struct {
	tag string
	typ plc.Type
}

type goServing struct {
	pub    *goose.Publisher
	tr     goose.Transport
	cancel context.CancelFunc
	done   chan struct{}
	key    string
	set    goSettings

	mu       sync.Mutex
	members  []goMember
	byTag    map[string][]int
	values   []*mms.Value
	sendErrs uint64
	lastErr  string
}

// goConfig is the publisher's configuration from the node: the library's, its members and the variables.
func goConfig(n *plc.Node) (goSettings, goose.PublisherConfig, []goMember, []plc.Var, map[string]bool, error) {
	set := goSettings{Interface: "eth0", Destination: "01-0C-CD-01-00-01", AppID: "1001", VLANPriority: 4, ConfRev: 1,
		MinTimeMs: int(goose.DefaultMinTime / time.Millisecond), MaxTimeMs: int(goose.DefaultMaxTime / time.Millisecond)}
	var cfg goose.PublisherConfig
	fail := func(err error) (goSettings, goose.PublisherConfig, []goMember, []plc.Var, map[string]bool, error) {
		return set, cfg, nil, nil, nil, err
	}
	if err := n.SettingsInto(&set); err != nil {
		return fail(err)
	}
	set.Interface, set.GocbRef, set.DataSet, set.GoID = strings.TrimSpace(set.Interface), strings.TrimSpace(set.GocbRef), strings.TrimSpace(set.DataSet), strings.TrimSpace(set.GoID)
	if set.Interface == "" {
		return fail(fmt.Errorf("GOOSE needs the network interface it is sent on"))
	}
	dst, err := goose.ParseMAC(strings.TrimSpace(set.Destination))
	if err != nil {
		return fail(fmt.Errorf("%q is not a MAC address (01-0C-CD-01-00-01)", set.Destination))
	}
	if dst[0]&0x01 == 0 {
		return fail(fmt.Errorf("the destination %s is not a multicast address (01-0C-CD-01-00-00 to 01-0C-CD-01-01-FF)", set.Destination))
	}
	appID, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(set.AppID), "0x"), 16, 16)
	if err != nil || appID > 0x3FFF {
		return fail(fmt.Errorf("the APPID %q is not 0000 to 3FFF (hexadecimal)", set.AppID))
	}
	if set.GocbRef == "" {
		return fail(fmt.Errorf("GOOSE needs the control block's reference (GoCB reference)"))
	}
	if set.DataSet == "" {
		return fail(fmt.Errorf("GOOSE needs the data set's reference"))
	}
	if set.ConfRev < 0 || set.ConfRev > 0xFFFFFFFF {
		return fail(fmt.Errorf("the confRev is 0 to 4294967295"))
	}
	if set.MinTimeMs < 1 || set.MaxTimeMs < 1 {
		return fail(fmt.Errorf("the minimum and maximum times are at least 1 ms"))
	}
	if set.MinTimeMs > set.MaxTimeMs {
		return fail(fmt.Errorf("the minimum time (%d ms) is longer than the maximum time (%d ms)", set.MinTimeMs, set.MaxTimeMs))
	}
	cfg = goose.PublisherConfig{Dst: dst, AppID: uint16(appID), GocbRef: set.GocbRef, DatSet: set.DataSet, GoID: set.GoID,
		ConfRev: uint32(set.ConfRev), MinTime: time.Duration(set.MinTimeMs) * time.Millisecond, MaxTime: time.Duration(set.MaxTimeMs) * time.Millisecond}
	if set.VLANID != nil {
		if *set.VLANID < 0 || *set.VLANID > 4095 || set.VLANPriority < 0 || set.VLANPriority > 7 {
			return fail(fmt.Errorf("the VLAN ID is 0 to 4095 and its priority 0 to 7"))
		}
		cfg.VLAN = &goose.VLAN{ID: uint16(*set.VLANID), Priority: uint8(set.VLANPriority)}
	}
	_, base, err := rowsOf[struct{}](n, "members")
	if err != nil {
		return fail(err)
	}
	var members []goMember
	for i := range base {
		v := base[i].Variable
		if goValueOf(v.Type, nil) == nil {
			return fail(fmt.Errorf("%s: a %s is not sent by GOOSE", v.Name, v.Type))
		}
		members = append(members, goMember{tag: v.Name, typ: v.Type})
		base[i].Access = "read" // the program's values out, nothing in
	}
	if len(members) == 0 {
		return fail(fmt.Errorf("no members: the list has no variables"))
	}
	vars, w := served(base)
	return set, cfg, members, vars, w, nil
}

// goValueOf is a value of the program as its member's MMS value: BOOL a Boolean, the signed integers and TIME (ms) an
// Integer, the unsigned ones and the bit strings (BYTE...LWORD) an Unsigned, REAL a 32-bit and LREAL a 64-bit
// Floating point, STRING a VisibleString. No value yet (nil): the type's zero. nil when the type is not sent.
func goValueOf(t plc.Type, v any) *mms.Value {
	switch t {
	case plc.BOOL:
		b, _ := v.(bool)
		return mms.NewBoolean(b)
	case plc.SINT, plc.INT, plc.DINT, plc.LINT, plc.TIME:
		var n int64
		switch x := v.(type) {
		case int64:
			n = x
		case time.Duration:
			n = x.Milliseconds()
		}
		return mms.NewInteger(n)
	case plc.USINT, plc.BYTE, plc.UINT, plc.WORD, plc.UDINT, plc.DWORD, plc.ULINT, plc.LWORD:
		u, _ := v.(uint64)
		return mms.NewUnsigned(u)
	case plc.REAL:
		f, _ := v.(float64)
		return mms.NewFloat32(float32(f))
	case plc.LREAL:
		f, _ := v.(float64)
		return mms.NewFloat64(f)
	case plc.STR:
		s, _ := v.(string)
		return mms.NewVisibleString(s)
	}
	return nil
}

// goKey is what makes a publisher: a change of it starts the publisher again.
func goKey(set goSettings, members []goMember) string {
	b, _ := json.Marshal(struct {
		S goSettings
		M []string
	}{set, func() []string {
		out := make([]string, len(members))
		for i, m := range members {
			out[i] = m.tag + ":" + string(m.typ)
		}
		return out
	}()})
	return string(b)
}

// goOpenError says why the interface cannot send Ethernet frames, with what to do about it.
func goOpenError(iface string, err error) error {
	if errors.Is(err, goose.ErrPermission) {
		return fmt.Errorf("interface %s: %w (raw Ethernet needs CAP_NET_RAW: a Linux service holds it in its unit; in Docker cap_add NET_RAW gives it to a process running as root)", iface, err)
	}
	return fmt.Errorf("interface %s: %w", iface, err)
}

func goStart(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, members, vars, w, err := goConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	// The first state is the program's newest values (a variable without one yet: its type's zero).
	values := make([]*mms.Value, len(members))
	byTag := map[string][]int{}
	for i, m := range members {
		var x any
		if t != nil {
			if v, ok := t.env.Value(vars[i].V); ok {
				x = v
			}
		}
		values[i] = goValueOf(m.typ, x)
		byTag[m.tag] = append(byTag[m.tag], i)
	}
	cfg.Values = values
	tr, err := gooseOpen(set.Interface, goose.TransportOptions{})
	if err != nil {
		return nil, nil, nil, goOpenError(set.Interface, err)
	}
	pub, err := goose.NewPublisher(tr, cfg)
	if err != nil {
		_ = tr.Close()
		return nil, nil, nil, err
	}
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	g := &goServing{pub: pub, tr: tr, cancel: cancel, done: make(chan struct{}), key: goKey(set, members), set: set,
		members: members, byTag: byTag, values: values}
	go func() {
		defer close(g.done)
		_ = pub.Run(rctx)
	}()
	logf("GOOSE publisher %s on %s to %s, APPID %04X: %d members, %d to %d ms", set.GocbRef, set.Interface, cfg.Dst, cfg.AppID, len(members), set.MinTimeMs, set.MaxTimeMs)
	return g, vars, w, nil
}

// goAgain keeps the publisher running when nothing that makes it changed; otherwise it is made again.
func goAgain(s serving, n *plc.Node, _ *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*goServing)
	set, _, members, vars, w, err := goConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	if goKey(set, members) != cur.key {
		return false, nil, nil, nil
	}
	return true, vars, w, nil
}

// SetValues takes the program's values into the data set: when one differs, the data set is sent as a new state.
func (g *goServing) SetValues(vals []northbound.Value) {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := make([]*mms.Value, len(g.values))
	copy(next, g.values)
	changed := false
	for _, v := range vals {
		for _, i := range g.byTag[v.ID] {
			x := goValueOf(g.members[i].typ, v.V)
			if !x.Equal(next[i]) {
				next[i], changed = x, true
			}
		}
	}
	if !changed {
		return
	}
	if err := g.pub.Publish(next); err != nil {
		g.lastErr = err.Error()
		return
	}
	g.values, g.lastErr = next, ""
}

func (g *goServing) Stop() {
	g.cancel()
	_ = g.pub.Close()
	<-g.done
	_ = g.tr.Close()
}

// goView is the publisher's status for the IDE: its state (publishing, failing), why it fails, the frames sent and
// the sequence numbers of the newest one.
type goView struct {
	State       string `json:"state"`
	Error       string `json:"lastError,omitempty"`
	Sent        uint64 `json:"sent"`
	SendErrors  uint64 `json:"sendErrors,omitempty"`
	SendDropped uint64 `json:"sendDropped,omitempty"`
	StNum       uint32 `json:"stNum"`
	SqNum       uint32 `json:"sqNum"`
	Interface   string `json:"interface"`
	Members     int    `json:"members"`
}

func (g *goServing) view() any {
	st := g.pub.State()
	g.mu.Lock()
	defer g.mu.Unlock()
	out := goView{State: "publishing", Sent: st.Sent, SendErrors: st.SendErrors, SendDropped: st.SendDropped, StNum: st.StNum,
		SqNum: st.SqNum, Interface: g.set.Interface, Members: len(g.members)}
	failedSince := st.SendErrors > g.sendErrs // a send that failed since the last look
	g.sendErrs = st.SendErrors
	switch {
	case g.lastErr != "":
		out.State, out.Error = "failing", g.lastErr
	case failedSince:
		out.State, out.Error = "failing", "the interface refused what was sent"
	}
	return out
}
