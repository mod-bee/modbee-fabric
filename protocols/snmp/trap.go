// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

// Notifications: the traps and informs an agent sends on its own (a link down, a cold start, a UPS on battery), taken
// as they come and reported to the points that ask for them at once (no poll). One UDP socket per port (162 by default)
// serves every connection that listens on it; a notification goes to the connections whose agent's address sent it
// (as snmptrapd's authCommunity SOURCE), and is taken only with the connection's credentials:
//
//   - SNMPv1 and SNMPv2c: the connection's trap community (else its community). A v1 Trap-PDU is translated into the
//     SNMPv2 form as RFC 3584 3.1 says (sysUpTime.0 from its time-stamp, snmpTrapOID.0 from its generic and specific
//     trap), with snmpTrapAddress.0 and snmpTrapEnterprise.0 appended as net-snmp's snmptrapd appends them (not
//     snmpTrapCommunity.0: the community is a secret the gateway keeps).
//   - SNMPv3 (USM, RFC 3414): the connection's user, its keys localized with the sender's msgAuthoritativeEngineID (the
//     sender of a notification that expects no answer is authoritative: RFC 3414 1.5.1), at no lower a security level
//     than the connection's (as snmptrapd's authUser LEVEL), and inside the time window of the sender's engine as RFC
//     3414 3.2.7 b keeps it (a replayed trap is refused).
//
// An InformRequest is answered with a Response of the same request-id and variable bindings (RFC 3416 4.2.7) once it
// is taken. An SNMPv3 inform is not taken: its receiver is the authoritative engine, and the gateway has no
// snmpEngineID of its own (nor the persistent snmpEngineBoots RFC 3414 2.2.2 asks of one).
//
// A notification no connection takes is dropped and counted (trap:dropped), with why, on the connections of its kind
// (SNMPv3, or v1 and v2c) at its address, or on all of them there when none is of its kind.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gosnmp/gosnmp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	snmpTrapOID        = "1.3.6.1.6.3.1.1.4.1.0" // SNMPv2-MIB (RFC 3418)
	snmpTrapEnterprise = "1.3.6.1.6.3.1.1.4.3.0"
	snmpTraps          = "1.3.6.1.6.3.1.1.5"    // coldStart is snmpTraps.1 … egpNeighborLoss snmpTraps.6
	snmpTrapAddress    = "1.3.6.1.6.3.18.1.3.0" // SNMP-COMMUNITY-MIB (RFC 3584)

	defaultTrapPort = 162
	timeWindow      = 150        // seconds (RFC 3414 2.2.3)
	bootsMax        = 2147483647 // an snmpEngineBoots that has reached it is latched (RFC 3414 2.2.2)
)

// ── points ──

// trapPoint is a point a notification sets: the count of the traps of a trap OID ("*": of every trap), a variable
// binding of the newest of them, or the notifications dropped.
type trapPoint struct {
	trap    string // its snmpTrapOID, "*" any
	varbind string // "": the count
	dropped bool
}

// trapAddress reads a point's address as a trap point: trap:<trap OID>[/<varbind OID>], trap:*[/<varbind OID>] or
// trap:dropped. ok is false for an address that is not one (an OID to read); err says why one is malformed.
func trapAddress(address string) (p trapPoint, normalized string, ok bool, err error) {
	a := strings.TrimSpace(address)
	if len(a) < 5 || !strings.EqualFold(a[:5], "trap:") {
		return trapPoint{}, "", false, nil
	}
	rest := a[5:]
	if strings.EqualFold(rest, "dropped") {
		return trapPoint{dropped: true}, "trap:dropped", true, nil
	}
	trap, vb, hasVB := strings.Cut(rest, "/")
	if trap != "*" {
		if trap, err = oid(trap); err != nil {
			return trapPoint{}, "", true, fmt.Errorf("%q: trap:<trap OID>, trap:<trap OID>/<varbind OID>, trap:* or trap:dropped (the trap OID is the snmpTrapOID.0 the agent sends, 1.3.6.1.6.3.1.1.5.3 is linkDown)", address)
		}
	}
	p.trap, normalized = trap, "trap:"+trap
	if hasVB {
		if p.varbind, err = oid(vb); err != nil {
			return trapPoint{}, "", true, fmt.Errorf("%q: the variable binding after / is an OID (1.3.6.1.2.1.2.2.1.1 is ifIndex)", address)
		}
		normalized += "/" + p.varbind
	}
	return p, normalized, true, nil
}

func (p trapPoint) validate(w pb.WireType) error {
	if !wireTypes[w] {
		return fmt.Errorf("a trap point is read as int32, uint32, uint64 or text, not %s", strings.ToLower(w.String()))
	}
	if p.varbind == "" && !p.dropped && w == pb.WireType_STRING {
		return errors.New("a trap's count is a number (a variable binding of it, trap:<trap OID>/<OID>, may be text)")
	}
	return nil
}

// ── what a connection has received ──

// notice is a notification taken: its variable bindings in the SNMPv2 form (sysUpTime.0, snmpTrapOID.0, the rest) and
// when it came.
type notice struct {
	at   int64
	trap string
	vars []gosnmp.SnmpPDU
}

// book is what one connection has received, kept across its reconnects (a count does not start again when the agent
// was away for a while): by connection id, so a device of the PLC or a connection of the gateway keeps its own.
type book struct {
	mu      sync.Mutex
	counts  map[string]uint64 // by trap OID, "*" every trap
	countAt map[string]int64
	last    map[string]*notice // the newest by trap OID, "*" the newest of all
	dropped uint64
	why     string
	dropAt  int64
	// engines: the local notion of each sending SNMPv3 engine's boots and time (RFC 3414 3.2.7 b)
	engines map[string]*engineClock
	// usm: the connection's user with its keys localized for the engine that sent last (localizing takes a million
	// bytes of hashing); usmFor the credentials it is for
	usm    *gosnmp.UsmSecurityParameters
	usmFor string
}

type engineClock struct {
	boots, time, latest uint32
	at                  time.Time
}

var books = struct {
	sync.Mutex
	m map[string]*book
}{m: map[string]*book{}}

// bookFor is the book of a connection id ("": one of its own).
func bookFor(id string) *book {
	if id == "" {
		return newBook()
	}
	books.Lock()
	defer books.Unlock()
	b := books.m[id]
	if b == nil {
		b = newBook()
		books.m[id] = b
	}
	return b
}

func newBook() *book {
	return &book{counts: map[string]uint64{}, countAt: map[string]int64{}, last: map[string]*notice{}, engines: map[string]*engineClock{}}
}

// value is a trap point's value now (nil: none yet).
func (b *book) value(it *pb.Item, p trapPoint, now int64) *pb.Value {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := it.GetItemId()
	switch {
	case p.dropped:
		at := b.dropAt
		if at == 0 {
			at = now
		}
		if it.GetWireType() == pb.WireType_STRING {
			return drv.ToValue(id, b.why, at)
		}
		return number(it, b.dropped, at)
	case p.varbind == "":
		at := b.countAt[p.trap]
		if at == 0 {
			at = now
		}
		return number(it, b.counts[p.trap], at)
	}
	n := b.last[p.trap]
	if n == nil {
		return nil
	}
	for _, v := range n.vars {
		if strings.TrimPrefix(v.Name, ".") == p.varbind {
			return valueFor(it, v, n.at)
		}
	}
	return drv.Bad(id, drv.QualityBad, n.at) // the newest such trap had no such variable binding
}

// number is a count as the point's wire type holds it.
func number(it *pb.Item, n uint64, at int64) *pb.Value {
	if it.GetWireType() == pb.WireType_INT32 {
		return drv.ToValue(it.GetItemId(), int64(int32(n)), at) // wraps as a Counter32 does
	}
	if it.GetWireType() == pb.WireType_UINT32 {
		return drv.ToValue(it.GetItemId(), uint64(uint32(n)), at)
	}
	return drv.ToValue(it.GetItemId(), n, at)
}

// timely: an authenticated message of an engine that is not the gateway's is inside its time window, the local notion
// of the engine's boots and time updated first (RFC 3414 3.2.7 b). An engine not heard before is taken as it comes
// (3.2.3 a: a non-authoritative engine may make a new entry and go on). b.mu held.
func (b *book) timely(engine string, boots, t uint32, now time.Time) bool {
	e := b.engines[engine]
	if e == nil {
		e = &engineClock{at: now}
		b.engines[engine] = e
	}
	if boots > e.boots || boots == e.boots && t > e.latest {
		e.boots, e.time, e.latest, e.at = boots, t, t, now
	}
	notion := int64(e.time) + int64(now.Sub(e.at)/time.Second)
	return e.boots != bootsMax && boots >= e.boots && !(boots == e.boots && int64(t) < notion-timeWindow)
}

// ── a listening socket ──

// sub is one subscription's interest in notifications: the agent's addresses, its credentials, its trap points.
type sub struct {
	conn   string // the connection, for Trace
	cfg    Config
	from   map[netip.Addr]bool
	book   *book
	items  []*pb.Item
	points []trapPoint
	report func([]*pb.Value)
}

type listener struct {
	port int
	pc   *net.UDPConn
	mu   sync.Mutex
	subs map[*sub]bool
}

var listeners = struct {
	sync.Mutex
	m map[int]*listener
}{m: map[int]*listener{}}

// listen adds s to the socket of its port (opened for the first); the returned func takes it off (and closes the
// socket after the last).
func listen(port int, s *sub) (func(), error) {
	listeners.Lock()
	defer listeners.Unlock()
	l := listeners.m[port]
	if l == nil {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		if err != nil {
			return nil, trapPortError(port, err)
		}
		l = &listener{port: port, pc: pc, subs: map[*sub]bool{}}
		listeners.m[port] = l
		go l.serve()
	}
	l.mu.Lock()
	l.subs[s] = true
	l.mu.Unlock()
	return func() {
		listeners.Lock()
		defer listeners.Unlock()
		l.mu.Lock()
		delete(l.subs, s)
		empty := len(l.subs) == 0
		l.mu.Unlock()
		if empty && listeners.m[port] == l {
			delete(listeners.m, port)
			_ = l.pc.Close()
		}
	}, nil
}

// trapPortError says why the trap port could not be opened.
func trapPortError(port int, err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "permission denied") && port < 1024:
		return fmt.Errorf("the trap port %d: %w (a port below 1024 needs CAP_NET_BIND_SERVICE, or set a port of 1024 or above on the device and send its traps there)", port, err)
	case strings.Contains(msg, "address already in use"):
		return fmt.Errorf("the trap port %d is held by another program (snmptrapd?): %w", port, err)
	}
	return fmt.Errorf("the trap port %d: %w", port, err)
}

func (l *listener) serve() {
	buf := make([]byte, 65536)
	for {
		n, from, err := l.pc.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		at := time.Now()
		msg := make([]byte, n)
		copy(msg, buf[:n])
		l.handle(msg, from, at)
	}
}

// handle takes one datagram: to the connections of its sender, each with its own credentials; an inform is answered
// once one took it.
func (l *listener) handle(msg []byte, from *net.UDPAddr, at time.Time) {
	src := from.AddrPort().Addr().Unmap()
	l.mu.Lock()
	byBook := map[*book][]*sub{}
	var order []*book
	for s := range l.subs {
		if !s.from[src] {
			continue
		}
		if byBook[s.book] == nil {
			order = append(order, s.book)
		}
		byBook[s.book] = append(byBook[s.book], s)
	}
	l.mu.Unlock()
	if len(order) == 0 {
		return // from no agent of ours (as snmptrapd's authCommunity SOURCE)
	}
	version, versionOK := versionOf(msg)
	var inform *gosnmp.SnmpPacket
	took := false
	why := map[*book]string{}
	for _, b := range order {
		subs := byBook[b]
		var n *notice
		var pkt *gosnmp.SnmpPacket
		var reason string
		if !versionOK {
			reason = "not an SNMP message"
		} else {
			n, pkt, reason = b.take(subs[0].cfg, version, msg, at)
		}
		if n == nil {
			why[b] = reason
			continue
		}
		took = true
		if pkt.PDUType == gosnmp.InformRequest {
			inform = pkt
		}
		b.record(n)
		for _, s := range subs {
			drv.Trace(s.conn, "rx", msg, fmt.Sprintf("%s %s", kindOf(pkt), n.trap))
			s.deliver(n)
		}
	}
	if !took {
		// counted on the connections of the message's kind (SNMPv3, or v1 and v2c), or on every one when none is
		var mine []*book
		for _, b := range order {
			if versionOK && (version == 3) == (byBook[b][0].cfg.Version == "v3") {
				mine = append(mine, b)
			}
		}
		if len(mine) == 0 {
			mine = order
		}
		for _, b := range mine {
			b.drop(why[b], at)
			for _, s := range byBook[b] {
				drv.Trace(s.conn, "rx", msg, "dropped: "+why[b])
				s.deliverDropped()
			}
		}
		return
	}
	if inform != nil {
		l.answer(inform, from)
	}
}

func kindOf(p *gosnmp.SnmpPacket) string {
	switch {
	case p.PDUType == gosnmp.InformRequest:
		return "inform"
	case p.Version == gosnmp.Version1:
		return "SNMPv1 trap"
	}
	return "trap"
}

// answer acknowledges an inform: a Response with its request-id and variable bindings, no error (RFC 3416 4.2.7).
func (l *listener) answer(p *gosnmp.SnmpPacket, to *net.UDPAddr) {
	r := *p
	r.PDUType, r.Error, r.ErrorIndex = gosnmp.GetResponse, gosnmp.NoError, 0
	out, err := r.MarshalMsg()
	if err != nil {
		return
	}
	_, _ = l.pc.WriteToUDP(out, to)
}

// versionOf is an SNMP message's msgVersion (0 v1, 1 v2c, 3 v3): the INTEGER first in its SEQUENCE.
func versionOf(msg []byte) (int, bool) {
	if len(msg) < 2 || msg[0] != 0x30 {
		return 0, false
	}
	i := 2
	if msg[1]&0x80 != 0 {
		i += int(msg[1] & 0x7f)
	}
	if i+3 > len(msg) || msg[i] != 0x02 || msg[i+1] != 1 {
		return 0, false
	}
	return int(msg[i+2]), true
}

// take reads a notification with a connection's credentials: the notification in the SNMPv2 form and its packet, or
// why it is not taken.
func (b *book) take(c Config, version int, msg []byte, at time.Time) (*notice, *gosnmp.SnmpPacket, string) {
	v3 := c.Version == "v3"
	var p *gosnmp.SnmpPacket
	switch version {
	case 0, 1:
		if v3 {
			return nil, nil, fmt.Sprintf("an SNMPv%s notification to an SNMPv3 device", map[int]string{0: "1", 1: "2c"}[version])
		}
		var err error
		if p, err = (&gosnmp.GoSNMP{}).UnmarshalTrap(msg, false); err != nil {
			return nil, nil, fmt.Sprintf("not a notification (%v)", err)
		}
		want := c.TrapCommunity
		if want == "" {
			want = c.Community
		}
		if subtle.ConstantTimeCompare([]byte(p.Community), []byte(want)) != 1 {
			return nil, nil, "not the device's community (snmpInBadCommunityNames)"
		}
	case 3:
		if !v3 {
			return nil, nil, "an SNMPv3 notification to an SNMP " + orDefault(c.Version, "v2c") + " device"
		}
		var why string
		if p, why = b.user(c, msg, at); p == nil {
			return nil, nil, why
		}
	default:
		return nil, nil, fmt.Sprintf("SNMP message version %d", version)
	}
	n := &notice{at: at.UnixMilli()}
	switch {
	case p.Version == gosnmp.Version1 && p.PDUType == gosnmp.Trap:
		vars, err := fromV1(p)
		if err != nil {
			return nil, nil, err.Error()
		}
		n.vars = vars
	case p.Version != gosnmp.Version1 && p.PDUType == gosnmp.SNMPv2Trap,
		p.Version == gosnmp.Version2c && p.PDUType == gosnmp.InformRequest:
		// "The first two variable bindings … are sysUpTime.0 and snmpTrapOID.0 respectively" (RFC 3416 4.2.6, 4.2.7)
		if len(p.Variables) < 2 || strings.TrimPrefix(p.Variables[0].Name, ".") != sysUpTime ||
			strings.TrimPrefix(p.Variables[1].Name, ".") != snmpTrapOID || p.Variables[1].Type != gosnmp.ObjectIdentifier {
			return nil, nil, "not sysUpTime.0 and snmpTrapOID.0 first"
		}
		n.vars = p.Variables
	case p.Version == gosnmp.Version3 && p.PDUType == gosnmp.InformRequest:
		return nil, nil, "an SNMPv3 inform: SNMPv3 traps are taken, not informs (no local engine ID)"
	default:
		return nil, nil, fmt.Sprintf("a %v PDU, not a notification", p.PDUType)
	}
	n.trap = strings.TrimPrefix(fmt.Sprint(n.vars[1].Value), ".")
	return n, p, ""
}

// user reads an SNMPv3 message as the connection's user (RFC 3414 3.2): its user name, its authentication and
// privacy with the keys localized for the sender's engine, no lower a level than the device's, inside the time window.
func (b *book) user(c Config, msg []byte, at time.Time) (*gosnmp.SnmpPacket, string) {
	g, err := c.client()
	if err != nil {
		return nil, err.Error()
	}
	usm := g.SecurityParameters.(*gosnmp.UsmSecurityParameters)
	creds, _ := json.Marshal([]any{usm.UserName, usm.AuthenticationProtocol, usm.AuthenticationPassphrase, usm.PrivacyProtocol, usm.PrivacyPassphrase})
	b.mu.Lock()
	if b.usmFor != string(creds) || b.usm == nil {
		b.usm, b.usmFor = usm, string(creds)
	}
	tmpl := b.usm.Copy()
	b.mu.Unlock()
	cp := make([]byte, len(msg)) // the message is changed as it is read (its MAC blanked)
	copy(cp, msg)
	r := &gosnmp.GoSNMP{Version: gosnmp.Version3, SecurityModel: gosnmp.UserSecurityModel, MsgFlags: g.MsgFlags, SecurityParameters: tmpl}
	p, err := r.UnmarshalTrap(cp, true)
	if err != nil {
		return nil, explainUSM(err)
	}
	got, ok := p.SecurityParameters.(*gosnmp.UsmSecurityParameters)
	if !ok {
		return nil, "not a USM message"
	}
	if got.UserName == "" && got.AuthoritativeEngineID == "" {
		// an engine ID discovery (RFC 3414 4), the first step of an SNMPv3 inform
		return nil, "an SNMPv3 inform's engine ID discovery: SNMPv3 informs are not taken"
	}
	if p.MsgFlags&gosnmp.AuthPriv < g.MsgFlags&gosnmp.AuthPriv {
		return nil, fmt.Sprintf("security level %s, below the device's %s", p.MsgFlags&gosnmp.AuthPriv, g.MsgFlags&gosnmp.AuthPriv)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.MsgFlags&gosnmp.AuthNoPriv != 0 && !b.timely(got.AuthoritativeEngineID, got.AuthoritativeEngineBoots, got.AuthoritativeEngineTime, at) {
		return nil, fmt.Sprintf("outside the time window: boots %d, time %d (usmStatsNotInTimeWindows)", got.AuthoritativeEngineBoots, got.AuthoritativeEngineTime)
	}
	if b.usmFor == string(creds) {
		b.usm = got.Copy().(*gosnmp.UsmSecurityParameters) // its keys are localized for this engine now
	}
	return p, ""
}

// explainUSM words gosnmp's refusal of an SNMPv3 message as RFC 3414's counters name it.
func explainUSM(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unknown user name"):
		return "not the device's user (usmStatsUnknownUserNames)"
	case strings.Contains(msg, "not authentic"):
		return "wrong authentication password or protocol (usmStatsWrongDigests)"
	case strings.Contains(msg, "requires authentication"):
		return "unauthenticated, for a user with authentication"
	case strings.Contains(msg, "decrypt"), strings.Contains(msg, "privacy"):
		return "wrong privacy password or protocol (usmStatsDecryptionErrors)"
	}
	return fmt.Sprintf("not an SNMPv3 message of the device's user: %v", err)
}

// fromV1 is an SNMPv1 Trap-PDU in the SNMPv2 form (RFC 3584 3.1): sysUpTime.0 its time-stamp, snmpTrapOID.0 snmpTraps.
// (generic-trap + 1), or for enterpriseSpecific(6) the enterprise, 0 and the specific-trap; then its variable
// bindings; then, as net-snmp's snmptrapd appends them when the agent did not send them, snmpTrapAddress.0 (the
// agent-addr, unless 0.0.0.0) and snmpTrapEnterprise.0.
func fromV1(p *gosnmp.SnmpPacket) ([]gosnmp.SnmpPDU, error) {
	enterprise := strings.TrimPrefix(p.Enterprise, ".")
	var trap string
	switch g := p.GenericTrap; {
	case g >= 0 && g <= 5:
		trap = fmt.Sprintf("%s.%d", snmpTraps, g+1)
	case g == 6:
		if _, err := oid(enterprise); err != nil {
			return nil, errors.New("an enterprise-specific SNMPv1 trap without an enterprise OID")
		}
		trap = fmt.Sprintf("%s.0.%d", enterprise, p.SpecificTrap)
	default:
		return nil, fmt.Errorf("an SNMPv1 trap of generic-trap %d (0 to 6)", g)
	}
	vars := []gosnmp.SnmpPDU{
		{Name: sysUpTime, Type: gosnmp.TimeTicks, Value: uint32(p.Timestamp)},
		{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: trap},
	}
	vars = append(vars, p.Variables...)
	has := func(o string) bool {
		for _, v := range p.Variables {
			if strings.TrimPrefix(v.Name, ".") == o {
				return true
			}
		}
		return false
	}
	if !has(snmpTrapAddress) && p.AgentAddress != "" && p.AgentAddress != "0.0.0.0" {
		vars = append(vars, gosnmp.SnmpPDU{Name: snmpTrapAddress, Type: gosnmp.IPAddress, Value: p.AgentAddress})
	}
	if !has(snmpTrapEnterprise) && enterprise != "" {
		vars = append(vars, gosnmp.SnmpPDU{Name: snmpTrapEnterprise, Type: gosnmp.ObjectIdentifier, Value: enterprise})
	}
	return vars, nil
}

// record counts a notification taken and keeps it as the newest of its trap.
func (b *book) record(n *notice) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, k := range []string{n.trap, "*"} {
		b.counts[k]++
		b.countAt[k] = n.at
		b.last[k] = n
	}
}

func (b *book) drop(why string, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropped++
	b.why, b.dropAt = short(why), at.UnixMilli()
}

// maxWhy is the longest reason trap:dropped reads as: a STRING of the default length, 80 characters, holds all of one
// (a longer value is cut to its STRING variable, which would lose the counter's name at its end).
const maxWhy = 80

// short is a reason cut to maxWhy bytes, at a character, with "..." when cut (an error's words can be longer).
func short(s string) string {
	if len(s) <= maxWhy {
		return s
	}
	n := maxWhy - 3
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// deliver reports a notification's points: the counts of its trap and of every trap, and its variable bindings.
func (s *sub) deliver(n *notice) {
	var out []*pb.Value
	for i, p := range s.points {
		if p.dropped || p.trap != "*" && p.trap != n.trap {
			continue
		}
		if v := s.book.value(s.items[i], p, n.at); v != nil {
			out = append(out, v)
		}
	}
	if len(out) > 0 {
		s.report(out)
	}
}

func (s *sub) deliverDropped() {
	var out []*pb.Value
	for i, p := range s.points {
		if p.dropped {
			out = append(out, s.book.value(s.items[i], p, time.Now().UnixMilli()))
		}
	}
	if len(out) > 0 {
		s.report(out)
	}
}
