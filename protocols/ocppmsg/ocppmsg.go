// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocppmsg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/ocpp16"
	"github.com/otfabric/go-ocpp/ocpp201"
	"github.com/otfabric/go-ocpp/ocpp21"
)

// Package ocppmsg is how the gateway's OCPP roles (the central system and the charging station) speak every OCPP
// version go-ocpp has, through one code path: messages are JSON documents, each validated against its version's OCA
// schema by the library on the way in and on the way out (the version packages' ValidateRequest and ValidateResponse),
// so a request or answer the gateway builds is checked exactly as a typed one is.

// Versions is every version the gateway offers, newest first.
var Versions = []ocpp.Version{ocpp.V21, ocpp.V201, ocpp.V16}

// Action is who sends an action, and whether it is an OCPP 2.1 SEND (no answer).
type Action struct {
	From ocpp.Role // 0: either side (DataTransfer)
	Send bool
}

// Actions are each version's actions, by name.
var Actions = map[ocpp.Version]map[string]Action{ocpp.V16: {}, ocpp.V201: {}, ocpp.V21: {}}

func init() {
	for _, a := range ocpp16.Actions {
		Actions[ocpp.V16][a.Name] = Action{From: a.From, Send: a.Send}
	}
	for _, a := range ocpp201.Actions {
		Actions[ocpp.V201][a.Name] = Action{From: a.From, Send: a.Send}
	}
	for _, a := range ocpp21.Actions {
		Actions[ocpp.V21][a.Name] = Action{From: a.From, Send: a.Send}
	}
}

// SentBy says whether role sends action on version v.
func SentBy(v ocpp.Version, role ocpp.Role, name string) bool {
	a, ok := Actions[v][name]
	return ok && (a.From == 0 || a.From == role)
}

// ValidateRequest checks a request against its version's schema.
func ValidateRequest(v ocpp.Version, name string, payload json.RawMessage) error {
	switch v {
	case ocpp.V16:
		return ocpp16.ValidateRequest(name, payload)
	case ocpp.V201:
		return ocpp201.ValidateRequest(name, payload)
	case ocpp.V21:
		return ocpp21.ValidateRequest(name, payload)
	}
	return ocpp.ErrUnsupportedVersion
}

// ValidateResponse checks an answer against its version's schema.
func ValidateResponse(v ocpp.Version, name string, payload json.RawMessage) error {
	switch v {
	case ocpp.V16:
		return ocpp16.ValidateResponse(name, payload)
	case ocpp.V201:
		return ocpp201.ValidateResponse(name, payload)
	case ocpp.V21:
		return ocpp21.ValidateResponse(name, payload)
	}
	return ocpp.ErrUnsupportedVersion
}

// AsCallError is a validation failure as the CALLERROR its version spells.
func AsCallError(err error) error {
	var ve *ocpp.ValidationError
	if errors.As(err, &ve) {
		return ve.CallError()
	}
	return err
}

// Doc is a JSON object decoded with its numbers kept as written.
type Doc = map[string]any

// Decode reads a JSON object.
func Decode(raw json.RawMessage) (Doc, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var out Doc
	if err := d.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// Call sends action to the peer with payload (anything that marshals to a JSON object), validated both ways, and
// returns the answer.
func Call(ctx context.Context, p ocpp.Peer, role ocpp.Role, name string, payload any) (Doc, error) {
	v := p.Version()
	if !SentBy(v, role, name) {
		return nil, fmt.Errorf("%s is not an action a %s sends in OCPP %s", name, roleWord(role), v)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if err := ValidateRequest(v, name, raw); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var resp json.RawMessage
	if err := p.Call(ctx, name, json.RawMessage(raw), &resp); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := ValidateResponse(v, name, resp); err != nil {
		return nil, fmt.Errorf("%s: the answer: %w", name, err)
	}
	return Decode(resp)
}

func roleWord(r ocpp.Role) string {
	if r == ocpp.CSMS {
		return "central system"
	}
	return "charging station"
}

// Str is a document's field as text ("" when absent).
func Str(d Doc, k string) string {
	switch x := d[k].(type) {
	case string:
		return x
	case json.Number:
		return string(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return ""
}

// Int is a document's field as a whole number.
func Int(d Doc, k string) (int, bool) {
	if n, ok := d[k].(json.Number); ok {
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

// Sub is a document's object field (nil when absent).
func Sub(d Doc, k string) Doc {
	m, _ := d[k].(map[string]any)
	return m
}

// List is a document's list of objects.
func List(d Doc, k string) []Doc {
	xs, _ := d[k].([]any)
	out := make([]Doc, 0, len(xs))
	for _, x := range xs {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
