// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-serial"
	"github.com/otfabric/go-sunspec"
)

// Modbus exception codes the server answers.
const (
	ExIllegalFunction byte = 0x01 // a function code it does not serve
	ExIllegalAddress  byte = 0x02 // a read with no point of the map in it; a write to an address no writable point covers, or to half a point
	ExIllegalValue    byte = 0x03 // a malformed request, a quantity out of range, a value the gateway refuses
	ExDeviceFailure   byte = 0x04 // the value does not fit its wire type, core did not answer the write
	ExPathUnavailable byte = 0x0A // a unit id this gateway does not answer
	ExTargetFailed    byte = 0x0B // a tag that is not Good: the device behind the gateway is not answering for it
)

// Limits are the server's connection limits, set when it starts.
type Limits struct {
	// MaxClients is how many clients may be connected at once; one more is refused.
	MaxClients int
	// MaxClientsPerHost is how many of them one client address may hold (0: no limit of its own).
	MaxClientsPerHost int
	// Idle disconnects a client silent this long (its slot is freed for a client that is there).
	Idle time.Duration
	// Security is TLS with client certificates and their roles (zero: plain Modbus TCP).
	Security Security
	// Line is a serial port the server is also a slave on (nil: none).
	Line *SerialLine
	// UDP answers Modbus TCP's frames in UDP datagrams too, on the same port number.
	UDP bool
	// Tunnel answers a serial line's frames that come over the network (nil: none).
	Tunnel *Tunnel
}

// Tunnel is a port answering the frames of a serial line carried over the network, as a serial-to-Ethernet converter
// or a master's "RTU over TCP" sends them: rtu-tcp, rtu-udp or ascii-tcp.
type Tunnel struct {
	Kind string
	Port int
}

var tunnelScheme = map[string]string{"rtu-tcp": "rtuovertcp", "rtu-udp": "rtuoverudp", "ascii-tcp": "asciiovertcp"}

// DefaultLimits are a fresh gateway's.
var DefaultLimits = Limits{MaxClients: 32, Idle: time.Hour}

// Value is a tag's live value as core gives it: the value and its quality (192 Good).
type Value struct {
	V any `json:"v"`
	Q int `json:"q"`
}

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path: the exception to answer (0: written) and why.
type Writer interface {
	// Write writes through core; on success it gives the device's read-back (nil when core gave none).
	Write(ctx context.Context, tagID string, value any, client string) (readBack *Value, exception byte, err error)
}

// Server answers Modbus TCP from the register map and the live values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)

	mu     sync.RWMutex
	cfg    *compiled
	values map[string]Value
	stale  bool // core has not answered lately: no value is known to be live

	st    *northbound.Stats
	count counters

	ssCfg     *ssCompiled     // the SunSpec device's config (mu)
	ss        *sunspec.Server // the SunSpec device served (mu)
	ssWriting map[int]int     // writes being decided, by model (mu)
	ssHeld    map[string]bool // tags changed while one was (mu)

	cmu sync.Mutex
	ms  *gomodbus.Server
	// more are the servers beside Modbus TCP: over UDP, and of a serial line's frames over the network.
	more []*gomodbus.Server
	// units is sent to when the unit ids may have changed: a serial line opens again for the new ones.
	units  chan struct{}
	limits Limits
	open   map[gomodbus.ConnectionID]string // each served connection's client address (cmu)
}

// New is a server writing through w and logging with log (nil: silent).
func New(w Writer, log func(format string, a ...any)) *Server {
	if log == nil {
		log = func(string, ...any) {}
	}
	return &Server{w: w, log: log, values: map[string]Value{}, st: northbound.NewStats(), ssWriting: map[int]int{}, ssHeld: map[string]bool{}, units: make(chan struct{}, 1)}
}

// SetConfig replaces the map, the unit ids and the allowlist; a config that does not hold is refused and the old one kept.
func (s *Server) SetConfig(c Config) error {
	cc, err := compile(c)
	if err != nil {
		return err
	}
	defer func() {
		select {
		case s.units <- struct{}{}:
		default:
		}
	}()
	defer s.endNotAllowed(cc)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cc
	if cc.ss == nil {
		s.ssCfg, s.ss = nil, nil
		return nil
	}
	if s.ssCfg != nil && sameSunSpec(s.ssCfg.cfg, cc.ss.cfg) {
		return nil
	}
	dev, err := s.newSunSpecDevice(cc.ss, s.values)
	if err != nil {
		return fmt.Errorf("SunSpec: %w", err)
	}
	s.ssCfg, s.ss = cc.ss, dev
	return nil
}

// endNotAllowed ends the connections of clients outside an allowlist: they are refused when they connect again.
func (s *Server) endNotAllowed(cc *compiled) {
	s.cmu.Lock()
	servers := s.servers()
	var gone []gomodbus.ConnectionID
	for id, addr := range s.open {
		if a, err := net.ResolveTCPAddr("tcp", addr); err != nil || !cc.allowed(a) {
			gone = append(gone, id)
		}
	}
	s.cmu.Unlock()
	for _, id := range gone {
		if closeConnection(servers, id) {
			s.log("ended a connection: its client is no longer on the allowlist")
		}
	}
}

// servers are those with connections of their own (cmu held).
func (s *Server) servers() []*gomodbus.Server {
	out := slices.Clone(s.more)
	if s.ms != nil {
		out = append(out, s.ms)
	}
	return out
}

// closeConnection ends the connection id on the server that has it.
func closeConnection(servers []*gomodbus.Server, id gomodbus.ConnectionID) bool {
	return slices.ContainsFunc(servers, func(ms *gomodbus.Server) bool { return ms.CloseConnection(id) })
}

func sameSunSpec(a, b SunSpec) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Version is the config's version (-1 before the first).
func (s *Server) Version() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cfg == nil {
		return -1
	}
	return s.cfg.version
}

// SetValues replaces the live values (tag id → value) and marks them live.
func (s *Server) SetValues(v map[string]Value) {
	s.mu.Lock()
	s.values, s.stale = v, false
	ids := make([]string, 0, len(v))
	for id := range v {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	s.refreshSunSpec(ids)
}

// TakeValues takes core's live values as they come (the first message holds them all) and marks them live.
func (s *Server) TakeValues(vals []northbound.Value) {
	s.mu.Lock()
	ids := make([]string, len(vals))
	for i, v := range vals {
		s.values[v.ID] = Value{V: v.V, Q: v.Q}
		ids[i] = v.ID
	}
	s.stale = false
	s.mu.Unlock()
	s.refreshSunSpec(ids)
}

// SetStale says core is not answering: every read answers ExTargetFailed until values come again.
func (s *Server) SetStale() {
	s.mu.Lock()
	s.stale = true
	var ids []string
	if s.ssCfg != nil {
		for id := range s.ssCfg.byTag {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	s.refreshSunSpec(ids)
}

// Fail records the last error (shown on the gateway's card); logged when it is not the one before (a client polling a
// bad tag ten times a second logs it once).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// Status is how the server is doing now.
func (s *Server) Status() northbound.Status { return s.st.View() }

// Start serves Modbus TCP at addr (host:port; port 0 takes a free one) until Stop, and gives the address it listens
// on. A client not on the allowlist is refused as it connects, and so is one past the limits.
func (s *Server) Start(addr string, lim Limits) (net.Addr, error) {
	if lim.MaxClients < 1 {
		lim.MaxClients = DefaultLimits.MaxClients
	}
	if lim.Idle <= 0 {
		lim.Idle = DefaultLimits.Idle
	}
	s.limits = lim
	conf := &gomodbus.ServerConfig{
		URL: "tcp://" + addr, Timeout: lim.Idle, MaxClients: uint(lim.MaxClients), MaxClientsPerHost: uint(max(lim.MaxClientsPerHost, 0)),
		AllowClient: gomodbus.ClientFilterFunc(s.allow), Metrics: (*events)(s), Logger: gomodbus.NopLogger(),
	}
	if sec := lim.Security; sec.TLS {
		cert, err := ownCertificate(sec.PKI, s.log)
		if err != nil {
			return nil, fmt.Errorf("the server's TLS certificate: %w", err)
		}
		cas, err := clientCAs(sec.PKI)
		if err != nil {
			return nil, err
		}
		conf.URL = "tcp+tls://" + addr
		conf.TLSServerCert, conf.TLSClientCAs = &cert, cas
		conf.Authorizer = s.authorizer(sec)
	}
	ms, err := gomodbus.NewServer(conf, &handler{s: s})
	if err != nil {
		return nil, err
	}
	if err := ms.Start(); err != nil {
		return nil, err
	}
	s.cmu.Lock()
	s.ms = ms
	s.cmu.Unlock()
	return ms.Addr(), nil
}

// StartUDP answers Modbus TCP's frames, one a datagram, at addr until Stop, and gives the address it listens on.
// Datagrams from a client not on the allowlist are not answered.
func (s *Server) StartUDP(addr string) (net.Addr, error) {
	return s.startMore(&gomodbus.ServerConfig{URL: "udp://" + addr}, &handler{s: s, datagrams: true})
}

// StartTunnel answers a serial line's frames that come over the network to host and t's port until Stop, and gives the
// address it listens on. As a slave on a line does, it stays silent for a unit id that is not its own and for a
// broadcast.
func (s *Server) StartTunnel(host string, t Tunnel) (net.Addr, error) {
	scheme := tunnelScheme[t.Kind]
	if scheme == "" {
		return nil, fmt.Errorf("serial frames over the network %q: rtu-tcp, rtu-udp or ascii-tcp", t.Kind)
	}
	conf := &gomodbus.ServerConfig{URL: scheme + "://" + net.JoinHostPort(host, strconv.Itoa(t.Port))}
	udp := t.Kind == "rtu-udp"
	if !udp {
		conf.Timeout, conf.MaxClients, conf.MaxClientsPerHost = s.limits.Idle, uint(s.limits.MaxClients), uint(max(s.limits.MaxClientsPerHost, 0))
		conf.AllowClient = gomodbus.ClientFilterFunc(s.allow)
	}
	return s.startMore(conf, &handler{s: s, serial: true, datagrams: udp})
}

func (s *Server) startMore(conf *gomodbus.ServerConfig, h *handler) (net.Addr, error) {
	conf.Metrics, conf.Logger = (*events)(s), gomodbus.NopLogger()
	ms, err := gomodbus.NewServer(conf, h)
	if err != nil {
		return nil, err
	}
	if err := ms.Start(); err != nil {
		return nil, err
	}
	s.cmu.Lock()
	s.more = append(s.more, ms)
	s.cmu.Unlock()
	return ms.Addr(), nil
}

// Stop closes the listeners and every client, and returns once they are closed.
func (s *Server) Stop() {
	s.cmu.Lock()
	all := s.servers()
	s.ms, s.more = nil, nil
	s.cmu.Unlock()
	for _, ms := range all {
		_ = ms.Stop()
	}
}

// SerialLine is a serial port the server is also a slave on, answering the same map: the port, its framing and its
// character, and its flow control and RS-485 mode.
type SerialLine struct {
	Port string `json:"port"`
	// Framing is how a message is sent on the line: rtu (the default) or ascii.
	Framing  string `json:"framing"`
	BaudRate int    `json:"baudRate"`
	DataBits int    `json:"dataBits"`
	Parity   string `json:"parity"` // none | even | odd
	StopBits int    `json:"stopBits"`
	serialtext.Lines
}

// lineRetry is how long a serial port that failed, or is not there, is left before it is opened again.
const lineRetry = 2 * time.Second

// ServeLine serves the map as a Modbus slave on line until ctx ends, for the config's unit ids: it opens the port again
// when it failed (a USB adapter unplugged) or was not there, and when the unit ids change. It returns an error only for
// a line that can never be served.
func (s *Server) ServeLine(ctx context.Context, line SerialLine) error {
	if _, err := lineConfig(line, gomodbus.MustUnitIDSet(1)); err != nil {
		return err
	}
	for ctx.Err() == nil {
		s.mu.RLock()
		units := lineUnits(s.cfg)
		s.mu.RUnlock()
		err := s.serveLine(ctx, line, units)
		if ctx.Err() != nil || err == nil {
			continue
		}
		s.Fail("the serial line: %v", err)
		select {
		case <-ctx.Done():
		case <-s.units:
		case <-time.After(lineRetry):
		}
	}
	return nil
}

// serveLine serves the line for units until ctx ends or they change (nil), or it fails.
func (s *Server) serveLine(ctx context.Context, line SerialLine, units gomodbus.UnitIDSet) error {
	if units.IsEmpty() {
		return errors.New("a slave on a serial line needs a unit id from 1 to 247")
	}
	conf, err := lineConfig(line, units)
	if err != nil {
		return err
	}
	conf.Metrics, conf.Logger = (*events)(s), gomodbus.NopLogger()
	ms, err := gomodbus.NewServer(conf, &handler{s: s, serial: true})
	if err != nil {
		return err
	}
	if err := ms.Start(); err != nil {
		return fmt.Errorf("cannot open the serial port %s (does it exist, and is another program using it?): %w", line.Port, err)
	}
	defer func() { _ = ms.Stop() }()
	s.log("a Modbus %s slave on %s, unit ids %v", strings.ToUpper(cmp.Or(line.Framing, "rtu")), line.Port, units.IDs())
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := make(chan error, 1)
	go func() { failed <- ms.Wait(wctx) }()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("the serial port %s: %w", line.Port, err)
		case <-s.units:
			s.mu.RLock()
			now := lineUnits(s.cfg)
			s.mu.RUnlock()
			if now != units {
				return nil
			}
		}
	}
}

func lineConfig(line SerialLine, units gomodbus.UnitIDSet) (*gomodbus.ServerConfig, error) {
	if strings.TrimSpace(line.Port) == "" {
		return nil, errors.New("the serial line has no port")
	}
	framing := cmp.Or(line.Framing, "rtu")
	if framing != "rtu" && framing != "ascii" {
		return nil, fmt.Errorf("framing %q: rtu or ascii", line.Framing)
	}
	parity, ok := map[string]gomodbus.Parity{"": gomodbus.ParityEven, "even": gomodbus.ParityEven, "odd": gomodbus.ParityOdd, "none": gomodbus.ParityNone}[line.Parity]
	if !ok {
		return nil, fmt.Errorf("parity %q: none, even or odd", line.Parity)
	}
	flow, err := line.Lines.Check()
	if err != nil {
		return nil, err
	}
	if line.RS485 && flow == serial.FlowRTSCTS {
		return nil, errors.New("RS-485 mode drives RTS: flow control RTS/CTS cannot be used with it")
	}
	var port serial.Config
	line.Lines.Apply(&port)
	return &gomodbus.ServerConfig{
		URL: framing + "://" + line.Port, UnitIDs: units, Speed: uint(max(line.BaudRate, 0)), DataBits: uint(max(line.DataBits, 0)), Parity: parity,
		StopBits: uint(max(line.StopBits, 0)), SerialFlowControl: port.FlowControl, SerialRS485: port.RS485,
	}, nil
}

// lineUnits are the unit ids a config answers on a serial line: the map's and the SunSpec device's that are slave
// addresses (1 to 247).
func lineUnits(cfg *compiled) gomodbus.UnitIDSet {
	if cfg == nil {
		return gomodbus.UnitIDSet{}
	}
	var ids []uint8
	for u := range cfg.units {
		if u >= 1 && u <= 247 {
			ids = append(ids, uint8(u))
		}
	}
	if cfg.ss != nil && cfg.ss.cfg.UnitID >= 1 && cfg.ss.cfg.UnitID <= 247 && !slices.Contains(ids, uint8(cfg.ss.cfg.UnitID)) {
		ids = append(ids, uint8(cfg.ss.cfg.UnitID))
	}
	set, err := gomodbus.NewUnitIDSet(ids...)
	if err != nil {
		return gomodbus.UnitIDSet{}
	}
	return set
}

// allow: a client may connect when the allowlist has its address.
func (s *Server) allow(remote net.Addr) bool {
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	return cfg != nil && cfg.allowed(remote)
}

// hostOf is a connection's host (its address without the port).
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// exErr is the error that makes go-modbus answer an exception code (0: none).
func exErr(code byte) error {
	switch code {
	case 0:
		return nil
	case ExIllegalFunction:
		return gomodbus.ErrIllegalFunction
	case ExIllegalAddress:
		return gomodbus.ErrIllegalDataAddress
	case ExIllegalValue:
		return gomodbus.ErrIllegalDataValue
	case ExPathUnavailable:
		return gomodbus.ErrGWPathUnavailable
	case ExTargetFailed:
		return gomodbus.ErrGWTargetFailedToRespond
	}
	return gomodbus.ErrServerDeviceFailure
}

// events is the server's view of go-modbus: exceptions, refused clients, clients connecting and leaving.
type events Server

func (e *events) OnRequest(uint8, gomodbus.FunctionCode) { (*Server)(e).count.messages.Add(1) }
func (e *events) OnResponse(uint8, gomodbus.FunctionCode, time.Duration) {
	(*Server)(e).count.events.Add(1)
}
func (e *events) OnError(uint8, gomodbus.FunctionCode, time.Duration, error) {
	s := (*Server)(e)
	s.st.Exception()
	s.count.exceptions.Add(1)
}

// OnServerConnection names each client's connection by go-modbus's connection id, what "end this connection" takes.
func (e *events) OnServerConnection(ev gomodbus.ServerConnectionEvent) {
	s := (*Server)(e)
	switch ev.Kind {
	case gomodbus.ServerConnectionOpened:
		s.st.SetID(ev.RemoteAddr, ev.ConnectionID.String())
		s.cmu.Lock()
		if s.open == nil {
			s.open = map[gomodbus.ConnectionID]string{}
		}
		s.open[ev.ConnectionID] = ev.RemoteAddr
		s.cmu.Unlock()
	case gomodbus.ServerConnectionClosed:
		s.cmu.Lock()
		delete(s.open, ev.ConnectionID)
		s.cmu.Unlock()
	}
}

func (e *events) OnConnectionRejected(addr string, reason gomodbus.RejectReason) {
	s := (*Server)(e)
	s.st.Refuse()
	switch reason {
	case gomodbus.RejectNotAllowed:
		s.Fail("refused a client at %s: not on the allowlist", hostOf(addr))
	case gomodbus.RejectMaxClients:
		s.Fail("refused a client at %s: %d clients are connected already", hostOf(addr), s.limits.MaxClients)
	case gomodbus.RejectPerHostLimit:
		s.Fail("refused a client at %s: it holds %d connections already", hostOf(addr), s.limits.MaxClientsPerHost)
	}
}

func (e *events) OnConnectionOpened(addr, _ string) {
	s := (*Server)(e)
	s.st.Join(addr, hostOf(addr))
	s.log("client %s connected", hostOf(addr))
}

func (e *events) OnConnectionClosed(addr string) {
	s := (*Server)(e)
	s.st.Leave(addr)
	s.log("client %s disconnected", hostOf(addr))
}

// handler answers go-modbus's requests from the map: a unit id the gateway does not answer is ExPathUnavailable.
type handler struct {
	s *Server
	// serial frames: a unit id that is not its own is another slave's, left unanswered.
	serial bool
	// datagrams have no connection to refuse: each one's sender is checked against the allowlist.
	datagrams bool
}

// barred: the request came in a datagram of a client not on the allowlist.
func (h *handler) barred(addr string) bool {
	if !h.datagrams {
		return false
	}
	a, err := netip.ParseAddrPort(addr)
	return err != nil || !h.s.allow(net.TCPAddrFromAddrPort(a))
}

// begin counts a client's request and gives the map, or the error for a unit the gateway does not answer.
func (h *handler) begin(addr string, unit uint8) (*compiled, error) {
	s := h.s
	if h.barred(addr) {
		s.st.Refuse()
		s.Fail("refused a client at %s: not on the allowlist", hostOf(addr))
		return nil, gomodbus.ErrNoResponse
	}
	s.st.Request(addr)
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	if cfg == nil || !cfg.units[int(unit)] {
		// On a serial line a slave stays silent for another slave's unit id; a broadcast (unit 0) is served from the
		// map and answered by no one.
		if h.serial {
			if cfg == nil || unit != 0 {
				return nil, gomodbus.ErrNoResponse
			}
		} else {
			return nil, exErr(ExPathUnavailable)
		}
	}
	s.count.served.Add(1)
	return cfg, nil
}

// Command carries out an action a person took on the card: "disconnect" ends a client's connection, named by the id
// the status gave it.
func (s *Server) Command(_ context.Context, cmd northbound.Command) (any, error) {
	if cmd.Kind != "disconnect" {
		return nil, northbound.ErrUnknownCommand
	}
	var args struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		return nil, fmt.Errorf("the command's id: %w", err)
	}
	id, err := strconv.ParseUint(args.ID.String(), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("the command's id: %w", err)
	}
	s.cmu.Lock()
	servers := s.servers()
	s.cmu.Unlock()
	if !closeConnection(servers, gomodbus.ConnectionID(id)) {
		return nil, northbound.ErrNotFound
	}
	return map[string]any{"ended": true}, nil
}

// device is the SunSpec device when a request is for its unit id (the request counted), else nil.
func (h *handler) device(addr string, unit uint8) *sunspec.Server {
	s := h.s
	s.mu.RLock()
	dev, ss := s.ss, s.ssCfg
	s.mu.RUnlock()
	if dev == nil || int(unit) != ss.cfg.UnitID || h.barred(addr) {
		return nil
	}
	s.st.Request(addr)
	s.count.served.Add(1)
	return dev
}

func (h *handler) HandleCoils(ctx context.Context, req *gomodbus.CoilsRequest) ([]bool, error) {
	if dev := h.device(req.ClientAddr, req.UnitID); dev != nil {
		return dev.HandleCoils(ctx, req)
	}
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	s := h.s
	if req.IsWrite {
		return nil, exErr(s.writeBits(ctx, cfg, int(req.Addr), req.Args, hostOf(req.ClientAddr)))
	}
	bits, ex := s.readBits(cfg, Coil, int(req.Addr), int(req.Quantity))
	return bits, exErr(ex)
}

func (h *handler) HandleDiscreteInputs(ctx context.Context, req *gomodbus.DiscreteInputsRequest) ([]bool, error) {
	if dev := h.device(req.ClientAddr, req.UnitID); dev != nil {
		return dev.HandleDiscreteInputs(ctx, req)
	}
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	bits, ex := h.s.readBits(cfg, DiscreteInput, int(req.Addr), int(req.Quantity))
	return bits, exErr(ex)
}

func (h *handler) HandleHoldingRegisters(ctx context.Context, req *gomodbus.HoldingRegistersRequest) ([]uint16, error) {
	if dev := h.device(req.ClientAddr, req.UnitID); dev != nil {
		return dev.HandleHoldingRegisters(ctx, req)
	}
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	s := h.s
	if req.IsWrite {
		return nil, exErr(s.writeRegs(ctx, cfg, int(req.Addr), req.Args, hostOf(req.ClientAddr)))
	}
	regs, ex := s.readRegs(cfg, HoldingReg, int(req.Addr), int(req.Quantity))
	return regs, exErr(ex)
}

func (h *handler) HandleInputRegisters(ctx context.Context, req *gomodbus.InputRegistersRequest) ([]uint16, error) {
	if dev := h.device(req.ClientAddr, req.UnitID); dev != nil {
		return dev.HandleInputRegisters(ctx, req)
	}
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	regs, ex := h.s.readRegs(cfg, InputRegister, int(req.Addr), int(req.Quantity))
	return regs, exErr(ex)
}

// HandleReadWriteRegisters (function 23) writes before it reads, as the Modbus specification has it.
func (h *handler) HandleReadWriteRegisters(ctx context.Context, req *gomodbus.ReadWriteRegistersRequest) ([]uint16, error) {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	s := h.s
	if ex := s.writeRegs(ctx, cfg, int(req.WriteAddr), req.WriteValues, hostOf(req.ClientAddr)); ex != 0 {
		return nil, exErr(ex)
	}
	regs, ex := s.readRegs(cfg, HoldingReg, int(req.ReadAddr), int(req.ReadQty))
	return regs, exErr(ex)
}

// value is a point's live value, or the exception a read of it answers.
func (s *Server) value(p *Point) (any, byte) {
	s.mu.RLock()
	v, ok := s.values[p.TagID]
	stale := s.stale
	s.mu.RUnlock()
	switch {
	case stale:
		s.Fail("answered 0x0B for %s: gateway-core is not answering", p.Path)
		return nil, ExTargetFailed
	case !ok:
		s.Fail("answered 0x0B for %s: it has no value yet", p.Path)
		return nil, ExTargetFailed
	case !good(v.Q):
		s.Fail("answered 0x0B for %s: its quality is %d, not Good", p.Path, v.Q)
		return nil, ExTargetFailed
	}
	return v.V, 0
}

func (s *Server) readBits(cfg *compiled, table string, start, qty int) ([]bool, byte) {
	if qty < 1 || qty > 2000 {
		return nil, ExIllegalValue
	}
	if start+qty > 65536 {
		return nil, ExIllegalAddress
	}
	t := cfg.tables[table]
	out := make([]bool, qty)
	mapped := false
	for i := 0; i < qty; i++ {
		sl, ok := t[start+i]
		if !ok {
			continue // a gap between points reads 0 (a client reads neighbours as one block)
		}
		mapped = true
		v, ex := s.value(sl.p)
		if ex != 0 {
			return nil, ex
		}
		on, err := bit(v)
		if err != nil {
			s.Fail("answered 0x04 for %s: %v", sl.p.Path, err)
			return nil, ExDeviceFailure
		}
		out[i] = on
	}
	if !mapped {
		return nil, ExIllegalAddress
	}
	return out, 0
}

func (s *Server) readRegs(cfg *compiled, table string, start, qty int) ([]uint16, byte) {
	if qty < 1 || qty > 125 {
		return nil, ExIllegalValue
	}
	if start+qty > 65536 {
		return nil, ExIllegalAddress
	}
	t := cfg.tables[table]
	out := make([]uint16, qty)
	done := map[*Point][]uint16{}
	for i := 0; i < qty; i++ {
		sl, ok := t[start+i]
		if !ok {
			continue // a gap between points reads 0 (a client reads neighbours as one block)
		}
		regs, ok := done[sl.p]
		if !ok {
			v, ex := s.value(sl.p)
			if ex != 0 {
				return nil, ex
			}
			var err error
			if regs, err = encode(sl.p, v); err != nil {
				s.Fail("answered 0x04: %v", err)
				return nil, ExDeviceFailure
			}
			done[sl.p] = regs
		}
		out[i] = regs[sl.word]
	}
	if len(done) == 0 {
		return nil, ExIllegalAddress // nothing of the map in the range
	}
	return out, 0
}

// writeBits writes coils from start on: each a writable point of the map, else nothing is written.
func (s *Server) writeBits(ctx context.Context, cfg *compiled, start int, bits []bool, client string) byte {
	if start+len(bits) > 65536 {
		return ExIllegalAddress
	}
	t := cfg.tables[Coil]
	pts := make([]*Point, len(bits))
	for i := range bits {
		sl, ok := t[start+i]
		if !ok || !sl.p.Writable {
			return ExIllegalAddress
		}
		pts[i] = sl.p
	}
	for i, p := range pts {
		f := 0.0
		if bits[i] {
			f = 1
		}
		if ex := s.write(ctx, p, asTag(p, f, true), client); ex != 0 {
			return ex
		}
	}
	return 0
}

// writeRegs writes holding registers from start on: they must cover whole writable points of the map (half a 32-bit
// value is never written), else nothing is written. Modbus has no transaction: points are written in order and the
// first refusal answers its exception (the ones before it stay written).
func (s *Server) writeRegs(ctx context.Context, cfg *compiled, start int, regs []uint16, client string) byte {
	end := start + len(regs)
	if end > 65536 {
		return ExIllegalAddress
	}
	t := cfg.tables[HoldingReg]
	type one struct {
		p *Point
		v any
	}
	var todo []one
	for i := 0; i < len(regs); {
		sl, ok := t[start+i]
		if !ok || !sl.p.Writable || sl.word != 0 || i+sl.p.span() > len(regs) {
			return ExIllegalAddress
		}
		v, err := decode(sl.p, regs[i:i+sl.p.span()])
		if err != nil {
			s.Fail("refused a write to %s from %s: %v", sl.p.Path, client, err)
			return ExIllegalValue
		}
		todo = append(todo, one{sl.p, v})
		i += sl.p.span()
	}
	for _, w := range todo {
		if ex := s.write(ctx, w.p, w.v, client); ex != 0 {
			return ex
		}
	}
	return 0
}

func (s *Server) write(ctx context.Context, p *Point, v any, client string) byte {
	back, ex, err := s.w.Write(ctx, p.TagID, v, client)
	if err != nil {
		if ex == 0 {
			ex = ExDeviceFailure
		}
		s.Fail("refused a write of %v to %s from %s (0x%02X): %v", v, p.Path, client, ex, err)
		return ex
	}
	if ex != 0 {
		s.Fail("refused a write of %v to %s from %s (0x%02X)", v, p.Path, client, ex)
		return ex
	}
	// The next read answers what the device read back, not what was held before the write (a client that writes then
	// reads at once would otherwise see the old value until the next refresh).
	if back != nil {
		s.mu.Lock()
		if s.values != nil {
			s.values[p.TagID] = *back
		}
		s.mu.Unlock()
	}
	s.log("%s wrote %v to %s", client, v, p.Path)
	return 0
}
