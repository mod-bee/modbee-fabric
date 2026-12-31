// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package doip

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// How long a connection may be quiet: before its tester activated it, after, and when it is asked whether it is there.
var (
	quietAtFirst = 2 * time.Second
	quietAfter   = 5 * time.Minute
	aliveWithin  = 500 * time.Millisecond
)

// ServerConfig is a vehicle's side: one control unit that answers testers over the network.
type ServerConfig struct {
	// Port it takes testers on (0: any). On one of the standard's, 13400 or 3496 for encrypted ones, the network finds it
	// where testers ask, on UDP port 13400; on another, on that one.
	Port int
	// Unit is its logical address.
	Unit uint16
	// VIN is the vehicle's number, 17 characters ("": it says it has none).
	VIN string
	// Testers is how many may be connected at once.
	Testers int
	// MaxMessage is the longest message it takes, with the 4 bytes of its addresses (0: this package's).
	MaxMessage int
	// TLS, when it is set, encrypts the connections (the network is still told in the open who is there).
	TLS *tls.Config
	// Allow says whether an address may ask at all.
	Allow func(netip.Addr) bool
	// Serve answers one tester until ctx ends.
	Serve func(ctx context.Context, t *Tester)
	// Joined and Left tell of testers; Refused, why one was not let in.
	Joined, Left func(t *Tester)
	Refused      func(who string, why string)
}

// Server is the control unit on the network.
type Server struct {
	cfg  ServerConfig
	ln   net.Listener
	pc   *net.UDPConn
	eid  [6]byte
	stop context.CancelFunc
	ctx  context.Context
	work sync.WaitGroup

	mu      sync.Mutex
	sockets map[*Tester]struct{}
	down    error
	done    chan struct{}
}

// Tester is one tester's connection.
type Tester struct {
	// Address is its logical address, Remote where it is.
	Address uint16
	Remote  netip.Addr

	s       *Server
	nc      net.Conn
	version byte
	writing sync.Mutex
	asked   chan Question
	alive   chan struct{}
	cancel  context.CancelFunc
	active  bool // guarded by s.mu, as Address until it is
}

// Question is what a tester asks.
type Question struct {
	Data []byte
	// Everybody: all control units were asked, so only who has something to say answers.
	Everybody bool
}

func (t *Tester) String() string { return fmt.Sprintf("%s (%04X)", t.Remote, t.Address) }

// Listen starts to answer.
func Listen(cfg ServerConfig) (*Server, error) {
	if cfg.VIN != "" && len(cfg.VIN) != 17 {
		return nil, fmt.Errorf("a vehicle's number has 17 characters, not %d", len(cfg.VIN))
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(cfg.Port)))
	if err != nil {
		return nil, err
	}
	at := ln.Addr().(*net.TCPAddr).Port
	if at == TLSPort {
		at = Port
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{Port: at})
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	if cfg.MaxMessage <= 0 {
		cfg.MaxMessage = MaxMessage
	}
	s := &Server{cfg: cfg, ln: ln, pc: pc, eid: hardware(), sockets: map[*Tester]struct{}{}, done: make(chan struct{})}
	s.ctx, s.stop = context.WithCancel(context.Background())
	s.work.Add(3)
	go s.accept()
	go s.tell()
	go s.announce()
	return s, nil
}

// hardware is the first network card's address, by which the network tells vehicles without a number apart.
func hardware() (eid [6]byte) {
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagLoopback == 0 && len(i.HardwareAddr) == 6 {
			copy(eid[:], i.HardwareAddr)
			return eid
		}
	}
	return eid
}

// Port is where it answers.
func (s *Server) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

// Done is closed when it stops answering; Err says why (nil: Close).
func (s *Server) Done() <-chan struct{} { return s.done }

func (s *Server) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.down
}

// Close ends every connection.
func (s *Server) Close() error {
	s.end(nil)
	s.work.Wait()
	return nil
}

func (s *Server) end(why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	s.down = why
	s.stop()
	close(s.done)
	_ = s.ln.Close()
	_ = s.pc.Close()
	for t := range s.sockets {
		t.cancel()
		_ = t.nc.Close()
	}
}

func (s *Server) allowed(a netip.Addr) bool { return s.cfg.Allow == nil || s.cfg.Allow(a) }

func (s *Server) refused(who netip.Addr, why string) {
	if s.cfg.Refused != nil {
		s.cfg.Refused(who.String(), why)
	}
}

// identity is what it says of itself to the network.
func (s *Server) identity() []byte {
	b := make([]byte, 17, 33)
	copy(b, s.cfg.VIN)
	b = binary.BigEndian.AppendUint16(b, s.cfg.Unit)
	b = append(b, s.eid[:]...)
	b = append(b, make([]byte, 6)...) // no group of vehicles
	return append(b, 0, 0)            // nothing more to do before it is asked; its number is settled
}

// announce tells the network that it is there, three times as the standard has it.
func (s *Server) announce() {
	defer s.work.Done()
	if s.pc.LocalAddr().(*net.UDPAddr).Port != Port {
		return // nobody listens for it elsewhere
	}
	for range 3 {
		for _, to := range broadcasts() {
			_, _ = s.pc.WriteToUDP(message(version2012, msgVehicle, s.identity()), to)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// tell answers who asks the network.
func (s *Server) tell() {
	defer s.work.Done()
	b := make([]byte, 2048)
	for {
		n, from, err := s.pc.ReadFromUDPAddrPort(b)
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			select { // a refused datagram's ICMP answer on Windows, which ends nothing
			case <-s.ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if !s.allowed(from.Addr().Unmap()) {
			continue
		}
		if kind, answer := s.told(b[:n]); answer != nil {
			_, _ = s.pc.WriteToUDPAddrPort(message(spoken(b[0]), kind, answer), from)
		}
	}
}

// spoken is the version who asked with b is answered in.
func spoken(b byte) byte {
	if b == version2019 {
		return b
	}
	return version2012
}

func (s *Server) told(b []byte) (uint16, []byte) {
	if len(b) < 8 {
		return 0, nil
	}
	kind, n, err := header(b)
	if err != nil {
		return msgRefused, []byte{badPattern}
	}
	p := b[8:]
	if int(n) != len(p) {
		return msgRefused, []byte{badLength}
	}
	switch kind {
	case msgIdentify:
		return msgVehicle, s.identity()
	case msgIdentifyEID:
		if string(p) == string(s.eid[:]) {
			return msgVehicle, s.identity()
		}
	case msgIdentifyVIN:
		if s.cfg.VIN != "" && string(p) == s.cfg.VIN {
			return msgVehicle, s.identity()
		}
	case msgStatus:
		s.mu.Lock()
		open := 0
		for t := range s.sockets {
			if t.active {
				open++
			}
		}
		s.mu.Unlock()
		return msgStatusIs, binary.BigEndian.AppendUint32([]byte{1, byte(min(s.cfg.Testers, 255)), byte(min(open, 255))}, uint32(s.cfg.MaxMessage))
	case msgPower:
		return msgPowerIs, []byte{1}
	case msgVehicle, msgStatusIs, msgPowerIs, msgRefused:
	default:
		return msgRefused, []byte{badType}
	}
	return 0, nil
}

func (s *Server) accept() {
	defer s.work.Done()
	for {
		nc, err := s.ln.Accept()
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			s.end(fmt.Errorf("the port is not listened on any more: %w", err))
			return
		}
		at, _ := netip.ParseAddrPort(nc.RemoteAddr().String())
		remote := at.Addr().Unmap()
		if !s.allowed(remote) {
			s.refused(remote, "it is not an allowed tester")
			_ = nc.Close()
			continue
		}
		if s.cfg.TLS != nil {
			nc = tls.Server(nc, s.cfg.TLS)
		}
		s.mu.Lock()
		// One more than it takes, to be able to say no; and never more, however many do not say who they are.
		full := len(s.sockets) > s.cfg.Testers
		if !full && s.ctx.Err() == nil {
			t := &Tester{Remote: remote, s: s, nc: nc, version: version2012, asked: make(chan Question, 16), alive: make(chan struct{}, 1)}
			var ctx context.Context
			ctx, t.cancel = context.WithCancel(s.ctx)
			s.sockets[t] = struct{}{}
			s.work.Add(1)
			go t.run(ctx)
		}
		s.mu.Unlock()
		if full {
			s.refused(remote, "as many testers are connected as may be")
			_ = nc.Close()
		}
	}
}

func (t *Tester) run(ctx context.Context) {
	defer t.s.work.Done()
	var serving sync.WaitGroup
	defer func() {
		t.cancel()
		_ = t.nc.Close()
		serving.Wait()
		t.s.mu.Lock()
		delete(t.s.sockets, t)
		was := t.active
		t.s.mu.Unlock()
		if was && t.s.cfg.Left != nil {
			t.s.cfg.Left(t)
		}
	}()
	if tc, ok := t.nc.(*tls.Conn); ok {
		hello, stop := context.WithTimeout(ctx, 10*time.Second)
		err := tc.HandshakeContext(hello)
		stop()
		if err != nil {
			t.s.refused(t.Remote, fmt.Sprintf("the encrypted connection: %v", err))
			return
		}
	}
	active := false
	_ = t.nc.SetReadDeadline(time.Now().Add(quietAtFirst)) // whatever it says before it is let in
	for {
		if active {
			_ = t.nc.SetReadDeadline(time.Now().Add(quietAfter))
		}
		version, kind, b, err := receive(t.nc, t.s.cfg.MaxMessage)
		switch {
		case errors.Is(err, errPattern):
			_ = t.write(msgRefused, []byte{badPattern})
			return
		case errors.Is(err, errSize):
			_ = t.write(msgRefused, []byte{badSize})
			continue
		case err != nil:
			return
		}
		t.speak(version)
		switch kind {
		case msgActivate:
			if len(b) != 7 && len(b) != 11 {
				_ = t.write(msgRefused, []byte{badLength})
				return
			}
			code := t.activate(binary.BigEndian.Uint16(b), b[2])
			_ = t.write(msgActivated, b[:2], two(t.s.cfg.Unit), []byte{code, 0, 0, 0, 0})
			if code != 0x10 {
				return
			}
			if !active {
				active = true
				if t.s.cfg.Joined != nil {
					t.s.cfg.Joined(t)
				}
				serving.Go(func() { t.s.cfg.Serve(ctx, t) })
			}
		case msgAliveYes:
			select {
			case t.alive <- struct{}{}:
			default:
			}
		case msgDiagnostic:
			if len(b) < 5 {
				_ = t.write(msgRefused, []byte{badLength})
				return
			}
			from, to := binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])
			no := func(code byte) { _ = t.write(msgNotTaken, two(to), two(from), []byte{code}) }
			switch {
			case !active || from != t.Address:
				no(badSource)
				return
			case to != t.s.cfg.Unit && to != Everybody:
				no(badTarget)
				continue
			}
			if err := t.write(msgTaken, two(to), two(from), []byte{0}); err != nil {
				return
			}
			select {
			case t.asked <- Question{Data: b[4:], Everybody: to == Everybody}:
			case <-ctx.Done():
				return
			}
		case msgRefused, msgTaken, msgNotTaken:
		default:
			_ = t.write(msgRefused, []byte{badType})
		}
	}
}

// activate decides on a tester's routing activation: the standard's code for yes (10) or why not.
func (t *Tester) activate(from uint16, kind byte) byte {
	s := t.s
	switch {
	case !IsTester(from):
		s.refused(t.Remote, fmt.Sprintf("%04X is not a tester's address (0E00 to 0FFF)", from))
		return 0x00
	case kind > 1:
		s.refused(t.Remote, fmt.Sprintf("routing activation %02X is not known here", kind))
		return 0x06
	}
	for range 2 {
		s.mu.Lock()
		if t.active {
			s.mu.Unlock()
			if t.Address == from {
				return 0x10
			}
			return 0x02
		}
		var same *Tester
		var others []*Tester
		for o := range s.sockets {
			if o.active {
				others = append(others, o)
				if o.Address == from {
					same = o
				}
			}
		}
		if same == nil && len(others) < s.cfg.Testers {
			t.active, t.Address = true, from
			s.mu.Unlock()
			return 0x10
		}
		s.mu.Unlock()
		if same != nil {
			others = []*Tester{same}
		}
		// Those that are gone without a word make room.
		var asking sync.WaitGroup
		for _, o := range others {
			asking.Go(o.check)
		}
		asking.Wait()
		if same != nil && s.on(same) {
			s.refused(t.Remote, fmt.Sprintf("the tester address %04X is connected from %s already", from, same.Remote))
			return 0x03
		}
	}
	s.refused(t.Remote, "as many testers are connected as may be")
	return 0x01
}

func (s *Server) on(t *Tester) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return t.active
}

// check asks a tester whether it is still there, and ends its connection when it is not.
func (t *Tester) check() {
	select {
	case <-t.alive:
	default:
	}
	if t.write(msgAlive) == nil {
		select {
		case <-t.alive:
			return
		case <-time.After(aliveWithin):
		}
	}
	t.s.mu.Lock()
	was := t.active
	t.active = false
	t.s.mu.Unlock()
	t.cancel()
	_ = t.nc.Close()
	if was && t.s.cfg.Left != nil {
		t.s.cfg.Left(t)
	}
}

// speak answers in the version the tester speaks.
func (t *Tester) speak(version byte) {
	t.writing.Lock()
	defer t.writing.Unlock()
	t.version = spoken(version)
}

func (t *Tester) write(kind uint16, parts ...[]byte) error {
	t.writing.Lock()
	defer t.writing.Unlock()
	_ = t.nc.SetWriteDeadline(time.Now().Add(takeTimeout))
	_, err := t.nc.Write(message(t.version, kind, parts...))
	return err
}

// Receive is the tester's next question.
func (t *Tester) Receive(ctx context.Context) (Question, error) {
	select {
	case q := <-t.asked:
		return q, nil
	case <-ctx.Done():
		return Question{}, ctx.Err()
	}
}

// Send answers.
func (t *Tester) Send(_ context.Context, data []byte) error {
	return t.write(msgDiagnostic, two(t.s.cfg.Unit), two(t.Address), data)
}
