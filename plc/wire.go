// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package plc runs the protocols of a ModBee PLC's project beside its Linux runtime (modbee-plc-fabric). The runtime
// starts the program with one end of a socket pair as fd 3, sends it the configuration (the project's protocol nodes,
// each variable they name numbered) and the variables that changed after each run of their task; the program writes
// values back into the program, reports its status and answers actions. Each protocol node runs as a Role registered
// under its protocol id. The wire is modbee-plc's ide/docs/spec/fabric.md.
package plc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Frame kinds.
const (
	KindConfig     byte = 1  // runtime -> program: JSON
	KindValues     byte = 2  // runtime -> program: u32 count, then per value u32 variable, u16 length, bytes
	KindWrites     byte = 3  // program -> runtime: the same layout
	KindStatus     byte = 4  // program -> runtime: JSON
	KindLog        byte = 5  // program -> runtime: a line of text
	KindHello      byte = 6  // program -> runtime: JSON {"version", "protocols"}
	KindAction     byte = 7  // runtime -> program: JSON {"id", "action"}
	KindActionDone byte = 8  // program -> runtime: JSON {"id", "ok", "why"}
	KindReset      byte = 9  // runtime -> program: u8 task; a cold start set every variable to its initial value (that task's copy comes next)
	KindState      byte = 10 // runtime -> program: u8 1 the PLC program runs (RUN), 0 it does not (STOP, a fault, none); after each configuration and on each change
)

// MaxFrame is the largest frame either side takes.
const MaxFrame = 64 << 20

// ReadFrame reads one frame: its kind and payload.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(h[:])
	if n == 0 || n > MaxFrame {
		return 0, nil, fmt.Errorf("a frame of %d octets", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, nil, err
	}
	return b[0], b[1:], nil
}

// AppendFrame appends one frame to b.
func AppendFrame(b []byte, kind byte, payload []byte) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(payload)+1))
	b = append(b, kind)
	return append(b, payload...)
}

// Raw is one variable's bytes as they cross the wire.
type Raw struct {
	V    int
	Data []byte
}

// DecodeValues reads a Values or Writes payload.
func DecodeValues(p []byte) ([]Raw, error) {
	if len(p) < 4 {
		return nil, errors.New("values: no count")
	}
	n := int(binary.LittleEndian.Uint32(p))
	at := 4
	out := make([]Raw, 0, min(n, len(p)/6))
	for i := 0; i < n; i++ {
		if at+6 > len(p) {
			return out, errors.New("values: cut short")
		}
		v := int(binary.LittleEndian.Uint32(p[at:]))
		l := int(binary.LittleEndian.Uint16(p[at+4:]))
		at += 6
		if at+l > len(p) {
			return out, errors.New("values: cut short")
		}
		out = append(out, Raw{V: v, Data: p[at : at+l]})
		at += l
	}
	return out, nil
}

// EncodeValues writes a Values or Writes payload.
func EncodeValues(vals []Raw) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(vals)))
	for _, r := range vals {
		b = binary.LittleEndian.AppendUint32(b, uint32(r.V))
		b = binary.LittleEndian.AppendUint16(b, uint16(len(r.Data)))
		b = append(b, r.Data...)
	}
	return b
}
