// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import "encoding/json"

// How a device is asked to open and close its end of a session, and what it says of it.
//
// Every request is an envelope {"cmd", "args", "corrId"} and is answered {"corrId", "ok", "result" | "error", "code"}:
// ModBee's device commands. A PLC takes them on `<prefix>/<node>/$vpn/request` and answers on `…/$vpn/response`, and
// keeps its State on `…/$vpn/state` (retained); a gateway takes them over its own control channel. The device never
// opens a session by itself, and closes each when its time is over whatever became of the network.
//
//	get        what the device offers and its sessions, with what they carried so far
//	challenge  a device with a password: what the person's program needs to sign one open, extend or close (Challenge)
//	open       opens a session (Open, or Signed on a device with a password); answered with Opened, or Sealed
//	extend     gives a session more time (Extend, or Signed on a device with a password)
//	close      ends a session (Close, or Signed on a device with a password). Unsigned at a device with a password it
//	           ends one whose other end sends nothing any more: anybody who may publish there could have asked

// Request is what a device is asked.
type Request struct {
	Cmd    string          `json:"cmd"`
	Args   json.RawMessage `json:"args,omitempty"`
	CorrID string          `json:"corrId"`
}

// Answer is a device's answer.
type Answer struct {
	CorrID string `json:"corrId"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
	// Code names the reason for programs (Code…).
	Code string `json:"code,omitempty"`
}

// Why a device refuses.
const (
	CodeOff         = "off"         // remote access is switched off at the device
	CodeUnsupported = "unsupported" // the device has no VPN
	CodePassword    = "password"    // the device needs its password, or the signature is wrong
	CodeWait        = "wait"        // wrong passwords came just before: ask again in a second
	CodeBusy        = "busy"        // as many sessions as it takes are open
	CodeNoSession   = "no-session"  // no such session (it ended)
	CodeInvalid     = "invalid"     // the request makes no sense
	CodeFailed      = "failed"      // it could not be opened
)

// Open is a session as the device is asked to open it. A device refuses one with a name it does not know, or written in
// another case: what it cannot read may be what narrows the session.
type Open struct {
	// Session is its id, chosen by the server.
	Session string `json:"session"`
	// Server is where the device sends: "host:port", or ":port", the host it already reaches its MQTT broker at.
	Server string `json:"server"`
	// PeerKey is the public key of the person's end.
	PeerKey string `json:"peerKey"`
	// Address is the device's address in the tunnel, PeerAddress the person's.
	Address     string `json:"address"`
	PeerAddress string `json:"peerAddress"`
	// Seconds is how long the session lasts (a device's clock may be wrong, so never a time of day).
	Seconds int `json:"seconds"`
	// Networks narrows what is reached: nil (absent; null is refused) is all the device offers, empty only the device itself.
	Networks []string `json:"networks,omitzero"`
	// Ports narrows the device's own ports the same way: nil (absent) is all it offers, empty none of them.
	Ports []uint16 `json:"ports,omitzero"`
	// Who opened it, as the device shows it.
	Who string `json:"who,omitempty"`
	// Device is the device it is for (Offer.Device). One with a password takes only an open that names it, so two with
	// the same password cannot be passed off as each other: the person's program checks the name before it signs.
	Device string `json:"device,omitempty"`
	// Stays: the session waits for the person's end however long it is away; it ends when its time is over, and the
	// server gives it more for as long as it is wanted.
	Stays bool `json:"stays,omitempty"`
}

// Opened is a device's end of a session.
type Opened struct {
	Session string `json:"session"`
	// Key is the public key of the device's end.
	Key string `json:"key"`
	// Networks and Ports are what the session reaches.
	Networks []Network `json:"networks"`
	Ports    []Port    `json:"ports"`
	Seconds  int       `json:"seconds"`
}

// Signed is an open, an extend or a close on a device with a password. Offer is an Open (an Extend, a Close) as JSON text
// and Proof the signature the device checks over exactly that text and its challenge's nonce (Hide), so what lies between
// the two ends can change neither, nor try passwords against it.
type Signed struct {
	Offer string `json:"offer"`
	Nonce string `json:"nonce"`
	Proof string `json:"proof"`
}

// Sealed is the answer to a signed open: Answer is an Opened as JSON text, Seal what proves the device wrote it.
type Sealed struct {
	Answer string `json:"answer"`
	Seal   string `json:"seal"`
}

// Extend gives a session `Seconds` from now; Device as in Open.
type Extend struct {
	Session string `json:"session"`
	Seconds int    `json:"seconds"`
	Device  string `json:"device,omitempty"`
}

// Close ends a session.
type Close struct {
	Session string `json:"session"`
	// Device as in Open; one with a password takes only a signed close that names it.
	Device string `json:"device,omitempty"`
	// Who ended it, as the device shows it.
	Who string `json:"who,omitempty"`
}

// The states of a session.
const (
	StateConnecting = "connecting"
	StateConnected  = "connected"
	StateEnded      = "ended"
)

// Why a session ended.
const (
	EndClosed  = "closed"  // a person ended it
	EndTime    = "time"    // its time was over
	EndIdle    = "idle"    // the other end was away too long
	EndStopped = "stopped" // the device stopped, or remote access was switched off there
)

// SessionState is one session as the device has it.
type SessionState struct {
	Session string `json:"session"`
	State   string `json:"state"`
	// Who opened it: for the device's own use. A device with a password does not tell it to those who ask (get).
	Who string `json:"who,omitempty"`
	// Reason: why it ended (End…); Error: what goes wrong while it connects, in plain words.
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	// SecondsLeft, Received, Sent and Connections are as they are when said: `get` asks for them now.
	SecondsLeft int    `json:"secondsLeft"`
	Received    uint64 `json:"received"`
	Sent        uint64 `json:"sent"`
	Connections int    `json:"connections"`
}

// State is what a device says of its remote access: at its start and whenever something changed, never on a clock (a
// site on a mobile network pays for every byte).
type State struct {
	// Supported is false on a device without a VPN; Allowed false where it is switched off.
	Supported bool `json:"supported"`
	Allowed   bool `json:"allowed"`
	// Password: the device takes only signed opens.
	Password bool `json:"password,omitempty"`
	// Stays: it knows an open that waits (Open.Stays).
	Stays    bool           `json:"stays,omitempty"`
	Networks []Network      `json:"networks"`
	Ports    []Port         `json:"ports"`
	Sessions []SessionState `json:"sessions"`
}
