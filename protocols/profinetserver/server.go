// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinetserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/device"
	"github.com/otfabric/go-profinet/gsdml"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/pnio"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/profinetrpc"
)

// Writer is core's one write path for what the controller writes to an output.
type Writer interface {
	Write(ctx context.Context, tagID string, v any, client string) error
}

// Port is the interface the device answers on: its frames, its UDP stack for RPC (nil: the operating system's), its
// address as the operating system set it, and how to let go of it.
type Port struct {
	Mux    *l2.Mux
	Listen device.ListenPacketFunc
	IP     dcp.IPSuite
	Close  func()
}

// Server is the gateway's PROFINET IO device.
type Server struct {
	core    Writer
	port    Port
	gsdml   string // where the GSDML file is written (blank: not written)
	version string
	logf    func(string, ...any)
	stats   *northbound.Stats
	outputs chan struct{} // a controller's frame brought other outputs (device.Config.OnOutput)

	mu     sync.Mutex
	cfg    Config
	shape  string
	dev    *device.Device
	values map[string]northbound.Value
	sent   map[[2]uint16][]byte // the outputs last taken, by slot and subslot
	// unwritten are outputs that did not reach core or that core could not take then (not ones it refused): tried
	// again every second while the controller still sends them (its frames bring nothing new, so nothing else would
	// take them again); a newer value replaces one
	unwritten map[[2]uint16]bool
	again     bool   // a try again is due
	gsdmlOut  string // the GSDML file's own name
	failed    string

	live       atomic.Pointer[device.Device] // s.dev, for the device's own goroutines (its handler): never s.mu there
	cmu        sync.Mutex
	controller ControllerState
	lost       string                // why the last connection ended other than by a release ("" none)
	onCtrl     func(ControllerState) // told of each change of controller
}

// ControllerState is the device's controller as the program sees it.
type ControllerState struct {
	// Connected: a controller's IO connection (AR) exchanges data.
	Connected bool
	// Controllers: the IO connections that exchange data.
	Controllers int
	// Run: a connected controller runs (the ProviderState of its frames); in STOP the outputs it gave last are held.
	Run bool
	// Lost: why the last connection ended other than by the controller's release (a data hold time, an abort), ""
	// none; it goes when a controller is connected again.
	Lost string
}

// OnController sets what is told of each change of the controller's state (called once at once, then on its
// own goroutine).
func (s *Server) OnController(f func(ControllerState)) {
	s.cmu.Lock()
	s.onCtrl = f
	c := s.controller
	s.cmu.Unlock()
	if f != nil {
		f(c)
	}
}

// Controller is the controller's state now.
func (s *Server) Controller() ControllerState {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	return s.controller
}

// checkController finds the controller's state from the device's ARs and tells of a change.
func (s *Server) checkController() {
	var ars []device.ARInfo
	if d := s.live.Load(); d != nil {
		ars = d.ARs()
	}
	var c ControllerState
	for _, a := range ars {
		if a.Type == pnio.ARTypeIOSAR || a.State != device.ARStateData {
			continue
		}
		c.Controllers++
		c.Run = c.Run || a.OutputStatus.Running()
	}
	c.Connected = c.Controllers > 0
	s.cmu.Lock()
	if c.Connected {
		s.lost = ""
	}
	c.Lost = s.lost
	f := s.onCtrl
	changed := c != s.controller
	s.controller = c
	s.cmu.Unlock()
	if changed && f != nil {
		f(c)
	}
}

// ended: a connection ended; other than by a release, its reason is the controller's Lost.
func (s *Server) ended(ar device.ARInfo) {
	if ar.Type != pnio.ARTypeIOSAR && ar.CloseReason != 0 {
		who := ar.ControllerName
		if who == "" && ar.ControllerAddr != nil {
			who = ar.ControllerAddr.String()
		}
		s.cmu.Lock()
		s.lost = fmt.Sprintf("the connection of controller %s ended: %v", who, ar.CloseReason)
		s.cmu.Unlock()
	}
	s.checkController()
}

// Held are the outputs last taken from a controller, by tag: after the program's cold start they are its values
// again until the controller changes them.
func (s *Server) Held() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{}
	for _, p := range s.cfg.Points {
		if p.Direction != "output" {
			continue
		}
		data, ok := s.sent[[2]uint16{p.Slot, p.Subslot}]
		if !ok {
			continue
		}
		if v, err := decode(p.PNType, p.DataType, data); err == nil {
			out[p.TagID] = v
		}
	}
	return out
}

func New(core Writer, port Port, gsdmlPath, version string, logf func(string, ...any)) *Server {
	return &Server{core: core, port: port, gsdml: gsdmlPath, version: version, logf: logf, stats: northbound.NewStats(),
		values: map[string]northbound.Value{}, sent: map[[2]uint16][]byte{}, unwritten: map[[2]uint16]bool{},
		outputs: make(chan struct{}, 1)}
}

func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// SetConfig takes a map: a new shape (the submodules, the station, the identity) starts the device again with its
// new GSDML file; the live values are carried over.
func (s *Server) SetConfig(c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	m := modelOf(c, softwareRevision(s.version), "")
	if err := m.Validate(); err != nil {
		return fmt.Errorf("the device the map describes: %w", err)
	}
	shape := fmt.Sprint(c.StationName, c.VendorID, c.DeviceID, m.Expected())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = c
	if shape == s.shape && s.dev != nil {
		s.applyInputs(nil)
		return nil
	}
	if s.dev != nil {
		s.live.Store(nil)
		_ = s.dev.Close()
		s.dev = nil
	}
	name, err := s.writeGSDML(m, c.StationName)
	if err != nil {
		return err
	}
	dev, err := device.New(device.Config{
		Model: m, Mux: s.port.Mux, ListenPacket: s.rpcPort().ListenPacket, StationName: c.StationName, IP: s.port.IP,
		ApplyIP: func(dcp.IPSuite, bool) error {
			return errors.New("the device's address is set by its operating system, not by DCP")
		},
		Handler: &handler{s: s},
		// go-profinet calls it when a controller's frame brings other outputs: Run takes them at once
		OnOutput: s.outputsChanged,
	})
	if err != nil {
		return fmt.Errorf("the PROFINET device: %w", err)
	}
	s.dev, s.shape, s.gsdmlOut = dev, shape, name
	s.live.Store(dev)
	s.sent = map[[2]uint16][]byte{}
	s.unwritten = map[[2]uint16]bool{}
	s.applyInputs(nil)
	return nil
}

// rpcPort is where the device answers RPC: UDP 34964 beside the gateway's IO connections on the interface.
func (s *Server) rpcPort() *profinetrpc.Endpoint {
	return &profinetrpc.Endpoint{Mux: s.port.Mux, Addr: s.port.IP.Addr, Mask: s.port.IP.Mask,
		Listen: profinetrpc.ListenPacketFunc(s.port.Listen), Role: profinetrpc.Device, Logf: s.logf}
}

// writeGSDML writes the device's GSDML file: the library's, with each submodule's data typed and named as its tag.
func (s *Server) writeGSDML(m *model.Device, station string) (string, error) {
	doc, err := gsdml.FromModel(m, gsdml.GenerateOptions{MainFamily: s.cfg.product().MainFamily, DNSCompatibleName: station})
	if err != nil {
		return "", fmt.Errorf("the GSDML file: %w", err)
	}
	typeData(doc, s.cfg.Points)
	b, err := gsdml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("the GSDML file: %w", err)
	}
	name := gsdml.FileName(m, "", time.Now())
	if s.gsdml == "" {
		return name, nil
	}
	if err := os.MkdirAll(filepath.Dir(s.gsdml), 0o755); err != nil {
		return "", err
	}
	tmp := s.gsdml + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return "", err
	}
	return name, os.Rename(tmp, s.gsdml)
}

// typeData gives each point's submodule one DataItem of its PROFINET data type, named as its tag, in place of the
// octet string the library writes.
func typeData(doc *gsdml.Document, points []Point) {
	if doc.ProfileBody == nil || doc.ProfileBody.ApplicationProcess == nil || doc.ProfileBody.ApplicationProcess.ModuleList == nil {
		return
	}
	ap := doc.ProfileBody.ApplicationProcess
	byIdent := map[uint32][]Point{}
	for _, p := range points {
		id := ident(p.Direction, p.PNType)
		byIdent[id] = append(byIdent[id], p)
	}
	var texts []*gsdml.Text
	n := 0
	for _, mi := range ap.ModuleList.ModuleItems {
		if mi.VirtualSubmoduleList == nil {
			continue
		}
		for _, vs := range mi.VirtualSubmoduleList.VirtualSubmoduleItems {
			id, err := gsdml.ParseUint32(vs.SubmoduleIdentNumber)
			if err != nil || len(byIdent[id]) == 0 || vs.IOData == nil {
				continue
			}
			p := byIdent[id][0]
			n++
			text := "TOK_DataItem_" + strconv.Itoa(n)
			label := p.PNType + " input"
			if p.Direction == "output" {
				label = p.PNType + " output"
			}
			texts = append(texts, &gsdml.Text{TextID: text, Value: label})
			item := []*gsdml.DataItem{{DataType: p.PNType, TextID: text}}
			if vs.IOData.Input != nil {
				vs.IOData.Input.DataItems = item
			}
			if vs.IOData.Output != nil {
				vs.IOData.Output.DataItems = item
			}
		}
	}
	if ap.ExternalTextList != nil && ap.ExternalTextList.PrimaryLanguage != nil {
		ap.ExternalTextList.PrimaryLanguage.Texts = append(ap.ExternalTextList.PrimaryLanguage.Texts, texts...)
	}
}

func softwareRevision(v string) pnio.SoftwareRevision {
	r := pnio.SoftwareRevision{Prefix: 'V'}
	var a, b, c int
	if _, err := fmt.Sscanf(v, "%d.%d.%d", &a, &b, &c); err == nil {
		r.FunctionalEnhance, r.BugFix, r.InternalChange = uint8(a), uint8(b), uint8(c)
	}
	return r
}

// SetValues takes live values: the inputs of their tags change in the next frames.
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := map[string]bool{}
	for _, v := range vals {
		s.values[v.ID] = v
		ids[v.ID] = true
	}
	s.applyInputs(ids)
}

// SetStale marks every input bad (core's live values stopped).
func (s *Server) SetStale() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, v := range s.values {
		v.Q = 516
		s.values[id] = v
	}
	s.applyInputs(nil)
}

// applyInputs sets the inputs of these tags (nil: all): the value as its data type, IOPS good only for a good value
// that fits. s.mu is held.
func (s *Server) applyInputs(only map[string]bool) {
	if s.dev == nil {
		return
	}
	for _, p := range s.cfg.Points {
		if p.Direction != "input" || only != nil && !only[p.TagID] {
			continue
		}
		v, ok := s.values[p.TagID]
		data, err := encode(p.PNType, v.V)
		iops := pnio.IOxSGood
		if !ok || err != nil || v.Q != 0 && v.Q != 192 {
			iops = pnio.IOxSBad
			if data == nil {
				data = make([]byte, pnSizes[p.PNType])
			}
		}
		_ = s.dev.SetInput(p.Slot, p.Subslot, data, iops)
	}
}

// takeOutputs writes, through core, each output a controller changed (with IOPS good) since it was last taken, and
// each one core did not take before. One core refused is not written again until the controller changes it.
func (s *Server) takeOutputs(ctx context.Context) {
	type change struct {
		p    Point
		k    [2]uint16
		v    any
		from string
	}
	var todo []change
	s.mu.Lock()
	if s.dev != nil {
		// The controller as core's audit names it ("PROFINET controller <its station name>").
		from := "?"
		if ars := s.dev.ARs(); len(ars) > 0 && ars[0].ControllerName != "" {
			from = ars[0].ControllerName
		}
		for _, p := range s.cfg.Points {
			if p.Direction != "output" {
				continue
			}
			k := [2]uint16{p.Slot, p.Subslot}
			data, iops, ok := s.dev.Output(p.Slot, p.Subslot)
			if !ok || iops&pnio.IOxSGood == 0 || (bytes.Equal(data, s.sent[k]) && !s.unwritten[k]) {
				continue
			}
			delete(s.unwritten, k)
			s.sent[k] = append([]byte(nil), data...)
			v, err := decode(p.PNType, p.DataType, data)
			if err != nil {
				s.fail("slot %d subslot %d: %v", p.Slot, p.Subslot, err)
				continue
			}
			todo = append(todo, change{p, k, v, from})
		}
	}
	s.mu.Unlock()
	for _, c := range todo {
		s.stats.Request(c.from)
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.core.Write(wctx, c.p.TagID, c.v, c.from)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.stats.Exception()
			s.fail("%s ← %v: %v", c.p.Path, c.v, err)
			if northbound.Refused(err) {
				continue
			}
			s.mu.Lock()
			s.unwritten[c.k] = true
			if !s.again {
				s.again = true
				time.AfterFunc(retryEvery, func() {
					s.mu.Lock()
					s.again = false
					s.mu.Unlock()
					s.outputsChanged()
				})
			}
			s.mu.Unlock()
		}
	}
}

// retryEvery is how soon an output core did not take is written again.
var retryEvery = time.Second

// Run takes the outputs until ctx ends, then closes the device: each time a controller's frame brings other outputs
// (go-profinet's OnOutput, called after Output returns them), at once; nothing is read while nothing changes.
func (s *Server) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			if s.dev != nil {
				s.live.Store(nil)
				_ = s.dev.Close()
				s.dev = nil
			}
			s.mu.Unlock()
			return
		case <-s.outputs:
			s.takeOutputs(ctx)
			s.checkController() // a frame's status may say RUN or STOP
		}
	}
}

// outputsChanged wakes Run. It never waits: go-profinet calls it on the delivery goroutine of a controller's frames;
// a wake not yet taken covers the frames after it (takeOutputs reads the newest outputs).
func (s *Server) outputsChanged() {
	select {
	case s.outputs <- struct{}{}:
	default:
	}
}

func (s *Server) fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.stats.Fail(msg) {
		s.logf("%s", msg)
	}
}

// Fail records an error for the status (and logs it once).
func (s *Server) Fail(format string, a ...any) { s.fail(format, a...) }

// Status is what the Settings card shows: the controllers connected, writes, the last error, and the device as a
// controller finds it.
type Status struct {
	northbound.Status
	StationName string    `json:"stationName"`
	Address     string    `json:"address"`
	GSDMLFile   string    `json:"gsdmlFile"`
	ARs         []ARState `json:"ars"`
}

type ARState struct {
	Controller string  `json:"controller"`
	State      string  `json:"state"`
	CycleMs    float64 `json:"cycleMs"`
}

func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Status: s.stats.View(), GSDMLFile: s.gsdmlOut, ARs: []ARState{}}
	if s.dev != nil {
		st.StationName = s.dev.StationName()
		if ip := s.dev.IP(); !ip.IsZero() {
			st.Address = ip.Addr.String()
		}
		for _, a := range s.dev.ARs() {
			st.ARs = append(st.ARs, ARState{Controller: a.ControllerName, State: a.State.String(), CycleMs: float64(a.CycleNanos) / 1e6})
		}
	}
	return st
}

// handler counts the controllers connected as the device's clients.
type handler struct {
	device.NopHandler
	s *Server
}

func (h *handler) StateChanged(ar device.ARInfo, from, to device.ARState) {
	key := ar.UUID.String()
	switch {
	case to == device.ARStateData:
		shown := ar.ControllerName
		if ar.ControllerAddr != nil {
			shown = fmt.Sprintf("%s (%s)", ar.ControllerName, ar.ControllerAddr)
		}
		h.s.stats.Join(key, shown)
	case to == device.ARStateClosed || from == device.ARStateData:
		h.s.stats.Leave(key)
	}
	if to == device.ARStateClosed {
		h.s.ended(ar)
	} else {
		h.s.checkController()
	}
}

func (h *handler) NameChanged(name string, permanent bool) {
	h.s.logf("a DCP Set named the device %q (until the server restarts, the map's name comes back then)", name)
}
