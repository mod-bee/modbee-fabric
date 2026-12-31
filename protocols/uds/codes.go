// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"errors"
	"fmt"
	"slices"
)

// The services a tester asks for here: ISO 14229-1's, and those of the emissions diagnostics every road vehicle has
// (ISO 15031-5, SAE J1979).
const (
	SvcLive          = 0x01
	SvcFreeze        = 0x02
	SvcStored        = 0x03
	SvcClearStored   = 0x04
	SvcPending       = 0x07
	SvcVehicle       = 0x09
	SvcPermanent     = 0x0A
	SvcSession       = 0x10
	SvcReset         = 0x11
	SvcClear         = 0x14
	SvcFaults        = 0x19
	SvcRead          = 0x22
	SvcReadMemory    = 0x23
	SvcSecurity      = 0x27
	SvcWrite         = 0x2E
	SvcControl       = 0x2F
	SvcRoutine       = 0x31
	SvcWriteMemory   = 0x3D
	SvcTesterPresent = 0x3E

	Refused  = 0x7F
	Answered = 0x40 // added to a service for its answer
	Quiet    = 0x80 // in a sub-function: do not answer
)

// The refusals that are not just told.
const (
	CodeBusy            = 0x21
	CodeNotNow          = 0x22
	CodeOutOfRange      = 0x31
	CodeDenied          = 0x33
	CodePending         = 0x78
	CodeNotInSession    = 0x7E
	CodeServiceNotNow   = 0x7F
	CodeNoSuchService   = 0x11
	CodeNoSuchSub       = 0x12
	CodeWrongKey        = 0x35
	CodeTooManyAttempts = 0x36
	CodeWaitFirst       = 0x37
)

var reasons = map[byte]string{
	0x10: "refused, without a reason", CodeNoSuchService: "it does not have this service", CodeNoSuchSub: "it does not have this kind of the service",
	0x13: "the request's length or format is wrong", 0x14: "the answer is too long", CodeBusy: "it is busy", CodeNotNow: "the conditions for it are not met",
	0x24: "something else has to be asked for first", 0x25: "a control unit behind it does not answer", 0x26: "a fault keeps it from doing this",
	CodeOutOfRange: "it does not have this, or not with this value", CodeDenied: "it is locked: security access is needed", 0x34: "it asks for a certificate",
	CodeWrongKey: "the key is wrong", CodeTooManyAttempts: "too many wrong keys", CodeWaitFirst: "it takes the next key only after a while",
	0x70: "it takes no upload or download", 0x71: "the transfer stopped", 0x72: "it failed to store it", 0x73: "a wrong part of the transfer",
	CodeNotInSession: "it does not do this in the diagnostic session it is in", CodeServiceNotNow: "it does not have this service in the diagnostic session it is in",
	0x81: "the engine speed is too high", 0x82: "the engine speed is too low", 0x83: "the engine runs", 0x84: "the engine does not run",
	0x85: "the engine has not run long enough", 0x86: "it is too hot", 0x87: "it is too cold", 0x88: "the vehicle is too fast", 0x89: "the vehicle is too slow",
	0x8A: "the throttle is too far open", 0x8B: "the throttle is too far closed", 0x8C: "the gearbox is not in neutral", 0x8D: "the gearbox is not in gear",
	0x8F: "the brake is not pressed", 0x90: "the selector is not in park", 0x91: "the clutch slips", 0x92: "the voltage is too high", 0x93: "the voltage is too low",
}

// Refusal is a control unit's no.
type Refusal struct {
	Service, Code byte
}

func (r *Refusal) Error() string {
	why := reasons[r.Code]
	if why == "" {
		why = "a reason of its maker's"
	}
	return fmt.Sprintf("the control unit refuses: %s (code %02X)", why, r.Code)
}

// is says whether an error is a refusal, for one of the codes when some are given.
func is(err error, codes ...byte) bool {
	var r *Refusal
	return errors.As(err, &r) && (len(codes) == 0 || slices.Contains(codes, r.Code))
}
