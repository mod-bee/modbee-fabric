// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
)

// device is a Modbus device for the tests: go-modbus's own server with every function it serves — the four tables,
// a FIFO queue, files, identification, exception status, diagnostics, event counter and log, server id, mask write
// and read/write — for units 1 to 3 (another unit is behind a gateway that gets no answer). It notes each request.
type device struct {
	mu      sync.Mutex
	coils   [2000]bool
	inputs  [2000]bool
	holding [10000]uint16
	input   [10000]uint16
	files   map[[2]uint16]uint16
	reqs    []string
	diagReg uint16
	listen  bool
	cleared int
	conns   int
	// stall: how many requests to come the device leaves unanswered past a client's timeout.
	stall int
	// slow: how long the device takes over each answer.
	slow time.Duration
	// noMask: it has no Mask Write Register; muteMask: nor does it answer one.
	noMask, muteMask bool
}

func (d *device) note(u uint8, fc gomodbus.FunctionCode, f string, a ...any) error {
	d.mu.Lock()
	d.reqs = append(d.reqs, fmt.Sprintf("u%d fc%d ", u, fc)+fmt.Sprintf(f, a...))
	stall := d.stall > 0
	if stall {
		d.stall--
	}
	slow := d.slow
	d.mu.Unlock()
	if stall {
		time.Sleep(time.Second)
	}
	time.Sleep(slow)
	if u == 0 || u > 3 {
		return gomodbus.ErrGWTargetFailedToRespond
	}
	return nil
}

// requests: what the device was asked since the last call.
func (d *device) requests() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.reqs
	d.reqs = nil
	return r
}

func (d *device) HandleCoils(_ context.Context, r *gomodbus.CoilsRequest) ([]bool, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "%d+%d", r.Addr, r.Quantity); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.IsWrite {
		copy(d.coils[r.Addr:], r.Args)
		return nil, nil
	}
	return append([]bool{}, d.coils[r.Addr:r.Addr+r.Quantity]...), nil
}

func (d *device) HandleDiscreteInputs(_ context.Context, r *gomodbus.DiscreteInputsRequest) ([]bool, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "%d+%d", r.Addr, r.Quantity); err != nil {
		return nil, err
	}
	return append([]bool{}, d.inputs[r.Addr:r.Addr+r.Quantity]...), nil
}

func (d *device) HandleHoldingRegisters(_ context.Context, r *gomodbus.HoldingRegistersRequest) ([]uint16, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "%d+%d", r.Addr, r.Quantity); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.IsWrite {
		copy(d.holding[r.Addr:], r.Args)
		return nil, nil
	}
	if int(r.Addr)+int(r.Quantity) > 9000 {
		return nil, gomodbus.ErrIllegalDataAddress
	}
	return append([]uint16{}, d.holding[r.Addr:r.Addr+r.Quantity]...), nil
}

func (d *device) HandleInputRegisters(_ context.Context, r *gomodbus.InputRegistersRequest) ([]uint16, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "%d+%d", r.Addr, r.Quantity); err != nil {
		return nil, err
	}
	return append([]uint16{}, d.input[r.Addr:r.Addr+r.Quantity]...), nil
}

func (d *device) HandleMaskWrite(_ context.Context, r *gomodbus.MaskWriteRequest) error {
	if err := d.note(r.UnitID, r.FunctionCode, "%d &%04x |%04x", r.Addr, r.AndMask, r.OrMask); err != nil {
		return err
	}
	if d.muteMask {
		time.Sleep(time.Second)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.noMask || d.muteMask {
		return gomodbus.ErrIllegalFunction
	}
	d.holding[r.Addr] = d.holding[r.Addr]&r.AndMask | r.OrMask&^r.AndMask
	return nil
}

func (d *device) HandleReadWriteRegisters(_ context.Context, r *gomodbus.ReadWriteRegistersRequest) ([]uint16, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "w%d+%d r%d+%d", r.WriteAddr, len(r.WriteValues), r.ReadAddr, r.ReadQty); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(d.holding[r.WriteAddr:], r.WriteValues)
	return append([]uint16{}, d.holding[r.ReadAddr:r.ReadAddr+r.ReadQty]...), nil
}

func (d *device) HandleReadFIFOQueue(_ context.Context, r *gomodbus.FIFOQueueRequest) ([]uint16, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "%d", r.Addr); err != nil {
		return nil, err
	}
	if r.Addr != 99 {
		return nil, gomodbus.ErrIllegalDataAddress
	}
	return []uint16{7, 8, 9}, nil
}

func (d *device) HandleReadFileRecords(_ context.Context, r *gomodbus.ReadFileRecordsRequest) ([][]uint16, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "%d sub-requests", len(r.Requests)); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out [][]uint16
	for _, q := range r.Requests {
		rec := make([]uint16, q.RecordLength)
		for i := range rec {
			rec[i] = d.files[[2]uint16{q.FileNumber, q.RecordNumber + uint16(i)}]
		}
		out = append(out, rec)
	}
	return out, nil
}

func (d *device) HandleWriteFileRecords(_ context.Context, r *gomodbus.WriteFileRecordsRequest) error {
	if err := d.note(r.UnitID, r.FunctionCode, "%d records", len(r.Records)); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, rec := range r.Records {
		for i, v := range rec.Data {
			d.files[[2]uint16{rec.FileNumber, rec.RecordNumber + uint16(i)}] = v
		}
	}
	return nil
}

func (d *device) HandleDeviceIdentification(_ context.Context, r *gomodbus.DeviceIdentificationRequest) (*gomodbus.DeviceIdentificationResponse, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "category %d", r.Category); err != nil {
		return nil, err
	}
	objs := []gomodbus.DeviceIdentificationObject{{ID: 0, Value: "ModBee"}, {ID: 1, Value: "SIM-1"}, {ID: 2, Value: "v1.2"}}
	if r.Category != gomodbus.DeviceIDBasic {
		objs = append(objs, gomodbus.DeviceIdentificationObject{ID: 4, Value: "Test device"}, gomodbus.DeviceIdentificationObject{ID: 0x80, Value: "serial 42"})
	}
	return &gomodbus.DeviceIdentificationResponse{ConformityLevel: 0x83, Objects: objs}, nil
}

func (d *device) HandleExceptionStatus(_ context.Context, r *gomodbus.ExceptionStatusRequest) (uint8, error) {
	if err := d.note(r.UnitID, r.FunctionCode, ""); err != nil {
		return 0, err
	}
	return 0b1010_0101, nil
}

func (d *device) HandleDiagnostics(_ context.Context, r *gomodbus.DiagnosticsRequest) ([]byte, error) {
	if err := d.note(r.UnitID, r.FunctionCode, "sub %d data % x", r.SubFunction, r.Data); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch r.SubFunction {
	case gomodbus.DiagReturnQueryData, gomodbus.DiagRestartCommunications, gomodbus.DiagChangeASCIIInputDelimiter:
		return r.Data, nil
	case gomodbus.DiagReturnDiagnosticRegister:
		return []byte{byte(d.diagReg >> 8), byte(d.diagReg)}, nil
	case gomodbus.DiagForceListenOnlyMode:
		d.listen = true
		return r.Data, nil
	case gomodbus.DiagClearCountersAndDiagnosticReg, gomodbus.DiagClearOverrunCounterAndFlag:
		d.cleared++
		return r.Data, nil
	}
	return []byte{0, byte(r.SubFunction)}, nil // each counter is its sub-function's number
}

func (d *device) HandleCommEventCounter(_ context.Context, r *gomodbus.CommEventCounterRequest) (*gomodbus.CommEventCounterResponse, error) {
	if err := d.note(r.UnitID, r.FunctionCode, ""); err != nil {
		return nil, err
	}
	return &gomodbus.CommEventCounterResponse{Status: 0xFFFF, EventCount: 12}, nil
}

func (d *device) HandleCommEventLog(_ context.Context, r *gomodbus.CommEventLogRequest) (*gomodbus.CommEventLogResponse, error) {
	if err := d.note(r.UnitID, r.FunctionCode, ""); err != nil {
		return nil, err
	}
	return &gomodbus.CommEventLogResponse{EventCount: 12, MessageCount: 30, Events: []byte{0x20, 0x00}}, nil
}

func (d *device) HandleReportServerID(_ context.Context, r *gomodbus.ReportServerIDRequest) ([]byte, error) {
	if err := d.note(r.UnitID, r.FunctionCode, ""); err != nil {
		return nil, err
	}
	return []byte("PUMP-7\x00\xff"), nil
}

// serve starts the device on a free local port (url's scheme: tcp or tcp+tls) and stops it with the test.
func serve(t testing.TB, scheme string, cert *tls.Certificate, clients *x509.CertPool) (*device, string) {
	t.Helper()
	d := &device{files: map[[2]uint16]uint16{}}
	s, err := gomodbus.NewServer(&gomodbus.ServerConfig{
		URL: scheme + "://127.0.0.1:0", Timeout: 5 * time.Second, MaxClients: 64, TLSServerCert: cert, TLSClientCAs: clients,
		AllowClient: gomodbus.ClientFilterFunc(func(net.Addr) bool {
			d.mu.Lock()
			d.conns++
			d.mu.Unlock()
			return true
		}),
	}, d)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop() })
	return d, s.Addr().String()
}
