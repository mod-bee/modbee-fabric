// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"
)

// Identity's words: the English joined by "; ", and its parts kept for the host's Test to send as messages.
func TestIdentifiedKeepsItsParts(t *testing.T) {
	said := &identitySaid{}
	ctx := context.WithValue(context.Background(), identityKey{}, said)
	text := Identified(ctx, Say("Modbus unit {unit} answered", "unit", 3), Say("SunSpec at {base}, {n} models", "base", 40000, "n", 2))
	if text != "Modbus unit 3 answered; SunSpec at 40000, 2 models" {
		t.Fatalf("%q", text)
	}
	if len(said.parts) != 2 || said.parts[0].Message != "Modbus unit {unit} answered" || said.parts[1].Values["n"] != "2" {
		t.Fatalf("%+v", said.parts)
	}
	if Identified(context.Background(), Say("plain")) != "plain" {
		t.Fatal("without a Test asking, the English")
	}
}
