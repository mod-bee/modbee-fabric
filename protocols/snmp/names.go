// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"strings"

	"github.com/gosnmp/gosnmp"
)

// mib2 names the objects of MIB-2 (RFC 1213, RFC 2863, RFC 2790, RFC 4293) and the roots people browse from: a gateway
// has no MIB files, so this is what Browse calls them. An instance is the object's name and its index
// (ifInOctets.3); anything not here is shown by its number.
var mib2 = map[string]string{
	"1.3.6.1.2.1":     "mib-2",
	"1.3.6.1.4.1":     "enterprises",
	"1.3.6.1.6.3":     "snmpModules",
	"1.3.6.1.2.1.1":   "system",
	"1.3.6.1.2.1.1.1": "sysDescr", "1.3.6.1.2.1.1.2": "sysObjectID", "1.3.6.1.2.1.1.3": "sysUpTime",
	"1.3.6.1.2.1.1.4": "sysContact", "1.3.6.1.2.1.1.5": "sysName", "1.3.6.1.2.1.1.6": "sysLocation",
	"1.3.6.1.2.1.1.7": "sysServices", "1.3.6.1.2.1.1.8": "sysORLastChange", "1.3.6.1.2.1.1.9": "sysORTable",
	"1.3.6.1.2.1.2":       "interfaces",
	"1.3.6.1.2.1.2.1":     "ifNumber",
	"1.3.6.1.2.1.2.2":     "ifTable",
	"1.3.6.1.2.1.2.2.1":   "ifEntry",
	"1.3.6.1.2.1.2.2.1.1": "ifIndex", "1.3.6.1.2.1.2.2.1.2": "ifDescr", "1.3.6.1.2.1.2.2.1.3": "ifType",
	"1.3.6.1.2.1.2.2.1.4": "ifMtu", "1.3.6.1.2.1.2.2.1.5": "ifSpeed", "1.3.6.1.2.1.2.2.1.6": "ifPhysAddress",
	"1.3.6.1.2.1.2.2.1.7": "ifAdminStatus", "1.3.6.1.2.1.2.2.1.8": "ifOperStatus", "1.3.6.1.2.1.2.2.1.9": "ifLastChange",
	"1.3.6.1.2.1.2.2.1.10": "ifInOctets", "1.3.6.1.2.1.2.2.1.11": "ifInUcastPkts", "1.3.6.1.2.1.2.2.1.13": "ifInDiscards",
	"1.3.6.1.2.1.2.2.1.14": "ifInErrors", "1.3.6.1.2.1.2.2.1.16": "ifOutOctets", "1.3.6.1.2.1.2.2.1.17": "ifOutUcastPkts",
	"1.3.6.1.2.1.2.2.1.19": "ifOutDiscards", "1.3.6.1.2.1.2.2.1.20": "ifOutErrors",
	"1.3.6.1.2.1.4":          "ip",
	"1.3.6.1.2.1.6":          "tcp",
	"1.3.6.1.2.1.7":          "udp",
	"1.3.6.1.2.1.11":         "snmp",
	"1.3.6.1.2.1.25":         "host",
	"1.3.6.1.2.1.25.1":       "hrSystem",
	"1.3.6.1.2.1.25.1.1":     "hrSystemUptime",
	"1.3.6.1.2.1.25.2":       "hrStorage",
	"1.3.6.1.2.1.25.2.3.1.3": "hrStorageDescr", "1.3.6.1.2.1.25.2.3.1.4": "hrStorageAllocationUnits",
	"1.3.6.1.2.1.25.2.3.1.5": "hrStorageSize", "1.3.6.1.2.1.25.2.3.1.6": "hrStorageUsed",
	"1.3.6.1.2.1.25.3.3.1.2": "hrProcessorLoad",
	"1.3.6.1.2.1.31":         "ifMIB",
	"1.3.6.1.2.1.31.1.1.1.1": "ifName", "1.3.6.1.2.1.31.1.1.1.6": "ifHCInOctets", "1.3.6.1.2.1.31.1.1.1.10": "ifHCOutOctets",
	"1.3.6.1.2.1.31.1.1.1.15": "ifHighSpeed", "1.3.6.1.2.1.31.1.1.1.18": "ifAlias",
	"1.3.6.1.2.1.33":       "upsMIB",
	"1.3.6.1.2.1.33.1.2.1": "upsBatteryStatus", "1.3.6.1.2.1.33.1.2.3": "upsEstimatedMinutesRemaining",
	"1.3.6.1.2.1.33.1.2.4": "upsEstimatedChargeRemaining", "1.3.6.1.2.1.33.1.2.7": "upsBatteryTemperature",
	"1.3.6.1.2.1.33.1.4.1": "upsOutputSource",
}

// readWrite holds the named objects whose MIB access is read-write; every other named object is read-only.
var readWrite = map[string]bool{
	"1.3.6.1.2.1.1.4": true, "1.3.6.1.2.1.1.5": true, "1.3.6.1.2.1.1.6": true, // sysContact, sysName, sysLocation
	"1.3.6.1.2.1.2.2.1.7":     true, // ifAdminStatus
	"1.3.6.1.2.1.31.1.1.1.18": true, // ifAlias
	"1.3.6.1.2.1.25.2.3.1.5":  true, // hrStorageSize
}

// writable says whether a value at an OID can be set, as its MIB says: a named object by its access; an object the
// gateway has no name for by its type (a counter or a time tick is never written; anything else may be, and the agent
// refuses what it does not allow).
func writable(o string, t gosnmp.Asn1BER) bool {
	best := ""
	for prefix := range mib2 {
		if strings.HasPrefix(o, prefix+".") && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best != "" && !groups[best] {
		return readWrite[best]
	}
	switch t {
	case gosnmp.Counter32, gosnmp.Counter64, gosnmp.TimeTicks:
		return false
	}
	return true
}

// groups are the named OIDs that are groups and tables rather than objects: what is under them has no named access.
var groups = map[string]bool{
	"1.3.6.1.2.1": true, "1.3.6.1.4.1": true, "1.3.6.1.6.3": true, "1.3.6.1.2.1.1": true, "1.3.6.1.2.1.2": true,
	"1.3.6.1.2.1.2.2": true, "1.3.6.1.2.1.2.2.1": true, "1.3.6.1.2.1.4": true, "1.3.6.1.2.1.6": true, "1.3.6.1.2.1.7": true,
	"1.3.6.1.2.1.11": true, "1.3.6.1.2.1.25": true, "1.3.6.1.2.1.25.1": true, "1.3.6.1.2.1.25.2": true,
	"1.3.6.1.2.1.31": true, "1.3.6.1.2.1.33": true,
}
