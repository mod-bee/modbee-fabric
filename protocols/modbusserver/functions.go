// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"encoding/binary"
	"sync/atomic"

	gomodbus "github.com/otfabric/go-modbus"
)

// Identity is what the server says of itself: Read Device Identification (function 43/14, the basic and regular
// objects) and Report Server ID (function 17, the product name and the run indicator).
type Identity struct {
	VendorName  string `json:"vendorName"`
	ProductCode string `json:"productCode"`
	Revision    string `json:"revision"`
	VendorURL   string `json:"vendorUrl"`
	ProductName string `json:"productName"`
	ModelName   string `json:"modelName"`
	AppName     string `json:"userApplicationName"`
}

// counters are the diagnostics counters (function 8) since the server started or a client cleared them.
type counters struct {
	messages   atomic.Uint64 // every request it read (bus message count)
	exceptions atomic.Uint64 // the requests answered with an exception
	served     atomic.Uint64 // the requests for a unit id it answers (server message count)
	events     atomic.Uint64 // the requests that completed (comm event counter, function 11)
}

func (c *counters) clear() {
	c.messages.Store(0)
	c.exceptions.Store(0)
	c.served.Store(0)
	c.events.Store(0)
}

func word(n uint64) []byte { return binary.BigEndian.AppendUint16(nil, uint16(min(n, 0xFFFF))) }

// HandleDiagnostics (function 8): Return Query Data echoes its data; the counters are this server's; Clear Counters
// clears them. Restart Communications, Listen Only Mode and the serial-line sub-functions have nothing to act on over
// TCP: they are refused with illegal function, as the specification has a device do for what it does not support.
func (h *handler) HandleDiagnostics(_ context.Context, req *gomodbus.DiagnosticsRequest) ([]byte, error) {
	if _, err := h.begin(req.ClientAddr, req.UnitID); err != nil {
		return nil, err
	}
	c := &(*Server)(h).count
	switch req.SubFunction {
	case gomodbus.DiagReturnQueryData:
		return req.Data, nil
	case gomodbus.DiagReturnDiagnosticRegister:
		return word(0), nil
	case gomodbus.DiagClearCountersAndDiagnosticReg:
		c.clear()
		return req.Data, nil
	case gomodbus.DiagReturnBusMessageCount:
		return word(c.messages.Load()), nil
	case gomodbus.DiagReturnBusExceptionErrorCount:
		return word(c.exceptions.Load()), nil
	case gomodbus.DiagReturnServerMessageCount:
		return word(c.served.Load()), nil
	case gomodbus.DiagReturnBusCommunicationErrorCount, gomodbus.DiagReturnServerNoResponseCount, gomodbus.DiagReturnServerNAKCount,
		gomodbus.DiagReturnServerBusyCount, gomodbus.DiagReturnBusCharacterOverrunCount:
		// No CRC errors, no unanswered requests, no NAK or busy answers and no overruns over TCP: always 0.
		return word(0), nil
	}
	return nil, gomodbus.ErrIllegalFunction
}

// HandleExceptionStatus (function 7): no exception status outputs: 0.
func (h *handler) HandleExceptionStatus(_ context.Context, req *gomodbus.ExceptionStatusRequest) (uint8, error) {
	if _, err := h.begin(req.ClientAddr, req.UnitID); err != nil {
		return 0, err
	}
	return 0, nil
}

// HandleCommEventCounter (function 11): the requests that completed, and never busy.
func (h *handler) HandleCommEventCounter(_ context.Context, req *gomodbus.CommEventCounterRequest) (*gomodbus.CommEventCounterResponse, error) {
	if _, err := h.begin(req.ClientAddr, req.UnitID); err != nil {
		return nil, err
	}
	c := &(*Server)(h).count
	return &gomodbus.CommEventCounterResponse{EventCount: uint16(min(c.events.Load(), 0xFFFF))}, nil
}

// HandleCommEventLog (function 12): the counters; no event bytes (the serial-line events do not occur over TCP).
func (h *handler) HandleCommEventLog(_ context.Context, req *gomodbus.CommEventLogRequest) (*gomodbus.CommEventLogResponse, error) {
	if _, err := h.begin(req.ClientAddr, req.UnitID); err != nil {
		return nil, err
	}
	c := &(*Server)(h).count
	return &gomodbus.CommEventLogResponse{EventCount: uint16(min(c.events.Load(), 0xFFFF)), MessageCount: uint16(min(c.messages.Load(), 0xFFFF)), Events: []byte{}}, nil
}

// HandleReportServerID (function 17): the product name, then the run indicator (0xFF: running).
func (h *handler) HandleReportServerID(_ context.Context, req *gomodbus.ReportServerIDRequest) ([]byte, error) {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	id := []byte(cfg.identity.ProductName)
	if len(id) > 200 {
		id = id[:200]
	}
	return append(id, 0xFF), nil
}

// HandleDeviceIdentification (function 43/14): the basic objects (vendor, product code, revision) and the regular
// ones that are set (vendor URL, product name, model name, user application name).
func (h *handler) HandleDeviceIdentification(_ context.Context, req *gomodbus.DeviceIdentificationRequest) (*gomodbus.DeviceIdentificationResponse, error) {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	id := cfg.identity
	objs := []gomodbus.DeviceIdentificationObject{
		{ID: 0x00, Name: "VendorName", Value: id.VendorName},
		{ID: 0x01, Name: "ProductCode", Value: id.ProductCode},
		{ID: 0x02, Name: "MajorMinorRevision", Value: id.Revision},
	}
	for i, v := range []string{id.VendorURL, id.ProductName, id.ModelName, id.AppName} {
		if v != "" {
			objs = append(objs, gomodbus.DeviceIdentificationObject{ID: gomodbus.DeviceIDObjectID(0x03 + i), Value: v})
		}
	}
	return &gomodbus.DeviceIdentificationResponse{Objects: objs}, nil
}

// HandleMaskWrite (function 22): the holding register's value (a one-register point: bool, int16, uint16) ANDed and
// ORed as the specification has it, written through core's write path like any write.
func (h *handler) HandleMaskWrite(ctx context.Context, req *gomodbus.MaskWriteRequest) error {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return err
	}
	s := (*Server)(h)
	sl, ok := cfg.tables[HoldingReg][int(req.Addr)]
	if !ok || !sl.p.Writable || sl.p.span() != 1 {
		return exErr(ExIllegalAddress)
	}
	v, ex := s.value(sl.p)
	if ex != 0 {
		return exErr(ex)
	}
	regs, err := encode(sl.p, v)
	if err != nil {
		s.Fail("answered 0x04 for %s: %v", sl.p.Path, err)
		return exErr(ExDeviceFailure)
	}
	next := (regs[0] & req.AndMask) | (req.OrMask &^ req.AndMask)
	return exErr(s.writeRegs(ctx, cfg, int(req.Addr), []uint16{next}, hostOf(req.ClientAddr)))
}
