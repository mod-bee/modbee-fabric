// SPDX-FileCopyrightText: 2026 MR Electrical \& Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package vpn is remote access to a device and the networks it is on, over WireGuard, for as long as a session lasts.
//
// A session joins two ends, and only them: the person's computer (Client, or any WireGuard program) and the device
// (Site: an edge gateway, a PLC). Each makes a key of its own for the session, which never leaves it. Both send to a
// server that passes their packets on and cannot read them.
//
// A Site needs no administrator rights, adapter or route: WireGuard and an IP stack run inside the program, and what
// the person sends to a machine on the device's networks goes on as the device's own connections. The machine sees the
// device's address, so it needs no route back, and two sites with the same addresses never meet.
//
// Controller answers the requests that open and close sessions, however they reach the device (wire.go).
package vpn

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"

	"golang.org/x/crypto/curve25519"
)

// Key is a WireGuard key, private or public.
type Key [32]byte

// NewKey makes a private key.
func NewKey() (Key, error) {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return k, err
	}
	k[0] &= 248
	k[31] = k[31]&127 | 64
	return k, nil
}

// Public is the public key of a private key.
func (k Key) Public() Key {
	var p Key
	out, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err == nil {
		copy(p[:], out)
	}
	return p
}

// String is the key as WireGuard writes it (base64).
func (k Key) String() string { return base64.StdEncoding.EncodeToString(k[:]) }

func (k Key) hex() string { return hex.EncodeToString(k[:]) }

// ParseKey reads a key as WireGuard writes it.
func ParseKey(s string) (Key, error) {
	var k Key
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != len(k) {
		return k, fmt.Errorf("not a WireGuard key")
	}
	copy(k[:], b)
	return k, nil
}
