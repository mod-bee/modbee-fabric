// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// box is a switch of `ports` ports whose interfaces count from `first`, as the lines of a recording.
func box(ports, first int, more ...string) string {
	l := []string{
		"1.3.6.1.2.1.1.1.0|4|A switch, version 1", "1.3.6.1.2.1.1.2.0|6|1.3.6.1.4.1.99999.1", "1.3.6.1.2.1.1.5.0|4|SW1",
		"1.3.6.1.2.1.17.1.1.0|4x|020000000100",
	}
	for p := 1; p <= ports; p++ {
		n := first + p - 1
		l = append(l,
			fmt.Sprintf("%s.%d|2|6", ifType, n), fmt.Sprintf("%s.%d|4|Port %d of a long description", ifDescr, n, p), fmt.Sprintf("%s.%d|4|P%d", ifName, n, p),
			fmt.Sprintf("%s.%d|2|1", ifOperStatus, n), fmt.Sprintf("%s.%d|2|1", ifAdminStatus, n), fmt.Sprintf("%s.%d|66|100", ifHighSpeed, n),
			fmt.Sprintf("%s.%d|4x|0200000001%02x", ifPhysAddress, n, p), fmt.Sprintf("%s.%d|2|%d", dot1dBasePortIfIndex, p, n))
	}
	return strings.Join(append(l, more...), "\n")
}

func lldp(port, neighbour int, kind int, id, portID, name, does string) string {
	at := fmt.Sprintf("0.%d.%d", port, neighbour)
	return strings.Join([]string{
		fmt.Sprintf("%s.4.%s|2|%d", lldpRemEntry, at, kind), fmt.Sprintf("%s.5.%s|%s", lldpRemEntry, at, id), fmt.Sprintf("%s.6.%s|2|7", lldpRemEntry, at),
		fmt.Sprintf("%s.7.%s|4|%s", lldpRemEntry, at, portID), fmt.Sprintf("%s.9.%s|4|%s", lldpRemEntry, at, name), fmt.Sprintf("%s.12.%s|%s", lldpRemEntry, at, does),
	}, "\n")
}

func looked(t *testing.T, r *recorded) (*Switch, map[string]Port) {
	t.Helper()
	s, err := look(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Port{}
	for _, p := range s.Ports {
		by[p.Name] = p
	}
	return s, by
}

func TestCablingOfASwitch(t *testing.T) {
	s, ports := looked(t, record(t, box(4, 101,
		lldp(1, 1, 4, "4x|020000000200", "port-008", "SW2", "4x|2000"),
		lldpRemManAddr+".0.1.1.1.4.0.0.0.0|2|2", lldpRemManAddr+".0.1.1.1.4.10.0.0.2|2|2",
		lldp(2, 7, 7, "4|press-io", "port-001", "", "4|21 00 2 7"),
		lldp(3, 1, 4, "4|02-00-00-00-03-00", "1", "", "4x|01"),
		fmt.Sprintf("%s.10.2.0.0.0.9.1|2|4", dot1qTpFdbPort), fmt.Sprintf("%s.20.2.0.0.0.9.1|2|4", dot1qTpFdbPort), fmt.Sprintf("%s.10.2.0.0.0.9.2|2|4", dot1qTpFdbPort),
		// its own, one for many, and one on no port
		fmt.Sprintf("%s.10.2.0.0.0.1.2|2|2", dot1qTpFdbPort), fmt.Sprintf("%s.10.1.0.94.0.0.1|2|2", dot1qTpFdbPort), fmt.Sprintf("%s.10.2.0.0.0.9.3|2|0", dot1qTpFdbPort),
		dot1dStpPortState+".1|2|2", dot1dStpPortDesignBridge+".1|4x|8000020000000200", dot1dStpPortState+".2|2|5", dot1dStpPortDesignBridge+".2|4x|8000020000000100",
	)))
	if s.Name != "SW1" || s.ID != "02:00:00:00:01:00" || len(s.MACs) != 5 || !slices.Equal(s.Says, []string{saysNeighbours, saysTree, saysAddresses}) {
		t.Fatalf("the switch: %+v", s)
	}
	one := ports["P1"]
	if one.N != 101 || !one.Up || one.Mbps != 100 || !one.Blocked || one.Tree != "02:00:00:00:02:00" {
		t.Fatalf("port 1: %+v", one)
	}
	if n := one.Near[0]; n.ID != "02:00:00:00:02:00" || n.Name != "SW2" || n.Port != "port-008" || !slices.Equal(n.Addresses, []string{"10.0.0.2"}) || !slices.Equal(n.Is, []string{"bridge"}) {
		t.Fatalf("its neighbour: %+v", n)
	}
	if n := ports["P2"].Near[0]; n.ID != "press-io" || !slices.Equal(n.Is, []string{"bridge", "station"}) || ports["P2"].Tree != "" {
		t.Fatalf("a neighbour by its own name: %+v", n)
	}
	if id := ports["P3"].Near[0].ID; id != "02:00:00:00:03:00" {
		t.Fatalf("a hardware address written as text: %q", id)
	}
	if h := ports["P4"].Heard; !slices.Equal(h, []string{"02:00:00:00:09:01", "02:00:00:00:09:02"}) || len(ports["P2"].Heard) != 0 {
		t.Fatalf("heard: %v and %v", h, ports["P2"].Heard)
	}
}

// Which port a neighbour is on, as agents that number LLDP's ports each in their own way say it.
func TestCablingPortOfANeighbour(t *testing.T) {
	near := lldp(2, 1, 4, "4x|020000000200", "x", "", "4x|20")
	for name, x := range map[string]struct {
		lines []string
		on    string
	}{
		"by the bridge's number":     {nil, "P2"},
		"by its name":                {[]string{lldpLocPortIDKind + ".2|2|5", lldpLocPortID + ".2|4|P3"}, "P3"},
		"by its hardware address":    {[]string{lldpLocPortIDKind + ".2|2|3", lldpLocPortID + ".2|4x|020000000104"}, "P4"},
		"by its description":         {[]string{lldpLocPortIDKind + ".2|2|7", lldpLocPortID + ".2|4|2", lldpLocPortDesc + ".2|4|Port 1 of a long description"}, "P1"},
		"a name of nobody's":         {[]string{lldpLocPortIDKind + ".2|2|7", lldpLocPortID + ".2|4|port-002"}, "P2"},
		"a name that is on two, too": {[]string{lldpLocPortID + ".2|4|same", ifAlias + ".1|4|same", ifAlias + ".3|4|same"}, "P2"},
	} {
		_, ports := looked(t, record(t, box(4, 1, append(x.lines, near)...)))
		for p, v := range ports {
			if (len(v.Near) > 0) != (p == x.on) {
				t.Errorf("%s: port %s has %d neighbours, want it on %s", name, p, len(v.Near), x.on)
			}
		}
	}
}

func TestCablingOfPortsBoundTogether(t *testing.T) {
	_, ports := looked(t, record(t, box(4, 1,
		ifType+".53|2|161", ifName+".53|4|AG1", ifOperStatus+".53|2|1", dot1dBasePortIfIndex+".53|2|53",
		ifType+".54|2|161", ifName+".54|4|AG2", ifOperStatus+".54|2|2",
		dot3adAggPortAttachedAgg+".3|2|53", dot3adAggPortAttachedAgg+".4|2|53", dot3adAggPortAttachedAgg+".1|2|0", dot3adAggPortAttachedAgg+".2|2|2",
		dot1qTpFdbPort+".1.2.0.0.0.9.1|2|53")))
	if ports["P3"].Within != 53 || ports["P4"].Within != 53 || ports["P1"].Within != 0 || ports["P2"].Within != 0 {
		t.Fatalf("within: %+v", ports)
	}
	if _, there := ports["AG2"]; there || len(ports["AG1"].Heard) != 1 {
		t.Fatalf("the bundles: %+v", ports)
	}
}

// An agent whose interfaces are not the ports of its bridge: the bridge's own numbers are the ports then.
func TestCablingWhereInterfacesAreOthers(t *testing.T) {
	s, ports := looked(t, record(t, strings.Join([]string{
		"1.3.6.1.2.1.1.1.0|4|A switch", ifType + ".2|2|6", ifDescr + ".2|4|cpu", ifOperStatus + ".2|2|1",
		dot1dBasePortIfIndex + ".1|2|1000001", dot1dBasePortIfIndex + ".2|2|1000002", dot1qTpFdbPort + ".1.2.0.0.0.9.1|2|1",
	}, "\n")))
	if len(s.Ports) != 2 || !ports["1"].Up || ports["2"].Up || len(ports["1"].Heard) != 1 {
		t.Fatalf("%+v", s.Ports)
	}
}

// One maker's switches keep a table of addresses for each VLAN, and give each to a community of its own.
func TestCablingLeavesTheSwitchItselfOut(t *testing.T) {
	const itself = "\n" + ifType + ".90|2|6\n" + ifName + ".90|4|br0\n" + ifOperStatus + ".90|2|1\n" + ifPhysAddress + ".90|4x|020000000100"
	for _, lines := range []string{box(2, 1) + itself, strings.Replace(box(2, 1)+itself, dot1dBaseBridgeAddress+"|", bareBridgeAddress+"|", 1)} {
		s, ports := looked(t, record(t, lines))
		if _, there := ports["br0"]; there || len(ports) != 2 || s.ID != "02:00:00:00:01:00" {
			t.Fatalf("%s: %v", s.ID, ports)
		}
	}
	// One that is no part of the bridge but has an address of its own is a port.
	if _, ports := looked(t, record(t, box(2, 1)+strings.ReplaceAll(itself, "0100", "0177"))); len(ports) != 3 {
		t.Fatalf("a port beside the bridge: %v", ports)
	}
}

func TestCablingVlanByVlan(t *testing.T) {
	r := record(t, strings.ReplaceAll(box(4, 1, vtpVlanState+".1.1|2|1", vtpVlanState+".1.20|2|1", vtpVlanState+".1.1003|2|1"), "99999", "9"))
	r.vlans[20] = record(t, dot1dTpFdbPort+".2.0.0.0.9.1|2|7\n"+dot1dBasePortIfIndex+".7|2|3")
	_, ports := looked(t, r)
	if !slices.Equal(ports["P3"].Heard, []string{"02:00:00:00:09:01"}) {
		t.Fatalf("heard in VLAN 20: %+v", ports["P3"])
	}
}

func TestCablingOfVeryMany(t *testing.T) {
	var l []string
	for i := range heardMost {
		l = append(l, fmt.Sprintf("%s.1.2.0.0.1.%d.%d|2|1", dot1qTpFdbPort, i>>8, i&255))
	}
	s, ports := looked(t, record(t, box(2, 1, append(l, dot1qTpFdbPort+".1.2.0.0.0.9.1|2|2")...)))
	if !s.Short || len(ports["P2"].Heard) != 1 || len(ports["P1"].Heard) != 0 {
		t.Fatalf("short %v, port 2 hears %d, port 1 %d", s.Short, len(ports["P2"].Heard), len(ports["P1"].Heard))
	}
}

// A device without any of it answers all the same: it has no cabling to tell.
func TestCablingOfAnAgentWithout(t *testing.T) {
	s, _ := looked(t, record(t, "1.3.6.1.2.1.1.5.0|4|ups"))
	if s.Name != "ups" || len(s.Ports) != 0 || len(s.Says) != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestRatesOfCounters(t *testing.T) {
	c := func(kind gosnmp.Asn1BER, n uint64) gosnmp.SnmpPDU { return gosnmp.SnmpPDU{Type: kind, Value: n} }
	at := time.Now()
	for name, x := range map[string]struct {
		from, to gosnmp.SnmpPDU
		rate     float64
		ok       bool
	}{
		"grows":             {c(gosnmp.Counter64, 1000), c(gosnmp.Counter64, 3000), 1000, true},
		"goes round":        {c(gosnmp.Counter32, 1<<32-500), c(gosnmp.Counter32, 1500), 1000, true},
		"started again":     {c(gosnmp.Counter64, 5000), c(gosnmp.Counter64, 10), 0, false},
		"started again, 32": {c(gosnmp.Counter32, 5000), c(gosnmp.Counter32, 10), 0, false},
	} {
		m := &meter{}
		if _, ok := m.rate("x", x.from, at); ok {
			t.Errorf("%s: a rate from one reading", name)
		}
		if r, ok := m.rate("x", x.to, at.Add(2*time.Second)); r != x.rate || ok != x.ok {
			t.Errorf("%s: %v %v", name, r, ok)
		}
		// Asked again at once, by another point: the same answer.
		if r, ok := m.rate("x", c(gosnmp.Counter64, 1<<40), at.Add(2*time.Second)); r != x.rate || ok != x.ok {
			t.Errorf("%s, at once: %v %v", name, r, ok)
		}
	}
}

func TestPortAddresses(t *testing.T) {
	for a, w := range map[string]pb.WireType{
		"port/3/up": pb.WireType_BOOL, "port/10101/in": pb.WireType_FLOAT64, "port/3/errors": pb.WireType_UINT64, "cabling": pb.WireType_STRING, "traffic": pb.WireType_STRING,
	} {
		if n, err := (Protocol{}).Validate(item(1, a, w)); err != nil || n != a {
			t.Errorf("%s: %q %v", a, n, err)
		}
	}
	for a, w := range map[string]pb.WireType{
		"port/0/up": pb.WireType_BOOL, "port/3": pb.WireType_BOOL, "port/3/speed": pb.WireType_BOOL, "port/3/up": pb.WireType_FLOAT64, "port/3/in": pb.WireType_BOOL, "cabling": pb.WireType_BOOL,
	} {
		if _, err := (Protocol{}).Validate(item(1, a, w)); err == nil {
			t.Errorf("%s as %s is taken", a, w)
		}
	}
}
