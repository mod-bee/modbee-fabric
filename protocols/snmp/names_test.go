// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"testing"

	"github.com/gosnmp/gosnmp"
)

func TestABrowsedObjectIsWritableOnlyWhereItsMIBSaysSo(t *testing.T) {
	cases := []struct {
		oid  string
		typ  gosnmp.Asn1BER
		want bool
		what string
	}{
		{"1.3.6.1.2.1.1.3.0", gosnmp.TimeTicks, false, "sysUpTime"},
		{"1.3.6.1.2.1.1.1.0", gosnmp.OctetString, false, "sysDescr"},
		{"1.3.6.1.2.1.1.5.0", gosnmp.OctetString, true, "sysName"},
		{"1.3.6.1.2.1.2.2.1.7.3", gosnmp.Integer, true, "ifAdminStatus.3"},
		{"1.3.6.1.2.1.2.2.1.8.3", gosnmp.Integer, false, "ifOperStatus.3"},
		{"1.3.6.1.2.1.2.2.1.10.3", gosnmp.Counter32, false, "ifInOctets.3"},
		{"1.3.6.1.4.1.9999.1.1.0", gosnmp.Integer, true, "an enterprise object: the agent decides"},
		{"1.3.6.1.4.1.9999.1.2.0", gosnmp.Counter64, false, "a counter never is"},
		{"1.3.6.1.2.1.4.20.1.1.10.0.0.1", gosnmp.IPAddress, true, "an unnamed object under ip"},
	}
	for _, c := range cases {
		if got := writable(c.oid, c.typ); got != c.want {
			t.Errorf("%s: writable(%s, %v) = %v, want %v", c.what, c.oid, c.typ, got, c.want)
		}
	}
}
