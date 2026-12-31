// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package knxserver is the gateway's KNXnet/IP server (northbound): the gateway as a KNX IP interface whose virtual
// device holds the gateway's tags as group objects, by the map an administrator keeps in core. KNX tools and
// visualisations tunnel to it (over UDP and TCP, KNX IP Secure when set), find it by a search, or meet it on the
// routing multicast group. It is otfabric's go-knx server: a group read is answered with the tag's live value in the
// datapoint type the gateway's KNX driver reads the same address with; a change of a tag whose row transmits is sent
// as a group write, paced (pace.go); a client's group write goes through core's one write path before the group object takes it, and a
// write core refuses, a write to a row that is not writable, and a read of a value that is not good (or while core is
// silent) are refused at the server (a tunnelling client gets a negative L_Data.con, a routing indication is dropped).
package knxserver

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/apdu"
	"github.com/otfabric/go-knx/cemi"
	"github.com/otfabric/go-knx/device"
	"github.com/otfabric/go-knx/server"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path.
type Writer interface {
	// Write writes through core; nil when written.
	Write(ctx context.Context, tagID string, value any, client string) error
}

// served is a group object of the running server and its row.
type served struct {
	obj *object
	g   *device.GroupObject
	ok  bool // its value is good and fits its datapoint type

	// The bus's value as this server knows it, for a row's deadband and minimum interval (limits.go): the bytes of its
	// last group write (or of a client's write the group object took), when it was handed to the pacer, and the timer
	// of a change that waits for the interval's end.
	sent   []byte
	sentAt time.Time
	held   *time.Timer
}

// Server answers KNXnet/IP from the map and the live values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)
	st  *northbound.Stats

	stale atomic.Bool // core's live values stopped: no value is known to be live

	mu      sync.Mutex
	cfg     *compiled
	version int
	listen  string
	ks      *server.Server
	ctx     context.Context
	stop    context.CancelFunc
	dev     *device.Device
	byGroup map[knx.GroupAddress]*served
	byTag   map[string][]*served
	values  map[string]northbound.Value
	pace    *pacer // the server's own group writes, paced (pace.go)
}

// New returns a server that writes through w and logs with logf.
func New(w Writer, logf func(string, ...any)) *Server {
	s := &Server{w: w, log: logf, st: northbound.NewStats(), values: map[string]northbound.Value{}}
	s.pace = newPacer(server.DefaultRoutingRate, s.transmit)
	return s
}

// Version is the config's version the server serves.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Status is what the server reports to core.
func (s *Server) Status() northbound.Status { return s.st.View() }

// Fail keeps an error for the status (and logs it the first time).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// Addr is where the server listens (zero before Start).
func (s *Server) Addr() netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ks == nil {
		return netip.AddrPort{}
	}
	return s.ks.Addr()
}

// SetConfig takes a config: a changed map is applied to the running device in place (the clients stay connected); a
// changed setting makes the library server again.
func (s *Server) SetConfig(cfg Config) error {
	c, err := cfg.compile()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	restart := s.ks != nil && (s.cfg == nil || s.cfg.shape() != c.shape())
	s.cfg, s.version = c, cfg.Version
	if restart {
		s.log("restarting the KNXnet/IP server: its settings changed")
		if err := s.startLocked(); err != nil {
			return err
		}
		return nil
	}
	if s.dev != nil {
		s.mapLocked()
	}
	return nil
}

// Start listens on listen (":3671") with the config taken; the server runs until Stop or ctx ends.
func (s *Server) Start(ctx context.Context, listen string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return errors.New("no config yet")
	}
	s.listen = listen
	s.ctx, s.stop = context.WithCancel(ctx)
	if err := s.startLocked(); err != nil {
		return err
	}
	go s.pace.run(s.ctx)
	return nil
}

// Stop closes the server.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ks != nil {
		_ = s.ks.Close()
		s.ks = nil
	}
	if s.stop != nil {
		s.stop()
	}
}

// startLocked makes the library server with the config's options and its device with the map (a running one is
// closed first: its clients reconnect). mu is held.
func (s *Server) startLocked() error {
	if s.ks != nil {
		_ = s.ks.Close()
		s.ks = nil
	}
	c := s.cfg
	opts, err := c.options(s.listen)
	if err != nil {
		return err
	}
	opts = append(opts,
		server.WithConnectAuthorizer(s.authorizeConnect),
		server.WithTelegramAuthorizer(s.authorizeTelegram),
		server.WithEvents(s.event),
		server.WithMetrics(drops{s: s}),
	)
	ks, err := server.New(opts...)
	if err != nil {
		return err
	}
	s.dev = device.New("gateway", c.addr)
	s.byGroup, s.byTag = map[knx.GroupAddress]*served{}, map[string][]*served{}
	ks.AddDevice(s.dev)
	s.ks = ks
	s.mapLocked()
	if err := ks.Start(s.ctx); err != nil {
		s.ks = nil
		return err
	}
	return nil
}

// mapLocked brings the device's group objects in step with the map: a row that is gone or changed is removed, a new
// or changed one added with the tag's value. mu is held.
func (s *Server) mapLocked() {
	keep := map[knx.GroupAddress]*served{}
	for _, o := range s.cfg.objects {
		g := o.srv.Group()
		if old, ok := s.byGroup[g]; ok && samePoint(old.obj.pt, o.pt) {
			old.obj = o
			keep[g] = old
		}
	}
	var gone []*device.GroupObject
	for g, old := range s.byGroup {
		if keep[g] == nil {
			gone = append(gone, old.g)
		}
	}
	s.dev.Remove(gone...)
	s.byGroup, s.byTag = keep, map[string][]*served{}
	for _, sv := range keep {
		s.byTag[sv.obj.pt.TagID] = append(s.byTag[sv.obj.pt.TagID], sv)
	}
	for _, o := range s.cfg.objects {
		g := o.srv.Group()
		if s.byGroup[g] != nil {
			continue
		}
		flags := "C"
		if o.pt.answers() {
			flags += "R"
		}
		if o.pt.Writable {
			flags += "W"
		}
		if o.pt.Transmit {
			flags += "T"
		}
		if o.pt.Update {
			flags += "U"
		}
		gobj, err := device.NewGroupObject(o.pt.Path, o.srv.Type().ID.String(), flags, g.String())
		if err != nil {
			s.Fail("%s: %v", o.pt.Path, err)
			continue
		}
		sv := &served{obj: o, g: gobj}
		s.byGroup[g] = sv
		s.byTag[o.pt.TagID] = append(s.byTag[o.pt.TagID], sv)
		if v, ok := s.values[o.pt.TagID]; ok {
			s.putLocked(sv, v, false)
		}
		s.dev.Add(gobj)
	}
}

// samePoint is whether two rows make the same group object.
func samePoint(a, b Point) bool {
	return a.TagID == b.TagID && a.Path == b.Path && a.DataType == b.DataType && a.Address == b.Address &&
		a.Writable == b.Writable && a.Transmit == b.Transmit && a.answers() == b.answers() && a.Update == b.Update
}

// SetValues takes core's live values: each mapped tag's group object holds its value, and a change of one that
// transmits is sent as a group write.
func (s *Server) SetValues(vs []northbound.Value) {
	s.stale.Store(false)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vs {
		s.values[v.ID] = v
		for _, sv := range s.byTag[v.ID] {
			s.putLocked(sv, v, true)
		}
	}
}

// SetStale says core's live values stopped: every mapped value is refused as not good until they come again.
func (s *Server) SetStale() { s.stale.Store(true) }

// putLocked sets a group object's value; send: a changed value of a transmitting object goes out as a group write.
// mu is held.
func (s *Server) putLocked(sv *served, v northbound.Value, send bool) {
	if !good(v.Q) || v.V == nil {
		sv.ok = false
		return
	}
	raw, err := sv.obj.srv.Encode(v.V)
	if err != nil {
		sv.ok = false
		s.Fail("%s: %v is not a %s value: %v", sv.obj.pt.Path, v.V, sv.obj.srv.Type().ID, err)
		return
	}
	before, had := sv.g.Raw()
	if err := sv.g.SetRaw(raw); err != nil {
		sv.ok = false
		s.Fail("%s: %v", sv.obj.pt.Path, err)
		return
	}
	sv.ok = true
	if !send || !sv.obj.pt.Transmit || s.ks == nil || (had && string(before) == string(raw)) {
		return
	}
	if sv.obj.pt.limited() {
		s.offerLocked(sv, raw)
		return
	}
	s.sendLocked(sv, raw)
}

// sendLocked queues a group write of a transmitting row's value to the pacer. mu is held.
func (s *Server) sendLocked(sv *served, raw []byte) {
	tpdu, err := apdu.GroupValueWrite(apdu.GroupValue{Data: raw, Small: sv.obj.srv.Type().Small()})
	if err != nil {
		s.Fail("%s: not sent: %v", sv.obj.pt.Path, err)
		return
	}
	s.pace.put(sv.obj.srv.Group(), cemi.NewGroupFrame(cemi.LDataInd, s.cfg.addr, sv.obj.srv.Group(), knx.PriorityLow, tpdu))
	sv.sent, sv.sentAt = slices.Clone(raw), time.Now()
}

// transmit sends a paced group write, when its row still transmits (the map may have changed while it waited).
func (s *Server) transmit(f *cemi.LData) {
	s.mu.Lock()
	ks := s.ks
	var pt Point
	if sv := s.byGroup[knx.GroupAddress(f.Destination)]; sv != nil {
		pt = sv.obj.pt
	}
	s.mu.Unlock()
	if ks == nil || !pt.Transmit {
		return
	}
	if err := ks.Send(f); err != nil {
		s.Fail("%s: not sent: %v", pt.Path, err)
	}
}

// lookup is the group object of a group address with its row now, whether its value is good, and the config, as the
// decisions read them.
func (s *Server) lookup(g knx.GroupAddress) (*served, *object, bool, *compiled) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sv := s.byGroup[g]
	if sv == nil {
		return nil, nil, false, s.cfg
	}
	return sv, sv.obj, sv.ok && !s.stale.Load(), s.cfg
}

func (s *Server) authorizeConnect(_ context.Context, req server.ConnectRequest) error {
	s.mu.Lock()
	c := s.cfg
	s.mu.Unlock()
	if !c.allowed(req.Remote) {
		return fmt.Errorf("%s is not an allowed client", req.Remote.Addr())
	}
	return nil
}

// client is who wrote, for core's audit: the peer's address and the telegram's source.
func clientOf(req server.TelegramRequest) string {
	return fmt.Sprintf("%s (%s)", req.Remote.Addr(), req.Frame.Source)
}

// authorizeTelegram decides each telegram a client or a router sends: a read of a mapped group whose value is not good
// is refused; a write of a mapped group (and a response, where the row updates) goes through core first and is refused
// when the row is not writable, the value does not fit the datapoint type, or core refuses it. Everything else passes.
func (s *Server) authorizeTelegram(ctx context.Context, req server.TelegramRequest) error {
	conn := fmt.Sprintf("%d", req.Conn)
	if req.Origin == server.FromRouting {
		conn = "routing " + req.Remote.Addr().String()
	}
	s.st.Request(conn)
	g, ok := req.Frame.Group()
	if !ok {
		return nil
	}
	sv, obj, isGood, c := s.lookup(g)
	if req.Origin == server.FromRouting && !c.allowed(req.Remote) {
		s.st.Refuse()
		return fmt.Errorf("%s is not an allowed router", req.Remote.Addr())
	}
	if sv == nil {
		return nil
	}
	svc, gv, err := apdu.ParseGroupValue(req.Frame.TPDU)
	if err != nil {
		return nil
	}
	switch svc {
	case apdu.GroupValueReadService:
		if !isGood {
			s.st.Exception()
			return fmt.Errorf("%s: the value is not good", obj.pt.Path)
		}
	case apdu.GroupValueWriteService, apdu.GroupValueResponseService:
		if svc == apdu.GroupValueResponseService && !obj.pt.Update {
			return nil // not taken: the group object has no U flag
		}
		if svc == apdu.GroupValueWriteService && !obj.pt.Writable {
			s.st.Exception()
			return fmt.Errorf("%s is not written by a client", obj.pt.Path)
		}
		v, err := obj.srv.Decode(gv.Data)
		if err != nil {
			s.st.Exception()
			return fmt.Errorf("%s: %w", obj.pt.Path, err)
		}
		if err := s.w.Write(ctx, obj.pt.TagID, v, clientOf(req)); err != nil {
			s.st.Exception()
			s.Fail("%s: the write was refused: %v", obj.pt.Path, err)
			return err
		}
		s.took(sv, gv.Data)
	}
	return nil
}

// event keeps the clients and the refusals for the status.
func (s *Server) event(e server.Event) {
	switch e.Kind {
	case server.EventConnected:
		s.st.Join(fmt.Sprintf("%d", e.Conn), e.Remote.String())
	case server.EventDisconnected:
		s.st.Leave(fmt.Sprintf("%d", e.Conn))
	case server.EventConnectRefused, server.EventAuthenticationFailed, server.EventSessionRefused, server.EventTCPRefused:
		s.st.Refuse()
	}
}
