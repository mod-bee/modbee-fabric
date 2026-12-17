// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"testing"

	"github.com/gosnmp/gosnmp"
)

// A v3 user with authentication and privacy whose protocols were left as the form shows them (blank: SHA-256, AES).
func TestV3BlankProtocolsAreTheDefaults(t *testing.T) {
	g, err := Config{Host: "10.0.0.5", Version: "v3", User: "ops", AuthPass: "auth pass 1", PrivPass: "priv pass 1"}.client()
	if err != nil {
		t.Fatal(err)
	}
	usm := g.SecurityParameters.(*gosnmp.UsmSecurityParameters)
	if usm.AuthenticationProtocol != gosnmp.SHA256 || usm.PrivacyProtocol != gosnmp.AES || g.MsgFlags != gosnmp.AuthPriv {
		t.Fatalf("blank protocols: auth %v, priv %v, flags %v", usm.AuthenticationProtocol, usm.PrivacyProtocol, g.MsgFlags)
	}
	if _, err := (Config{Host: "10.0.0.5", Version: "v3", User: "ops", AuthProto: "SHA-1024", AuthPass: "auth pass 1"}).client(); err == nil {
		t.Fatal("an unknown authentication protocol is refused")
	}
}
