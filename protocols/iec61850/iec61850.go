// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec61850 is the gateway's IEC 61850 driver on otfabric's go-iec61850: the MMS client of an IED (points by
// object reference with their quality and time, reports, controls, data sets, logs, files, setting groups; browse live
// or from the SCL file) and the GOOSE and Sampled Values subscribers. Addresses are in address.go, goose.go and sv.go.
package iec61850

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Protocol is the MMS client (connection type iec-61850).
type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-61850", Label: "IEC 61850 (MMS)", Operations: []string{"read", "write", "subscribe", "browse", "discover", "test", "select"}}
}

// tagOptions are a point's own settings (edge-contract tagOptions of iec-61850); a control's left empty take the
// connection's.
type tagOptions struct {
	OrCat          string `json:"orCat"`
	OrIdent        string `json:"orIdent"`
	InterlockCheck string `json:"interlockCheck"` // yes, no; empty: as the connection
	SynchroCheck   string `json:"synchroCheck"`
	Test           string `json:"controlTest"`
	OperateDelayMs int    `json:"operateDelayMs"`
	JournalHours   int    `json:"journalHours"`
	JournalEntries int    `json:"journalEntries"`
}

func optionsOf(raw string) (tagOptions, error) {
	var o tagOptions
	if strings.TrimSpace(raw) == "" {
		return o, nil
	}
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return o, fmt.Errorf("the point's options: %w", err)
	}
	if _, err := orCat(o.OrCat); err != nil {
		return o, err
	}
	for _, v := range []string{o.InterlockCheck, o.SynchroCheck, o.Test} {
		if v != "" && v != "yes" && v != "no" {
			return o, fmt.Errorf("%q is not yes, no or empty (as the connection)", v)
		}
	}
	if o.OperateDelayMs < 0 || o.JournalHours < 0 || o.JournalEntries < 0 {
		return o, errors.New("the point's operate delay, journal hours and journal entries are 0 or more")
	}
	return o, nil
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("an IEC 61850 point is one value (an array or a structure is read as json)")
	}
	if !slices.Contains(a.wires(), it.GetWireType()) {
		return "", fmt.Errorf("%s is not read or written as %s", a.key(), wireName(it.GetWireType()))
	}
	if _, err := optionsOf(it.GetOptionsJson()); err != nil {
		return "", err
	}
	return a.key(), nil
}

func (p Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	c, err := configOf(configJSON)
	if err != nil {
		return nil, err
	}
	doc, err := c.sclDoc()
	if err != nil {
		return nil, err
	}
	opts, err := c.dialOptions(ctx, doc)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, c.timeout()+5*time.Second)
	defer cancel()
	cl, err := iec.Dial(dctx, c.addr(), opts)
	if err != nil {
		return nil, fmt.Errorf("IEC 61850 server at %s: %w", c.addr(), err)
	}
	cn := newConn(c, cl, doc)
	go cn.watch()
	return cn, nil
}

func configOf(configJSON string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	return c, c.check()
}

type conn struct {
	cfg  Config
	cl   *iec.Client
	doc  *sclDoc
	done chan struct{}

	mu       sync.Mutex
	types    map[string]*mms.TypeSpec // reference → its MMS type, as the server declares it
	models   map[string]iec.CtlModel  // control → its control model
	statusOf map[string]iec.Ref       // control → the attribute its status is read from
	heldMs   map[string]uint32        // control → how long the device keeps a selection of it
	selected map[string]*sequence     // handle → the control sequence selected
	ctlNum   uint8                    // the last control number used

	failed    chan error
	failOnce  sync.Once
	closeOnce sync.Once
	reports   *reporter
}

func newConn(c Config, cl *iec.Client, doc *sclDoc) *conn {
	cn := &conn{cfg: c, cl: cl, doc: doc, done: make(chan struct{}), types: map[string]*mms.TypeSpec{}, models: map[string]iec.CtlModel{},
		statusOf: map[string]iec.Ref{}, heldMs: map[string]uint32{}, selected: map[string]*sequence{}, failed: make(chan error, 1)}
	cn.reports = newReporter(cn)
	return cn
}

// watch: an association the server ends or loses is a failed connection (the SDK redials).
func (c *conn) watch() {
	select {
	case <-c.cl.Done():
		c.fail(c.cl.Err())
	case <-c.done:
	}
}

func (c *conn) fail(err error) {
	if err == nil {
		err = errors.New("the server ended the association")
	}
	c.failOnce.Do(func() { c.failed <- err })
}

// Failed: the association ended (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	c.reports.close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.cl.Close(ctx)
}

// Identity: the server's vendor, model and revision (MMS Identify), else its logical devices.
func (c *conn) Identity(ctx context.Context) (string, error) {
	id, err := c.cl.MMS().Identify(ctx)
	if err == nil {
		return drv.Identified(ctx, drv.Say("{device} (IEC 61850 server at {address})", "device", strings.TrimSpace(fmt.Sprintf("%s %s %s", id.Vendor, id.Model, id.Revision)), "address", c.cfg.addr())), nil
	}
	lds, lerr := c.cl.ListLogicalDevices(ctx)
	if lerr != nil {
		return "", fmt.Errorf("the server answered neither Identify (%v) nor its directory: %w", err, lerr)
	}
	names := make([]string, len(lds))
	for i, ld := range lds {
		names[i] = ld.Name
	}
	return drv.Identified(ctx, drv.Say("IEC 61850 server at {address}, logical devices {devices}", "address", c.cfg.addr(), "devices", strings.Join(names, ", "))), nil
}

// typeOf: a reference's MMS type, asked once.
func (c *conn) typeOf(ctx context.Context, ref iec.Ref) (*mms.TypeSpec, error) {
	k := ref.String()
	c.mu.Lock()
	ts, ok := c.types[k]
	c.mu.Unlock()
	if ok {
		return ts, nil
	}
	ts, err := c.cl.GetVariableType(ctx, ref)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.types[k] = ts
	c.mu.Unlock()
	return ts, nil
}

// ---- reading -------------------------------------------------------------------------------------------------------

// fcdOf: the functional-constrained data object a data attribute belongs to (LD/LN.DO[FC]): it is read whole, so the
// quality and time beside the attribute come with it.
func fcdOf(r iec.Ref) iec.Ref {
	return iec.Ref{LD: r.LD, LN: r.LN, Path: r.Path[:1], FC: r.FC}
}

// within: the attribute at path inside a data object's value, with the quality and time nearest above it.
func within(v *mms.Value, ts *mms.TypeSpec, path []string) (val *mms.Value, vt *mms.TypeSpec, q *iec.Quality, t *iec.Timestamp, err error) {
	val, vt = v, ts
	look := func(s *mms.Value, st *mms.TypeSpec) {
		els, ok := s.Structure()
		if !ok || st == nil || st.Type != mms.ValueTypeStructure || len(st.Elements) != len(els) {
			return
		}
		for i, e := range st.Elements {
			switch e.Name {
			case "q":
				if qq, err := iec.DecodeQuality(els[i]); err == nil {
					q = &qq
				}
			case "t":
				if tt, err := iec.DecodeTimestamp(els[i]); err == nil {
					t = &tt
				}
			}
		}
	}
	look(val, vt)
	for _, name := range path {
		els, ok := val.Structure()
		if !ok || vt == nil || vt.Type != mms.ValueTypeStructure || len(vt.Elements) != len(els) {
			return nil, nil, nil, nil, fmt.Errorf("%s is not inside the data object the server sent", name)
		}
		found := false
		for i, e := range vt.Elements {
			if e.Name == name {
				et := e.Type
				val, vt, found = els[i], &et, true
				break
			}
		}
		if !found {
			return nil, nil, nil, nil, fmt.Errorf("the data object has no %s", name)
		}
		look(val, vt)
	}
	return val, vt, q, t, nil
}

// fetch is one reference read for the batch, and the points it serves.
type fetch struct {
	ref   iec.Ref
	value *mms.Value
	err   error
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	refs := map[string]*fetch{}
	var order []string
	want := func(r iec.Ref) {
		k := r.String()
		if _, ok := refs[k]; !ok {
			refs[k] = &fetch{ref: r}
			order = append(order, k)
		}
	}
	type planned struct {
		a     address
		whole iec.Ref // what is read
		path  []string
	}
	plans := make([]*planned, len(items))
	for i, it := range items {
		a, err := parse(it.GetAddress())
		if err != nil || !a.readable() {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
			continue
		}
		switch a.kind {
		case kindData:
			p := &planned{a: a, whole: a.ref}
			if on(c.cfg.PointQuality, true) && len(a.ref.Path) > 0 {
				p.whole, p.path = fcdOf(a.ref), a.ref.Path[1:]
			}
			plans[i] = p
			want(p.whole)
		case kindControl:
			st, err := c.statusRef(ctx, a.ref)
			if err != nil {
				if c.lost(err) {
					return nil, err
				}
				out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
				continue
			}
			p := &planned{a: a, whole: st, path: nil}
			if on(c.cfg.PointQuality, true) {
				p.whole, p.path = fcdOf(st), st.Path[1:]
			}
			plans[i] = p
			want(p.whole)
		default:
			v, err := c.readOther(ctx, it, a)
			if err != nil && c.lost(err) {
				return nil, err
			}
			out[i] = v
		}
	}
	if len(order) > 0 {
		list := make([]iec.Ref, len(order))
		for i, k := range order {
			list[i] = refs[k].ref
		}
		for start := 0; start < len(list); start += readChunk {
			end := min(start+readChunk, len(list))
			res, err := c.cl.ReadMultiple(ctx, list[start:end])
			if err != nil {
				if c.lost(err) {
					return nil, err
				}
				for _, r := range list[start:end] {
					refs[r.String()].err = err
				}
				continue
			}
			for _, r := range res {
				f := refs[r.Ref.String()]
				if f == nil {
					continue
				}
				if r.Err != nil {
					f.err = r.Err
				} else if r.Value != nil {
					f.value = r.Value.MMS()
				}
			}
		}
	}
	for i, p := range plans {
		if p == nil {
			continue
		}
		it := items[i]
		f := refs[p.whole.String()]
		if f.err != nil || f.value == nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
			continue
		}
		ts, err := c.typeOf(ctx, p.whole)
		if err != nil {
			if c.lost(err) {
				return nil, err
			}
			ts = nil
		}
		out[i] = c.valueOf(it, f.value, ts, p.path)
	}
	return out, nil
}

// fileNonExistent is MMS's file error file-non-existent (ISO 9506-2).
const fileNonExistent = 7

// readChunk: how many references one MMS Read carries.
const readChunk = 64

// valueOf: a point's value from the data it was read in (the data object, when the point is an attribute of it).
func (c *conn) valueOf(it *pb.Item, whole *mms.Value, ts *mms.TypeSpec, path []string) *pb.Value {
	v, vt, q, t, err := within(whole, ts, path)
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, nowMs())
	}
	name := ""
	if len(path) > 0 {
		name = path[len(path)-1]
	}
	qual := uint32(drv.QualityGood)
	var at time.Time
	if q != nil && name != "q" {
		qual = quality(*q)
	}
	if t != nil && name != "t" && !t.IsZero() {
		at = t.Time
	}
	return pointValue(it, goValue(v, vt, name), qual, at)
}

// statusRef: the attribute a control's status is read from: stVal (ST), else mxVal (MX).
func (c *conn) statusRef(ctx context.Context, ctl iec.Ref) (iec.Ref, error) {
	k := ctl.String()
	c.mu.Lock()
	r, ok := c.statusOf[k]
	c.mu.Unlock()
	if ok {
		return r, nil
	}
	var last error
	for _, cand := range []struct {
		fc   iec.FunctionalConstraint
		name string
	}{{iec.FCST, "stVal"}, {iec.FCMX, "mxVal"}} {
		r := iec.Ref{LD: ctl.LD, LN: ctl.LN, Path: append(slices.Clone(ctl.Path), cand.name), FC: cand.fc}
		if _, err := c.typeOf(ctx, r); err != nil {
			last = err
			continue
		}
		c.mu.Lock()
		c.statusOf[k] = r
		c.mu.Unlock()
		return r, nil
	}
	return iec.Ref{}, fmt.Errorf("%s[CO] has no status (stVal or mxVal): %w", ctl, last)
}

// lost: the error means the association is gone (the SDK redials), not that one point failed.
func (c *conn) lost(err error) bool {
	if errors.Is(err, iec.ErrClosed) || errors.Is(err, mms.ErrClosed) {
		c.fail(err)
		return true
	}
	return false
}

func nowMs() int64 { return time.Now().UnixMilli() }

// readOther reads a data set, a journal, a file or the directory, a setting group or the server's identity.
func (c *conn) readOther(ctx context.Context, it *pb.Item, a address) (*pb.Value, error) {
	var v any
	var err error
	switch a.kind {
	case kindDataSet:
		v, err = c.readDataSet(ctx, a)
	case kindJournal:
		v, err = c.readJournal(ctx, it, a)
	case kindFile:
		var data []byte
		data, _, err = c.cl.ReadFile(ctx, a.name)
		if err == nil && it.GetWireType() == pb.WireType_STRING {
			v = string(data)
		} else {
			v = data
		}
	case kindDeleteFile:
		_, ferr := c.cl.GetFileAttributes(ctx, a.name)
		var se *mms.ServiceError
		switch {
		case ferr == nil:
			v = false
		case errors.As(ferr, &se) && se.Class == mms.ErrorClassFile && se.Code == fileNonExistent:
			v = true
		default:
			err = ferr
		}
	case kindDirectory:
		var files []iec.FileEntry
		files, err = c.cl.ListFiles(ctx, a.name)
		list := make([]map[string]any, len(files))
		for i, f := range files {
			e := map[string]any{"name": f.Name, "size": f.Size}
			if !f.LastModified.IsZero() {
				e["lastModified"] = f.LastModified.UTC().Format(time.RFC3339)
			}
			list[i] = e
		}
		v = list
	case kindSettingGroup:
		var info *iec.SettingGroupInfo
		info, err = c.cl.GetSettingGroupInfo(ctx, a.ld)
		if err == nil {
			switch a.name {
			case "active":
				v = uint64(info.ActSG)
			case "edit":
				v = uint64(info.EditSG)
			default:
				m := map[string]any{"numOfSGs": info.NumOfSGs, "actSG": info.ActSG, "editSG": info.EditSG, "cnfEdit": info.CnfEdit, "resvTms": info.ResvTms}
				if !info.LActTm.IsZero() {
					m["lActTm"] = info.LActTm.Time.UTC().Format(time.RFC3339Nano)
				}
				v = m
			}
		}
	case kindServer:
		if a.name == "identity" {
			var id *mms.ServerIdentity
			id, err = c.cl.MMS().Identify(ctx)
			if err == nil {
				v = map[string]any{"vendor": id.Vendor, "model": id.Model, "revision": id.Revision}
			}
		} else {
			var st *mms.ServerStatus
			st, err = c.cl.MMS().Status(ctx)
			if err == nil {
				v = map[string]any{"logical": int(st.Logical), "physical": int(st.Physical), "logicalText": fmt.Sprint(st.Logical), "physicalText": fmt.Sprint(st.Physical)}
			}
		}
	}
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, nowMs()), err
	}
	return pointValue(it, v, drv.QualityGood, time.Time{}), nil
}

// readDataSet: a data set's members by their references, each with its value.
func (c *conn) readDataSet(ctx context.Context, a address) (any, error) {
	vals, err := c.cl.ReadDataSet(ctx, a.ld, a.name)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, m := range vals {
		key := m.Member.Ref.String()
		if m.Err != nil || m.Value == nil {
			out[key] = map[string]any{"error": fmt.Sprint(m.Err)}
			continue
		}
		ts, _ := c.typeOf(ctx, m.Member.Ref)
		name := ""
		if n := len(m.Member.Ref.Path); n > 0 {
			name = m.Member.Ref.Path[n-1]
		}
		out[key] = goValue(m.Value.MMS(), ts, name)
	}
	return out, nil
}

// readJournal: a log's newest entries (the point's journalEntries, 100 unless set) of the last journalHours (24).
func (c *conn) readJournal(ctx context.Context, it *pb.Item, a address) (any, error) {
	o, _ := optionsOf(it.GetOptionsJson())
	hours, most := o.JournalHours, o.JournalEntries
	if hours == 0 {
		hours = 24
	}
	if most == 0 {
		most = 100
	}
	entries, err := c.cl.ReadJournalAll(ctx, a.ld, a.name, time.Now().Add(-time.Duration(hours)*time.Hour), time.Time{})
	if err != nil {
		return nil, err
	}
	if len(entries) > most {
		entries = entries[len(entries)-most:]
	}
	out := make([]map[string]any, len(entries))
	for i, e := range entries {
		vars := map[string]any{}
		for _, jv := range e.Variables {
			if jv.Value != nil {
				vars[jv.Tag] = goValue(jv.Value.MMS(), nil, "")
			}
		}
		out[i] = map[string]any{"entryId": hex.EncodeToString(e.EntryID), "time": e.OccurrenceTime.UTC().Format(time.RFC3339Nano), "values": vars}
	}
	return out, nil
}
