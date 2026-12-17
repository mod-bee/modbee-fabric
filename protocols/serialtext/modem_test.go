// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"

	"github.com/otfabric/go-serial"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// fakeLines is a port's modem lines: inputs as set, outputs recorded.
type fakeLines struct {
	st          serial.ModemStatus
	statusErr   error
	setErr      error
	dtr, rts    []bool
	statusReads int
}

func (f *fakeLines) SetDTR(on bool) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.dtr = append(f.dtr, on)
	return nil
}

func (f *fakeLines) SetRTS(on bool) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.rts = append(f.rts, on)
	return nil
}

func (f *fakeLines) ModemStatus() (serial.ModemStatus, error) {
	f.statusReads++
	return f.st, f.statusErr
}

// withLines is an in-memory line with modem lines, as the port layer's port has.
type withLines struct {
	net.Conn
	l serial.ModemLines
}

func (w withLines) modemLines() serial.ModemLines { return w.l }

func modemRig(t *testing.T, c Config, l *fakeLines) *conn {
	t.Helper()
	a, b := net.Pipe()
	s, err := c.check()
	if err != nil {
		t.Fatal(err)
	}
	cn := newConn(withLines{a, l}, s)
	t.Cleanup(func() { _ = cn.Close(); _ = b.Close() })
	return cn
}

func setValue(c *conn, line string, v *pb.Value) (*pb.WriteStatus, error) {
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(9, "modem:"+line, pb.WireType_BOOL), Value: v}})
	if err != nil {
		return nil, err
	}
	return st[0], nil
}

func TestModemInputsReadFromOneStatusRead(t *testing.T) {
	l := &fakeLines{st: serial.ModemStatus{CTS: true, DCD: true}}
	c := modemRig(t, Config{SerialPort: "x"}, l)
	v := read(t, c, item(1, "modem:cts", pb.WireType_BOOL), item(2, "modem:dsr", pb.WireType_BOOL),
		item(3, "modem:ri", pb.WireType_BOOL), item(4, "modem:dcd", pb.WireType_BOOL))
	for i, want := range []bool{true, false, false, true} {
		if b, _ := drv.FromValue(v[i]); v[i].Quality != drv.QualityGood || b != want {
			t.Errorf("input %d: %v", i+1, v[i])
		}
	}
	if l.statusReads != 1 {
		t.Errorf("status reads per scan: %d, want 1", l.statusReads)
	}
	l.statusErr = syscall.ENOTTY
	if q := read(t, c, item(1, "modem:cts", pb.WireType_BOOL))[0].Quality; q != drv.QualityBad {
		t.Errorf("a port that cannot report its lines reads %d, not bad", q)
	}
}

func TestModemOutputsAreWrittenAndReadBackAsSet(t *testing.T) {
	l := &fakeLines{}
	c := modemRig(t, Config{SerialPort: "x"}, l)
	dtr := item(1, "modem:dtr", pb.WireType_BOOL)
	if q := read(t, c, dtr)[0].Quality; q != drv.QualityBad {
		t.Errorf("DTR never set reads %d, not bad", q)
	}
	for _, tc := range []struct {
		line string
		v    *pb.Value
	}{{"dtr", &pb.Value{V: &pb.Value_B{B: true}}}, {"rts", &pb.Value{V: &pb.Value_D{D: 0}}}, {"dtr", &pb.Value{V: &pb.Value_I{I: 0}}}} {
		if st, err := setValue(c, tc.line, tc.v); err != nil || !st.Ok {
			t.Fatalf("set %s: %v %v", tc.line, st, err)
		}
	}
	if fmt.Sprint(l.dtr, l.rts) != "[true false] [false]" {
		t.Errorf("lines set: DTR %v RTS %v", l.dtr, l.rts)
	}
	if b, _ := drv.FromValue(read(t, c, dtr)[0]); b != false {
		t.Errorf("DTR reads %v after it was cleared", b)
	}

	for name, tc := range map[string]struct {
		line, want string
		v          *pb.Value
	}{
		"an input":   {"cts", "is an input", &pb.Value{V: &pb.Value_B{B: true}}},
		"not a bool": {"dtr", "true or false", &pb.Value{V: &pb.Value_D{D: 2}}},
		"a string":   {"rts", "true or false", &pb.Value{V: &pb.Value_S{S: "on"}}},
	} {
		st, err := setValue(c, tc.line, tc.v)
		if err != nil || st.Ok || !strings.Contains(st.Error, tc.want) {
			t.Errorf("%s: %v %v", name, st, err)
		}
	}
	l.setErr = fmt.Errorf("serial: set RTS: %w", serial.ErrLineInUse)
	if st, _ := setValue(c, "rts", &pb.Value{V: &pb.Value_B{B: true}}); st.Ok || !strings.Contains(st.Error, "flow control or RS-485") {
		t.Errorf("a line flow control drives: %v", st)
	}
	l.setErr = fmt.Errorf("serial: set DTR: %w", syscall.ENOTTY)
	if st, _ := setValue(c, "dtr", &pb.Value{V: &pb.Value_B{B: true}}); st.Ok || !strings.Contains(st.Error, "does the port have modem lines") {
		t.Errorf("a port without modem lines: %v", st)
	}
}

func TestModemPointsOnATCPLine(t *testing.T) {
	c, _ := rig(t, Config{Transport: "tcp", Host: "h", Port: 1})
	if q := read(t, c, item(1, "modem:cts", pb.WireType_BOOL))[0].Quality; q != drv.QualityBad {
		t.Errorf("CTS on a TCP line reads %d, not bad", q)
	}
	st, err := setValue(c, "dtr", &pb.Value{V: &pb.Value_B{B: true}})
	if err != nil || st.Ok || !strings.Contains(st.Error, "a TCP line has none") {
		t.Errorf("DTR on a TCP line: %v %v", st, err)
	}
}

func TestModemLinesSetWhenThePortOpens(t *testing.T) {
	l := &fakeLines{}
	c := modemRig(t, Config{SerialPort: "x", DTROnOpen: "on", RTSOnOpen: "off"}, l)
	if err := c.setLinesOnOpen(); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(l.dtr, l.rts) != "[true] [false]" {
		t.Errorf("lines set on open: DTR %v RTS %v", l.dtr, l.rts)
	}
	if b, _ := drv.FromValue(read(t, c, item(1, "modem:dtr", pb.WireType_BOOL))[0]); b != true {
		t.Errorf("DTR set on open reads %v", b)
	}
	keep := &fakeLines{}
	if err := modemRig(t, Config{SerialPort: "x", DTROnOpen: "keep"}, keep).setLinesOnOpen(); err != nil || keep.dtr != nil || keep.rts != nil {
		t.Errorf("keep: %v DTR %v RTS %v", err, keep.dtr, keep.rts)
	}
}

func TestModemAddressAndWireType(t *testing.T) {
	for _, a := range []string{"modem:dtr", "modem:rts", "modem:cts", "modem:dsr", "modem:ri", "modem:dcd"} {
		if _, err := check(item(1, a, pb.WireType_BOOL)); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
	for _, a := range []string{"modem:", "modem:DTR", "modem:tx", "modem:dtr|line"} {
		if _, err := check(item(1, a, pb.WireType_BOOL)); err == nil {
			t.Errorf("%s accepted", a)
		}
	}
	if _, err := check(item(1, "modem:cts", pb.WireType_FLOAT64)); err == nil || !strings.Contains(err.Error(), "read as bool") {
		t.Errorf("a modem line as a number: %v", err)
	}
}
