// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"

	"github.com/mod-bee/modbee-fabric/vpn"
)

// The codes a failed request carries beside its words.
const (
	codeBadRequest = "bad-request"
	codeNoSession  = "no-session"
	codeNotUp      = "not-up"
	codeAlreadyUp  = "already-up"
	codeCancelled  = "cancelled"
	codeOverlap    = "overlap"
	codeNeedsAdmin = "needs-admin"
	codeNoWintun   = "no-wintun"
	codeOutside    = "outside-session"
	codePort       = "port"
	codeFailed     = "failed"
	// The codes of a session's end.
	codeClosed  = "closed"
	codeAdapter = "adapter-stopped"
)

// fault is why a request failed, in words and as a code. An overlap names the two networks and the computer's adapter.
type fault struct {
	Code    string `json:"code"`
	Text    string `json:"error"`
	Network string `json:"network,omitempty"`
	Own     string `json:"own,omitempty"`
	On      string `json:"on,omitempty"`
}

func (f *fault) Error() string { return f.Text }

func failed(code, text string) *fault { return &fault{Code: code, Text: text} }

// faultOf gives an error its code, `code` when it has none of its own.
func faultOf(err error, code string) *fault {
	var f *fault
	var o *vpn.OverlapError
	switch {
	case errors.As(err, &f):
		return f
	case errors.As(err, &o):
		return &fault{Code: codeOverlap, Text: o.Error(), Network: o.Network, Own: o.Own, On: o.On}
	case errors.Is(err, vpn.ErrNeedsAdmin):
		code = codeNeedsAdmin
	case errors.Is(err, vpn.ErrNoWintun):
		code = codeNoWintun
	}
	return failed(code, err.Error())
}
