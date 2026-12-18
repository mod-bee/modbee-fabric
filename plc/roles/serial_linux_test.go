// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package roles

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/mod-bee/modbee-fabric/plc"
)

// nullModem is two pseudo-terminals whose master ends are joined, as a null-modem cable joins two serial ports: what
// a program writes to one serial end the other reads. Each serial end is held open (raw) by the test, so that a role
// that closes and opens its port again finds the line as it was.
func nullModem(t *testing.T) (a, b string) {
	t.Helper()
	ma, a := ptyPair(t)
	mb, b := ptyPair(t)
	carry := func(from, to *os.File) {
		buf := make([]byte, 4096)
		for {
			n, err := from.Read(buf)
			if n > 0 {
				if _, werr := to.Write(buf[:n]); werr != nil && !errors.Is(werr, os.ErrClosed) {
					return
				}
			}
			if err != nil {
				if errors.Is(err, os.ErrClosed) || errors.Is(err, io.EOF) {
					return
				}
				time.Sleep(5 * time.Millisecond) // EIO while no one has the serial end open
			}
		}
	}
	go carry(ma, mb)
	go carry(mb, ma)
	return a, b
}

// ptyPair opens a pseudo-terminal: its master end, and the path of its serial end (held open, raw, until the test
// ends).
func ptyPair(t *testing.T) (*os.File, string) {
	t.Helper()
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	m := os.NewFile(uintptr(fd), "/dev/ptmx")
	unlock := 0
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); e != 0 {
		t.Fatal(e)
	}
	var n uint32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); e != 0 {
		t.Fatal(e)
	}
	path := fmt.Sprintf("/dev/pts/%d", n)
	s, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var tio syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, s.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&tio))); e != 0 {
		t.Fatal(e)
	}
	tio.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	tio.Oflag &^= syscall.OPOST
	tio.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	tio.Cflag = tio.Cflag&^(syscall.CSIZE|syscall.PARENB) | syscall.CS8
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, s.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&tio))); e != 0 {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = m.Close(); _ = s.Close() })
	return m, path
}

// serialServer is a server role of the protocol on a serial node (its device the runtime's).
func serialServer(t *testing.T, protocol string, env plc.Env, settings string, port string, rows ...string) *srvRole {
	t.Helper()
	s := &srvRole{env: env, kind: serverKinds[protocol], tags: newTags(env)}
	t.Cleanup(s.Close)
	n := &plc.Node{ID: "s", Name: "Station", Kind: "protocol", Type: protocol, Iface: "serial-1", IfaceKind: "serial", SerialPort: port,
		Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{"points": rawRows(rows)}}
	if err := s.Apply(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	return s
}

// serialMaster is a client role of the driver with one device on a serial node.
func serialMaster(t *testing.T, protocol, driver string, env plc.Env, settings string, port string, rows ...string) *client {
	t.Helper()
	c := newClient(env, driver)
	t.Cleanup(c.Close)
	dev := &plc.Node{ID: "d", Name: "Station", Kind: "device", Type: "generic", Iface: "serial-2", IfaceKind: "serial", SerialPort: port,
		Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{"points": rawRows(rows)}}
	node := &plc.Node{ID: "m", Name: "Master", Kind: "protocol", Type: protocol, Iface: "serial-2", IfaceKind: "serial", SerialPort: port,
		Children: []*plc.Node{dev}}
	if err := c.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	return c
}

func rawRows(rows []string) []json.RawMessage {
	out := make([]json.RawMessage, len(rows))
	for i, r := range rows {
		out[i] = json.RawMessage(r)
	}
	return out
}

// varJSON is a list's variable field.
func varJSON(v int, name, typ string) string {
	return fmt.Sprintf(`{"v":%d,"name":%q,"type":%q,"addr":%d}`, v, name, typ, v*8)
}

// near: a value read is the one sent (a REAL through a protocol's float).
func near(x any, want float64) bool {
	f, ok := x.(float64)
	return ok && f > want-1e-4 && f < want+1e-4
}

// The controller's DNP3 master and its DNP3 outstation, each on a serial port of its own, joined by a null-modem
// cable: the outstation's analog input read by the master, the master's control of a binary output in the
// outstation's program.
func TestDNP3OnSerialPorts(t *testing.T) {
	a, b := nullModem(t)
	out := &knxEnv{t: t, values: map[int]any{1: 12.5, 2: false}, wrote: map[int]any{}}
	srv := serialServer(t, "dnp3-outstation", out, `{"address":10,"baudRate":19200}`, a,
		`{"variable":`+varJSON(1, "Level", "REAL")+`,"index":0}`,
		`{"variable":`+varJSON(2, "Pump", "BOOL")+`,"index":0,"access":"readwrite"}`)
	st := srv.Status().(map[string]any)
	if st["running"] != true {
		t.Fatalf("the outstation: %v", st)
	}
	in := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	m := serialMaster(t, "dnp3-master", "dnp3", in, `{"transport":"tcp","host":"","outstationAddress":10,"masterAddress":1,"baudRate":19200,"scanMs":200}`, b,
		`{"variable":`+varJSON(1, "Level", "LREAL")+`,"address":"analog-input:0","access":"read"}`,
		`{"variable":`+varJSON(2, "PumpCmd", "BOOL")+`,"address":"binary-output:0","access":"write","operation":"latch"}`)
	waitFor(t, "the analog input read over the serial line", 20*time.Second, func() bool { x, _ := in.written(1); return near(x, 12.5) })
	m.Changed([]plc.Value{{Var: 2, Value: false}}) // the program's start value (the runtime's first copy): a command's is not sent
	m.Changed([]plc.Value{{Var: 2, Value: true}})
	waitFor(t, "the control in the outstation's program", 20*time.Second, func() bool { x, _ := out.written(2); return x == true })
	if s, _ := m.state("d"); s != "UP" {
		t.Errorf("the master's connection: %s", s)
	}
	if v := srv.Status().(map[string]any); !strings.Contains(fmt.Sprint(v["masters"]), a) {
		t.Errorf("the outstation's status names its line %s: %v", a, v)
	}
}

// The controller's IEC 101 master and its IEC 101 controlled station (unbalanced, the standard's field sizes), each on
// a serial port, joined by a null-modem cable: measured values and a single point read, a single command into the
// station's program.
func TestIEC101OnSerialPorts(t *testing.T) {
	a, b := nullModem(t)
	out := &knxEnv{t: t, values: map[int]any{1: 21.5, 2: true, 3: false}, wrote: map[int]any{}}
	serialServer(t, "iec101-slave", out, `{"linkAddress":3,"baudRate":19200}`, a,
		`{"variable":`+varJSON(1, "Level", "REAL")+`,"commonAddress":1,"ioa":100}`,
		`{"variable":`+varJSON(2, "Alarm", "BOOL")+`,"commonAddress":1,"ioa":101}`,
		`{"variable":`+varJSON(3, "Pump", "BOOL")+`,"commonAddress":1,"ioa":200,"access":"readwrite"}`)
	in := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	m := serialMaster(t, "iec101-master", "iec-101", in, `{"linkAddress":3,"baudRate":19200,"scanMs":200}`, b,
		`{"variable":`+varJSON(1, "Level", "LREAL")+`,"address":"1/100","access":"read"}`,
		`{"variable":`+varJSON(2, "Alarm", "BOOL")+`,"address":"1/101","access":"read"}`,
		`{"variable":`+varJSON(3, "PumpCmd", "BOOL")+`,"address":"1/200","access":"write"}`)
	waitFor(t, "the station's values read over the serial line", 20*time.Second, func() bool {
		x, _ := in.written(1)
		y, _ := in.written(2)
		return near(x, 21.5) && y == true
	})
	m.Changed([]plc.Value{{Var: 3, Value: false}}) // the program's start value (the runtime's first copy): a command's is not sent
	m.Changed([]plc.Value{{Var: 3, Value: true}})
	waitFor(t, "the command in the station's program", 20*time.Second, func() bool { x, _ := out.written(3); return x == true })
}

// The controller's IEC 103 master and its IEC 103 protection equipment, each on a serial port, joined by a null-modem
// cable: an indication and a measurand read, a general command into the equipment's program.
func TestIEC103OnSerialPorts(t *testing.T) {
	a, b := nullModem(t)
	out := &knxEnv{t: t, values: map[int]any{1: true, 2: 0.5, 3: false}, wrote: map[int]any{}}
	serialServer(t, "iec103-slave", out, `{"linkAddress":4,"baudRate":19200,"measurandMs":200}`, a,
		`{"variable":`+varJSON(1, "Trip", "BOOL")+`,"inf":16}`,
		`{"variable":`+varJSON(2, "Current", "REAL")+`,"kind":"measurand","inf":148,"position":1}`,
		`{"variable":`+varJSON(3, "Reset", "BOOL")+`,"inf":19,"access":"readwrite"}`)
	in := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	m := serialMaster(t, "iec103-master", "iec-103", in, `{"linkAddress":4,"baudRate":19200,"scanMs":200}`, b,
		`{"variable":`+varJSON(1, "Trip", "BOOL")+`,"address":"160/16","access":"read"}`,
		`{"variable":`+varJSON(2, "Current", "LREAL")+`,"address":"160/148/1","access":"read"}`,
		`{"variable":`+varJSON(3, "ResetCmd", "BOOL")+`,"address":"160/19","access":"write"}`)
	waitFor(t, "the equipment's indication and measurand read over the serial line", 20*time.Second, func() bool {
		x, _ := in.written(1)
		y, _ := in.written(2)
		return x == true && near(y, 0.5)
	})
	m.Changed([]plc.Value{{Var: 3, Value: false}}) // the program's start value (the runtime's first copy): a command's is not sent
	m.Changed([]plc.Value{{Var: 3, Value: true}})
	waitFor(t, "the general command in the equipment's program", 20*time.Second, func() bool { x, _ := out.written(3); return x == true })
}

// deviceServer is a serial device server on 127.0.0.1: the line's bytes of the serial port at path over the TCP
// connection it accepts (one at a time). Its port.
func deviceServer(t *testing.T, path string) int {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(f, c) }()
			_, _ = io.Copy(c, f)
			_ = c.Close()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// networkMaster is a client role of the driver on the controller's network with one device, its settings given.
func networkMaster(t *testing.T, protocol, driver string, env plc.Env, settings string, rows ...string) *client {
	t.Helper()
	c := newClient(env, driver)
	t.Cleanup(c.Close)
	dev := &plc.Node{ID: "d", Name: "Station", Kind: "device", Type: "generic", Iface: "network", IfaceKind: "network",
		Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{"points": rawRows(rows)}}
	node := &plc.Node{ID: "m", Name: "Master", Kind: "protocol", Type: protocol, Iface: "network", IfaceKind: "network",
		Children: []*plc.Node{dev}}
	if err := c.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	return c
}

// The IEC 101 and 103 masters on the network reach their station through a serial device server (TCP); the slaves
// on a serial port at its other end.
func TestIECMastersThroughASerialServer(t *testing.T) {
	t.Run("iec101", func(t *testing.T) {
		a, b := nullModem(t)
		out := &knxEnv{t: t, values: map[int]any{1: 21.5, 2: false}, wrote: map[int]any{}}
		serialServer(t, "iec101-slave", out, `{"linkAddress":3}`, a,
			`{"variable":`+varJSON(1, "Level", "REAL")+`,"commonAddress":1,"ioa":100}`,
			`{"variable":`+varJSON(2, "Pump", "BOOL")+`,"commonAddress":1,"ioa":200,"access":"readwrite"}`)
		in := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
		m := networkMaster(t, "iec101-master", "iec-101", in, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"linkAddress":3,"scanMs":200}`, deviceServer(t, b)),
			`{"variable":`+varJSON(1, "Level", "LREAL")+`,"address":"1/100","access":"read"}`,
			`{"variable":`+varJSON(2, "PumpCmd", "BOOL")+`,"address":"1/200","access":"write"}`)
		waitFor(t, "the station's value through the serial server", 20*time.Second, func() bool { x, _ := in.written(1); return near(x, 21.5) })
		m.Changed([]plc.Value{{Var: 2, Value: false}}) // the program's start value (the runtime's first copy): a command's is not sent
		m.Changed([]plc.Value{{Var: 2, Value: true}})
		waitFor(t, "the command in the station's program", 20*time.Second, func() bool { x, _ := out.written(2); return x == true })
	})
	t.Run("iec103", func(t *testing.T) {
		a, b := nullModem(t)
		out := &knxEnv{t: t, values: map[int]any{1: true, 2: false}, wrote: map[int]any{}}
		serialServer(t, "iec103-slave", out, `{"linkAddress":4}`, a,
			`{"variable":`+varJSON(1, "Trip", "BOOL")+`,"inf":16}`,
			`{"variable":`+varJSON(2, "Reset", "BOOL")+`,"inf":19,"access":"readwrite"}`)
		in := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
		m := networkMaster(t, "iec103-master", "iec-103", in, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"linkAddress":4,"scanMs":200}`, deviceServer(t, b)),
			`{"variable":`+varJSON(1, "Trip", "BOOL")+`,"address":"160/16","access":"read"}`,
			`{"variable":`+varJSON(2, "ResetCmd", "BOOL")+`,"address":"160/19","access":"write"}`)
		waitFor(t, "the indication through the serial server", 20*time.Second, func() bool { x, _ := in.written(1); return x == true })
		m.Changed([]plc.Value{{Var: 2, Value: false}}) // the program's start value (the runtime's first copy): a command's is not sent
		m.Changed([]plc.Value{{Var: 2, Value: true}})
		waitFor(t, "the general command in the equipment's program", 20*time.Second, func() bool { x, _ := out.written(2); return x == true })
	})
}

// A node on a serial interface the controller has no device for says where to give it one; a DNP3, IEC 101 or 103
// master on the network refuses a serial line (it belongs on a serial interface).
func TestSerialNodeWithoutDevice(t *testing.T) {
	env := &knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}
	for _, protocol := range []string{"dnp3-outstation", "iec101-slave", "iec103-slave"} {
		s := &srvRole{env: env, kind: serverKinds[protocol], tags: newTags(env)}
		err := s.Apply(t.Context(), &plc.Node{ID: "s", Name: "S", Kind: "protocol", Type: protocol, Iface: "serial-3", IfaceKind: "serial", Settings: json.RawMessage(`{}`)})
		if err == nil || !strings.Contains(err.Error(), "no device for serial-3") || !strings.Contains(err.Error(), "--serial serial-3=") {
			t.Errorf("%s: %v", protocol, err)
		}
	}
	for _, x := range []struct{ driver, settings, iface, kind, want string }{
		{"iec-101", `{}`, "serial-3", "serial", "no device for serial-3"},
		{"iec-103", `{"transport":"serial","serialPort":"/dev/ttyS0"}`, "network", "network", "put the master on a serial interface"},
		{"dnp3", `{"transport":"serial","serialPort":"/dev/ttyS0"}`, "network", "network", "put the DNP3 master on a serial interface"},
	} {
		c := newClient(env, x.driver)
		dev := &plc.Node{ID: "d", Name: "D", Kind: "device", Type: "generic", Iface: x.iface, IfaceKind: x.kind, Settings: json.RawMessage(x.settings)}
		err := c.Apply(t.Context(), &plc.Node{ID: "m", Name: "M", Kind: "protocol", Iface: x.iface, IfaceKind: x.kind, Children: []*plc.Node{dev}})
		c.Close()
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s on %s: %v", x.driver, x.iface, err)
		}
	}
}
