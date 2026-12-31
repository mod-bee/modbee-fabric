// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package canopen is the gateway's driver for CANopen (CiA 301) nodes on a CAN bus, as their master (network manager),
// on otfabric's go-canopen and go-canbus over SocketCAN, reached through a Linux CAN interface as the CAN driver does.
// A point's address:
//
//	SDO:5:0x1018/1:UNSIGNED32        object 0x1018 sub-index 1 of node 5, over SDO (SDO:5/6:... is answered by node 6)
//	TRANSMIT_PDO_1:5:2:INTEGER16     bytes 2-3 of node 5's TPDO1; RECEIVE_PDO_1:5:UNSIGNED16[2] is written as PDO data
//	TRANSMIT_PDO_1:5:4.3:BOOLEAN     bit 3 of byte 4; written, only that bit of the PDO changes
//	TRANSMIT_PDO_2:5:0x6000/1:UNSIGNED8  object 0x6000/1 where the node's mapping puts it (or as an MPDO carries it)
//	TRANSMIT_PDO_1:5:CONFIG          the PDO's communication parameter and mapping, read and written over SDO
//	HEARTBEAT:5  NMT:5  EMCY:5       node 5's heartbeat (NMT state), the NMT commands to it, its emergencies (omit the
//	                                 node for any)
//	GUARD:5                          node 5's state by node guarding
//	NODE:5                           node 5's identity and state; written, a command (store, restore, configure, boot)
//	PROGRAM:5                        a program downloaded to node 5 (CiA 302-3)
//	DRIVE:5:STATE                    node 5 as a CiA 402 drive: its state (or mode, position, velocity, torque, fault…)
//	SYNC  TIME                       the SYNC and TIME the bus carries; written, the gateway sends one
//	LSS:0x4D2.0x501.0x1.0x7:NODE_ID  layer setting services: a device's node-ID or bit timing, UNCONFIGURED, ASSIGN
//
// An index or sub-index is decimal or 0x hex; [n] (1 to 9) is n values in a row. An SDO point is read when asked (a
// subscription polls at its scan class's period); a PDO, heartbeat, NMT, EMCY, guarding, SYNC or TIME point holds the
// last one the bus carried (a PDO, heartbeat, NMT, SYNC or TIME one stale once older than the connection's staleMs).
package canopen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	canbus "github.com/otfabric/go-canbus"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/eds"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/master"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/pdo"
	"github.com/otfabric/go-canopen/sdo"
	syncobj "github.com/otfabric/go-canopen/sync"
	"github.com/otfabric/go-canopen/timestamp"
	"github.com/otfabric/go-canopen/usdo"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// Config is a CANopen connection's config bag (edge-contract FIELD_PROTOCOLS 'canopen').
type Config struct {
	// Link is the bus: a SocketCAN interface, or an slcan adapter on a serial port or behind a serial server.
	canlink.Link
	// NodeID is the gateway's own node-ID on the bus (1 to 127; 0 none), which its heartbeat goes out as.
	NodeID    int  `json:"nodeId"`
	Heartbeat bool `json:"heartbeat"`
	TimeoutMs int  `json:"timeoutMs"`
	// StaleMs: a PDO, heartbeat, NMT, SYNC or TIME value older than this reads as stale (0: never). An emergency is
	// the node's last whatever its age, and guarding finds a silent node lost on its own.
	StaleMs int `json:"staleMs"`
	// SDOBlock is when SDO transfers use block transfer: never, auto (large objects) or always; SDORetries how many
	// times a transfer that timed out is repeated.
	SDOBlock   string `json:"sdoBlock"`
	SDORetries int    `json:"sdoRetries"`
	// HeartbeatTimeoutMs supervises the heartbeat of every node a HEARTBEAT point names: silent this long, the point
	// reads bad (0: no supervision).
	HeartbeatTimeoutMs int `json:"heartbeatTimeoutMs"`
	// GuardTimeMs and LifeTimeFactor are node guarding's: a GUARD point's node is asked every guard time, and lost
	// after guard time × factor without an answer.
	GuardTimeMs    int `json:"guardTimeMs"`
	LifeTimeFactor int `json:"lifeTimeFactor"`
	// SyncPeriodMs: the gateway produces SYNC this often (0: only when a SYNC point is written), with a counter that
	// runs to SyncOverflow (0: none, or 2 to 240).
	SyncPeriodMs int `json:"syncPeriodMs"`
	SyncOverflow int `json:"syncOverflow"`
	// TimePeriodMs: the gateway sends its clock as TIME this often (0: only when the TIME point is written).
	TimePeriodMs int `json:"timePeriodMs"`
	// FD: a CANopen FD network (CiA 1301): CAN FD frames, 64-byte PDOs, the USDO in place of SDO; BRS switches the
	// data phase's bitrate.
	FD  bool `json:"fd"`
	BRS bool `json:"brs"`
	// EDS is an EDS or DCF file's text: its objects are what a browse lists for the nodes it describes (EDSNodes, "5"
	// or "5,6,10-12"; blank: a DCF's own node-ID, else every node), and a DCF's values what CONFIGURE writes.
	EDS      string `json:"eds"`
	EDSNodes string `json:"edsNodes"`
	// Boot is what the gateway does when a node boots up: none, start (NMT start), or configure (write the DCF's
	// values, then start).
	Boot string `json:"boot"`
}

func (c *Config) check() error {
	if err := c.Link.Check(c.frames()); err != nil {
		return err
	}
	if c.SocketCAN() && (c.Bitrate != 0 || c.DataBitrate != 0) {
		return fmt.Errorf("%s's bitrate is the operating system's, set when it is brought up: bitrate is an slcan adapter's", c.Interface)
	}
	switch {
	case c.NodeID < 0 || c.NodeID > 127:
		return fmt.Errorf("the gateway's node-ID is 1 to 127 (0: none), not %d", c.NodeID)
	case c.Heartbeat && c.NodeID == 0:
		return errors.New("a heartbeat goes out as the gateway's node-ID: set one (1 to 127), one no other node has")
	case c.FD && c.NodeID == 0:
		return errors.New("CANopen FD's USDO requests go out as the gateway's node-ID: set one (1 to 127)")
	case c.StaleMs < 0 || c.HeartbeatTimeoutMs < 0 || c.GuardTimeMs < 0 || c.SyncPeriodMs < 0 || c.TimePeriodMs < 0:
		return errors.New("a time is 0 (none) or more")
	case c.SDORetries < 0 || c.SDORetries > 10:
		return errors.New("sdoRetries is 0 to 10")
	case c.LifeTimeFactor < 0 || c.LifeTimeFactor > 255:
		return errors.New("lifeTimeFactor is 1 to 255")
	case c.SyncOverflow == 1 || c.SyncOverflow < 0 || c.SyncOverflow > 240:
		return errors.New("syncOverflow is 0 (no counter) or 2 to 240")
	}
	if _, ok := blockModes[c.SDOBlock]; !ok {
		return fmt.Errorf("sdoBlock is never, auto or always, not %q", c.SDOBlock)
	}
	switch c.Boot {
	case "", "none", "start":
	case "configure":
		if strings.TrimSpace(c.EDS) == "" {
			return errors.New("configuring nodes at boot-up writes a DCF's values: paste the DCF")
		}
	default:
		return fmt.Errorf("boot is none, start or configure, not %q", c.Boot)
	}
	return nil
}

var blockModes = map[string]sdo.BlockMode{"": sdo.BlockNever, "never": sdo.BlockNever, "auto": sdo.BlockAuto, "always": sdo.BlockAlways}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "canopen", Label: "CANopen", Operations: []string{"read", "write", "subscribe", "browse", "discover", "test"}}
}

const (
	// defaultTimeout: how long an SDO answer, or a first PDO, heartbeat or NMT frame, may take when the connection sets
	// none.
	defaultTimeout = 5 * time.Second
	// heartbeatPeriod: how often the gateway's own heartbeat goes out.
	heartbeatPeriod = 10 * time.Second
	// defaultGuardTime and defaultLifeTimeFactor: node guarding's when the connection sets none.
	defaultGuardTime      = time.Second
	defaultLifeTimeFactor = 3
)

// scanParallel is how many nodes a scan asks at once: every node-ID, so a scan takes about two SDO timeouts (a
// request that times out is repeated once).
const scanParallel = 127

// fastscanWindow is how long an LSS Fastscan listens for each answer (0: go-canopen's default, 25 ms). The tests,
// alone on an in-process bus, shorten it.
var fastscanWindow time.Duration

// frames is what the bus carries: CAN FD frames on a CANopen FD network, else classical ones.
func (c Config) frames() string {
	if c.FD {
		return "fd"
	}
	return "classic"
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	var file *eds.File
	if strings.TrimSpace(c.EDS) != "" {
		var err error
		if file, err = eds.ParseBytes([]byte(c.EDS)); err != nil {
			return nil, fmt.Errorf("the EDS: %w", err)
		}
	}
	nodes, err := nodeList(c.EDSNodes, file)
	if err != nil {
		return nil, err
	}
	timeout := defaultTimeout
	if c.TimeoutMs > 0 {
		timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	t, err := canlink.Open(ctx, c.Link, c.frames(), false)
	if err != nil {
		return nil, err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(c.Where()))
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	cn := &conn{bus: b, up: canlink.Transports.Up, cfg: c, timeout: timeout, eds: file, edsNodes: nodes,
		last: map[string]heard{}, followed: map[string]bool{}, byFrame: map[uint32][]point{}, frames: map[uint32][]byte{},
		clients: map[[2]int]*sdo.Client{}, pdos: map[pdoKey]pdo.Config{}, rpdo: map[pdoKey][][]byte{},
		guarded: map[int]bool{}, monitored: map[int]bool{}, booted: map[int]string{}, arrived: make(chan struct{}),
		listeners: map[int]func(string, heard){}, bootUp: make(chan struct{}), failed: make(chan error, 1), done: make(chan struct{})}
	if err := cn.start(); err != nil {
		cn.closeServices()
		_ = b.Close()
		return nil, err
	}
	go cn.receive()
	go cn.watch()
	return cn, nil
}

// sdoOptions are the SDO clients' options: the timeout, block transfer and retries.
func (c Config) sdoOptions(timeout time.Duration) []sdo.ClientOption {
	return []sdo.ClientOption{sdo.WithTimeout(timeout), sdo.WithBlockMode(blockModes[c.SDOBlock]), sdo.WithRetries(c.SDORetries)}
}

// start starts the connection's services: the master (NMT, heartbeat and EMCY consumers, SDO, LSS, SYNC and TIME
// producers, the gateway's heartbeat), the SYNC and TIME consumers, node guarding, and the frames of PDO, heartbeat
// and NMT points.
func (c *conn) start() error {
	b := loopBus{Bus: c.bus, sent: c.sent}
	opts := []master.Option{master.WithSDOOptions(c.cfg.sdoOptions(c.timeout)...), master.WithScanOptions(sdo.WithTimeout(c.timeout)), master.WithScanParallelism(scanParallel),
		master.WithEventHandler(c.onEvent), master.WithLSSOptions(lss.WithTimeout(c.timeout))}
	if fastscanWindow > 0 {
		opts = append(opts, master.WithLSSOptions(lss.WithTimeout(c.timeout), lss.WithFastscanTimeout(fastscanWindow)))
	}
	if c.cfg.Heartbeat {
		// The gateway as a node: its heartbeat, operational, every heartbeatPeriod.
		opts = append(opts, master.WithHeartbeat(canopen.NodeID(c.cfg.NodeID), heartbeatPeriod))
	}
	if c.cfg.FD {
		opts = append(opts, master.WithFD(c.cfg.BRS), master.WithUSDOClient(canopen.NodeID(c.cfg.NodeID)))
	}
	m, err := master.New(b, opts...)
	if err != nil {
		return err
	}
	c.m = m
	if err := m.Start(); err != nil {
		return fmt.Errorf("the gateway's CANopen services: %w", err)
	}
	if c.cfg.SyncPeriodMs > 0 {
		if err := m.SYNC().SetOverflow(uint8(c.cfg.SyncOverflow)); err != nil {
			return err
		}
		m.SYNC().SetPeriod(time.Duration(c.cfg.SyncPeriodMs) * time.Millisecond)
	}
	sopts := []syncobj.Option{syncobj.WithHandler(c.onSync)}
	if c.cfg.FD {
		sopts = append(sopts, syncobj.WithFD(c.cfg.BRS))
	}
	if c.syncC, err = syncobj.NewConsumer(c.bus, sopts...); err == nil {
		err = c.syncC.Start()
	}
	if err != nil {
		return fmt.Errorf("the SYNC consumer: %w", err)
	}
	if c.timeC, err = timestamp.NewConsumer(c.bus, timestamp.WithHandler(c.onTime)); err == nil {
		err = c.timeC.Start()
	}
	if err != nil {
		return fmt.Errorf("the TIME consumer: %w", err)
	}
	if c.cfg.TimePeriodMs > 0 {
		if c.timeP, err = timestamp.NewProducer(b, timestamp.WithPeriod(time.Duration(c.cfg.TimePeriodMs)*time.Millisecond)); err == nil {
			err = c.timeP.Start()
		}
		if err != nil {
			return fmt.Errorf("the TIME producer: %w", err)
		}
	}
	c.guard = nmt.NewGuardMaster(b, nmt.WithGuardHandler(c.onGuard))
	if err := c.guard.Start(); err != nil {
		return fmt.Errorf("node guarding: %w", err)
	}
	if err := c.setBoot(); err != nil {
		return err
	}
	// Every frame on the bus, but not the gateway's own (a write records what it sent itself).
	if c.sub, err = c.bus.Subscribe(canbus.WithoutEcho()); err != nil {
		return err
	}
	return nil
}

// closeServices stops what start started.
func (c *conn) closeServices() {
	if c.sub != nil {
		_ = c.sub.Close()
	}
	if c.guard != nil {
		_ = c.guard.Close()
	}
	if c.timeP != nil {
		_ = c.timeP.Close()
	}
	if c.timeC != nil {
		_ = c.timeC.Close()
	}
	if c.syncC != nil {
		_ = c.syncC.Close()
	}
	if c.m != nil {
		_ = c.m.Close()
	}
}

// heard is the last of what the bus carried for an event point: a frame's data (a PDO's, or the bytes of the object
// a PDO point names), the node it is of (a heartbeat's sender, an NMT command's target), a service's message (an
// emergency, a SYNC, a TIME, a guarded node's state), or that its node fell silent.
type heard struct {
	data  []byte
	node  uint8
	value any
	lost  bool
	at    time.Time
}

// pdoKey names a node's PDO.
type pdoKey struct {
	node     int
	transmit bool
	n        int
}

type conn struct {
	bus     *canbus.Bus
	sub     *canbus.Subscription
	m       *master.Master
	guard   *nmt.GuardMaster
	syncC   *syncobj.Consumer
	timeC   *timestamp.Consumer
	timeP   *timestamp.Producer
	up      func(name string) error // the interface is there and up
	cfg     Config
	timeout time.Duration
	eds     *eds.File
	// edsNodes are the nodes the EDS describes (nil: every node).
	edsNodes map[int]bool

	mu        sync.Mutex
	last      map[string]heard
	followed  map[string]bool
	byFrame   map[uint32][]point // the points followed, by the CAN identifier their frames come with
	frames    map[uint32][]byte  // the last frame of each identifier followed, a positioned write's base
	clients   map[[2]int]*sdo.Client
	pdos      map[pdoKey]pdo.Config // the nodes' PDO configurations, as read or written
	rpdo      map[pdoKey][][]byte   // the values last sent in an RPDO, one per mapping entry
	guarded   map[int]bool
	monitored map[int]bool
	booted    map[int]string // each node's last boot procedure: "done" or why it failed
	assigned  []lss.Assignment
	arrived   chan struct{}
	bootUp    chan struct{} // closed (and made again) at a node's boot-up: PDOs not yet followed are tried again
	listeners map[int]func(string, heard)
	next      int
	lssMu     sync.Mutex // one LSS exchange at a time

	failed chan error
	done   chan struct{}
	once   sync.Once
}

func (c *conn) Close() error {
	c.once.Do(func() { close(c.done) })
	c.closeServices()
	c.mu.Lock()
	for _, cl := range c.clients {
		_ = cl.Close()
	}
	c.mu.Unlock()
	return c.bus.Close()
}

// Failed: the interface went away or down (the socket failed), or the connection closed (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) gone() error {
	select {
	case <-c.bus.Done():
		return fmt.Errorf("%s went away or down", c.cfg.Where())
	default:
	}
	return nil
}

// watch fails the connection when the bus ends or its transport reports it down (an slcan adapter's stream ended), or
// a SocketCAN interface goes away or down (a socket on a removed interface is not told). Both are looked at each
// second: the bus tells a state change only to its Metrics, which would queue a copy of every frame received, and the
// kernel does not tell a socket that its interface went down.
func (c *conn) watch() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-c.bus.Done():
			c.failed <- c.gone()
			return
		case <-t.C:
			if c.bus.State() == canbus.StateDown {
				c.failed <- fmt.Errorf("%s went away or down", c.cfg.Where())
				return
			}
			if !c.cfg.SocketCAN() {
				continue
			}
			if err := c.up(c.cfg.Interface); err != nil {
				c.failed <- err
				return
			}
		}
	}
}

// Identity: the bus the gateway is on, and the node-ID it is there as.
func (c *conn) Identity(ctx context.Context) (string, error) {
	if err := c.gone(); err != nil {
		return "", err
	}
	what := "CANopen"
	if c.cfg.FD {
		what = "CANopen FD"
	}
	if c.cfg.SocketCAN() {
		if err := c.up(c.cfg.Interface); err != nil {
			return "", err
		}
		if c.cfg.NodeID > 0 {
			return drv.Identified(ctx, drv.Say("{protocol} on {interface} (SocketCAN), as node {node}", "protocol", what, "interface", c.cfg.Interface, "node", c.cfg.NodeID)), nil
		}
		return drv.Identified(ctx, drv.Say("{protocol} on {interface} (SocketCAN)", "protocol", what, "interface", c.cfg.Interface)), nil
	}
	port, address := c.cfg.SerialPort, c.cfg.Address()
	switch {
	case c.cfg.Transport == "serial" && c.cfg.NodeID > 0:
		return drv.Identified(ctx, drv.Say("{protocol} through the slcan adapter on {port}, as node {node}", "protocol", what, "port", port, "node", c.cfg.NodeID)), nil
	case c.cfg.Transport == "serial":
		return drv.Identified(ctx, drv.Say("{protocol} through the slcan adapter on {port}", "protocol", what, "port", port)), nil
	case c.cfg.NodeID > 0:
		return drv.Identified(ctx, drv.Say("{protocol} through the slcan adapter at {address}, as node {node}", "protocol", what, "address", address, "node", c.cfg.NodeID)), nil
	}
	return drv.Identified(ctx, drv.Say("{protocol} through the slcan adapter at {address}", "protocol", what, "address", address)), nil
}

// frameKey is the key a CAN identifier's points are followed under (bit 31: a 29-bit identifier).
func frameKey(cob canopen.COBID) uint32 {
	k := uint32(cob.ID())
	if cob.Extended() {
		k |= 1 << 31
	}
	return k
}

// event says whether a point holds what the bus carried (rather than being asked for).
func (p point) event() bool {
	switch p.kind {
	case kindPDO, kindPDOObject, kindHeartbeat, kindNMT, kindEMCY, kindGuard, kindSync, kindTime:
		return true
	}
	return false
}

// follow keeps the frames and messages of these event points from now on: a PDO's frames (its COB-ID the predefined
// one of PDOs 1 to 4 positioned by byte, else the node's own, read over SDO), a node's heartbeat (supervised when the
// connection says so), the NMT service, a guarded node's answers. A PDO whose configuration cannot be read is not
// followed: it reads bad, and the next read tries again; it is among those returned.
func (c *conn) follow(ctx context.Context, ps []point) (missing []point) {
	for _, p := range ps {
		c.mu.Lock()
		done := c.followed[p.address()]
		c.mu.Unlock()
		if done {
			continue
		}
		var key uint32
		switch p.kind {
		case kindPDO, kindPDOObject:
			cob, err := c.cobOf(ctx, p)
			if err != nil {
				missing = append(missing, p)
				continue
			}
			key = frameKey(cob)
		case kindHeartbeat:
			key = 0x700 + uint32(p.node)
			if c.cfg.HeartbeatTimeoutMs > 0 && p.node > 0 {
				c.mu.Lock()
				first := !c.monitored[p.node]
				c.monitored[p.node] = true
				c.mu.Unlock()
				if first {
					_ = c.m.Monitor(canopen.NodeID(p.node), time.Duration(c.cfg.HeartbeatTimeoutMs)*time.Millisecond)
				}
			}
		case kindGuard:
			c.startGuarding(p.node)
		case kindNMT:
			key = 0
		}
		c.mu.Lock()
		if !c.followed[p.address()] {
			c.followed[p.address()] = true
			if p.kind == kindPDO || p.kind == kindPDOObject || p.kind == kindHeartbeat || p.kind == kindNMT {
				c.byFrame[key] = append(c.byFrame[key], p)
			}
		}
		c.mu.Unlock()
	}
	return missing
}

// receive passes each data frame on the bus on (deliver), with the time the transport received it. A full queue keeps
// the newest frames (canbus DropOldest), which the library counts (Subscription.Dropped).
func (c *conn) receive() {
	take := func() {
		for f, ok := c.sub.TryReceive(); ok; f, ok = c.sub.TryReceive() {
			if f.IsRemote() || f.IsError() {
				continue
			}
			key := uint32(f.ID)
			if f.IsExtended() {
				key |= 1 << 31
			}
			at := f.Timestamp
			if at.IsZero() {
				at = time.Now()
			}
			c.deliver(key, slices.Clone(f.Data[:f.Len]), at)
		}
	}
	for {
		select {
		case <-c.sub.Ready():
			take()
		case <-c.sub.Done():
			take()
			return
		case <-c.done:
			return
		}
	}
}

// deliver passes a frame to the points that follow its identifier: a heartbeat to its node's, an NMT command to its
// target's (one to all nodes to every one) and to the NMT point of no node, a PDO to its values and objects.
func (c *conn) deliver(key uint32, data []byte, now time.Time) {
	c.mu.Lock()
	ps := slices.Clone(c.byFrame[key])
	if key > 0x700 && key <= 0x77F {
		ps = append(ps, c.byFrame[0x700]...) // HEARTBEAT of any node
	}
	if len(ps) > 0 {
		c.frames[key] = data
	}
	c.mu.Unlock()
	for _, p := range ps {
		h := heard{data: data, at: now}
		switch p.kind {
		case kindHeartbeat:
			h.node = uint8(p.node)
			if p.node == 0 { // HEARTBEAT of any node: the sender's
				h.node = uint8(key - 0x700)
			}
		case kindNMT:
			if len(data) < 2 || (p.node != 0 && data[1] != 0 && int(data[1]) != p.node) {
				continue
			}
			h.node = data[1]
		case kindPDOObject:
			b, ok := c.objectIn(p, data)
			if !ok {
				continue
			}
			h.data = b
		}
		c.onHeard(p.address(), h)
	}
}

func (c *conn) onHeard(tag string, h heard) {
	c.mu.Lock()
	c.last[tag] = h
	close(c.arrived)
	c.arrived = make(chan struct{})
	ls := make([]func(string, heard), 0, len(c.listeners))
	for _, l := range c.listeners {
		ls = append(ls, l)
	}
	c.mu.Unlock()
	for _, l := range ls {
		l(tag, h)
	}
}

// lastHeard is the last value of tag, waiting for a first one until deadline.
func (c *conn) lastHeard(ctx context.Context, tag string, deadline time.Time) (heard, bool) {
	for {
		c.mu.Lock()
		h, ok := c.last[tag]
		arrived := c.arrived
		c.mu.Unlock()
		if ok {
			return h, true
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return heard{}, false
		}
		t := time.NewTimer(wait)
		select {
		case <-arrived:
			t.Stop()
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return heard{}, false
		}
	}
}

// points reads the items' addresses, and lists the event points among them.
func (c *conn) points(items []*pb.Item) ([]point, []error, []point) {
	ps := make([]point, len(items))
	errs := make([]error, len(items))
	var events []point
	for i, it := range items {
		ps[i], errs[i] = tagOf(it)
		if errs[i] == nil && ps[i].event() {
			events = append(events, ps[i])
		}
	}
	return ps, errs, events
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	if err := c.gone(); err != nil {
		return nil, err
	}
	ps, errs, events := c.points(items)
	c.follow(ctx, events)
	// A point followed just now has had no time to come: each waits for its first, all within one timeout.
	deadline := time.Now().Add(c.timeout)
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		if errs[i] != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		if ps[i].event() {
			h, ok := c.lastHeard(ctx, ps[i].address(), deadline)
			if !ok {
				out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli()) // nothing came for it yet
				continue
			}
			out[i] = c.valueOf(it, ps[i], h)
			continue
		}
		v, err := c.ask(ctx, it, ps[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// ask reads a point that is asked for (SDO, a PDO's configuration, a node, a drive, LSS). A node that refuses (an SDO
// abort) or does not answer is that point's bad quality: the bus is fine, and the other nodes on it with it. Only an
// interface gone fails the connection.
func (c *conn) ask(ctx context.Context, it *pb.Item, p point) (*pb.Value, error) {
	var x any
	var err error
	switch p.kind {
	case kindSDO:
		if p.multi() {
			x, err = c.uploadMulti(ctx, p)
			break
		}
		var data []byte
		if data, err = c.upload(ctx, p.node, p.answer, p.index, p.subIndex); err == nil {
			x, err = wireValue(p, data)
		}
	case kindPDOConfig:
		x, err = c.readPDOConfig(ctx, p)
	case kindNode:
		x, err = c.readNode(ctx, p)
	case kindDrive:
		x, err = c.readDrive(ctx, p)
	case kindLSS:
		x, err = c.readLSS(ctx, p)
	default:
		err = errWriteOnly
	}
	now := time.Now()
	if err != nil {
		if gone := c.gone(); gone != nil {
			return nil, gone
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return drv.Bad(it.GetItemId(), drv.QualityBad, now.UnixMilli()), nil
	}
	return drv.ToValue(it.GetItemId(), x, now.UnixMilli()), nil
}

// upload reads an object of a node over SDO (the USDO on a CANopen FD network).
func (c *conn) upload(ctx context.Context, node, answer, index, sub int) ([]byte, error) {
	if c.cfg.FD && answer == node {
		u, err := c.m.USDO()
		if err != nil {
			return nil, err
		}
		return u.Upload(ctx, canopen.NodeID(node), uint16(index), uint8(sub))
	}
	cl, err := c.sdoClient(node, answer)
	if err != nil {
		return nil, err
	}
	return cl.Upload(ctx, uint16(index), uint8(sub))
}

// download writes an object of a node over SDO (the USDO on a CANopen FD network).
func (c *conn) download(ctx context.Context, node, answer, index, sub int, data []byte) error {
	if c.cfg.FD && answer == node {
		u, err := c.m.USDO()
		if err != nil {
			return err
		}
		return u.Download(ctx, canopen.NodeID(node), uint16(index), uint8(sub), data)
	}
	cl, err := c.sdoClient(node, answer)
	if err != nil {
		return err
	}
	return cl.Download(ctx, uint16(index), uint8(sub), data)
}

// usdoMulti is the USDO client for an SDO point of every node or a group: CANopen FD's alone.
func (c *conn) usdoMulti() (*usdo.Client, error) {
	if !c.cfg.FD {
		return nil, errors.New("every node (0) or a group (128 to 255) at once is CANopen FD's USDO: turn CANopen FD on")
	}
	return c.m.USDO()
}

// uploadMulti reads an object of every node (or a group's) by one USDO request: {node-ID: value} of those that
// answered (a node that refused, its abort's text).
func (c *conn) uploadMulti(ctx context.Context, p point) (any, error) {
	u, err := c.usdoMulti()
	if err != nil {
		return nil, err
	}
	got, err := u.UploadMulti(ctx, usdo.Address(p.node), uint16(p.index), uint8(p.subIndex))
	if err != nil {
		return nil, err
	}
	q := p
	q.wire = wireOf[p.dataType]
	out := map[string]any{}
	for n, r := range got {
		key := strconv.Itoa(int(n))
		if r.Err != nil {
			out[key] = map[string]any{"error": r.Err.Error()}
			continue
		}
		v, err := wireValue(q, r.Data)
		if err != nil {
			out[key] = map[string]any{"error": err.Error()}
			continue
		}
		out[key] = v
	}
	return out, nil
}

// downloadMulti writes an object of every node (or a group's) by one USDO request; a node that refused fails it.
func (c *conn) downloadMulti(ctx context.Context, p point, data []byte) error {
	u, err := c.usdoMulti()
	if err != nil {
		return err
	}
	got, err := u.DownloadMulti(ctx, usdo.Address(p.node), uint16(p.index), uint8(p.subIndex), data)
	if err != nil {
		return err
	}
	var refused []error
	for n, e := range got {
		if e != nil {
			refused = append(refused, fmt.Errorf("node %d: %w", n, e))
		}
	}
	return errors.Join(refused...)
}

// sdoClient is the SDO client to a node: the master's (requests to 0x600 + node, answers from 0x580 + node), or one
// of its own for a node another answers for (answers from 0x580 + the answering node).
func (c *conn) sdoClient(node, answer int) (*sdo.Client, error) {
	if answer == node {
		return c.m.SDO(canopen.NodeID(node))
	}
	key := [2]int{node, answer}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl := c.clients[key]; cl != nil {
		return cl, nil
	}
	opts := append(c.cfg.sdoOptions(c.timeout), sdo.WithCOBIDs(canopen.NewCOBID(canbus.ID(0x600+node)), canopen.NewCOBID(canbus.ID(0x580+answer))))
	cl, err := sdo.NewClient(loopBus{Bus: c.bus, sent: c.sent}, canopen.NodeID(node), opts...)
	if err != nil {
		return nil, err
	}
	c.clients[key] = cl
	return cl, nil
}

// valueOf is an event point's value as its wire type: bad when its node fell silent, stale once older than staleMs.
func (c *conn) valueOf(it *pb.Item, p point, h heard) *pb.Value {
	if h.lost {
		return drv.Bad(it.GetItemId(), drv.QualityBad, h.at.UnixMilli())
	}
	var x any
	var err error
	switch p.kind {
	case kindHeartbeat, kindNMT:
		if len(h.data) < 1 {
			err = errors.New("not a state")
			break
		}
		state := h.data[0]
		if p.kind == kindHeartbeat {
			state &= 0x7F // the toggle bit of node guarding
		}
		x = stateValue(p, state, h.node)
	case kindGuard:
		x = stateValue(p, uint8(h.value.(canopen.NMTState)), uint8(p.node))
	case kindEMCY:
		x = emcyValue(p, h)
	case kindSync:
		x = syncValue(p, h)
	case kindTime:
		x, err = timeValue(p, h)
	case kindPDOObject:
		q := p
		q.byteOffset, q.positioned = 0, false
		x, err = wireValue(q, h.data)
	default:
		x, err = wireValue(p, h.data)
	}
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, h.at.UnixMilli())
	}
	v := drv.ToValue(it.GetItemId(), x, h.at.UnixMilli())
	if c.cfg.StaleMs > 0 && p.kind != kindEMCY && p.kind != kindGuard && time.Since(h.at) > time.Duration(c.cfg.StaleMs)*time.Millisecond {
		v.Quality = drv.QualityStale
	}
	return v
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		p, err := tagOf(it)
		if err != nil {
			st.Error = err.Error()
			continue
		}
		x, err := drv.FromValue(w.GetValue())
		if err != nil {
			st.Error = err.Error()
			continue
		}
		if w.GetAlone() && (p.kind == kindPDO || p.kind == kindPDOObject || p.kind == kindDrive) { // a PDO carries all its values
			err := drv.Shared(it.GetAddress())
			st.Error, st.Cause = err.Error(), drv.CauseOf(err)
			continue
		}
		if err := c.write(ctx, p, x); err != nil {
			if gone := c.gone(); gone != nil {
				return nil, gone
			}
			st.Error = err.Error()
			continue
		}
		st.Ok = true
	}
	return out, nil
}

// write writes one point.
func (c *conn) write(ctx context.Context, p point, x any) error {
	switch p.kind {
	case kindHeartbeat, kindEMCY, kindGuard:
		return errors.New("a heartbeat, emergency or guarding answer is the node's own: it is read, not written")
	case kindSDO:
		data, err := encoded(p, x)
		if err != nil {
			return err
		}
		if p.multi() {
			return c.downloadMulti(ctx, p, data)
		}
		return c.download(ctx, p.node, p.answer, p.index, p.subIndex, data)
	case kindNMT:
		code, err := command(x)
		if err != nil {
			return err
		}
		c.follow(ctx, []point{p}) // the command sent is the point's value
		return c.m.NMT(ctx, canopen.NodeID(p.node), canopen.NMTCommand(code))
	case kindPDO:
		return c.writePDO(ctx, p, x)
	case kindPDOObject:
		return c.writePDOObject(ctx, p, x)
	case kindPDOConfig:
		return c.writePDOConfig(ctx, p, x)
	case kindSync:
		return c.sendSync(ctx)
	case kindTime:
		return c.sendTime(ctx, x)
	case kindNode:
		return c.writeNode(ctx, p, x)
	case kindProgram:
		return c.downloadProgram(ctx, p, x)
	case kindDrive:
		return c.writeDrive(ctx, p, x)
	case kindLSS:
		return c.writeLSS(ctx, p, x)
	}
	return errReadOnly
}

// Cyclic: a PDO's (or an event point's) values are reported with the frame that brought them, each frame a report of
// its own, so the host sends them on at once and not gathered for a while (drv.Cyclic).
func (c *conn) Cyclic() bool { return true }

// Subscribe reports these items' values: an event point as the bus carries it (what is known now first), and once as
// stale when it falls silent for longer than staleMs; a point that is asked for read at the period.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	ps, errs, events := c.points(items)
	byTag := map[string][]int{}
	var asked []int
	for i := range items {
		switch {
		case errs[i] != nil || ps[i].kind == kindProgram:
		case !ps[i].event():
			asked = append(asked, i)
		default:
			byTag[ps[i].address()] = append(byTag[ps[i].address()], i)
		}
	}
	report := func(tag string, h heard) []*pb.Value {
		var vals []*pb.Value
		for _, i := range byTag[tag] {
			vals = append(vals, c.valueOf(items[i], ps[i], h))
		}
		return vals
	}
	c.mu.Lock()
	key := c.next
	c.next++
	c.listeners[key] = func(tag string, h heard) {
		if vals := report(tag, h); len(vals) > 0 {
			send(vals)
		}
	}
	var now []*pb.Value
	for tag := range byTag {
		if h, ok := c.last[tag]; ok {
			now = append(now, report(tag, h)...)
		}
	}
	c.mu.Unlock()
	if len(now) > 0 {
		send(now)
	}
	stop := make(chan struct{})
	// the event points are followed on a goroutine of their own (a PDO's configuration is read over SDO, one node
	// after another): the scan class does not wait for them
	go c.followAll(ctx, events, items, ps, periodMs, stop, send)
	if len(asked) > 0 {
		go c.poll(ctx, items, ps, asked, periodMs, stop, send)
	}
	if c.cfg.StaleMs > 0 && len(byTag) > 0 {
		go c.staleness(byTag, report, periodMs, stop, send)
	}
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		c.mu.Lock()
		delete(c.listeners, key)
		c.mu.Unlock()
	}, nil
}

// followAll follows a subscription's event points. A PDO whose configuration cannot be read (the node silent, or not
// yet configured) is reported bad, and tried again at the period and at each boot-up, until it is followed.
func (c *conn) followAll(ctx context.Context, events []point, items []*pb.Item, ps []point, periodMs uint32, stop chan struct{}, send func([]*pb.Value)) {
	missing := c.follow(ctx, events)
	retry := max(time.Duration(periodMs)*time.Millisecond, time.Second)
	for len(missing) > 0 {
		gone := map[string]bool{}
		for _, p := range missing {
			gone[p.address()] = true
		}
		var bad []*pb.Value
		for i, p := range ps {
			if gone[p.address()] {
				bad = append(bad, drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli()))
			}
		}
		send(bad)
		c.mu.Lock()
		boot := c.bootUp
		c.mu.Unlock()
		t := time.NewTimer(retry)
		select {
		case <-stop:
			t.Stop()
			return
		case <-ctx.Done():
			t.Stop()
			return
		case <-c.done:
			t.Stop()
			return
		case <-boot:
		case <-t.C:
		}
		t.Stop()
		missing = c.follow(ctx, missing)
	}
}

// poll reads the subscription's asked-for points every period (the host reports only what changed).
func (c *conn) poll(ctx context.Context, items []*pb.Item, ps []point, asked []int, periodMs uint32, stop chan struct{}, send func([]*pb.Value)) {
	t := time.NewTicker(max(time.Duration(periodMs)*time.Millisecond, 50*time.Millisecond))
	defer t.Stop()
	for {
		vals := make([]*pb.Value, 0, len(asked))
		for _, i := range asked {
			v, err := c.ask(ctx, items[i], ps[i])
			if err != nil {
				return // the connection failed: the host redials, and subscribes again
			}
			vals = append(vals, v)
		}
		send(vals)
		select {
		case <-stop:
			return
		case <-c.done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// staleness reports a tag's values once as stale when nothing came for it for staleMs.
func (c *conn) staleness(byTag map[string][]int, report func(string, heard) []*pb.Value, periodMs uint32, stop chan struct{}, send func([]*pb.Value)) {
	t := time.NewTicker(max(time.Duration(periodMs)*time.Millisecond, 250*time.Millisecond))
	defer t.Stop()
	reported := map[string]time.Time{}
	for {
		select {
		case <-stop:
			return
		case <-c.done:
			return
		case <-t.C:
		}
		for tag := range byTag {
			c.mu.Lock()
			h, ok := c.last[tag]
			c.mu.Unlock()
			if !ok || time.Since(h.at) <= time.Duration(c.cfg.StaleMs)*time.Millisecond || reported[tag].Equal(h.at) {
				continue
			}
			reported[tag] = h.at
			send(report(tag, h))
		}
	}
}

// nodeList reads a list of node-IDs ("5", "5,6,10-12"); blank is a DCF's own node-ID, else every node (nil).
func nodeList(s string, f *eds.File) (map[int]bool, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		if f != nil && f.DeviceComissioning != nil && f.DeviceComissioning.NodeID > 0 {
			return map[int]bool{int(f.DeviceComissioning.NodeID): true}, nil
		}
		return nil, nil
	}
	out := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err1 := strconv.Atoi(strings.TrimSpace(lo))
		b := a
		var err2 error
		if isRange {
			b, err2 = strconv.Atoi(strings.TrimSpace(hi))
		}
		if err1 != nil || err2 != nil || a < 1 || b > 127 || a > b {
			return nil, fmt.Errorf("the EDS's nodes are node-IDs 1 to 127 and ranges (5,6,10-12), not %q", part)
		}
		for n := a; n <= b; n++ {
			out[n] = true
		}
	}
	return out, nil
}
