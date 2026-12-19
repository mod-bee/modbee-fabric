// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ethernetipserver is the gateway's EtherNet/IP adapter (northbound) on otfabric's go-ethernetip server: the
// identity core keeps (ListIdentity, the Identity object); assemblies holding tags at octet offsets as the gateway's
// EtherNet/IP driver reads an I/O image (an input produced on Class 1 I/O, unicast or multicast, and read explicitly;
// an output or configuration assembly whose changed points are written through core); tags served as Logix tags by
// name; optionally TLS with administrator-trusted client certificates. A Logix read of a value that is not good is
// refused with 0x10, a Logix write goes through core before the tag takes it, and the Identity object reports a minor
// recoverable fault while a served value is not good or core's live values stopped.
package ethernetipserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ethernetip "github.com/otfabric/go-ethernetip"
	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/encap"
	"github.com/otfabric/go-ethernetip/implicit"
	ablogix "github.com/otfabric/go-ethernetip/logix"
	"github.com/otfabric/go-ethernetip/server"

	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/ethernetipio"
	"github.com/mod-bee/modbee-fabric/protocols/logix"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// General statuses the server answers with beyond the library's own.
const (
	StatusOK          = cip.StatusSuccess
	StatusDeviceState = cip.StatusDeviceStateConflict // the value is not good, or the device behind the gateway failed
	StatusPrivilege   = cip.StatusPrivilegeViolation  // read-only, or the gateway refused the value
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path: the general status to answer (StatusOK: written) and why.
type Writer interface {
	// Write writes through core; on success it gives the device's read-back (nil when core gave none).
	Write(ctx context.Context, tagID string, value any, client string) (readBack *northbound.Value, status cip.GeneralStatus, err error)
}

// Server answers EtherNet/IP from the config and the live values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)
	st  *northbound.Stats
	pki string

	// cfg and health are what the library's handlers read: they never wait on mu (the tag database's lock is held
	// while a read is checked, and mu is held while the database is set).
	cfg    atomic.Pointer[compiled]
	stale  atomic.Bool // core's live values stopped: no value is known to be live
	hmu    sync.RWMutex
	health map[string]bool // tag id → its value is good and fits where it is served

	mu     sync.Mutex // the values, the library server and its objects, from the host side
	values map[string]northbound.Value
	srv    *server.Server
	ts     *ablogix.TagServer
	ep     *implicit.Endpoint
	shape  string
	port   int
	ioPort int
	images map[int][]byte // input assemblies as produced
	ctx    context.Context

	omu     sync.Mutex
	sent    map[string]any // an output point (assembly/offset/bit/tag) → the value last sent to core
	pending map[string]pendingWrite
	order   []string
	kick    chan struct{}
	// latest counts each tag's outputs as they came: a write core did not take is tried again every second while
	// none came after it (a scanner sends the same data again and again, so nothing else would write it again)
	latest map[string]uint64

	smu     sync.Mutex
	ioConns map[uint32]bool // the open I/O (Class 0/1) connections, by O→T connection id
	idle    map[int]bool    // an output assembly whose last I/O data came with the idle header
	lost    string          // why the last I/O connection ended other than by Forward_Close or our Close
	scanner ScannerState
	onScan  func(ScannerState)
}

// ScannerState is the adapter's scanners as the program sees them.
type ScannerState struct {
	// Connections: the open I/O (Class 0/1) connections.
	Connections int
	// Run: no output assembly's last I/O data came with the idle header (the scanner in program mode); while idle,
	// the outputs it gave last are held.
	Run bool
	// Lost: why the last I/O connection ended other than by a Forward_Close (a timeout: the scanner's packets
	// stopped), "" none; it goes when an I/O connection is open again.
	Lost string
}

// OnScanner sets what is told of each change of the scanners' state (called once at once, then on the library's
// goroutines).
func (s *Server) OnScanner(f func(ScannerState)) {
	s.smu.Lock()
	s.onScan = f
	c := s.scanner
	s.smu.Unlock()
	if f != nil {
		f(c)
	}
}

// checkScanner works out the scanners' state; s.smu held, released here; a change is told.
func (s *Server) checkScanner() {
	c := ScannerState{Connections: len(s.ioConns), Lost: s.lost}
	if c.Connections == 0 {
		clear(s.idle)
	}
	c.Run = c.Connections > 0
	for _, idle := range s.idle {
		c.Run = c.Run && !idle
	}
	f, changed := s.onScan, c != s.scanner
	s.scanner = c
	s.smu.Unlock()
	if changed && f != nil {
		f(c)
	}
}

// ioOpened and ioClosed follow the I/O connections (ServerMetrics).
func (s *Server) ioOpened(info ethernetip.ConnectionInfo) {
	if info.Class > 1 {
		return
	}
	s.smu.Lock()
	s.ioConns[info.OTConnID] = true
	s.lost = ""
	s.checkScanner()
}

func (s *Server) ioClosed(remote net.Addr, info ethernetip.ConnectionInfo, err error) {
	if info.Class > 1 {
		return
	}
	s.smu.Lock()
	delete(s.ioConns, info.OTConnID)
	if err != nil && !errors.Is(err, ethernetip.ErrClosed) {
		who := "a scanner"
		if remote != nil {
			who = hostOf(remote)
		}
		s.lost = fmt.Sprintf("the I/O connection of %s ended: %v", who, err)
	}
	s.checkScanner()
}

// Held are the outputs last taken from a scanner, by tag: after the program's cold start they are its values again
// until a scanner changes them.
func (s *Server) Held() map[string]any {
	cc := s.cfg.Load()
	out := map[string]any{}
	if cc == nil {
		return out
	}
	s.omu.Lock()
	defer s.omu.Unlock()
	for inst, ps := range cc.io {
		for _, p := range ps {
			if v, ok := s.sent[fmt.Sprintf("%d/%d/%d/%s", inst, p.Offset, p.Bit, p.TagID)]; ok && p.Writable {
				out[p.TagID] = v
			}
		}
	}
	return out
}

type pendingWrite struct {
	value  any
	client string
	n      uint64 // latest[tag] when it came
}

// retryEvery is how soon an output core did not take is written again.
var retryEvery = time.Second

// New is a server writing through w, keeping its TLS certificates under pki, and logging with log (nil: silent).
func New(w Writer, pki string, log func(format string, a ...any)) *Server {
	if log == nil {
		log = func(string, ...any) {}
	}
	s := &Server{w: w, pki: pki, log: log, st: northbound.NewStats(), values: map[string]northbound.Value{}, health: map[string]bool{},
		images: map[int][]byte{}, sent: map[string]any{}, pending: map[string]pendingWrite{}, latest: map[string]uint64{}, kick: make(chan struct{}, 1),
		ioConns: map[uint32]bool{}, idle: map[int]bool{}}
	s.stale.Store(true)
	return s
}

// Version is the config's version (0 before the first).
func (s *Server) Version() int {
	if c := s.cfg.Load(); c != nil {
		return c.cfg.Version
	}
	return 0
}

// SetConfig takes a new config: the assemblies and tags are filled again from the values held. A change of objects,
// identity, limits or transport makes the library server again (its sessions reconnect).
func (s *Server) SetConfig(c Config) error {
	cc, err := compile(c)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Store(cc)
	if s.srv != nil && cc.shape(s.port, s.ioPort) != s.shape {
		s.closeLocked()
		if err := s.listen(); err != nil {
			return err
		}
	}
	s.fill()
	return nil
}

// Start listens on port (TCP sessions, UDP ListIdentity) and ioPort (UDP I/O) and serves until ctx ends or Stop.
func (s *Server) Start(ctx context.Context, port, ioPort int) error {
	if s.cfg.Load() == nil {
		return errors.New("no config yet")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx, s.port, s.ioPort = ctx, port, ioPort
	if err := s.listen(); err != nil {
		return err
	}
	go s.writer(ctx)
	return nil
}

// Addr is the TCP address served (nil before Start).
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		return nil
	}
	return s.srv.Addr()
}

// IOAddr is the UDP address of implicit messaging.
func (s *Server) IOAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		return ""
	}
	return s.srv.IOAddr().String()
}

// Stop closes the server: sessions end, every connection is closed.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

func (s *Server) closeLocked() {
	if s.srv != nil {
		_ = s.srv.Close()
		s.srv = nil
	}
	if s.ep != nil {
		_ = s.ep.Close()
		s.ep = nil
	}
	s.ts = nil
}

// listen makes the library server from the config and serves it. mu is held.
func (s *Server) listen() error {
	cc := s.cfg.Load()
	opts := append(cc.options(), server.WithLogger(logger{s.log}), server.WithMetrics(metrics{s}), server.WithSecurityEvents(s.securityEvent), server.WithAuthorizer(s.authorize))
	srv, err := server.New(opts...)
	if err != nil {
		return err
	}
	s.images = map[int][]byte{}
	for _, a := range cc.cfg.Assemblies {
		asm, err := srv.AddAssembly(uint32(a.Instance), kinds[a.Kind], a.Size)
		if err != nil {
			return fmt.Errorf("assembly %d: %w", a.Instance, err)
		}
		switch a.Kind {
		case "input":
			s.images[a.Instance] = make([]byte, a.Size)
		case "output", "config":
			inst := a.Instance
			asm.OnWrite(func(data []byte, run bool) { s.consumed(inst, data, run) })
		}
	}
	var ts *ablogix.TagServer
	if len(cc.cfg.Tags) > 0 {
		ts = ablogix.NewTagServer(ablogix.WithProgramName("ModBee"))
		for _, t := range cc.tags {
			if t.wire == pb.WireType_STRING {
				err = ts.AddStructTag(t.Name, ablogix.StringTemplate.ID)
			} else {
				err = ts.AddTag(t.Name, t.typ)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", t.Path, err)
			}
		}
		ts.CheckRead(s.checkRead)
		ts.CheckWrite(s.checkWrite)
		ts.Attach(srv)
		// Each request carries its originator into the checks (the writes core audits name it).
		srv.HandleSymbols(fromSymbols{ts})
		srv.RegisterObject(fromObject{srv.Object(cip.ClassSymbol)})
	}
	s.objects(srv, cc)
	ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", s.port))
	if err != nil {
		return err
	}
	if cc.cfg.Security == "tls" {
		tc, err := s.tlsConfig(cc.cfg.ClientCerts)
		if err != nil {
			_ = ln.Close()
			return err
		}
		ln = tls.NewListener(ln, tc)
	}
	// Over TLS the port's UDP side is EtherNet/IP over DTLS, which is not served: no plain ListIdentity there.
	var udp *net.UDPConn
	if cc.cfg.Security != "tls" {
		if udp, err = net.ListenUDP("udp4", &net.UDPAddr{Port: ln.Addr().(*net.TCPAddr).Port}); err != nil {
			s.log("UDP port %d not available: ListIdentity over UDP is off (%v)", s.port, err)
			udp = nil
		}
	}
	epOpts := []implicit.EndpointOption{implicit.WithLogger(logger{s.log})}
	if name := cc.cfg.MulticastInterface; name != "" {
		ifi, err := net.InterfaceByName(name)
		if err != nil {
			_ = ln.Close()
			if udp != nil {
				_ = udp.Close()
			}
			return fmt.Errorf("the multicast interface %q: %w", name, err)
		}
		epOpts = append(epOpts, implicit.WithMulticastInterface(ifi))
	}
	// The gateway's I/O connections use the port too (ethernetipio shares it).
	ep, err := ethernetipio.Port{Addr: fmt.Sprintf(":%d", s.ioPort), Logf: s.log}.Listen(epOpts...)
	if err != nil {
		_ = ln.Close()
		if udp != nil {
			_ = udp.Close()
		}
		return fmt.Errorf("I/O port %d: %w", s.ioPort, err)
	}
	if err := srv.UseListeners(allowList{ln, s}, udp, ep); err != nil {
		_ = ep.Close()
		return err
	}
	s.srv, s.ts, s.ep = srv, ts, ep
	s.shape = cc.shape(s.port, s.ioPort)
	go func() {
		if err := srv.Serve(); err != nil && !errors.Is(err, ethernetip.ErrClosed) {
			s.Fail("the server stopped: %v", err)
		}
	}()
	s.fill()
	return nil
}

// SetValues takes live values from core (the first message holds them all, then the changes).
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vals {
		s.values[v.ID] = v
	}
	s.stale.Store(false)
	s.fill()
}

// SetStale: core's live values stopped, so no served value is known to be live.
func (s *Server) SetStale() {
	s.stale.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identityStatus()
}

// fill writes every input assembly and Logix tag from the values held and notes which tags are healthy. mu is held.
func (s *Server) fill() {
	cc := s.cfg.Load()
	health := map[string]bool{}
	for inst, img := range s.images {
		next := append([]byte(nil), img...)
		for _, p := range cc.io[inst] {
			v, ok := s.values[p.TagID]
			if !ok || !good(v.Q) {
				health[p.TagID] = false
				continue // the octets keep the last good value
			}
			if err := place(next, p, v.V); err != nil {
				health[p.TagID] = false
				s.Fail("%s: %v", p.Path, err)
				continue
			}
			if _, seen := health[p.TagID]; !seen {
				health[p.TagID] = true
			}
		}
		if !bytesEqual(next, img) {
			s.images[inst] = next
			if s.srv != nil {
				if a := s.srv.Assembly(uint32(inst)); a != nil {
					_ = a.SetData(next)
				}
			}
		}
	}
	for _, t := range cc.tags {
		v, ok := s.values[t.TagID]
		if !ok || !good(v.Q) {
			health[t.TagID] = false
			continue
		}
		lv, err := logix.TagValue(t.wire, v.V)
		if err == nil && s.ts != nil {
			err = s.ts.Set(t.Name, lv)
		}
		if err != nil {
			health[t.TagID] = false
			s.Fail("%s: %v", t.Path, err)
			continue
		}
		if _, seen := health[t.TagID]; !seen {
			health[t.TagID] = true
		}
	}
	for _, o := range cc.objs {
		v, ok := s.values[o.TagID]
		if !ok || !good(v.Q) {
			health[o.TagID] = false
			continue // the attribute keeps the last good value
		}
		b, err := logix.EncodeImage(o.wire, v.V)
		if err != nil {
			health[o.TagID] = false
			s.Fail("%s: %v", o.Path, err)
			continue
		}
		o.set(b)
		if _, seen := health[o.TagID]; !seen {
			health[o.TagID] = true
		}
	}
	s.hmu.Lock()
	s.health = health
	s.hmu.Unlock()
	s.identityStatus()
}

// identityStatus is the Identity object's status word: configured (it serves something), owned (a Class 1
// connection is open) and a minor recoverable fault while a served value is not good. mu is held.
func (s *Server) identityStatus() {
	if s.srv == nil {
		return
	}
	cc := s.cfg.Load()
	var st cip.IdentityStatus
	if len(cc.cfg.Assemblies) > 0 || len(cc.cfg.Tags) > 0 || len(cc.cfg.Objects) > 0 {
		st |= cip.StatusConfigured
	}
	for _, c := range s.srv.Connections() {
		if c.Class == 0 || c.Class == 1 {
			st |= cip.StatusOwned
		}
	}
	if s.stale.Load() || !s.allHealthy() {
		st |= cip.StatusMinorRecoverableFault
	}
	s.srv.SetIdentityStatus(st)
}

func (s *Server) allHealthy() bool {
	s.hmu.RLock()
	defer s.hmu.RUnlock()
	for _, ok := range s.health {
		if !ok {
			return false
		}
	}
	return true
}

func (s *Server) healthy(tagID string) bool {
	if s.stale.Load() {
		return false
	}
	s.hmu.RLock()
	defer s.hmu.RUnlock()
	return s.health[tagID]
}

// place lays a value into an image at a point.
func place(img []byte, p *ioPlaced, v any) error {
	if p.Bit >= 0 {
		b, err := logix.EncodeImage(pb.WireType_BOOL, v)
		if err != nil {
			return err
		}
		if b[0] != 0 {
			img[p.Offset] |= 1 << p.Bit
		} else {
			img[p.Offset] &^= 1 << p.Bit
		}
		return nil
	}
	b, err := logix.EncodeImage(p.wire, v)
	if err != nil {
		return err
	}
	copy(img[p.Offset:p.Offset+p.size], b)
	return nil
}

// take is a point's value from an image.
func take(img []byte, p *ioPlaced) (any, error) {
	if p.Bit >= 0 {
		if p.Offset >= len(img) {
			return nil, fmt.Errorf("the data has %d octets", len(img))
		}
		return img[p.Offset]>>p.Bit&1 == 1, nil
	}
	if p.Offset+p.size > len(img) {
		return nil, fmt.Errorf("the data has %d octets", len(img))
	}
	return logix.DecodeImage(p.wire, img[p.Offset:p.Offset+p.size])
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

// consumed is new data of an output or configuration assembly (an I/O packet, a Set_Attribute_Single or a
// Forward_Open's configuration data): each point whose value is not what was last sent to core is written to its tag,
// once, in the background (the library's goroutine never waits on core). Idle data (the scanner in program mode) is
// not written.
func (s *Server) consumed(inst int, data []byte, run bool) {
	s.smu.Lock()
	if s.idle[inst] != !run {
		s.idle[inst] = !run
		s.checkScanner()
	} else {
		s.smu.Unlock()
	}
	if !run {
		return
	}
	cc := s.cfg.Load()
	client := fmt.Sprintf("assembly %d", inst)
	s.omu.Lock()
	defer s.omu.Unlock()
	for _, p := range cc.io[inst] {
		v, err := take(data, p)
		if err != nil {
			continue
		}
		key := fmt.Sprintf("%d/%d/%d/%s", inst, p.Offset, p.Bit, p.TagID)
		if last, ok := s.sent[key]; ok && reflect.DeepEqual(last, v) {
			continue
		}
		s.sent[key] = v
		if !p.Writable {
			s.st.Exception()
			if s.st.Fail(fmt.Sprintf("%s is read only: %s was not written", p.Path, client)) {
				s.log("%s is read only: %s was not written", p.Path, client)
			}
			continue
		}
		if _, queued := s.pending[p.TagID]; !queued {
			s.order = append(s.order, p.TagID)
		}
		s.latest[p.TagID]++
		s.pending[p.TagID] = pendingWrite{value: v, client: client, n: s.latest[p.TagID]}
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// writer sends the outputs' writes to core, the latest value of each tag, in the order they came.
func (s *Server) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		}
		for {
			s.omu.Lock()
			if len(s.order) == 0 {
				s.omu.Unlock()
				break
			}
			id := s.order[0]
			s.order = s.order[1:]
			pw := s.pending[id]
			delete(s.pending, id)
			s.omu.Unlock()
			if _, st, err := s.w.Write(ctx, id, pw.value, pw.client); st != StatusOK || err != nil {
				s.st.Exception()
				if err == nil {
					err = fmt.Errorf("status 0x%02X", uint8(st))
				}
				s.Fail("the output of %s to %s was not written: %v", pw.client, id, err)
				// One core refused waits for the scanner to send another value: the same would be refused again. Core
				// answers a write it could not take then (the device not there) with StatusDeviceState, a value it
				// refused with another status.
				if ctx.Err() == nil && st == StatusDeviceState && !northbound.Refused(err) {
					s.retry(id, pw)
				}
			}
		}
	}
}

// retry queues an output core did not take again after retryEvery, unless another came for its tag meanwhile.
func (s *Server) retry(id string, pw pendingWrite) {
	time.AfterFunc(retryEvery, func() {
		s.omu.Lock()
		_, queued := s.pending[id]
		again := !queued && s.latest[id] == pw.n
		if again {
			s.order = append(s.order, id)
			s.pending[id] = pw
		}
		s.omu.Unlock()
		if again {
			select {
			case s.kick <- struct{}{}:
			default:
			}
		}
	})
}

// checkRead answers a Logix read: refused while the tag's value is not good.
func (s *Server) checkRead(name string) cip.GeneralStatus {
	t := s.cfg.Load().tags[strings.ToLower(name)]
	if t == nil || !s.healthy(t.TagID) {
		s.st.Exception()
		return StatusDeviceState
	}
	return StatusOK
}

// checkWrite takes a Logix write through core's write path before the tag takes it.
func (s *Server) checkWrite(ctx context.Context, name string, v ablogix.Value) cip.GeneralStatus {
	t := s.cfg.Load().tags[strings.ToLower(name)]
	if t == nil || !t.Writable {
		s.st.Exception()
		return StatusPrivilege
	}
	x, err := logix.FromTag(v, t.wire)
	if err != nil {
		s.st.Exception()
		return cip.StatusInvalidAttributeValue
	}
	client := "Logix client"
	if a, ok := ctx.Value(remoteKey{}).(net.Addr); ok && a != nil {
		client = hostOf(a)
	}
	_, st, err := s.w.Write(ctx, t.TagID, x, client)
	if st != StatusOK {
		s.st.Exception()
		if err != nil && s.st.Fail(fmt.Sprintf("%s: %v", t.Path, err)) {
			s.log("a write of %s by %s was refused: %v", t.Path, client, err)
		}
		return st
	}
	return StatusOK
}

func hostOf(a net.Addr) string {
	if h, _, err := net.SplitHostPort(a.String()); err == nil {
		return h
	}
	return a.String()
}

// Fail records an error (logged once until another comes).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// ConnectionView is one open CIP connection: Class 1 I/O (or Class 3 explicit), its intervals and the assemblies
// its path names.
type ConnectionView struct {
	// ID is its O->T connection ID, what "end this connection" names.
	ID        uint32 `json:"id"`
	Class     int    `json:"class"`
	Path      string `json:"path"`
	OTRPIms   int64  `json:"otRpiMs"`
	TORPIms   int64  `json:"toRpiMs"`
	Multicast string `json:"multicast"`
	// IO is set for a Class 0/1 connection, with the datagrams it sent, received and dropped (late, duplicate or
	// malformed) so far.
	IO       bool   `json:"io"`
	Sent     uint64 `json:"sent"`
	Received uint64 `json:"received"`
	Dropped  uint64 `json:"dropped"`
}

// Status is how the server is doing: the counters every northbound server keeps, and its open CIP connections.
type Status struct {
	northbound.Status
	Connections []ConnectionView `json:"connections"`
}

// Status is how the server is doing now.
func (s *Server) Status() Status {
	out := Status{Status: s.st.View(), Connections: []ConnectionView{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		return out
	}
	s.identityStatus()
	for _, c := range s.srv.Connections() {
		cv := ConnectionView{ID: c.OTConnID, Class: int(c.Class), Path: c.Path.String(), OTRPIms: c.OTRPI.Milliseconds(), TORPIms: c.TORPI.Milliseconds()}
		if c.Group.IsValid() {
			cv.Multicast = c.Group.String()
		}
		if st, ok := s.srv.IOStats(c.OTConnID); ok {
			cv.IO, cv.Sent, cv.Received, cv.Dropped = true, st.Sent, st.Received, st.Dropped
		}
		out.Connections = append(out.Connections, cv)
	}
	return out
}

// Command carries out an action a person took on the card: "disconnect" ends a client's TCP connection (its session
// and Class 3 connections with it), "close-connection" closes one CIP connection as a Forward_Close would. Both name
// what they end by the id the status gave it.
func (s *Server) Command(_ context.Context, cmd northbound.Command) (any, error) {
	var args struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		return nil, fmt.Errorf("the command's id: %w", err)
	}
	s.mu.Lock()
	srv := s.srv
	s.mu.Unlock()
	if srv == nil {
		return nil, northbound.ErrNotFound
	}
	switch cmd.Kind {
	case "disconnect":
		id, err := strconv.ParseUint(args.ID.String(), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("the command's id: %w", err)
		}
		if !srv.Disconnect(id) {
			return nil, northbound.ErrNotFound
		}
	case "close-connection":
		id, err := strconv.ParseUint(args.ID.String(), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("the command's id: %w", err)
		}
		if !srv.CloseConnection(uint32(id)) {
			return nil, northbound.ErrNotFound
		}
	default:
		return nil, northbound.ErrUnknownCommand
	}
	return map[string]any{"ended": true}, nil
}

// objects registers the config's CIP objects of the person's own classes: one object per class, its instances with
// their attributes. A read serves an attribute's last good value (the Identity object flags one that is not good, as
// for an assembly); Set_Attribute_Single goes through core's write path before the attribute takes the value.
func (s *Server) objects(srv *server.Server, cc *compiled) {
	byClass := map[int]*server.StandardObject{}
	for k := range cc.objs {
		o := byClass[k.class]
		if o == nil {
			o = server.NewObject(cip.Class(k.class), 1)
			class := k.class
			o.HandleService(cip.ServiceSetAttributeSingle, func(ctx context.Context, r *server.Request) cip.Response {
				return s.setAttribute(ctx, class, r)
			})
			byClass[k.class] = o
		}
		key := k
		o.AddInstance(uint32(k.instance)).SetAttribute(uint16(k.attribute), server.Attribute{
			Get: func() []byte {
				if p := s.cfg.Load().objs[key]; p != nil {
					return p.get()
				}
				return nil
			},
			InGetAll: true,
		})
	}
	for _, o := range byClass {
		srv.RegisterObject(o)
	}
}

// setAttribute is a Set_Attribute_Single of an object attribute: its value through core's write path (checked, read
// back, audited as the client), refused with the status core answers with.
func (s *Server) setAttribute(ctx context.Context, class int, r *server.Request) cip.Response {
	if r.Instance == 0 {
		return cip.Response{Status: cip.StatusAttributeNotSettable}
	}
	if !r.HasAttribute {
		return cip.Response{Status: cip.StatusPathSegmentError}
	}
	p := s.cfg.Load().objs[attrKey{class, int(r.Instance), int(r.Attribute)}]
	switch {
	case p == nil:
		return cip.Response{Status: cip.StatusAttributeNotSupported}
	case !p.Writable:
		s.st.Exception()
		return cip.Response{Status: cip.StatusAttributeNotSettable}
	case len(r.Data) < p.size:
		s.st.Exception()
		return cip.Response{Status: cip.StatusNotEnoughData}
	case len(r.Data) > p.size:
		s.st.Exception()
		return cip.Response{Status: cip.StatusTooMuchData}
	}
	data := append([]byte(nil), r.Data...)
	v, err := logix.DecodeImage(p.wire, data)
	if err != nil {
		s.st.Exception()
		return cip.Response{Status: cip.StatusInvalidAttributeValue}
	}
	client := "CIP client"
	if r.Remote != nil {
		client = hostOf(r.Remote)
	}
	back, st, err := s.w.Write(ctx, p.TagID, v, client)
	if st != StatusOK {
		s.st.Exception()
		if err != nil && s.st.Fail(fmt.Sprintf("%s: %v", p.Path, err)) {
			s.log("a write of %s by %s was refused: %v", p.Path, client, err)
		}
		return cip.Response{Status: st}
	}
	// The attribute serves what the device took (its read-back), else what the client sent.
	if back != nil && good(back.Q) {
		if b, err := logix.EncodeImage(p.wire, back.V); err == nil {
			data = b
		}
	}
	p.set(data)
	return cip.Response{}
}

// remoteKey carries a request's originator into the tag checks.
type remoteKey struct{}

type fromSymbols struct{ ts *ablogix.TagServer }

func (f fromSymbols) ServeSymbol(ctx context.Context, r *server.Request) cip.Response {
	return f.ts.ServeSymbol(context.WithValue(ctx, remoteKey{}, r.Remote), r)
}

type fromObject struct{ server.Object }

func (f fromObject) ServeCIP(ctx context.Context, r *server.Request) cip.Response {
	return f.Object.ServeCIP(context.WithValue(ctx, remoteKey{}, r.Remote), r)
}

// allowList refuses the sessions of clients the config does not let in.
var (
	errNotAllowed = errors.New("not in the allowed clients")
	errReadOnly   = errors.New("no point of the assembly is a client's to write")
)

// authorize decides what the listener in front of the server does not see: a ListIdentity over UDP from a client
// outside the allowed clients is not answered, and an explicit write of an assembly with no point a client may write
// (each of its tags read-only, or none) is refused before the assembly takes it. A TCP connection of a client outside
// them never reaches the server (allowList).
func (s *Server) authorize(_ context.Context, op server.Operation) error {
	cc := s.cfg.Load()
	if cc == nil {
		return nil
	}
	switch op.Kind {
	case server.OpConnection:
		// The connection's number, what "end this connection" names in the status's clients.
		if op.Peer.Remote != nil {
			s.st.SetID(op.Peer.Remote.String(), strconv.FormatUint(op.Peer.Conn, 10))
		}
	case server.OpDiscovery:
		if op.Peer.Remote != nil && !cc.allowed(op.Peer.Remote) {
			return errNotAllowed
		}
	case server.OpRequest:
		if op.Class == cip.ClassAssembly && op.Request.Service == cip.ServiceSetAttributeSingle && !cc.writable(op.Instance) {
			return errReadOnly
		}
	}
	return nil
}

// securityEvent puts what the server refused or could not read in the gateway's log, counted as refused: a TCP
// connection or a session refused, a TLS handshake that failed, input that breaks the protocol, a limit reached, a
// Forward_Open refused. What went as it should (connections and sessions opened and closed) is not logged.
func (s *Server) securityEvent(ev server.SecurityEvent) {
	switch ev.Kind {
	case server.EventConnectionRefused, server.EventHandshakeFailed, server.EventSessionRefused, server.EventMalformed,
		server.EventLimit, server.EventForwardOpenRefused:
	case server.EventDecision:
		if ev.Err == nil {
			return
		}
	default:
		return
	}
	from := "?"
	if ev.Peer.Remote != nil {
		from = ev.Peer.Remote.String()
	}
	what := ev.Kind.String()
	if ev.Kind == server.EventLimit || ev.Limit != 0 {
		what += " (" + ev.Limit.String() + ")"
	}
	why := ""
	if ev.Err != nil {
		why = ": " + ev.Err.Error()
	}
	s.st.Refuse()
	s.log("security: %s from %s%s", what, from, why)
}

type allowList struct {
	net.Listener
	s *Server
}

func (l allowList) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if cc := l.s.cfg.Load(); cc != nil && cc.allowed(c.RemoteAddr()) {
			return c, nil
		}
		l.s.st.Refuse()
		l.s.Fail("refused %s: not in the allowed clients", hostOf(c.RemoteAddr()))
		_ = c.Close()
	}
}

// metrics follow the sessions and their explicit requests.
type metrics struct{ s *Server }

func (m metrics) OnConnect(remote net.Addr)                 { m.s.st.Join(remote.String(), remote.String()) }
func (m metrics) OnDisconnect(remote net.Addr, _ error)     { m.s.st.Leave(remote.String()) }
func (m metrics) OnPacketSent(net.Addr, encap.Command, int) {}
func (m metrics) OnPacketReceived(remote net.Addr, cmd encap.Command, _ int) {
	if cmd == encap.CommandSendRRData || cmd == encap.CommandSendUnitData {
		m.s.st.Request(remote.String())
	}
}
func (m metrics) OnHandled(net.Addr, cip.Service, cip.GeneralStatus, time.Duration) {}
func (m metrics) OnConnectionOpened(_ net.Addr, info ethernetip.ConnectionInfo)     { m.s.ioOpened(info) }
func (m metrics) OnConnectionClosed(remote net.Addr, info ethernetip.ConnectionInfo, err error) {
	m.s.ioClosed(remote, info, err)
}
func (m metrics) OnDecodeError(remote net.Addr, err error) {
	m.s.st.Exception()
	m.s.Fail("a message from %s was not understood: %v", hostOf(remote), err)
}

// logger is the library's log in the process's own (warnings and errors).
type logger struct{ logf func(string, ...any) }

func (logger) Debugf(string, ...any)            {}
func (logger) Infof(string, ...any)             {}
func (l logger) Warnf(format string, a ...any)  { l.logf("EtherNet/IP: "+format, a...) }
func (l logger) Errorf(format string, a ...any) { l.logf("EtherNet/IP: "+format, a...) }
