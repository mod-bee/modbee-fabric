// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/cia402"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/master"
	"github.com/otfabric/go-canopen/store"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// readNode is a node's identity (0x1000, 0x1018), its NMT state as its heartbeat last said, and its last boot
// procedure's result: as json, or the identity as a string.
func (c *conn) readNode(ctx context.Context, p point) (any, error) {
	id, err := c.m.Identity(ctx, canopen.NodeID(p.node))
	if err != nil {
		return nil, err
	}
	if p.wire == pb.WireType_STRING {
		return id.String(), nil
	}
	dt, err := c.upload(ctx, p.node, p.node, 0x1000, 0)
	if err != nil {
		return nil, err
	}
	state := states[uint8(c.m.State(canopen.NodeID(p.node)))]
	c.mu.Lock()
	boot := c.booted[p.node]
	c.mu.Unlock()
	out := map[string]any{"node": p.node, "deviceType": uint32(0), "vendorId": id.VendorID, "productCode": id.ProductCode,
		"revision": id.Revision, "serialNumber": id.SerialNumber, "state": state}
	if len(dt) >= 4 {
		out["deviceType"] = binary.LittleEndian.Uint32(dt)
	}
	if boot != "" {
		out["boot"] = boot
	}
	return out, nil
}

// storeGroups are the parameter groups of STORE and RESTORE (0x1010, 0x1011).
var storeGroups = map[string]uint8{"": store.All, "_COMMUNICATION": store.Communication, "_APPLICATION": store.Application, "_MANUFACTURER": store.Manufacturer}

// writeNode runs a command on a node: STORE or RESTORE (its parameters, or a group of them: STORE_COMMUNICATION,
// _APPLICATION, _MANUFACTURER), CONFIGURE (the DCF's values written to it), BOOT (its boot procedure now: check,
// configure from the DCF when there is one for it, start).
func (c *conn) writeNode(ctx context.Context, p point, x any) error {
	s, _ := x.(string)
	cmd := strings.ToUpper(strings.TrimSpace(s))
	id := canopen.NodeID(p.node)
	for _, op := range []string{"STORE", "RESTORE"} {
		if g, ok := storeGroups[strings.TrimPrefix(cmd, op)]; ok && strings.HasPrefix(cmd, op) {
			if op == "STORE" {
				return c.m.StoreParameters(ctx, id, g)
			}
			return c.m.RestoreDefaults(ctx, id, g)
		}
	}
	switch cmd {
	case "CONFIGURE":
		if !c.described(p.node) {
			return fmt.Errorf("no DCF describes node %d: paste it into the connection (and name the node)", p.node)
		}
		return c.m.ConfigureFromDCF(ctx, id, c.eds)
	case "BOOT":
		cfg := master.BootConfig{Timeout: 4 * c.timeout}
		if c.described(p.node) {
			entries, err := master.DCFEntries(c.eds, id)
			if err != nil {
				return err
			}
			cfg.Entries = entries
		}
		return c.m.Boot(ctx, id, cfg)
	}
	return fmt.Errorf("a node is written STORE, RESTORE (or _COMMUNICATION, _APPLICATION, _MANUFACTURER), CONFIGURE or BOOT, not %v", x)
}

// described says whether the connection's EDS or DCF describes a node.
func (c *conn) described(node int) bool {
	return c.eds != nil && (c.edsNodes == nil || c.edsNodes[node])
}

// downloadProgram replaces a node's program (CiA 302-3: stop, clear, the image to 0x1F50 by block transfer, flash,
// start). The node must be pre-operational.
func (c *conn) downloadProgram(ctx context.Context, p point, x any) error {
	data, ok := x.([]byte)
	if list, isList := x.([]any); isList {
		var err error
		if data, err = byteList(list); err != nil {
			return err
		}
		ok = true
	}
	if !ok || len(data) == 0 {
		return errors.New("a program is written as its image's bytes")
	}
	return c.m.DownloadProgram(ctx, canopen.NodeID(p.node), data, master.ProgramOptions{Program: uint8(p.program)})
}

// drive is the CiA 402 controller of a node.
func (c *conn) drive(node int) *cia402.Controller {
	return c.m.Drive(canopen.NodeID(node), &cia402.ControllerOptions{Timeout: c.timeout})
}

// The drive objects read over SDO for the values the controller does not read itself.
const (
	indexControlword    = 0x6040
	indexVelocityActual = 0x606C
	indexTorqueActual   = 0x6077
	indexHomingMethod   = 0x6098
	controlwordHaltBit  = 8
)

// driveStates are the CiA 402 states by the names a DRIVE:n:STATE point reads.
var driveStates = map[uint8]string{
	uint8(cia402.Unknown): "UNKNOWN", uint8(cia402.NotReadyToSwitchOn): "NOT_READY_TO_SWITCH_ON",
	uint8(cia402.SwitchOnDisabled): "SWITCH_ON_DISABLED", uint8(cia402.ReadyToSwitchOn): "READY_TO_SWITCH_ON",
	uint8(cia402.SwitchedOn): "SWITCHED_ON", uint8(cia402.OperationEnabled): "OPERATION_ENABLED",
	uint8(cia402.QuickStopActive): "QUICK_STOP_ACTIVE", uint8(cia402.FaultReactionActive): "FAULT_REACTION_ACTIVE",
	uint8(cia402.Fault): "FAULT",
}

// readDrive reads a drive's value: STATE (from the statusword), MODE (the mode displayed), POSITION, VELOCITY and
// TORQUE (actual values), FAULT (the error code 0x603F), HOME (the homing method), HALT (the controlword's halt bit).
func (c *conn) readDrive(ctx context.Context, p point) (any, error) {
	d := c.drive(p.node)
	signed := func(index, size int) (any, error) {
		b, err := c.upload(ctx, p.node, p.node, index, 0)
		if err != nil {
			return nil, err
		}
		if len(b) < size {
			return nil, errors.New("the drive's answer is too short")
		}
		return scalarValue(p.wire, canopen.DecodeInt(b[:size]))
	}
	switch p.what {
	case "STATE":
		s, err := d.State(ctx)
		if err != nil {
			return nil, err
		}
		name := driveStates[uint8(s)]
		return codeValue(p.wire, uint64(s), name, map[string]any{"state": name, "code": uint8(s)}), nil
	case "MODE":
		m, err := d.Mode(ctx)
		if err != nil {
			return nil, err
		}
		if p.wire == pb.WireType_STRING {
			return m.String(), nil
		}
		if p.wire == pb.WireType_JSON {
			return map[string]any{"mode": m.String(), "code": int8(m)}, nil
		}
		return scalarValue(p.wire, int64(m))
	case "POSITION":
		pos, err := d.Position(ctx)
		if err != nil {
			return nil, err
		}
		return scalarValue(p.wire, int64(pos))
	case "VELOCITY":
		return signed(indexVelocityActual, 4)
	case "TORQUE":
		return signed(indexTorqueActual, 2)
	case "HOME":
		return signed(indexHomingMethod, 1)
	case "FAULT":
		code, err := d.FaultCode(ctx)
		if err != nil {
			return nil, err
		}
		return scalarValue(p.wire, uint64(code))
	}
	b, err := c.upload(ctx, p.node, p.node, indexControlword, 0) // HALT
	if err != nil {
		return nil, err
	}
	if len(b) < 2 {
		return nil, errors.New("the drive's answer is too short")
	}
	return binary.LittleEndian.Uint16(b)&(1<<controlwordHaltBit) != 0, nil
}

// whole is a written number as an integer within [lo, hi].
func whole(x any, lo, hi float64) (int64, error) {
	var f float64
	switch v := x.(type) {
	case float64:
		f = v
	case int64:
		f = float64(v)
	case uint64:
		f = float64(v)
	default:
		return 0, fmt.Errorf("%v is not a number", x)
	}
	if f != math.Trunc(f) || f < lo || f > hi {
		return 0, fmt.Errorf("%v is not a whole number from %.0f to %.0f", x, lo, hi)
	}
	return int64(f), nil
}

// writeDrive drives a node: its state takes a command (enable, disable, shutdown, disable operation, quick stop, fault
// reset), its mode a mode of operation (by name or code), its position a target (a profile position move), velocity
// and torque a target, homing a homing method (homing runs until done), halt true or false.
func (c *conn) writeDrive(ctx context.Context, p point, x any) error {
	d := c.drive(p.node)
	switch p.what {
	case "STATE":
		s, _ := x.(string)
		do := map[string]func(context.Context) error{"ENABLE": d.Enable, "DISABLE": d.Disable, "SHUTDOWN": d.Shutdown,
			"DISABLE_OPERATION": d.DisableOperation, "QUICK_STOP": d.QuickStop, "FAULT_RESET": d.FaultReset}[strings.ToUpper(strings.TrimSpace(s))]
		if do == nil {
			return fmt.Errorf("a drive is written ENABLE, DISABLE, SHUTDOWN, DISABLE_OPERATION, QUICK_STOP or FAULT_RESET, not %v", x)
		}
		return do(ctx)
	case "MODE":
		if s, ok := x.(string); ok {
			for m := cia402.Mode(-128); ; m++ {
				if strings.EqualFold(m.String(), strings.TrimSpace(s)) {
					return d.SetMode(ctx, m)
				}
				if m == 127 {
					return fmt.Errorf("%q is not a CiA 402 mode (PP, VL, PV, PT, HM, IP, CSP, CSV, CST)", s)
				}
			}
		}
		n, err := whole(x, -128, 127)
		if err != nil {
			return err
		}
		return d.SetMode(ctx, cia402.Mode(n))
	case "POSITION":
		n, err := whole(x, math.MinInt32, math.MaxInt32)
		if err != nil {
			return err
		}
		return d.MoveTo(ctx, int32(n), &cia402.MoveOptions{Immediate: true})
	case "VELOCITY":
		n, err := whole(x, math.MinInt32, math.MaxInt32)
		if err != nil {
			return err
		}
		return d.SetVelocity(ctx, int32(n))
	case "TORQUE":
		n, err := whole(x, math.MinInt16, math.MaxInt16)
		if err != nil {
			return err
		}
		return d.SetTorque(ctx, int16(n))
	case "HOME":
		n, err := whole(x, -128, 127)
		if err != nil {
			return err
		}
		return d.Home(ctx, int8(n), 0)
	case "HALT":
		on, ok := x.(bool)
		if !ok {
			return errors.New("HALT is true or false")
		}
		return d.Halt(ctx, on)
	}
	return errReadOnly // FAULT
}

// lssSwitchDelay is how long devices wait, and stay silent after, when told to activate a new bit timing.
const lssSwitchDelay = 200 * time.Millisecond

// readLSS reads by layer setting services: a device's node-ID (by its LSS address), the unconfigured devices (a
// Fastscan: json [{vendorId, productCode, revisionNumber, serialNumber}] or how many), or the node-IDs ASSIGN gave.
func (c *conn) readLSS(ctx context.Context, p point) (any, error) {
	c.lssMu.Lock()
	defer c.lssMu.Unlock()
	l := c.m.LSS()
	switch {
	case p.lssAddress != nil && p.what == "NODE_ID":
		var id canopen.NodeID
		err := l.Configure(ctx, *p.lssAddress, func(ctx context.Context) error {
			var err error
			id, err = l.InquireNodeID(ctx)
			return err
		})
		if err != nil {
			return nil, err
		}
		return scalarValue(p.wire, uint64(id))
	case p.what == "UNCONFIGURED":
		found, err := l.Fastscan(ctx, lss.FastscanOptions{})
		if err != nil {
			return nil, err
		}
		if p.wire == pb.WireType_JSON {
			return found, nil
		}
		return scalarValue(p.wire, uint64(len(found)))
	case p.what == "ASSIGN":
		c.mu.Lock()
		got := c.assigned
		c.mu.Unlock()
		if p.wire == pb.WireType_JSON {
			if got == nil {
				got = []lss.Assignment{}
			}
			return got, nil
		}
		return scalarValue(p.wire, uint64(len(got)))
	}
	return nil, errWriteOnly // a bit timing is set, not inquired
}

// writeLSS configures by layer setting services: a device's node-ID or bit timing (kbit/s: 1000, 800, 500, 250,
// 125, 50, 20, 10, or 0 for automatic), stored in it; ASSIGN gives every unconfigured device a node-ID from the one
// written up (stored); BIT_TIMING sets every device's, stores it and activates it (the gateway's interface is then set
// to the same bitrate by its operating system).
func (c *conn) writeLSS(ctx context.Context, p point, x any) error {
	c.lssMu.Lock()
	defer c.lssMu.Unlock()
	l := c.m.LSS()
	bitTiming := func() (lss.BitTiming, error) {
		n, err := whole(x, 0, 1000)
		if err != nil {
			return 0, err
		}
		b, ok := lss.BitTimingFor(int(n))
		if !ok {
			return 0, fmt.Errorf("%d kbit/s is not in CiA 301's table (1000, 800, 500, 250, 125, 50, 20, 10, 0 automatic)", n)
		}
		return b, nil
	}
	switch {
	case p.lssAddress != nil && p.what == "NODE_ID":
		n, err := whole(x, 1, 127)
		if err != nil {
			return err
		}
		return l.Configure(ctx, *p.lssAddress, func(ctx context.Context) error {
			if err := l.SetNodeID(ctx, canopen.NodeID(n)); err != nil {
				return err
			}
			return l.Store(ctx)
		})
	case p.lssAddress != nil: // BIT_TIMING
		b, err := bitTiming()
		if err != nil {
			return err
		}
		return l.Configure(ctx, *p.lssAddress, func(ctx context.Context) error {
			if err := l.SetBitTiming(ctx, b); err != nil {
				return err
			}
			return l.Store(ctx)
		})
	case p.what == "ASSIGN":
		n, err := whole(x, 1, 127)
		if err != nil {
			return err
		}
		got, err := l.AssignAll(ctx, canopen.NodeID(n), lss.AssignStore())
		c.mu.Lock()
		c.assigned = got
		c.mu.Unlock()
		return err
	case p.what == "BIT_TIMING":
		b, err := bitTiming()
		if err != nil {
			return err
		}
		if err := l.SwitchStateGlobal(ctx, lss.Configuration); err != nil {
			return err
		}
		err = l.SetBitTiming(ctx, b)
		if err == nil {
			err = l.Store(ctx)
		}
		if err == nil {
			return l.ActivateBitTiming(ctx, lssSwitchDelay)
		}
		_ = l.SwitchStateGlobal(context.WithoutCancel(ctx), lss.Waiting)
		return err
	}
	return errReadOnly // UNCONFIGURED
}
