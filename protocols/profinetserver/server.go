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

// outputEvery: how often the outputs are taken at most apart (a controller's shorter update time: that).
const outputEvery = 10 * time.Millisecond

// Server is the gateway's PROFINET IO device.
type Server struct {
	core    Writer
	port    Port
	gsdml   string // where the GSDML file is written (blank: not written)
	version string
	logf    func(string, ...any)
	stats   *northbound.Stats

	mu       sync.Mutex
	cfg      Config
	shape    string
	dev      *device.Device
	values   map[string]northbound.Value
	sent     map[[2]uint16][]byte // the outputs last taken, by slot and subslot
	gsdmlOut string               // the GSDML file's own name
	failed   string
}

func New(core Writer, port Port, gsdmlPath, version string, logf func(string, ...any)) *Server {
	return &Server{core: core, port: port, gsdml: gsdmlPath, version: version, logf: logf, stats: northbound.NewStats(),
		values: map[string]northbound.Value{}, sent: map[[2]uint16][]byte{}}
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
	})
	if err != nil {
		return fmt.Errorf("the PROFINET device: %w", err)
	}
	s.dev, s.shape, s.gsdmlOut = dev, shape, name
	s.sent = map[[2]uint16][]byte{}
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

// takeOutputs writes, through core, each output a controller changed (with IOPS good) since it was last taken.
func (s *Server) takeOutputs(ctx context.Context) {
	type change struct {
		p    Point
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
			if !ok || iops&pnio.IOxSGood == 0 || bytes.Equal(data, s.sent[k]) {
				continue
			}
			s.sent[k] = append([]byte(nil), data...)
			v, err := decode(p.PNType, p.DataType, data)
			if err != nil {
				s.fail("slot %d subslot %d: %v", p.Slot, p.Subslot, err)
				continue
			}
			todo = append(todo, change{p, v, from})
		}
	}
	s.mu.Unlock()
	for _, c := range todo {
		s.stats.Request(c.from)
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.core.Write(wctx, c.p.TagID, c.v, c.from)
		cancel()
		if err != nil {
			s.stats.Exception()
			s.fail("%s ← %v: %v", c.p.Path, c.v, err)
		}
	}
}

// Run takes the outputs until ctx ends, then closes the device: every update time of the fastest controller
// exchanging data (go-profinet keeps the newest frame and says nothing when one arrives), at most outputEvery apart.
// An output so reaches core at most one update time after its frame.
func (s *Server) Run(ctx context.Context) {
	period := outputEvery
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			if s.dev != nil {
				_ = s.dev.Close()
				s.dev = nil
			}
			s.mu.Unlock()
			return
		case <-t.C:
			s.takeOutputs(ctx)
			if p := s.outputPeriod(); p != period {
				period = p
				t.Reset(p)
			}
		}
	}
}

// outputPeriod is how often the outputs are taken: the shortest update time of the controllers exchanging data, at
// most outputEvery.
func (s *Server) outputPeriod() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := outputEvery
	if s.dev != nil {
		for _, a := range s.dev.ARs() {
			if c := time.Duration(a.CycleNanos); a.State == device.ARStateData && c > 0 && c < p {
				p = c
			}
		}
	}
	return p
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
}

func (h *handler) NameChanged(name string, permanent bool) {
	h.s.logf("a DCP Set named the device %q (until the server restarts, the map's name comes back then)", name)
}
