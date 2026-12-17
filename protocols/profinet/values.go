// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-profinet/pnio"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

var stringTypes = map[string]bool{"VisibleString": true, "61131_STRING": true, "UnicodeString8": true}

// decode reads bytes as an item's wire type. A data item's natural type is its own; a wire type of another size is
// read from its first bytes. Text is the data item's string (a string type) or the bytes in hex.
func decode(it *pb.Item, b []byte, dataType string) (any, error) {
	w := it.GetWireType()
	switch w {
	case pb.WireType_BYTES:
		return append([]byte(nil), b...), nil
	case pb.WireType_STRING:
		if stringTypes[dataType] {
			return strings.TrimRight(string(b), "\x00 "), nil
		}
		return hex.EncodeToString(b), nil
	case pb.WireType_JSON:
		return nil, errors.New("PROFINET data is not read as json")
	}
	n := drv.Size(w)
	if n == 0 || n > len(b) {
		return nil, fmt.Errorf("%d bytes do not hold a %s", len(b), strings.ToLower(w.String()))
	}
	return drv.DecodeBE(w, b[:n])
}

// encode writes a value as an item's wire type into n bytes (n: the data item's size, 0: the wire type's own).
func encode(it *pb.Item, v any, n int, dataType string) ([]byte, error) {
	w := it.GetWireType()
	switch w {
	case pb.WireType_BYTES:
		b, err := bytesOf(v)
		if err != nil {
			return nil, err
		}
		return fit(b, n)
	case pb.WireType_STRING:
		s := fmt.Sprint(v)
		if stringTypes[dataType] {
			return fit([]byte(s), n)
		}
		b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
		if err != nil {
			return nil, fmt.Errorf("%q is not hex: %w", s, err)
		}
		return fit(b, n)
	}
	b, err := drv.EncodeBE(w, v)
	if err != nil {
		return nil, err
	}
	if n > 0 && len(b) > n {
		return nil, fmt.Errorf("a %s does not fit in %d bytes", strings.ToLower(w.String()), n)
	}
	return b, nil
}

// bytesOf is a bytes point's value: bytes, hex text, or a list of numbers 0 to 255.
func bytesOf(v any) ([]byte, error) {
	switch x := v.(type) {
	case []byte:
		return x, nil
	case string:
		b, err := hex.DecodeString(strings.ReplaceAll(x, " ", ""))
		if err != nil {
			return nil, fmt.Errorf("%q is not hex: %w", x, err)
		}
		return b, nil
	case []any:
		b := make([]byte, len(x))
		for i, e := range x {
			n, ok := e.(float64)
			if !ok || n < 0 || n > 255 || n != float64(int(n)) {
				return nil, fmt.Errorf("byte %d (%v) is not 0 to 255", i, e)
			}
			b[i] = byte(n)
		}
		return b, nil
	}
	return nil, errors.New("a bytes point takes bytes, hex text or a list of numbers 0 to 255")
}

// fit pads text or bytes to n (0: as they are); longer is refused.
func fit(b []byte, n int) ([]byte, error) {
	if n == 0 {
		return b, nil
	}
	if len(b) > n {
		return nil, fmt.Errorf("%d bytes do not fit in %d", len(b), n)
	}
	return append(b, make([]byte, n-len(b))...), nil
}

// The I&M records (IEC 61158-6-10): indexes 0xAFF0 … 0xAFF4.
func imIndex(n int) uint16 { return 0xAFF0 + uint16(n) }

// imOf decodes an I&M record read as a block into its fields.
func imOf(n int, data []byte) (map[string]any, error) {
	blk, _, err := pnio.ReadBlock(data)
	if err != nil {
		return nil, fmt.Errorf("I&M%d: %w", n, err)
	}
	switch n {
	case 0:
		m, err := pnio.DecodeIM0(blk)
		if err != nil {
			return nil, err
		}
		return map[string]any{"vendorId": uint64(m.VendorID), "orderId": strings.TrimSpace(m.OrderID), "serialNumber": strings.TrimSpace(m.SerialNumber),
			"hardwareRevision": uint64(m.HardwareRevision), "softwareRevision": m.SoftwareRevision.String(), "revisionCounter": uint64(m.RevisionCounter),
			"profileId": uint64(m.ProfileID), "profileType": uint64(m.ProfileType), "version": fmt.Sprintf("%d.%d", m.VersionMajor, m.VersionMinor),
			"supported": uint64(m.Supported)}, nil
	case 1:
		m, err := pnio.DecodeIM1(blk)
		if err != nil {
			return nil, err
		}
		return map[string]any{"tagFunction": strings.TrimSpace(m.TagFunction), "tagLocation": strings.TrimSpace(m.TagLocation)}, nil
	case 2:
		m, err := pnio.DecodeIM2(blk)
		if err != nil {
			return nil, err
		}
		return map[string]any{"date": strings.TrimSpace(m.Date)}, nil
	case 3:
		m, err := pnio.DecodeIM3(blk)
		if err != nil {
			return nil, err
		}
		return map[string]any{"descriptor": strings.TrimSpace(m.Descriptor)}, nil
	}
	m, err := pnio.DecodeIM4(blk)
	if err != nil {
		return nil, err
	}
	return map[string]any{"signature": append([]byte(nil), m.Signature[:]...)}, nil
}

// imWith is an I&M1–4 record (as read) with one field changed, encoded to be written.
func imWith(n int, data []byte, field string, v any) ([]byte, error) {
	blk, _, err := pnio.ReadBlock(data)
	if err != nil {
		return nil, fmt.Errorf("I&M%d: %w", n, err)
	}
	text := fmt.Sprint(v)
	switch n {
	case 1:
		m, err := pnio.DecodeIM1(blk)
		if err != nil {
			return nil, err
		}
		if field == "tagFunction" {
			m.TagFunction = text
		} else {
			m.TagLocation = text
		}
		return m.Append(nil), nil
	case 2:
		if _, err := time.Parse("2006-01-02 15:04", text); err != nil {
			return nil, fmt.Errorf("the installation date %q is not YYYY-MM-DD HH:MM", text)
		}
		m := pnio.IM2{Date: text}
		return m.Append(nil), nil
	case 3:
		m := pnio.IM3{Descriptor: text}
		return m.Append(nil), nil
	case 4:
		var m pnio.IM4
		b, err := bytesOf(v)
		if err != nil {
			return nil, fmt.Errorf("the signature: %w", err)
		}
		if len(b) > len(m.Signature) {
			return nil, fmt.Errorf("the signature is at most %d bytes", len(m.Signature))
		}
		copy(m.Signature[:], b)
		return m.Append(nil), nil
	}
	return nil, errors.New("I&M0 is read only")
}

// The channel error types IEC 61158-6-10 defines for every device (a device's own, from 0x0100, are its GSDML's).
var channelErrors = map[uint16]string{
	0x0001: "short circuit", 0x0002: "undervoltage", 0x0003: "overvoltage", 0x0004: "overload", 0x0005: "overtemperature",
	0x0006: "line break", 0x0007: "upper limit value exceeded", 0x0008: "lower limit value exceeded", 0x0009: "error",
	0x000A: "simulation active", 0x000F: "manufacturer specific diagnosis", 0x0010: "parameterization fault",
	0x0011: "power supply fault", 0x0012: "fuse blown", 0x0013: "communication fault", 0x0014: "ground fault",
	0x0015: "reference point lost", 0x0016: "process event lost", 0x0017: "threshold warning", 0x0018: "output disabled",
	0x0019: "functional safety event", 0x001A: "external fault", 0x001F: "temporary fault",
	0x8000: "data transmission impossible", 0x8001: "remote mismatch", 0x8002: "media redundancy mismatch",
	0x8003: "sync mismatch", 0x8004: "isochronous mode mismatch", 0x8005: "multicast CR mismatch", 0x8007: "fiber optic mismatch",
	0x8008: "network component function mismatch", 0x8009: "time mismatch", 0x800A: "dynamic frame packing function mismatch",
	0x800B: "media redundancy with planned duplication mismatch", 0x800C: "system redundancy mismatch", 0x800D: "multiple interface mismatch",
	0x8010: "power failure over single pair Ethernet",
}

// diagnosisOf is the device's diagnosis as a person reads it: one entry per channel diagnosis (submodule, channel,
// error), or per manufacturer block.
func diagnosisOf(ds []pnio.DiagnosisData, at *slotSub) []map[string]any {
	out := []map[string]any{}
	for _, d := range ds {
		if at != nil && (d.Slot != at.slot || d.Subslot != at.subslot) {
			continue
		}
		base := map[string]any{"api": d.API, "slot": d.Slot, "subslot": d.Subslot, "channel": d.ChannelNumber, "usi": d.USI}
		if len(d.Items) == 0 {
			e := copyMap(base)
			if len(d.Data) > 0 {
				e["data"] = hex.EncodeToString(d.Data)
			}
			out = append(out, e)
			continue
		}
		for _, it := range d.Items {
			e := copyMap(base)
			e["channel"] = it.ChannelNumber
			e["errorType"] = it.ErrorType
			if text, ok := channelErrors[it.ErrorType]; ok {
				e["error"] = text
			}
			if it.ExtErrorType != 0 || it.ExtAddValue != 0 {
				e["extErrorType"], e["extAddValue"] = it.ExtErrorType, it.ExtAddValue
			}
			if it.Qualifier != 0 {
				e["qualifier"] = it.Qualifier
			}
			e["appears"] = it.Appears()
			out = append(out, e)
		}
	}
	return out
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+4)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// alarmOf is an alarm as an event a person reads.
func alarmOf(a pnio.AlarmNotification, at time.Time) map[string]any {
	e := map[string]any{"type": a.Type.String(), "typeCode": uint16(a.Type), "api": a.API, "slot": a.Slot, "subslot": a.Subslot,
		"moduleIdent": a.ModuleIdentNumber, "submoduleIdent": a.SubmoduleIdentNumber, "priority": "low", "sequence": a.Sequence(),
		"time": at.UTC().Format(time.RFC3339Nano)}
	if a.High {
		e["priority"] = "high"
	}
	if a.HasItem {
		e["usi"] = a.USI
		if len(a.Data) > 0 {
			e["data"] = hex.EncodeToString(a.Data)
		}
		if a.USI == 0x8000 || a.USI == 0x8002 || a.USI == 0x8003 {
			if items, err := pnio.DecodeDiagnosisItems(a.USI, a.Data); err == nil {
				var ds []map[string]any
				for _, it := range items {
					d := map[string]any{"channel": it.ChannelNumber, "errorType": it.ErrorType, "appears": it.Appears()}
					if text, ok := channelErrors[it.ErrorType]; ok {
						d["error"] = text
					}
					ds = append(ds, d)
				}
				e["diagnosis"] = ds
			}
		}
	}
	return e
}
