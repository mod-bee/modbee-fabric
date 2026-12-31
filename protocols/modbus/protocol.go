// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-modbus/batch"
	"github.com/otfabric/go-serial"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Config is a Modbus connection's config bag (edge-contract FIELD_PROTOCOLS: modbus-tcp / modbus-rtu).
type Config struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	UnitID    *int   `json:"unitId"`
	TimeoutMs int    `json:"timeoutMs"`
	// Transport: modbus-tcp: tcp | tls | udp; modbus-rtu: serial | tcp | udp (a serial server).
	Transport  string `json:"transport"`
	Framing    string `json:"framing"` // modbus-rtu: rtu | ascii
	SerialPort string `json:"serialPort"`
	BaudRate   int    `json:"baudRate"`
	DataBits   int    `json:"dataBits"`
	Parity     string `json:"parity"`
	StopBits   int    `json:"stopBits"`
	// VerifySerial: the port's settings are read back after it opens, and a port that did not take them fails.
	VerifySerial bool `json:"verifySerial"`
	// The serial port's flow control and RS-485 mode.
	serialtext.Lines
	// Modbus/TCP Security: the CA the device's certificate is checked against, and the gateway's own certificate.
	CaPem       string `json:"caPem"`
	CertPem     string `json:"certPem"`
	KeyPem      string `json:"keyPem"`
	ByteOrder   string `json:"byteOrder"`
	WordOrder   string `json:"wordOrder"`
	PingAddress string `json:"pingAddress"`
	// The batch planner: the unread registers a request may span, a request's most registers and bits, and the
	// addresses no request may span.
	MaxGap       *int   `json:"maxGap"`
	MaxRegisters int    `json:"maxRegisters"`
	MaxBits      int    `json:"maxBits"`
	Boundaries   string `json:"boundaries"`
	// The write functions: CoilWrite single | multiple; RegisterWrite single | multiple | read-write; BitWrite auto |
	// mask | read-modify-write.
	CoilWrite     string `json:"coilWrite"`
	RegisterWrite string `json:"registerWrite"`
	BitWrite      string `json:"bitWrite"`
	Retries       int    `json:"retries"`
	Connections   int    `json:"connections"`
	ReadOnly      bool   `json:"readOnly"`
	// SunSpec (sunspec.go): the device is read by model and point name too; where its "SunS" marker is (search, or 0,
	// 40000 or 50000), in which registers (holding | input), and the most models its chain is read to.
	Sunspec          bool   `json:"sunspec"`
	SunspecBase      string `json:"sunspecBase"`
	SunspecRegisters string `json:"sunspecRegisters"`
	SunspecMaxModels int    `json:"sunspecMaxModels"`
}

// Protocol is "modbus-tcp" or "modbus-rtu".
type Protocol struct{ typ string }

func TCP() *Protocol { return &Protocol{"modbus-tcp"} }
func RTU() *Protocol { return &Protocol{"modbus-rtu"} }

func (p *Protocol) Info() *pb.ProtocolInfo {
	label := map[string]string{"modbus-tcp": "Modbus TCP", "modbus-rtu": "Modbus RTU"}[p.typ]
	return &pb.ProtocolInfo{Type: p.typ, Label: label, Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (p *Protocol) Validate(it *pb.Item) (string, error) {
	a, _, err := validate(it)
	if err != nil {
		return "", err
	}
	return a.String(), nil
}

func parseConfig(configJSON string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	return c, nil
}

// network: the connection reaches its device over the network (Modbus TCP, or a serial server), where a unit is 0
// to 255; a serial line's units are 1 to 247 (0 is a broadcast, which nobody answers).
func (p *Protocol) network(c Config) bool {
	return p.typ == "modbus-tcp" || c.Transport == "tcp" || c.Transport == "udp"
}

func (p *Protocol) unitRange(c Config) (int, int) {
	if p.network(c) {
		return 0, 255
	}
	return 1, 247
}

// endpoint is where a config's line goes, and the unit its requests name.
func (p *Protocol) endpoint(c Config) (endpoint, uint8, error) {
	unit := 1
	if c.UnitID != nil {
		unit = *c.UnitID
	}
	if lo, hi := p.unitRange(c); unit < lo || unit > hi {
		return endpoint{}, 0, fmt.Errorf("unit id %d: a %s device's unit is %d to %d", unit, map[bool]string{true: "networked", false: "serial Modbus"}[lo == 0], lo, hi)
	}
	if p.typ == "modbus-rtu" && c.Framing != "ascii" && c.Transport != "tcp" && c.Transport != "udp" && c.DataBits != 0 && c.DataBits != 8 {
		return endpoint{}, 0, fmt.Errorf("RTU framing sends 8 data bits (ASCII framing uses 7)")
	}
	host := func(def int) (string, error) {
		if strings.TrimSpace(c.Host) == "" {
			return "", errors.New("the device's host is not set")
		}
		port := c.Port
		if port == 0 {
			port = def
		}
		return fmt.Sprintf("%s:%d", c.Host, port), nil
	}
	if p.typ == "modbus-tcp" {
		switch c.Transport {
		case "", "tcp", "udp":
			scheme := map[string]string{"": "tcp", "tcp": "tcp", "udp": "udp"}[c.Transport]
			h, err := host(gomodbus.PortModbusTCP)
			return endpoint{url: scheme + "://" + h}, uint8(unit), err
		case "tls":
			h, err := host(gomodbus.PortModbusTLS)
			if err != nil {
				return endpoint{}, 0, err
			}
			e := endpoint{url: "tcp+tls://" + h}
			e.cert, e.roots, err = certificates(c)
			return e, uint8(unit), err
		}
		return endpoint{}, 0, fmt.Errorf("%q is not a transport (tcp, tls or udp)", c.Transport)
	}
	// A serial line speaks RTU (binary) or ASCII framing, on the port itself or tunnelled through a serial server
	// over TCP (either framing) or UDP (RTU).
	scheme := "rtu"
	if c.Framing == "ascii" {
		scheme = "ascii"
	} else if c.Framing != "" && c.Framing != "rtu" {
		return endpoint{}, 0, fmt.Errorf("%q is not a framing (rtu or ascii)", c.Framing)
	}
	switch c.Transport {
	case "tcp":
		h, err := host(gomodbus.PortModbusTCP)
		return endpoint{url: scheme + "overtcp://" + h}, uint8(unit), err
	case "udp":
		if scheme == "ascii" {
			return endpoint{}, 0, errors.New("a serial server over UDP carries RTU framing: choose RTU, or a serial server over TCP")
		}
		h, err := host(gomodbus.PortModbusTCP)
		return endpoint{url: "rtuoverudp://" + h}, uint8(unit), err
	case "", "serial":
	default:
		return endpoint{}, 0, fmt.Errorf("%q is not a line (serial, tcp or udp)", c.Transport)
	}
	if strings.TrimSpace(c.SerialPort) == "" {
		return endpoint{}, 0, errors.New("the serial port is not set")
	}
	parity := map[string]gomodbus.Parity{"": gomodbus.ParityNone, "none": gomodbus.ParityNone, "even": gomodbus.ParityEven, "odd": gomodbus.ParityOdd}
	par, ok := parity[c.Parity]
	if !ok {
		return endpoint{}, 0, fmt.Errorf("%q is not a parity (none, even or odd)", c.Parity)
	}
	flow, err := c.Lines.Check()
	if err != nil {
		return endpoint{}, 0, err
	}
	if c.RS485 && flow == serial.FlowRTSCTS {
		return endpoint{}, 0, errors.New("RS-485 mode drives RTS: flow control RTS/CTS cannot be used with it")
	}
	var port serial.Config
	c.Lines.Apply(&port)
	return endpoint{
		url:   scheme + "://" + c.SerialPort,
		speed: uint(nonZero(c.BaudRate, 9600)), dataBits: uint(nonZero(c.DataBits, 8)), parity: par, stopBits: uint(nonZero(c.StopBits, 1)),
		verify: c.VerifySerial, flow: port.FlowControl, rs485: port.RS485,
	}, uint8(unit), nil
}

// certificates: Modbus/TCP Security authenticates both ends — the device by the CA, the gateway by its certificate.
func certificates(c Config) (*tls.Certificate, *x509.CertPool, error) {
	if strings.TrimSpace(c.CaPem) == "" || strings.TrimSpace(c.CertPem) == "" || strings.TrimSpace(c.KeyPem) == "" {
		return nil, nil, errors.New("Modbus/TCP Security needs the device's CA, and the gateway's certificate and key")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(c.CaPem)) {
		return nil, nil, errors.New("the CA is not a PEM certificate")
	}
	cert, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
	if err != nil {
		return nil, nil, fmt.Errorf("the gateway's certificate and key: %w", err)
	}
	return &cert, roots, nil
}

func nonZero(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func timeoutOf(c Config) int { return nonZero(c.TimeoutMs, 5000) }

// readOnlyFunctions: what a read-only connection may send — reads, the diagnostics (whose commands it refuses itself) and
// the identification.
var readOnlyFunctions = []gomodbus.FunctionCode{
	gomodbus.FCReadCoils, gomodbus.FCReadDiscreteInputs, gomodbus.FCReadHoldingRegisters, gomodbus.FCReadInputRegisters,
	gomodbus.FCReadExceptionStatus, gomodbus.FCDiagnostics, gomodbus.FCGetCommEventCounters, gomodbus.FCGetCommEventLog,
	gomodbus.FCReportServerID, gomodbus.FCReadFileRecord, gomodbus.FCReadFIFOQueue, gomodbus.FCEncapsulatedInterface,
}

func (p *Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	c, err := parseConfig(configJSON)
	if err != nil {
		return nil, err
	}
	e, unit, err := p.endpoint(c)
	if err != nil {
		return nil, err
	}
	opts, err := p.batchOptions(c, unit)
	if err != nil {
		return nil, err
	}
	if c.Sunspec {
		if _, err := sunspecOptions(c, unit); err != nil {
			return nil, err
		}
	}
	lo := lineOptions{timeout: time.Duration(timeoutOf(c)) * time.Millisecond, retries: max(0, min(c.Retries, 10))}
	if p.typ == "modbus-tcp" && c.Transport != "udp" {
		lo.conns = max(0, min(c.Connections, 16))
	}
	if c.ReadOnly {
		lo.allowed = readOnlyFunctions
	}
	// A Modbus RTU device is one of several on its line: the line is opened once and each request names the unit.
	ln, err := openLine(ctx, e, lo, p.typ == "modbus-rtu")
	if err != nil {
		return nil, err
	}
	cn := &conn{p: p, line: ln, unit: unit, masks: masksOn(e.url), cfg: c, opts: opts, order: order{byteLittle: c.ByteOrder == "little", wordLittle: c.WordOrder == "little"}}
	// UDP has no connection to fail: the device is there when it answers the health check (a refusal is an answer).
	if c.Transport == "udp" {
		if _, err := cn.ping(ctx); err != nil {
			_ = ln.leave()
			return nil, fmt.Errorf("no answer over UDP: %w", err)
		}
	}
	return cn, nil
}

// batchOptions: go-modbus's batch planner as the connection sets it.
func (p *Protocol) batchOptions(c Config, unit uint8) (batch.Options, error) {
	o := batch.Options{MaxGap: 8, MaxRegisters: uint16(c.MaxRegisters), MaxBits: uint16(c.MaxBits)}
	if c.MaxGap != nil {
		o.MaxGap = uint16(max(0, min(*c.MaxGap, maxRegisters-1)))
	}
	if c.MaxRegisters < 0 || c.MaxRegisters > maxRegisters {
		return o, fmt.Errorf("registers per request: 1 to %d", maxRegisters)
	}
	if c.MaxBits < 0 || c.MaxBits > maxCoils {
		return o, fmt.Errorf("coils per request: 1 to %d", maxCoils)
	}
	for _, f := range strings.FieldsFunc(c.Boundaries, func(r rune) bool { return r == ',' || r == ' ' || r == ';' || r == '\n' }) {
		a, err := ParseAddress(f)
		if err != nil || !a.Table.planned() {
			return o, fmt.Errorf("block boundary %q: a register or coil address (holding-register:1000)", f)
		}
		u := unit
		if a.Unit >= 0 {
			u = uint8(a.Unit)
		}
		o.Boundaries = append(o.Boundaries, batch.Boundary{UnitID: u, FC: readFunction(a.Table), Addr: uint16(a.Number - 1)})
	}
	return o, nil
}

func readFunction(t Table) gomodbus.FunctionCode {
	return map[Table]gomodbus.FunctionCode{
		Coil: gomodbus.FCReadCoils, DiscreteInput: gomodbus.FCReadDiscreteInputs,
		InputRegister: gomodbus.FCReadInputRegisters, HoldingReg: gomodbus.FCReadHoldingRegisters,
	}[t]
}

type conn struct {
	p *Protocol
	// line: the client this connection's requests go through (shared by every Modbus RTU device on one line), and the
	// unit they name unless a point names its own.
	line  *line
	unit  uint8
	cfg   Config
	opts  batch.Options
	order order
	// sunspec: each unit's SunSpec model chain, as found.
	sunspec sunspecDevices
	// masks: the units that have Mask Write Register (22). bits: one register read, changed and written back at a time.
	masks *maskWrites
	bits  drv.Turn
	// sent: the value written last to each point of every device (unit 0 of a serial line), which nobody answers for:
	// it is what the point reads.
	sentMu sync.Mutex
	sent   map[string]any
}

// everybody: the unit is 0 on a serial line of the gateway's own, where it means every device: they take a write and
// none answers.
func (c *conn) everybody(u uint8) bool { return u == 0 && !c.p.network(c.cfg) }

// broadcastKey names a point sent to every device: its address and how its value is laid out.
func broadcastKey(a Address, it *pb.Item) string {
	return fmt.Sprintf("%s|%d|%d|%d", a, it.GetWireType(), it.GetBitIndex(), drv.Count(it))
}

// WritesAlone: a bit addressed as one is written alone, or refused (drv.AloneWriter).
func (c *conn) WritesAlone() {}

func (c *conn) Close() error { return c.line.leave() }

// unitOf: the unit a point's requests name. A coil or a holding register may name 0 on a serial line: every device.
func (c *conn) unitOf(a Address) (uint8, error) {
	if a.Unit < 0 {
		return c.unit, nil
	}
	if a.Unit == 0 && c.everybody(0) && (a.Table == Coil || a.Table == HoldingReg) {
		return 0, nil
	}
	if lo, hi := c.p.unitRange(c.cfg); a.Unit < lo || a.Unit > hi {
		return 0, fmt.Errorf("unit %d: a device on this line is unit %d to %d", a.Unit, lo, hi)
	}
	return uint8(a.Unit), nil
}

// Identity: a read of the health-check point (or holding register 1) that gets ANY answer — an exception is an
// answer: the device is there — and, when the device has them, its vendor, product and revision.
func (c *conn) Identity(ctx context.Context) (string, error) {
	refused, err := c.ping(ctx)
	if err != nil {
		return "", err
	}
	u, err := c.unitOf(c.pingAddress())
	if err != nil {
		return "", err
	}
	// The identification costs one more request; a device that leaves it unanswered does not slow the test past a
	// second.
	ictx, cancel := context.WithTimeout(ctx, min(time.Second, time.Duration(timeoutOf(c.cfg))*time.Millisecond))
	defer cancel()
	device := ""
	if di, err := c.line.cl.ReadDeviceIdentification(ictx, u, gomodbus.DeviceIDBasic, 0); err == nil {
		var names []string
		for _, o := range di.Objects {
			if v := strings.TrimSpace(o.Value); v != "" {
				names = append(names, v)
			}
		}
		device = strings.Join(names, " ")
	} else {
		_ = c.failed(err)
	}
	var first drv.Words
	switch {
	case refused == "" && device == "":
		first = drv.Say("Modbus unit {unit} answered", "unit", u)
	case refused == "":
		first = drv.Say("Modbus unit {unit} answered: {device}", "unit", u, "device", device)
	case device == "":
		first = drv.Say("Modbus unit {unit} answered (it refused {address})", "unit", u, "address", refused)
	default:
		first = drv.Say("Modbus unit {unit} answered (it refused {address}): {device}", "unit", u, "address", refused, "device", device)
	}
	parts := []drv.Words{first}
	if c.cfg.Sunspec {
		if w, ok := c.sunspecIdentity(ctx, u); ok {
			parts = append(parts, w)
		} else {
			parts = append(parts, drv.Say("no SunSpec models found"))
		}
	}
	return drv.Identified(ctx, parts...), nil
}

// pingAddress is the health-check point: the connection's, or holding register 1.
func (c *conn) pingAddress() Address {
	a, err := ParseAddress(c.cfg.PingAddress)
	if err != nil {
		a = Address{Unit: -1, Table: HoldingReg, Number: 1}
	}
	return a
}

// ping reads the health-check point; any answer is the device's, a refusal noted.
func (c *conn) ping(ctx context.Context) (string, error) {
	addr := c.cfg.PingAddress
	if addr == "" {
		addr = "holding-register:1"
	}
	a, err := ParseAddress(addr)
	if err != nil {
		return "", err
	}
	u, err := c.unitOf(a)
	if err != nil {
		return "", err
	}
	if c.everybody(u) {
		return "", fmt.Errorf("health check %s: unit 0 is every device on the line, and none answers", addr)
	}
	it := &pb.Item{ItemId: 1, Address: addr, WireType: pb.WireType_UINT16, BitIndex: -1}
	switch {
	case a.Table.bits() || (a.Table == Diagnostic && a.Name == "loopback"):
		it.WireType = pb.WireType_BOOL
	case a.Table == DeviceID:
		it.WireType = pb.WireType_STRING
	case a.Table == ServerID || (a.Table == CommEvent && a.Name == "log"):
		it.WireType = pb.WireType_JSON
	}
	if _, _, err := validate(it); err != nil {
		return "", fmt.Errorf("health check %s: %w", addr, err)
	}
	vals, err := c.Read(ctx, []*pb.Item{it})
	if err != nil {
		return "", err
	}
	if vals[0].GetQuality() != drv.QualityGood {
		return a.String(), nil
	}
	return "", nil
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		id := w.GetItem().GetItemId()
		before := c.line.lost.Load()
		err := c.writeOne(ctx, w)
		if i == 0 && errors.Is(err, context.Canceled) && c.line.lost.Load() == before {
			err = drv.NeverSent(err)
		}
		if err != nil && !refused(err) && !errors.Is(err, errRefused) && drv.CauseOf(err) == nil {
			return nil, err // the connection failed
		}
		if err == nil {
			c.noteSent(w)
		}
		out[i] = &pb.WriteStatus{ItemId: id, Ok: err == nil}
		if err != nil {
			out[i].Error, out[i].Cause = err.Error(), drv.CauseOf(err)
		}
	}
	return out, nil
}

// noteSent keeps a value every device was sent, as what its point reads.
func (c *conn) noteSent(w *pb.WriteItem) {
	a, _, err := validate(w.GetItem())
	if err != nil || a.Unit != 0 || !c.everybody(0) {
		return
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if c.sent == nil {
		c.sent = map[string]any{}
	}
	c.sent[broadcastKey(a, w.GetItem())] = v
}

// wasSent is what every device was sent last at a point, as its value; bad before anything was.
func (c *conn) wasSent(pt point, now int64) *pb.Value {
	c.sentMu.Lock()
	v, ok := c.sent[broadcastKey(pt.a, pt.it)]
	c.sentMu.Unlock()
	if !ok {
		return drv.Bad(pt.it.GetItemId(), drv.QualityBad, now)
	}
	return drv.ToValue(pt.it.GetItemId(), v, now)
}

// errRefused: a write the gateway refuses before sending it (wrong table, a value that does not fit).
var errRefused = errors.New("not written")

func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errRefused, fmt.Sprintf(format, a...))
}

func (c *conn) writeOne(ctx context.Context, w *pb.WriteItem) error {
	it := w.GetItem()
	a, _, err := validate(it)
	if err != nil {
		return refuse("%v", err)
	}
	if !a.writable() {
		return refuse("%s is read-only", a)
	}
	if c.cfg.ReadOnly {
		return refuse("the connection is read-only")
	}
	u, err := c.unitOf(a)
	if err != nil {
		return refuse("%v", err)
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return refuse("%v", err)
	}
	if a.Table == Diagnostic {
		return c.command(ctx, u, a, v)
	}
	if a.Table == SunSpec {
		return c.writeSunSpec(ctx, u, a, v)
	}
	if n := drv.Count(it); n > 1 {
		return c.writeArray(ctx, u, a, it, v, n)
	}
	if a.Table == Coil {
		on, err := drv.Truthy(v)
		if err != nil {
			return refuse("a coil takes true or false")
		}
		return c.writeCoils(ctx, u, a.Number, []bool{on})
	}
	if it.GetWireType() == pb.WireType_BOOL {
		on, err := drv.Truthy(v)
		if err != nil {
			return refuse("%v", err)
		}
		if a.Table == FileRecord {
			return refuse("a bit of a file record is written with its whole register")
		}
		if it.GetBitIndex() < 0 { // a register read as a bool (not 0): written 1 or 0
			return c.writeRegs(ctx, u, a.Number, []uint16{map[bool]uint16{true: 1, false: 0}[on]})
		}
		return c.writeBit(ctx, u, a.Number, int(it.GetBitIndex()), on, w.GetAlone())
	}
	regs, err := c.encode(it, v)
	if err != nil {
		return refuse("%v", err)
	}
	return c.writeRegisters(ctx, u, a, regs)
}

// writeRegisters writes a point's registers where it is: holding registers or a file record.
func (c *conn) writeRegisters(ctx context.Context, u uint8, a Address, regs []uint16) error {
	if a.Table == FileRecord {
		return c.failed(c.line.cl.WriteFileRecords(ctx, u, []gomodbus.FileRecord{{FileNumber: uint16(a.File), RecordNumber: uint16(a.Number), Data: regs}}))
	}
	return c.writeRegs(ctx, u, a.Number, regs)
}

// writeArray writes a whole array point: n coils, or n elements' registers in one request.
func (c *conn) writeArray(ctx context.Context, u uint8, a Address, it *pb.Item, v any, n int) error {
	list, ok := v.([]any)
	if !ok || len(list) != n {
		return refuse("an array point of %d elements takes a list of %d values", n, n)
	}
	if a.Table == Coil {
		bits := make([]bool, n)
		for i, e := range list {
			on, err := drv.Truthy(e)
			if err != nil {
				return refuse("element %d: a coil takes true or false", i+1)
			}
			bits[i] = on
		}
		return c.writeCoils(ctx, u, a.Number, bits)
	}
	if it.GetWireType() == pb.WireType_BOOL {
		return refuse("an array of bits in registers is written one point at a time")
	}
	var regs []uint16
	for i, e := range list {
		r, err := c.encode(it, e)
		if err != nil {
			return refuse("element %d: %v", i+1, err)
		}
		regs = append(regs, r...)
	}
	return c.writeRegisters(ctx, u, a, regs)
}
