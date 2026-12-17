// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package s7server is the gateway's S7 server (northbound): the gateway's tags in S7 memory — data blocks, inputs,
// outputs, markers, timers and counters — by the map an administrator keeps in core, laid out as the gateway's S7
// driver reads the same address. Classic S7 clients (an HMI, a SCADA, another PLC's PUT/GET) read and write them over
// ISO-on-TCP. It is otfabric's go-s7comm server: the memory holds the tags' live values; a read of a tag whose value is
// not good (or while core is silent) is answered with item code 0x01 (hardware fault), as a CPU answers a failed I/O
// module; a client's write goes through core's one write path before the memory takes it, and the device's read-back
// is what the memory then holds.
package s7server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-s7comm/server"
	"github.com/otfabric/go-s7comm/wire"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// Item codes the server answers with beyond the library's own (Siemens item return values).
const (
	CodeOK            byte = wire.RetCodeSuccess
	CodeHardwareFault byte = wire.RetCodeHWFault       // the value is not good, or the device behind the gateway failed
	CodeAccess        byte = wire.RetCodeAccessFault   // read-only, or the gateway refused the value
	CodeAddress       byte = wire.RetCodeAddressFault  // no tag there
	CodeInconsistent  byte = wire.RetCodeDataSizeFault // part of a value, or bytes that are not one
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path: the item code to answer (CodeOK: written) and why.
type Writer interface {
	// Write writes through core; on success it gives the device's read-back (nil when core gave none).
	Write(ctx context.Context, tagID string, value any, client string) (readBack *northbound.Value, code byte, err error)
}

// Server answers S7 from the map and the live values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)
	st  *northbound.Stats

	// cfg and health are what the library's hooks read: they never wait on mu (the library holds its memory lock while
	// it asks CheckRead, and mu is held while memory is written).
	cfg    atomic.Pointer[compiled]
	stale  atomic.Bool // core's live values stopped: no value is known to be live
	hmu    sync.RWMutex
	health map[*placed]bool // a point's value is good and fits its address

	mu     sync.Mutex // the values, the library server and its memory, from the host side
	values map[string]northbound.Value
	srv    *server.Server
	shape  string
	addr   string
	ln     net.Listener
	ctx    context.Context
}

// New is a server writing through w and logging with log (nil: silent).
func New(w Writer, log func(format string, a ...any)) *Server {
	if log == nil {
		log = func(string, ...any) {}
	}
	s := &Server{w: w, log: log, st: northbound.NewStats(), values: map[string]northbound.Value{}, health: map[*placed]bool{}}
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

// SetConfig takes a new config: the memory is laid out again from the values held. A change of areas, PDU size,
// clients at once or idle timeout makes the library server again (its clients reconnect).
func (s *Server) SetConfig(c Config) error {
	cc, err := compile(c)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Store(cc)
	if s.srv != nil && cc.shape() != s.shape {
		_ = s.srv.Close()
		s.srv = nil
		return s.listen()
	}
	s.fill()
	return nil
}

// Start listens on addr (":102", ":1102") and serves until ctx ends or Stop.
func (s *Server) Start(ctx context.Context, addr string) (net.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Load() == nil {
		return nil, errors.New("no config yet")
	}
	s.ctx, s.addr = ctx, addr
	if err := s.listen(); err != nil {
		return nil, err
	}
	return s.ln.Addr(), nil
}

// listen makes the library server for the config: its areas, the values in them, the hooks; and serves it. mu is held.
func (s *Server) listen() error {
	c := s.cfg.Load()
	idle := time.Duration(c.cfg.IdleSeconds) * time.Second
	srv, err := server.New(server.Config{
		MaxPDUSize: c.cfg.PDUSize, MaxConnections: c.cfg.MaxClients, IdleTimeout: idle,
		CheckRead: s.checkRead, OnWrite: s.onWrite,
	})
	if err != nil {
		return err
	}
	for k, n := range c.areas {
		if k.area == server.AreaDB {
			err = srv.RegisterDB(k.db, make([]byte, n), server.AreaOptions{})
		} else {
			// Inputs are read-only to a client, as the driver treats them; timers and counters the library refuses.
			err = srv.RegisterArea(k.area, make([]byte, n), server.AreaOptions{ReadOnly: k.area == server.AreaInputs})
		}
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(s.ctx, "tcp", s.addr)
	if err != nil {
		return err
	}
	// Made again on the same port (the one the system chose, for port 0).
	s.srv, s.ln, s.shape, s.addr = srv, ln, c.shape(), ln.Addr().String()
	s.fill()
	go func() {
		if err := srv.Serve(s.ctx, gate{Listener: ln, s: s}); err != nil && !errors.Is(err, server.ErrServerClosed) && s.ctx.Err() == nil {
			s.Fail("stopped serving: %v", err)
		}
	}()
	return nil
}

// Stop closes the listener and every connection.
func (s *Server) Stop() {
	s.mu.Lock()
	srv := s.srv
	s.srv = nil
	s.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// Fail records an error (logged when it is a new one).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// Status is how the server is doing.
func (s *Server) Status() northbound.Status { return s.st.View() }

// SetStale says core's live values stopped: every mapped value is answered as not good until they come again.
func (s *Server) SetStale() { s.stale.Store(true) }

// SetValues takes live values (all of them, or the ones that changed) into memory. Every tag's last value is kept: a
// tag the map takes later is served from it (core sends a value again only when it changes).
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg.Load()
	for _, v := range vals {
		s.values[v.ID] = v
		if c == nil {
			continue
		}
		for _, p := range c.byTag[v.ID] {
			s.put(p, v)
		}
	}
	s.stale.Store(false)
}

// fill writes the held value of every mapped tag into memory. mu is held.
func (s *Server) fill() {
	c := s.cfg.Load()
	s.hmu.Lock()
	s.health = map[*placed]bool{}
	s.hmu.Unlock()
	for id, v := range s.values {
		for _, p := range c.byTag[id] {
			s.put(p, v)
		}
	}
}

// put writes a point's value into memory (a bool: its bit) and keeps whether it is good. mu is held.
func (s *Server) put(p *placed, v northbound.Value) {
	ok := good(v.Q) && v.V != nil
	if s.srv != nil && v.V != nil {
		b, err := p.at.Encode(v.V)
		if err != nil {
			ok = false
			s.Fail("%s: the value %v does not fit %s: %v", p.Path, v.V, p.at, err)
		} else {
			if bit := p.at.Bit(); bit >= 0 {
				cur, rerr := s.srv.Read(p.key.area, p.key.db, p.start(), 1)
				if rerr == nil {
					b = []byte{setBit(cur[0], bit, b[0] == 1)}
				}
			}
			if werr := s.srv.Write(p.key.area, p.key.db, p.start(), b); werr != nil {
				ok = false
				s.Fail("%s: %v", p.Path, werr)
			}
		}
	}
	s.hmu.Lock()
	s.health[p] = ok
	s.hmu.Unlock()
}

func setBit(b byte, bit int, on bool) byte {
	if on {
		return b | 1<<bit
	}
	return b &^ (1 << bit)
}

// ── the library's hooks ────────────────────────────────────────────────────────────────────────────────────────────

// checkRead answers a read item: refused (0x01) when a point it reaches is not good or core's values stopped.
func (s *Server) checkRead(it server.Item) byte {
	c := s.cfg.Load()
	pts := c.touched(areaKey{area: it.Area, db: it.DB}, it.Start, it.Size, it.Bit)
	code := CodeOK
	if len(pts) > 0 && s.stale.Load() {
		code = CodeHardwareFault
	} else {
		s.hmu.RLock()
		for _, p := range pts {
			if !s.health[p] {
				code = CodeHardwareFault
				break
			}
		}
		s.hmu.RUnlock()
	}
	s.count(it, code)
	return code
}

// onWrite takes a client's write item through core's write path, and lays the devices' read-back into data.
func (s *Server) onWrite(ctx context.Context, it server.Item, data []byte) byte {
	client := hostOf(it.Client.String())
	code := s.write(ctx, s.cfg.Load(), it, data, client)
	s.count(it, code)
	return code
}

// count counts an item a client read or wrote, and an item answered with an error return code.
func (s *Server) count(it server.Item, code byte) {
	s.st.Request(it.Client.String())
	if code != CodeOK {
		s.st.Exception()
	}
}

// write: the item must hold whole writable points and nothing else (a bit item: one bool); each is decoded and written
// through core in order, and the first refusal is the item's code.
func (s *Server) write(ctx context.Context, c *compiled, it server.Item, data []byte, client string) byte {
	k := areaKey{area: it.Area, db: it.DB}
	pts := c.touched(k, it.Start, it.Size, it.Bit)
	where := fmt.Sprintf("%s byte %d", k, it.Start)
	if it.Bit >= 0 {
		where = fmt.Sprintf("%s bit %d.%d", k, it.Start, it.Bit)
		if len(pts) == 0 {
			return s.refuse(CodeAddress, "%s wrote %s, where no tag is", client, where)
		}
		if pts[0].at.Bit() < 0 {
			return s.refuse(CodeInconsistent, "%s wrote one bit of %s (%s)", client, pts[0].Path, where)
		}
	} else {
		covered := make([]byte, it.Size) // the bits of each byte the points hold
		for _, p := range pts {
			if p.start() < it.Start || p.end() > it.Start+it.Size {
				return s.refuse(CodeInconsistent, "%s wrote part of %s (%s)", client, p.Path, where)
			}
			if bit := p.at.Bit(); bit >= 0 {
				covered[p.start()-it.Start] |= 1 << bit
				continue
			}
			for i := p.start(); i < p.end(); i++ {
				covered[i-it.Start] = 0xFF
			}
		}
		for i, m := range covered {
			if m != 0xFF {
				return s.refuse(CodeAddress, "%s wrote %s byte %d, where no tag is (or not every bit is one)", client, k, it.Start+i)
			}
		}
	}
	vals := make([]any, len(pts))
	for i, p := range pts {
		if !p.Writable {
			return s.refuse(CodeAccess, "%s wrote %s, which is read only", client, p.Path)
		}
		v, err := p.at.Decode(slice(p, it, data))
		if err != nil {
			return s.refuse(CodeInconsistent, "%s wrote %s: %v", client, p.Path, err)
		}
		vals[i] = v
	}
	for i, p := range pts {
		back, code, err := s.w.Write(ctx, p.TagID, vals[i], client)
		if code != CodeOK {
			if err != nil {
				s.Fail("refused a write of %v to %s from %s (0x%02X): %v", vals[i], p.Path, client, code, err)
			} else {
				s.Fail("refused a write of %v to %s from %s (0x%02X)", vals[i], p.Path, client, code)
			}
			return code
		}
		// What the memory holds is the device's read-back, not what the client sent.
		if back != nil && back.V != nil {
			if b, err := p.at.Encode(back.V); err == nil {
				place(p, it, data, b)
			}
		}
		s.log("%s wrote %v to %s", client, vals[i], p.Path)
	}
	return CodeOK
}

func (s *Server) refuse(code byte, format string, a ...any) byte {
	s.Fail(format, a...)
	return code
}

// slice is a point's bytes in an item's data (a bool: one byte, its bit in bit 0).
func slice(p *placed, it server.Item, data []byte) []byte {
	if it.Bit >= 0 {
		return []byte{data[0] & 1}
	}
	off := p.start() - it.Start
	if bit := p.at.Bit(); bit >= 0 {
		return []byte{data[off] >> bit & 1}
	}
	return data[off : off+p.at.Size()]
}

// place lays a point's encoded value into an item's data.
func place(p *placed, it server.Item, data, b []byte) {
	switch {
	case it.Bit >= 0:
		data[0] = b[0] & 1
	case p.at.Bit() >= 0:
		off := p.start() - it.Start
		data[off] = setBit(data[off], p.at.Bit(), b[0] == 1)
	default:
		copy(data[p.start()-it.Start:], b)
	}
}

// hostOf is a connection's host (its address without the port).
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// gate is the listener the library serves: a client the allowlist does not have is closed at accept; the others are
// counted while connected.
type gate struct {
	net.Listener
	s *Server
}

func (g gate) Accept() (net.Conn, error) {
	for {
		conn, err := g.Listener.Accept()
		if err != nil {
			return nil, err
		}
		c := g.s.cfg.Load()
		if !c.allowed(conn.RemoteAddr()) {
			g.s.st.Refuse()
			g.s.Fail("refused a connection from %s: not in the allowlist", hostOf(conn.RemoteAddr().String()))
			_ = conn.Close()
			continue
		}
		addr := conn.RemoteAddr().String()
		g.s.st.Join(addr, addr)
		return &counted{Conn: conn, leave: sync.OnceFunc(func() { g.s.st.Leave(addr) })}, nil
	}
}

type counted struct {
	net.Conn
	leave func()
}

func (c *counted) Close() error {
	c.leave()
	return c.Conn.Close()
}
