// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package canopenserver is the gateway's CANopen node (northbound): the gateway as a CANopen slave (CiA 301) on a CAN
// bus, its object dictionary holding the gateway's tags by the map an administrator keeps in core. A CANopen master
// reads and writes them by SDO (expedited, segmented and block) and exchanges them by PDO; the node follows NMT, sends
// its heartbeat, consumes SYNC, answers LSS when its node-ID is a master's to give, and raises an emergency while a
// mapped tag's value is not good. It is otfabric's go-canopen node: a read of a tag whose value is not good (or while
// core is silent) is refused with abort code 0x08000024 (no data available); a master's write (SDO download or RPDO)
// goes through core's one write path before the dictionary takes it, a write core refuses is aborted with 0x08000020
// (data cannot be transferred or stored), and a read-only row is refused by its access right (0x06010002).
package canopenserver

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	canbus "github.com/otfabric/go-canbus"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/eds"
	"github.com/otfabric/go-canopen/emcy"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/sdo"
	"github.com/otfabric/go-canopen/store"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path.
type Writer interface {
	// Write writes through core; nil when written. hardware: the device behind the gateway is not there.
	Write(ctx context.Context, tagID string, value any, client string) (hardware bool, err error)
}

// Status is how the node is doing, as it posts it to core: the shared counts (an SDO access or a PDO's write is one
// request), and the node's own: its node-ID, its NMT state, the bus, the emergencies active.
type Status struct {
	northbound.Status
	NodeID      int      `json:"nodeId"`
	State       string   `json:"state"`
	Bus         string   `json:"bus"`
	BusUp       bool     `json:"busUp"`
	Emergencies []string `json:"emergencies"`
}

// writeBudget bounds a write through core: a master's SDO wait is about a second, an RPDO's none.
const writeBudget = 5 * time.Second

// Server is the node, made from the config and the live values it is given.
type Server struct {
	w     Writer
	log   func(format string, a ...any)
	st    *northbound.Stats
	store string // the file the node keeps its LSS node-ID in

	stale atomic.Bool
	id    atomic.Int32 // the node's node-ID now (0: no node)

	// okmu guards ok, which the dictionary's hooks read on the services' goroutines (never under mu: a TPDO reads its
	// mapped objects while a value is set).
	okmu sync.RWMutex
	ok   map[*placed]bool

	// sdoWrites counts the SDO downloads under way by object (index<<8 | sub-index): the SDO server's authorizer is
	// asked just before the dictionary's write hook runs, so a hook with one counted is an SDO's, else an RPDO's.
	sdomu     sync.Mutex
	sdoWrites map[uint32]int

	mu      sync.Mutex
	cfg     *compiled
	version int
	values  map[string]northbound.Value
	emcy    map[uint16]bool
	bus     *canbus.Bus
	n       *node.Node
	d       *od.Dictionary
	hooks   []func()
	eds     []byte
	busUp   bool
	onEDS   func([]byte)

	// open reaches the bus and up says whether it is still there (canlink's, but for tests).
	open   func(context.Context, canlink.Link, string) (canbus.Transport, error)
	up     func(canlink.Link) error
	manage func(canlink.Link, string, can.Managed) error
}

// busOpen and busUp are canlink's: a SocketCAN interface must be there and up.
func busOpen(ctx context.Context, l canlink.Link, frames string) (canbus.Transport, error) {
	if l.SocketCAN() {
		if err := canlink.InterfaceUp(l.Interface); err != nil {
			return nil, err
		}
	}
	return canlink.Open(ctx, l, frames, false)
}

func busUp(l canlink.Link) error {
	if l.SocketCAN() {
		return canlink.InterfaceUp(l.Interface)
	}
	return nil
}

// New returns a node that writes through w, keeps its LSS node-ID in storeFile, and logs with logf.
func New(w Writer, storeFile string, logf func(string, ...any)) *Server {
	return &Server{w: w, log: logf, st: northbound.NewStats(), store: storeFile, values: map[string]northbound.Value{},
		ok: map[*placed]bool{}, emcy: map[uint16]bool{}, sdoWrites: map[uint32]int{}, open: busOpen, up: busUp, manage: can.ManageInterface}
}

// OnEDS is called with the node's EDS each time its dictionary is made.
func (s *Server) OnEDS(f func([]byte)) { s.onEDS = f }

// Version is the config's version the node serves.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Fail keeps an error for the status (and logs it the first time).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// Status is what the node reports to core.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Status{Status: s.st.View(), Emergencies: []string{}}
	if s.cfg != nil {
		out.Bus = s.cfg.cfg.Link.Where()
	}
	out.BusUp = s.busUp
	if s.n != nil {
		out.NodeID, out.State = int(s.n.NodeID()), s.n.State().String()
		if p := s.n.EMCY(); p != nil {
			for _, c := range p.Active() {
				out.Emergencies = append(out.Emergencies, fmt.Sprintf("0x%04X", c))
			}
		}
	}
	return out
}

// EDS is the node's EDS (nil before its dictionary is made).
func (s *Server) EDS() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eds
}

// SetConfig takes a config: a changed map is applied to the running dictionary in place (objects added and removed,
// the PDOs' mapping rewritten); a changed bus or node setting makes the node again (it boots up anew).
func (s *Server) SetConfig(cfg Config) error {
	c, err := cfg.compile()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	remake := s.n != nil && s.cfg.node() != c.node()
	old := s.cfg
	s.cfg, s.version = c, cfg.Version
	if s.n == nil {
		return nil
	}
	if remake {
		s.log("making the node again: its bus or node settings changed")
		s.closeLocked()
		return s.openLocked()
	}
	s.remapLocked(old)
	return nil
}

// Start opens the bus and starts the node with the config taken.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openLocked()
}

// Stop closes the node and the bus.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

// Up says whether the bus is still there; a failed one is closed (Start opens it again). Its transport reporting it
// down counts (an slcan adapter's stream ended: the bus goes on, backing off, and is never done).
func (s *Server) Up() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bus == nil {
		return false
	}
	failed := s.bus.State() == canbus.StateDown
	select {
	case <-s.bus.Done():
		failed = true
	default:
	}
	if !failed {
		failed = s.up(s.cfg.cfg.Link) != nil
	}
	if !failed && s.cfg.cfg.Managed.Manage {
		if err := can.RecoverBusOff(s.cfg.cfg.Link, s.cfg.cfg.frames(), s.cfg.cfg.Managed); err != nil {
			s.Fail("%v", err)
		}
	}
	if failed {
		s.closeLocked()
	}
	return !failed
}

func (s *Server) closeLocked() {
	for _, h := range s.hooks {
		h()
	}
	s.hooks = nil
	if s.n != nil {
		_ = s.n.Close()
		s.n = nil
		s.id.Store(0)
	}
	if s.bus != nil {
		_ = s.bus.Close()
		s.bus = nil
	}
	s.busUp = false
}

// openLocked opens the bus and makes the node: the standard communication objects, the map's objects, the PDOs'
// mapping and transmission, the hooks; then it boots up. mu is held.
func (s *Server) openLocked() error {
	c := s.cfg
	cfg := c.cfg
	if err := s.manage(cfg.Link, cfg.frames(), cfg.Managed); err != nil {
		return err
	}
	t, err := s.open(context.Background(), cfg.Link, cfg.frames())
	if err != nil {
		return err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(cfg.Link.Where()))
	if err != nil {
		_ = t.Close()
		return err
	}
	id := canopen.NodeID(cfg.NodeID)
	if cfg.LSS {
		id = lss.Unconfigured
	}
	entries := 8
	for _, p := range c.points {
		if p.tpdo > 0 || p.rpdo > 0 {
			entries = max(entries, s.entriesIn(p))
		}
	}
	d, err := od.Standard(od.Config{NodeID: id, DeviceType: cfg.DeviceType, VendorID: cfg.VendorID, ProductCode: cfg.ProductCode,
		Revision: cfg.Revision, SerialNumber: cfg.SerialNumber, DeviceName: cfg.DeviceName, SoftwareVersion: cfg.SoftwareVersion,
		HeartbeatMs: uint16(cfg.HeartbeatMs), ErrorHistory: 8, RPDOs: max(4, c.rpdos), TPDOs: max(4, c.tpdos), MappingEntries: entries,
		NodeGuarding: true, Time: true})
	if err != nil {
		_ = b.Close()
		return err
	}
	if cfg.SyncWindowUs > 0 {
		_ = d.SetUint(od.IndexSyncWindow, 0, uint64(cfg.SyncWindowUs))
	}
	for _, o := range c.objects() {
		if err := d.Add(o); err != nil {
			_ = b.Close()
			return err
		}
	}
	if err := s.pdosLocked(d, c); err != nil {
		_ = b.Close()
		return err
	}
	opts := []node.Option{node.WithStore(store.NewFile(s.store)), node.WithSDOServerOptions(sdo.WithAuthorizer(s.sdoDownload)), node.WithStateHandler(func(ch nmt.StateChange) {
		s.id.Store(int32(ch.Node))
		s.log("node %d: NMT %s", ch.Node, ch.To)
	})}
	if cfg.LSS {
		opts = append(opts, node.WithLSS())
	}
	if cfg.AutoStart {
		opts = append(opts, node.WithAutoStart())
	}
	if cfg.FD {
		opts = append(opts, node.WithFD(true))
	}
	n, err := node.New(b, d, opts...)
	if err != nil {
		_ = b.Close()
		return err
	}
	s.bus, s.n, s.d, s.busUp = b, n, d, true
	s.id.Store(int32(n.NodeID()))
	s.okmu.Lock()
	s.ok = map[*placed]bool{}
	s.okmu.Unlock()
	s.emcy = map[uint16]bool{}
	s.hookLocked(c.points)
	for _, p := range c.points {
		if v, ok := s.values[p.pt.TagID]; ok {
			s.putLocked(p, v)
		}
	}
	s.edsLocked()
	if err := n.Start(); err != nil {
		s.closeLocked()
		return err
	}
	return nil
}

// entriesIn is the number of rows mapped into p's PDO.
func (s *Server) entriesIn(p *placed) int {
	n := 0
	for _, q := range s.cfg.points {
		if q.pt.PDO == p.pt.PDO {
			n++
		}
	}
	return n
}

// pdosLocked writes the PDOs' mapping and transmission from the map: each PDO maps its rows in map order; one that maps
// none is made not valid (COB-ID bit 31), so it never sends an empty frame.
func (s *Server) pdosLocked(d *od.Dictionary, c *compiled) error {
	cfg := c.cfg
	set := func(i uint16, sub uint8, x uint64) error {
		if err := d.SetUint(i, sub, x); err != nil {
			return fmt.Errorf("0x%04X sub %d: %w", i, sub, err)
		}
		return nil
	}
	for _, kind := range []struct {
		comm, mapping uint16
		count         int
		number        func(*placed) int
	}{
		{0x1800, 0x1A00, max(4, c.tpdos), func(p *placed) int { return p.tpdo }},
		{0x1400, 0x1600, max(4, c.rpdos), func(p *placed) int { return p.rpdo }},
	} {
		for n := 1; n <= kind.count; n++ {
			comm, mapping := kind.comm+uint16(n-1), kind.mapping+uint16(n-1)
			if err := set(mapping, 0, 0); err != nil {
				return err
			}
			k := 0
			for _, p := range c.points {
				if kind.number(p) != n {
					continue
				}
				k++
				if err := set(mapping, uint8(k), uint64(p.pt.Index)<<16|uint64(p.pt.SubIndex)<<8|uint64(p.t.Bits())); err != nil {
					return err
				}
			}
			if err := set(mapping, 0, uint64(k)); err != nil {
				return err
			}
			cob, err := d.GetUint(comm, 1)
			if err != nil {
				return err
			}
			if k == 0 {
				cob |= 1 << 31
			} else {
				cob &^= 1 << 31
			}
			if err := set(comm, 1, cob); err != nil {
				return err
			}
			if kind.comm == 0x1800 {
				if err := set(comm, 2, uint64(cfg.TPDOType)); err != nil {
					return err
				}
				if err := set(comm, 3, uint64(cfg.TPDOInhibitMs*10)); err != nil {
					return err
				}
				if err := set(comm, 5, uint64(cfg.TPDOEventTimerMs)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// hookLocked registers each row's read hook (a value that is not good is refused) and a writable row's write hook
// (through core's write path).
func (s *Server) hookLocked(rows []*placed) {
	for _, p := range rows {
		s.hooks = append(s.hooks, s.d.OnRead(uint16(p.pt.Index), p.pt.SubIndex, func(_ *od.Variable, stored []byte) ([]byte, error) {
			s.st.Request("master")
			s.okmu.RLock()
			isGood := s.ok[p] && !s.stale.Load()
			s.okmu.RUnlock()
			if !isGood {
				s.st.Exception()
				return nil, canopen.AbortNoData
			}
			return stored, nil
		}))
		if !p.pt.Writable {
			continue
		}
		s.hooks = append(s.hooks, s.d.OnWrite(uint16(p.pt.Index), p.pt.SubIndex, func(_ *od.Variable, data []byte) error {
			s.st.Request("master")
			v, err := decode(p.t, data)
			if err != nil {
				s.st.Exception()
				return canopen.AbortLength
			}
			ctx, cancel := context.WithTimeout(context.Background(), writeBudget)
			defer cancel()
			who := "SDO"
			if !s.takeSDOWrite(p) {
				who = fmt.Sprintf("RPDO %d", p.rpdo)
			}
			hardware, err := s.w.Write(ctx, p.pt.TagID, v, fmt.Sprintf("node %d %s", s.id.Load(), who))
			if err != nil {
				s.st.Exception()
				s.Fail("%s: the write was refused: %v", p.pt.Path, err)
				if hardware {
					return canopen.AbortHardware
				}
				return canopen.AbortTransfer
			}
			return nil
		}))
	}
}

// remapLocked applies a changed map to the running dictionary: the map's objects removed and added again (their hooks
// with them), the PDOs' mapping rewritten. mu is held.
func (s *Server) remapLocked(old *compiled) {
	for _, h := range s.hooks {
		h()
	}
	s.hooks = nil
	for i := range old.byIndex {
		s.d.Remove(i)
	}
	for _, o := range s.cfg.objects() {
		if err := s.d.Add(o); err != nil {
			s.Fail("0x%04X: %v", o.Index, err)
		}
	}
	if err := s.pdosLocked(s.d, s.cfg); err != nil {
		s.Fail("the PDOs: %v", err)
	}
	s.okmu.Lock()
	s.ok = map[*placed]bool{}
	s.okmu.Unlock()
	s.hookLocked(s.cfg.points)
	for _, p := range s.cfg.points {
		if v, ok := s.values[p.pt.TagID]; ok {
			s.putLocked(p, v)
		}
	}
	s.edsLocked()
}

// edsLocked describes the dictionary as an EDS and hands it on. mu is held.
func (s *Server) edsLocked() {
	cfg := s.cfg.cfg
	info := eds.DeviceInfo{VendorName: "ModBee", VendorNumber: cfg.VendorID, ProductName: cfg.DeviceName, ProductNumber: cfg.ProductCode,
		RevisionNumber: cfg.Revision, BaudRate: [8]bool{true, true, true, true, true, true, true, true}, SimpleBootUpSlave: true,
		Granularity: 8, LSSSupported: cfg.LSS}
	maker := cfg.Maker
	if maker == "" {
		maker = "ModBee gateway"
	}
	now := time.Now()
	f := eds.FromDictionary(s.d, eds.ExportOptions{
		FileInfo: eds.FileInfo{FileName: strings.ToLower(strings.ReplaceAll(maker, " ", "-")) + ".eds", FileVersion: 1, Description: maker + " CANopen node", CreatedBy: maker,
			CreationDate: now.Format("01-02-2006"), CreationTime: now.Format("03:04PM")},
		DeviceInfo: info,
	})
	var buf bytes.Buffer
	if err := eds.Write(&buf, f); err != nil {
		s.Fail("the EDS: %v", err)
		return
	}
	s.eds = buf.Bytes()
	if s.onEDS != nil {
		go s.onEDS(s.eds)
	}
}

// SetValues takes core's live values: each mapped tag's sub-object holds its value (an event-driven TPDO mapping it
// sends the change), and a value that is not good raises the row's emergency.
func (s *Server) SetValues(vs []northbound.Value) {
	s.stale.Store(false)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vs {
		s.values[v.ID] = v
		if s.cfg == nil || s.d == nil {
			continue
		}
		for _, p := range s.cfg.points {
			if p.pt.TagID == v.ID {
				s.putLocked(p, v)
			}
		}
	}
}

// SetStale says core's live values stopped: every mapped value is refused as not good until they come again.
func (s *Server) SetStale() { s.stale.Store(true) }

// emergencyCode is a row's emergency code: 0xFF00 (device specific) and its place in the map (1..255).
func (s *Server) emergencyCode(p *placed) uint16 {
	for i, q := range s.cfg.points {
		if q == p {
			return 0xFF00 | uint16((i%255)+1)
		}
	}
	return 0xFF00
}

// putLocked sets a row's sub-object from a tag's value. mu is held.
func (s *Server) putLocked(p *placed, v northbound.Value) {
	ok := good(v.Q) && v.V != nil
	if ok {
		b, err := encode(p.t, v.V)
		if err == nil {
			err = s.d.Set(uint16(p.pt.Index), uint8(p.pt.SubIndex), b)
		}
		if err != nil {
			ok = false
			s.Fail("%s: %v is not a %s value: %v", p.pt.Path, v.V, p.t, err)
		}
	}
	s.okmu.Lock()
	s.ok[p] = ok
	s.okmu.Unlock()
	if !s.cfg.cfg.Emergency || s.n == nil || s.n.EMCY() == nil {
		return
	}
	code := s.emergencyCode(p)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	switch {
	case !ok && !s.emcy[code]:
		msef := [5]byte{byte(p.pt.Index), byte(p.pt.Index >> 8), byte(p.pt.SubIndex)}
		if err := s.n.EMCY().Raise(ctx, code, emcy.ClassRegister(code), msef); err == nil {
			s.emcy[code] = true
		}
	case ok && s.emcy[code]:
		if err := s.n.EMCY().Clear(ctx, code); err == nil {
			delete(s.emcy, code)
		}
	}
}

func objectKey(index uint16, sub uint8) uint32 { return uint32(index)<<8 | uint32(sub) }

// sdoDownload counts an SDO download of a mapped object; it refuses nothing (the dictionary's checks have passed, and
// the write hook decides).
func (s *Server) sdoDownload(_ context.Context, req sdo.Request) error {
	if req.Op == sdo.OpDownload {
		s.sdomu.Lock()
		s.sdoWrites[objectKey(req.Index, req.SubIndex)]++
		s.sdomu.Unlock()
	}
	return nil
}

// takeSDOWrite says whether a write of p's object is an SDO download (and counts it taken).
func (s *Server) takeSDOWrite(p *placed) bool {
	k := objectKey(uint16(p.pt.Index), uint8(p.pt.SubIndex))
	s.sdomu.Lock()
	defer s.sdomu.Unlock()
	if s.sdoWrites[k] == 0 {
		return false
	}
	s.sdoWrites[k]--
	return true
}
