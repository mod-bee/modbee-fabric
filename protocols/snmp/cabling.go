// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

// What a switch knows of its own cables, as one text (the point `cabling`): its ports and whether each has a link
// (IF-MIB, RFC 2863), which neighbours name themselves on a port (LLDP-MIB, IEEE 802.1AB), whose hardware addresses are
// heard on it (BRIDGE-MIB, RFC 4188, and Q-BRIDGE-MIB, RFC 4363), which switch its spanning tree sees there, and the
// ports bound together as one (IEEE8023-LAG-MIB). Any agent may be asked: a controller with two ports and LLDP tells its
// neighbours just as well. Nothing is written, and what an agent does not serve is left out and named in Says.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/gosnmp/gosnmp"
)

const (
	sysObjectID = "1.3.6.1.2.1.1.2.0"

	ifEntry       = "1.3.6.1.2.1.2.2.1"
	ifDescr       = ifEntry + ".2"
	ifType        = ifEntry + ".3"
	ifSpeed       = ifEntry + ".5"
	ifPhysAddress = ifEntry + ".6"
	ifAdminStatus = ifEntry + ".7"
	ifOperStatus  = ifEntry + ".8"
	ifXEntry      = "1.3.6.1.2.1.31.1.1.1"
	ifName        = ifXEntry + ".1"
	ifHighSpeed   = ifXEntry + ".15"
	ifAlias       = ifXEntry + ".18"

	dot1dBaseBridgeAddress = "1.3.6.1.2.1.17.1.1.0"
	dot1dBaseNumPorts      = "1.3.6.1.2.1.17.1.2.0"
	// The same address as switches built on Linux answer it: their agent leaves the instance off.
	bareBridgeAddress        = "1.3.6.1.2.1.17.1.1"
	ifNumber                 = "1.3.6.1.2.1.2.1.0"
	dot1dBasePortIfIndex     = "1.3.6.1.2.1.17.1.4.1.2"
	dot1dStpPortState        = "1.3.6.1.2.1.17.2.15.1.3"
	dot1dStpPortDesignBridge = "1.3.6.1.2.1.17.2.15.1.8"
	dot1dTpFdbPort           = "1.3.6.1.2.1.17.4.3.1.2"
	dot1qTpFdbPort           = "1.3.6.1.2.1.17.7.1.2.2.1.2"
	dot3adAggPortAttachedAgg = "1.2.840.10006.300.43.1.2.1.1.13"

	lldpLastChange    = "1.0.8802.1.1.2.1.2.1.0"
	lldpLocChassisID  = "1.0.8802.1.1.2.1.3.2.0"
	lldpLocPortIDKind = "1.0.8802.1.1.2.1.3.7.1.2"
	lldpLocPortID     = "1.0.8802.1.1.2.1.3.7.1.3"
	lldpLocPortDesc   = "1.0.8802.1.1.2.1.3.7.1.4"
	lldpRemEntry      = "1.0.8802.1.1.2.1.4.1.1"
	lldpRemManAddr    = "1.0.8802.1.1.2.1.4.2.1.3"

	// One maker keeps a table of addresses for each VLAN apart, and serves each to a community or a context of its own.
	ciscoEnterprise = "1.3.6.1.4.1.9."
	vtpVlanState    = "1.3.6.1.4.1.9.9.46.1.3.1.1.2"
)

const (
	// heardMost: hardware addresses told of one switch. Those of its fullest ports, which lead to other switches, go first.
	heardMost = 4096
	// vlansMost: VLANs whose tables are read one by one.
	vlansMost = 64
	textMost  = 200
)

// What a switch serves of all this (Switch.Says).
const (
	saysNeighbours = "neighbours"
	saysAddresses  = "addresses"
	saysTree       = "tree"
)

// Switch is what a switch says of itself and its cables.
type Switch struct {
	Name  string `json:"name,omitempty"`
	About string `json:"about,omitempty"`
	// Object is its sysObjectID: the maker's own number for what it is.
	Object string `json:"object,omitempty"`
	// ID is its bridge address; MACs are all the hardware addresses that are its own.
	ID    string   `json:"id,omitempty"`
	MACs  []string `json:"macs"`
	Ports []Port   `json:"ports"`
	Says  []string `json:"says"`
	// Short: it hears more addresses than are told here.
	Short bool `json:"short,omitempty"`
}

// Port is one port of a switch, by its ifIndex.
type Port struct {
	N     int    `json:"n"`
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	// On: it is not switched off; Up: it has a link.
	On   bool `json:"on"`
	Up   bool `json:"up"`
	Mbps int  `json:"mbps,omitempty"`
	// Within is the bundle of ports it is one of.
	Within int `json:"within,omitempty"`
	// Blocked: it has a link, and the switch holds it back so that a ring does not go round.
	Blocked bool `json:"blocked,omitempty"`
	// Tree is the bridge address of the switch its spanning tree sees on this port, where that is another one.
	Tree  string      `json:"tree,omitempty"`
	Near  []Neighbour `json:"near,omitempty"`
	Heard []string    `json:"heard,omitempty"`
}

// Neighbour is a device that names itself on a port.
type Neighbour struct {
	// ID is what it names itself by: a hardware address (as 00:1b:1b:aa:bb:cc), an address, or a name of its own.
	ID        string   `json:"id"`
	Port      string   `json:"port,omitempty"`
	PortAbout string   `json:"portAbout,omitempty"`
	Name      string   `json:"name,omitempty"`
	About     string   `json:"about,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	// Is: what it says it does (`bridge`, `router`, `wireless`, `phone`, `station` …).
	Is []string `json:"is,omitempty"`
}

// asker reads an agent's objects: get answers those it has, walk every instance under a column, by its index.
type asker interface {
	get(ctx context.Context, oids ...string) (map[string]gosnmp.SnmpPDU, error)
	walk(ctx context.Context, column string, each func(index string, v gosnmp.SnmpPDU)) error
	// vlan is the same agent's view of one VLAN.
	vlan(n int) (asker, func(), error)
}

// tables reads columns one after the other and keeps the first silence: an agent that answers "no such object" has an
// empty column, one that stops answering ends the look.
type tables struct {
	ctx context.Context
	a   asker
	err error
}

func (t *tables) column(oid string) map[string]gosnmp.SnmpPDU {
	out := map[string]gosnmp.SnmpPDU{}
	if t.err == nil {
		t.err = t.a.walk(t.ctx, oid, func(index string, v gosnmp.SnmpPDU) { out[index] = v })
	}
	return out
}

// numbers is a column whose index is one number.
func (t *tables) numbers(oid string) map[int]gosnmp.SnmpPDU {
	out := map[int]gosnmp.SnmpPDU{}
	for index, v := range t.column(oid) {
		if n, err := strconv.Atoi(index); err == nil {
			out[n] = v
		}
	}
	return out
}

// whole is a number an agent gives; 0 for anything else.
func whole(v gosnmp.SnmpPDU) int {
	switch v.Type {
	case gosnmp.Integer, gosnmp.Counter32, gosnmp.Gauge32, gosnmp.TimeTicks, gosnmp.Uinteger32, gosnmp.Counter64:
		return int(gosnmp.ToBigInt(v.Value).Int64())
	}
	return 0
}

// said is a text of the agent as it may be shown: one line, and no longer than people read.
func said(v gosnmp.SnmpPDU) string {
	s := strings.Join(strings.Fields(text(v)), " ")
	if r := []rune(s); len(r) > textMost {
		s = strings.TrimSpace(string(r[:textMost-1])) + "…"
	}
	return s
}

// octets is an OCTET STRING as it came; ok is false for anything else.
func octets(v gosnmp.SnmpPDU) ([]byte, bool) {
	b, ok := v.Value.([]byte)
	return b, ok
}

// hardware is a hardware address as this gateway writes them; "": it is none, or one no single device has. Some agents
// give it as text.
func hardware(b []byte) string {
	if len(b) == 17 {
		if mac, err := net.ParseMAC(string(b)); err == nil {
			b = mac
		}
	}
	if len(b) != 6 || b[0]&1 != 0 || slices.Equal(b, make([]byte, 6)) {
		return ""
	}
	return net.HardwareAddr(b).String()
}

// indexed is the hardware address the last six arcs of an index spell.
func indexed(index string) string {
	parts := strings.Split(index, ".")
	if len(parts) < 6 {
		return ""
	}
	b := make([]byte, 6)
	for i, p := range parts[len(parts)-6:] {
		n, err := strconv.ParseUint(p, 10, 8)
		if err != nil {
			return ""
		}
		b[i] = byte(n)
	}
	return hardware(b)
}

// The interface types that are ports a cable goes into, and those that are several of them bound together.
var cabled = map[int]bool{6: true, 26: true, 62: true, 69: true, 71: true, 117: true}

const bundled = 161

// look asks a switch for all it says of its cables.
func look(ctx context.Context, a asker) (*Switch, error) {
	about, err := a.get(ctx, sysName, sysDescr, sysObjectID, dot1dBaseBridgeAddress, bareBridgeAddress, lldpLocChassisID)
	if err != nil {
		return nil, err
	}
	s := &Switch{Name: said(about[sysName]), About: said(about[sysDescr]), Object: strings.TrimPrefix(text(about[sysObjectID]), "."), MACs: []string{}, Ports: []Port{}, Says: []string{}}
	own := map[string]bool{}
	for _, oid := range []string{dot1dBaseBridgeAddress, bareBridgeAddress, lldpLocChassisID} {
		if b, ok := octets(about[oid]); ok {
			if mac := hardware(b); mac != "" {
				own[mac] = true
				if s.ID == "" {
					s.ID = mac
				}
			}
		}
	}

	t := &tables{ctx: ctx, a: a}
	types, up, on := t.numbers(ifType), t.numbers(ifOperStatus), t.numbers(ifAdminStatus)
	names, descrs, aliases := t.numbers(ifName), t.numbers(ifDescr), t.numbers(ifAlias)
	fast, slow, macs := t.numbers(ifHighSpeed), t.numbers(ifSpeed), t.numbers(ifPhysAddress)
	base := t.numbers(dot1dBasePortIfIndex)
	within := t.numbers(dot3adAggPortAttachedAgg)
	if t.err != nil {
		return nil, t.err
	}
	bridged := map[int]bool{}
	for _, v := range base {
		bridged[whole(v)] = true
	}
	ports := map[int]*Port{}
	of := map[string]int{} // whose port has this hardware address: where several have it, nobody's
	for n, v := range types {
		if b, ok := octets(macs[n]); ok {
			if mac := hardware(b); mac != "" {
				own[mac] = true
				if _, taken := of[mac]; taken {
					of[mac] = 0
				} else {
					of[mac] = n
				}
			}
		}
		if kind := whole(v); !cabled[kind] && kind != bundled {
			continue
		}
		p := &Port{N: n, Name: said(names[n]), Label: said(aliases[n]), On: whole(on[n]) != 2, Up: whole(up[n]) == 1, Mbps: whole(fast[n])}
		if p.Name == "" {
			p.Name = said(descrs[n])
		}
		if p.Name == "" {
			p.Name = strconv.Itoa(n)
		}
		if p.Label == p.Name {
			p.Label = ""
		}
		if p.Mbps == 0 {
			p.Mbps = whole(slow[n]) / 1_000_000
		}
		ports[n] = p
	}
	// Some agents list other interfaces than the ports of their bridge: then those are the ports, by the bridge's own table.
	if len(bridged) > 0 && !slices.ContainsFunc(slices.Collect(maps.Keys(bridged)), func(n int) bool { return ports[n] != nil }) {
		clear(ports)
		for n, v := range base {
			ports[whole(v)] = &Port{N: whole(v), Name: strconv.Itoa(n), On: true}
		}
	}
	// A bundle nothing is in is no port.
	for n, p := range ports {
		if whole(types[n]) == bundled && !bridged[n] && !p.Up {
			delete(ports, n)
		}
	}
	for n, v := range within {
		if to := whole(v); to != 0 && to != n && ports[n] != nil && ports[to] != nil {
			ports[n].Within = to
		}
	}

	// A bridge port's number is not its interface's: the bridge says which is which, and an agent without that table counts them alike.
	ofBridge := func(n int) *Port {
		if v, ok := base[n]; ok {
			return ports[whole(v)]
		}
		if len(base) == 0 {
			return ports[n]
		}
		return nil
	}
	s.neighbours(t, ports, ofBridge, names, descrs, of, own)
	s.tree(t, ports, ofBridge, own)
	s.heard(t, ports, ofBridge, own)
	if t.err != nil {
		return nil, t.err
	}

	// The switch itself, as one of its interfaces: no part of its own bridge, with the bridge's address and nobody on it.
	for n, p := range ports {
		if b, ok := octets(macs[n]); ok && len(bridged) > 0 && !bridged[n] && p.Within == 0 && len(p.Near) == 0 && hardware(b) == s.ID {
			delete(ports, n)
		}
	}

	// What is heard on a port, or names itself there, has a cable to it.
	for _, p := range ports {
		p.Up = p.Up || types[p.N].Value == nil && len(p.Heard)+len(p.Near) > 0
	}
	s.MACs = slices.Sorted(maps.Keys(own))
	for _, n := range slices.Sorted(maps.Keys(ports)) {
		s.Ports = append(s.Ports, *ports[n])
	}
	return s, nil
}

// neighbours reads who names itself on which port.
func (s *Switch) neighbours(t *tables, ports map[int]*Port, ofBridge func(int) *Port, names, descrs map[int]gosnmp.SnmpPDU, of map[string]int, own map[string]bool) {
	ids := t.column(lldpRemEntry + ".5")
	if len(ids) == 0 {
		// None now: an agent that counts their changes, or names its ports for them, listens all the same.
		if len(t.column(lldpLocPortID)) > 0 {
			s.Says = append(s.Says, saysNeighbours)
		}
		return
	}
	s.Says = append(s.Says, saysNeighbours)
	kinds := t.column(lldpRemEntry + ".4")
	portKinds, portIDs, portAbouts := t.column(lldpRemEntry+".6"), t.column(lldpRemEntry+".7"), t.column(lldpRemEntry+".8")
	sysNames, abouts, is := t.column(lldpRemEntry+".9"), t.column(lldpRemEntry+".10"), t.column(lldpRemEntry+".12")
	locKinds, locIDs, locAbouts := t.numbers(lldpLocPortIDKind), t.numbers(lldpLocPortID), t.numbers(lldpLocPortDesc)
	addresses := map[string][]string{}
	for index := range t.column(lldpRemManAddr) {
		// timeMark.port.neighbour.addressKind.length.address…: an IPv4 address is kind 1 and four arcs.
		p := strings.Split(index, ".")
		if len(p) != 9 || p[3] != "1" || p[4] != "4" {
			continue
		}
		a, err := netip.ParseAddr(strings.Join(p[5:], "."))
		if key := strings.Join(p[1:3], "."); err == nil && a.IsGlobalUnicast() && !slices.Contains(addresses[key], a.String()) {
			addresses[key] = append(addresses[key], a.String())
		}
	}

	// The standard gives LLDP's port the bridge port's number; some agents give it the interface's, others one of their
	// own. What the port is called for its neighbours comes first, as it leaves no doubt.
	port := func(n int) *Port {
		id, about := said(locIDs[n]), said(locAbouts[n])
		if b, ok := octets(locIDs[n]); ok && whole(locKinds[n]) == 3 {
			if p := ports[of[hardware(b)]]; p != nil {
				return p
			}
		}
		for _, called := range []string{id, about} {
			var found *Port
			for i, p := range ports {
				if called != "" && (p.Name == called || p.Label == called || said(names[i]) == called || said(descrs[i]) == called) {
					if found != nil {
						found = nil
						break
					}
					found = p
				}
			}
			if found != nil {
				return found
			}
		}
		if p := ofBridge(n); p != nil {
			return p
		}
		return ports[n]
	}
	keys := slices.Sorted(maps.Keys(ids))
	for _, index := range keys {
		// timeMark.port.neighbour
		at := strings.Split(index, ".")
		if len(at) != 3 {
			continue
		}
		n, _ := strconv.Atoi(at[1])
		p := port(n)
		if p == nil {
			continue
		}
		nb := Neighbour{ID: chassis(whole(kinds[index]), ids[index]), PortAbout: said(portAbouts[index]), Name: said(sysNames[index]), About: said(abouts[index]), Is: does(is[index])}
		if whole(portKinds[index]) == 3 {
			if b, ok := octets(portIDs[index]); ok {
				nb.Port = hardware(b)
			}
		}
		if nb.Port == "" {
			nb.Port = said(portIDs[index])
		}
		nb.Addresses = addresses[strings.Join(at[1:], ".")]
		slices.Sort(nb.Addresses)
		// A switch that hears itself has a loop, not a neighbour.
		if nb.ID == "" || own[nb.ID] {
			continue
		}
		if !slices.ContainsFunc(p.Near, func(x Neighbour) bool { return x.ID == nb.ID && x.Port == nb.Port }) {
			p.Near = append(p.Near, nb)
		}
	}
}

// chassis is what a neighbour names itself by, in the kinds of the standard (4: hardware address, 5: network address).
func chassis(kind int, v gosnmp.SnmpPDU) string {
	b, ok := octets(v)
	if ok && kind == 4 {
		return hardware(b)
	}
	if ok && kind == 5 && len(b) == 5 && b[0] == 1 {
		return netip.AddrFrom4([4]byte(b[1:])).String()
	}
	return said(v)
}

// capabilities are the bits of LldpSystemCapabilitiesMap, the first the highest of its first octet.
var capabilities = []string{"other", "repeater", "bridge", "wireless", "router", "phone", "docsis", "station"}

func does(v gosnmp.SnmpPDU) []string {
	b, ok := octets(v)
	if !ok || len(b) == 0 {
		return nil
	}
	// Some agents write the bits out as text: "28 00 2 4".
	if len(b) > 2 {
		first, _, _ := strings.Cut(string(b), " ")
		if d, err := hex.DecodeString(first); err == nil && len(d) == 1 {
			b = d
		}
	}
	var out []string
	for i, name := range capabilities {
		if b[0]&(0x80>>i) != 0 {
			out = append(out, name)
		}
	}
	return out
}

// tree reads which switch the spanning tree sees on a port, and which ports it holds back.
func (s *Switch) tree(t *tables, ports map[int]*Port, ofBridge func(int) *Port, own map[string]bool) {
	states := t.numbers(dot1dStpPortState)
	if len(states) == 0 {
		return
	}
	s.Says = append(s.Says, saysTree)
	bridges := t.numbers(dot1dStpPortDesignBridge)
	for n, v := range states {
		p := ofBridge(n)
		if p == nil || !p.Up {
			continue
		}
		p.Blocked = whole(v) == 2
		// Two octets of priority, then the bridge address.
		if b, ok := octets(bridges[n]); ok && len(b) == 8 {
			if mac := hardware(b[2:]); mac != "" && !own[mac] {
				p.Tree = mac
			}
		}
	}
}

// heard reads whose hardware addresses are heard on which port.
func (s *Switch) heard(t *tables, ports map[int]*Port, ofBridge func(int) *Port, own map[string]bool) {
	at := map[int]map[string]bool{}
	take := func(rows map[string]gosnmp.SnmpPDU, of func(int) *Port) {
		for index, v := range rows {
			mac := indexed(index)
			if mac == "" || own[mac] {
				continue
			}
			if p := of(whole(v)); p != nil {
				if at[p.N] == nil {
					at[p.N] = map[string]bool{}
				}
				at[p.N][mac] = true
			}
		}
	}
	take(t.column(dot1qTpFdbPort), ofBridge)
	take(t.column(dot1dTpFdbPort), ofBridge)
	if strings.HasPrefix(s.Object, ciscoEnterprise) && t.err == nil {
		s.byVlan(t, ports, take)
	}
	if t.err != nil || len(at) == 0 {
		return
	}
	s.Says = append(s.Says, saysAddresses)
	total := 0
	for _, n := range slices.SortedFunc(maps.Keys(at), func(a, b int) int { return len(at[a]) - len(at[b]) }) {
		if total += len(at[n]); total > heardMost {
			s.Short = true
			break
		}
		ports[n].Heard = slices.Sorted(maps.Keys(at[n]))
	}
}

// byVlan reads the tables of a switch that keeps one for each VLAN.
func (s *Switch) byVlan(t *tables, ports map[int]*Port, take func(map[string]gosnmp.SnmpPDU, func(int) *Port)) {
	var vlans []int
	for index := range t.column(vtpVlanState) {
		_, last, _ := strings.Cut(index, ".")
		// 1002 to 1005 are kept for networks nobody has.
		if n, err := strconv.Atoi(last); err == nil && n > 0 && (n < 1002 || n > 1005) {
			vlans = append(vlans, n)
		}
	}
	slices.Sort(vlans)
	for _, n := range vlans[:min(len(vlans), vlansMost)] {
		a, done, err := t.a.vlan(n)
		if err != nil {
			t.err = err
			return
		}
		v := &tables{ctx: t.ctx, a: a}
		rows := v.column(dot1dTpFdbPort)
		var base map[int]gosnmp.SnmpPDU
		if len(rows) > 0 {
			base = v.numbers(dot1dBasePortIfIndex)
		}
		done()
		if v.err != nil {
			// An agent that does not serve its VLANs apart stays silent: what it said already is all there is.
			if errors.Is(v.err, errSilent) {
				return
			}
			t.err = v.err
			return
		}
		take(rows, func(n int) *Port { return ports[whole(base[n])] })
	}
}

var errSilent = errors.New("no answer")

// ── over the wire ──

// line is an agent asked over a client of its own, so that a long table keeps no tag waiting.
type line struct {
	g   *gosnmp.GoSNMP
	cfg Config
}

func (c Config) open(ctx context.Context) (*line, error) {
	g, err := c.client()
	if err != nil {
		return nil, err
	}
	g.Context = ctx
	g.MaxRepetitions = 25
	// Some agents give a table's rows out of order: what counts is that a walk ends, and each has an end of its own.
	g.AppOpts = map[string]any{"c": true}
	if err := g.Connect(); err != nil {
		return nil, fmt.Errorf("the agent at %s: %w", c.Host, err)
	}
	return &line{g: g, cfg: c}, nil
}

func (l *line) close() { _ = l.g.Conn.Close() }

func (l *line) get(ctx context.Context, oids ...string) (map[string]gosnmp.SnmpPDU, error) {
	l.g.Context = ctx
	out := map[string]gosnmp.SnmpPDU{}
	ask := func(oids []string) error {
		r, err := l.g.Get(oids)
		if err != nil {
			return explain(err, l.cfg)
		}
		for _, v := range r.Variables {
			switch v.Type {
			case gosnmp.NoSuchObject, gosnmp.NoSuchInstance, gosnmp.EndOfMibView, gosnmp.Null:
			default:
				out[strings.TrimPrefix(v.Name, ".")] = v
			}
		}
		return nil
	}
	// A v1 agent refuses the whole request for one object it does not have.
	if l.g.Version == gosnmp.Version1 {
		for _, o := range oids {
			if err := ask([]string{o}); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return out, ask(oids)
}

// rowsMost: rows of one column read at most.
const rowsMost = 20_000

func (l *line) walk(ctx context.Context, column string, each func(string, gosnmp.SnmpPDU)) error {
	l.g.Context = ctx
	seen := 0
	last := ""
	walk := l.g.BulkWalk
	if l.g.Version == gosnmp.Version1 {
		walk = l.g.Walk
	}
	err := walk(column, func(v gosnmp.SnmpPDU) error {
		name := strings.TrimPrefix(v.Name, ".")
		// The same row again: an agent that goes round.
		if seen++; seen > rowsMost || name == last {
			return errStop
		}
		last = name
		if index, ok := strings.CutPrefix(name, column+"."); ok {
			each(index, v)
		}
		return nil
	})
	if err == nil || errors.Is(err, errStop) {
		return nil
	}
	if strings.Contains(err.Error(), "timeout") {
		return fmt.Errorf("%w: %w", errSilent, explain(err, l.cfg))
	}
	return explain(err, l.cfg)
}

func (l *line) vlan(n int) (asker, func(), error) {
	c := l.cfg
	if c.Version == "v3" {
		c.ContextName = fmt.Sprintf("vlan-%d", n)
	} else {
		c.Community = fmt.Sprintf("%s@%d", c.Community, n)
	}
	o, err := c.open(l.g.Context)
	if err != nil {
		return nil, nil, err
	}
	o.g.Retries = 0
	return o, o.close, nil
}
