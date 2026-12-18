// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	linkDown = "1.3.6.1.6.3.1.1.5.3"
	ifIndex  = "1.3.6.1.2.1.2.2.1.1"
)

// agent is a stand-in SNMP agent on 127.0.0.1 that answers every GET with sysUpTime: what a connection asks to know the
// agent is there.
func agent(t *testing.T) *gosnmp.GoSNMP {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req, err := (&gosnmp.GoSNMP{}).SnmpDecodePacket(buf[:n])
			if err != nil {
				continue
			}
			req.PDUType = gosnmp.GetResponse
			req.Variables = []gosnmp.SnmpPDU{{Name: sysUpTime, Type: gosnmp.TimeTicks, Value: uint32(4200)}}
			if out, err := req.MarshalMsg(); err == nil {
				_, _ = pc.WriteToUDP(out, from)
			}
		}
	}()
	g := &gosnmp.GoSNMP{Target: "127.0.0.1", Port: uint16(pc.LocalAddr().(*net.UDPAddr).Port), Community: "public",
		Version: gosnmp.Version2c, Timeout: time.Second, Retries: 0, Context: context.Background()}
	if err := g.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Conn.Close() })
	return g
}

// freePort is a UDP port nothing listens on now.
func freePort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// reports keeps a subscription's reports in order; next takes each item's values one by one.
type reports struct {
	mu    sync.Mutex
	vals  []*pb.Value
	taken map[uint32]int
}

func (r *reports) add(v []*pb.Value) {
	r.mu.Lock()
	r.vals = append(r.vals, v...)
	r.mu.Unlock()
}

// take is item id's next value not taken yet, if one came.
func (r *reports) take(id uint32) *pb.Value {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := r.taken[id]; i < len(r.vals); i++ {
		if r.vals[i].GetItemId() == id {
			r.taken[id] = i + 1
			return r.vals[i]
		}
	}
	return nil
}

// next is item id's next value, within 2 s.
func (r *reports) next(t *testing.T, id uint32) *pb.Value {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := r.take(id); v != nil {
			return v
		}
	}
	t.Fatalf("no report of item %d", id)
	return nil
}

// none: no value of item id comes for a while.
func (r *reports) none(t *testing.T, id uint32, within time.Duration) {
	t.Helper()
	time.Sleep(within)
	if v := r.take(id); v != nil {
		t.Fatalf("item %d reported %v", id, v)
	}
}

// subscribed is a connection of cfg to a stand-in agent at 127.0.0.1, subscribed to items; its reports come on the
// returned channel.
func subscribed(t *testing.T, cfg Config, id string, items ...*pb.Item) (*conn, *reports) {
	t.Helper()
	cfg.Host = "127.0.0.1"
	c := &conn{g: agent(t), cfg: cfg, id: id, from: map[netip.Addr]bool{netip.MustParseAddr("127.0.0.1"): true}, book: bookFor(id),
		failed: make(chan error, 1)}
	r := &reports{taken: map[uint32]int{}}
	for _, it := range items {
		n, err := Protocol{}.Validate(it)
		if err != nil {
			t.Fatalf("%s: %v", it.GetAddress(), err)
		}
		it.Address = n
	}
	stop, err := c.Subscribe(context.Background(), items, 60000, r.add)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	r.mu.Lock() // what Subscribe reported before anything came
	for _, v := range r.vals {
		r.taken[v.GetItemId()] = len(r.vals)
	}
	r.mu.Unlock()
	return c, r
}

// sender is an SNMP client that sends notifications to the trap port from a source address of 127/8.
func sender(t *testing.T, port int, from string, v gosnmp.SnmpVersion, community string, set ...func(*gosnmp.GoSNMP)) *gosnmp.GoSNMP {
	t.Helper()
	g := &gosnmp.GoSNMP{Target: "127.0.0.1", Port: uint16(port), Version: v, Community: community, Timeout: time.Second, Retries: 0,
		LocalAddr: from + ":0", Context: context.Background()}
	for _, f := range set {
		f(g)
	}
	if err := g.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Conn.Close() })
	return g
}

func item(id uint32, address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: w}
}

func u(v *pb.Value) uint64 { return v.GetU() }

// An SNMPv2c trap and an inform from the agent's address with its community: the trap's count, the count of every
// trap and its variable bindings reported at once, with the trap's arrival time; the inform acknowledged with its
// variable bindings.
func TestV2cTrapAndInform(t *testing.T) {
	port := freePort(t)
	_, r := subscribed(t, Config{Version: "v2c", Community: "public", TrapPort: port}, "",
		item(1, "trap:"+linkDown, pb.WireType_UINT32),
		item(2, "TRAP:."+linkDown+"/."+ifIndex, pb.WireType_INT32),
		item(3, "trap:*", pb.WireType_UINT64),
		item(4, "trap:*/"+snmpTrapOID, pb.WireType_STRING),
		item(5, "trap:*/"+sysUpTime, pb.WireType_UINT32))
	if v := r.vals[0]; v.GetItemId() != 1 || v.GetQuality() != drv.QualityGood || u(v) != 0 {
		t.Fatalf("before a trap: %v", v)
	}
	g := sender(t, port, "127.0.0.1", gosnmp.Version2c, "public")
	sent := time.Now().UnixMilli()
	trap := gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{
		{Name: sysUpTime, Type: gosnmp.TimeTicks, Value: uint32(12345)},
		{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: "." + linkDown},
		{Name: ifIndex + ".7", Type: gosnmp.Integer, Value: 7},
		{Name: ifIndex, Type: gosnmp.Integer, Value: 3},
	}}
	if _, err := g.SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 1); u(v) != 1 || v.GetSourceTsMs() < sent || v.GetSourceTsMs() > time.Now().UnixMilli() {
		t.Fatalf("linkDown's count: %v (sent at %d)", v, sent)
	}
	if v := r.next(t, 2); v.GetI() != 3 {
		t.Fatalf("ifIndex: %v", v)
	}
	if v := r.next(t, 3); u(v) != 1 {
		t.Fatalf("every trap's count: %v", v)
	}
	if v := r.next(t, 4); v.GetS() != linkDown {
		t.Fatalf("snmpTrapOID: %v", v)
	}
	if v := r.next(t, 5); u(v) != 12345 {
		t.Fatalf("sysUpTime: %v", v)
	}

	// an inform of another trap: acknowledged; linkDown's points are not its
	trap.IsInform = true
	trap.Variables[1].Value = ".1.3.6.1.4.1.8072.2.3.0.1"
	res, err := g.SendTrap(trap)
	if err != nil {
		t.Fatalf("the inform is not acknowledged: %v", err)
	}
	if res.PDUType != gosnmp.GetResponse || res.Error != gosnmp.NoError || len(res.Variables) != 4 {
		t.Fatalf("the inform's response: %v %v %d variable bindings", res.PDUType, res.Error, len(res.Variables))
	}
	if v := r.next(t, 3); u(v) != 2 {
		t.Fatalf("every trap's count after the inform: %v", v)
	}
	r.none(t, 1, 200*time.Millisecond)
}

// An SNMPv1 trap in the SNMPv2 form (RFC 3584 3.1): snmpTrapOID.0 from its generic or specific trap, sysUpTime.0 its
// time-stamp, snmpTrapAddress.0 and snmpTrapEnterprise.0 appended.
func TestV1TrapAsV2(t *testing.T) {
	port := freePort(t)
	const enterprise = "1.3.6.1.4.1.318"
	_, r := subscribed(t, Config{Version: "v1", Community: "public", TrapPort: port}, "",
		item(1, "trap:"+enterprise+".0.5", pb.WireType_UINT32),
		item(2, "trap:"+enterprise+".0.5/"+snmpTrapEnterprise, pb.WireType_STRING),
		item(3, "trap:"+enterprise+".0.5/"+snmpTrapAddress, pb.WireType_STRING),
		item(4, "trap:"+enterprise+".0.5/"+sysUpTime, pb.WireType_UINT32),
		item(5, "trap:"+enterprise+".0.5/1.3.6.1.4.1.318.1.1.1.2.2.1.0", pb.WireType_UINT32),
		item(6, "trap:1.3.6.1.6.3.1.1.5.4", pb.WireType_UINT32))
	g := sender(t, port, "127.0.0.1", gosnmp.Version1, "public")
	if _, err := g.SendTrap(gosnmp.SnmpTrap{Enterprise: "." + enterprise, AgentAddress: "10.1.2.3", GenericTrap: 6, SpecificTrap: 5, Timestamp: 777,
		Variables: []gosnmp.SnmpPDU{{Name: "1.3.6.1.4.1.318.1.1.1.2.2.1.0", Type: gosnmp.Gauge32, Value: uint(88)}}}); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 1); u(v) != 1 {
		t.Fatalf("the enterprise-specific trap's count: %v", v)
	}
	if v := r.next(t, 2); v.GetS() != enterprise {
		t.Fatalf("snmpTrapEnterprise.0: %v", v)
	}
	if v := r.next(t, 3); v.GetS() != "10.1.2.3" {
		t.Fatalf("snmpTrapAddress.0: %v", v)
	}
	if v := r.next(t, 4); u(v) != 777 {
		t.Fatalf("sysUpTime.0: %v", v)
	}
	if v := r.next(t, 5); u(v) != 88 {
		t.Fatalf("the trap's own variable binding: %v", v)
	}
	// linkUp, generic-trap 3: snmpTraps.4
	if _, err := g.SendTrap(gosnmp.SnmpTrap{Enterprise: "." + enterprise, AgentAddress: "10.1.2.3", GenericTrap: 3, Timestamp: 778}); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 6); u(v) != 1 {
		t.Fatalf("linkUp's count: %v", v)
	}
}

// A notification with another community is dropped and counted, with why; one from another address is not the
// device's at all (neither taken nor counted).
func TestTrapCommunityAndSource(t *testing.T) {
	port := freePort(t)
	_, r := subscribed(t, Config{Version: "v2c", Community: "public", TrapCommunity: "traps", TrapPort: port}, "",
		item(1, "trap:*", pb.WireType_UINT32),
		item(2, "trap:dropped", pb.WireType_UINT32),
		item(3, "trap:dropped", pb.WireType_STRING))
	trap := gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: linkDown}}}
	if _, err := sender(t, port, "127.0.0.1", gosnmp.Version2c, "public").SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 2); u(v) != 1 {
		t.Fatalf("dropped: %v", v)
	}
	if v := r.next(t, 3); !strings.Contains(v.GetS(), "community") || len(v.GetS()) > maxWhy {
		t.Fatalf("why: %v", v)
	}
	if _, err := sender(t, port, "127.0.0.2", gosnmp.Version2c, "traps").SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	r.none(t, 1, 300*time.Millisecond)
	if _, err := sender(t, port, "127.0.0.1", gosnmp.Version2c, "traps").SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 1); u(v) != 1 {
		t.Fatalf("the trap community's trap: %v", v)
	}
}

// v3sender sends SNMPv3 traps as engine 80001F8880AABBCCDD with the given boots and time.
func v3sender(t *testing.T, port int, level gosnmp.SnmpV3MsgFlags, usm *gosnmp.UsmSecurityParameters, boots, engineTime uint32) *gosnmp.GoSNMP {
	t.Helper()
	usm.AuthoritativeEngineID, usm.AuthoritativeEngineBoots, usm.AuthoritativeEngineTime = string([]byte{0x80, 0, 0x1f, 0x88, 0x80, 0xaa, 0xbb, 0xcc, 0xdd}), boots, engineTime
	return sender(t, port, "127.0.0.1", gosnmp.Version3, "", func(g *gosnmp.GoSNMP) {
		g.SecurityModel, g.MsgFlags, g.SecurityParameters = gosnmp.UserSecurityModel, level, usm
	})
}

// An SNMPv3 trap of the device's user, its keys localized for the sender's engine, is taken; a wrong password, a
// lower security level and an old (replayed) message are dropped and counted (RFC 3414 3.2.6, 3.2.7 b).
func TestV3Trap(t *testing.T) {
	port := freePort(t)
	_, r := subscribed(t, Config{Version: "v3", User: "modbee", Security: "authPriv", AuthProto: "SHA-256", AuthPass: "modbee auth pw",
		PrivProto: "AES", PrivPass: "modbee priv pw", TrapPort: port}, "",
		item(1, "trap:"+linkDown, pb.WireType_UINT32),
		item(2, "trap:"+linkDown+"/"+ifIndex, pb.WireType_INT32),
		item(3, "trap:dropped", pb.WireType_UINT32),
		item(4, "trap:dropped", pb.WireType_STRING))
	user := func(auth, priv string) *gosnmp.UsmSecurityParameters {
		return &gosnmp.UsmSecurityParameters{UserName: "modbee", AuthenticationProtocol: gosnmp.SHA256, AuthenticationPassphrase: auth,
			PrivacyProtocol: gosnmp.AES, PrivacyPassphrase: priv}
	}
	trap := func(index int) gosnmp.SnmpTrap {
		return gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: linkDown},
			{Name: ifIndex, Type: gosnmp.Integer, Value: index}}}
	}
	if _, err := v3sender(t, port, gosnmp.AuthPriv, user("modbee auth pw", "modbee priv pw"), 5, 1000).SendTrap(trap(4)); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 1); u(v) != 1 {
		t.Fatalf("the v3 trap's count: %v", v)
	}
	if v := r.next(t, 2); v.GetI() != 4 {
		t.Fatalf("ifIndex: %v", v)
	}
	drops := []struct {
		name string
		g    *gosnmp.GoSNMP
		why  string
	}{
		{"a wrong authentication password", v3sender(t, port, gosnmp.AuthPriv, user("not the password", "modbee priv pw"), 5, 1001), "usmStatsWrongDigests"},
		{"authentication without privacy", v3sender(t, port, gosnmp.AuthNoPriv, &gosnmp.UsmSecurityParameters{UserName: "modbee",
			AuthenticationProtocol: gosnmp.SHA256, AuthenticationPassphrase: "modbee auth pw"}, 5, 1002), "below the device's"},
		{"an engine boots older than its last", v3sender(t, port, gosnmp.AuthPriv, user("modbee auth pw", "modbee priv pw"), 4, 5000), "time window"},
		{"a time 150 s older than its last", v3sender(t, port, gosnmp.AuthPriv, user("modbee auth pw", "modbee priv pw"), 5, 800), "time window"},
	}
	for i, d := range drops {
		if _, err := d.g.SendTrap(trap(9)); err != nil {
			t.Fatal(err)
		}
		if v := r.next(t, 3); u(v) != uint64(i+1) {
			t.Fatalf("%s: dropped %v", d.name, v)
		}
		if v := r.next(t, 4); !strings.Contains(v.GetS(), d.why) || len(v.GetS()) > maxWhy {
			t.Fatalf("%s: why %q", d.name, v.GetS())
		}
	}
	// a time within the window of the last: taken
	if _, err := v3sender(t, port, gosnmp.AuthPriv, user("modbee auth pw", "modbee priv pw"), 5, 900).SendTrap(trap(5)); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 1); u(v) != 2 {
		t.Fatalf("a trap 100 s behind the last: %v", v)
	}
}

// An SNMPv3 inform is not taken (the gateway has no engine ID of its own for it to be sent to): dropped, counted.
func TestV3InformDropped(t *testing.T) {
	port := freePort(t)
	_, r := subscribed(t, Config{Version: "v3", User: "modbee", Security: "authNoPriv", AuthProto: "SHA", AuthPass: "reader auth pw", TrapPort: port}, "",
		item(1, "trap:dropped", pb.WireType_STRING))
	g := sender(t, port, "127.0.0.1", gosnmp.Version3, "", func(g *gosnmp.GoSNMP) {
		g.SecurityModel, g.MsgFlags, g.Timeout = gosnmp.UserSecurityModel, gosnmp.AuthNoPriv, 300*time.Millisecond
		g.SecurityParameters = &gosnmp.UsmSecurityParameters{UserName: "modbee", AuthenticationProtocol: gosnmp.SHA, AuthenticationPassphrase: "reader auth pw"}
	})
	if _, err := g.SendTrap(gosnmp.SnmpTrap{IsInform: true, Variables: []gosnmp.SnmpPDU{{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: linkDown}}}); err == nil {
		t.Fatal("an SNMPv3 inform was answered")
	}
	// as a STRING of the default length (80) holds it: a longer value is not written into the program
	if v := r.next(t, 1); !strings.Contains(v.GetS(), "inform") || len(v.GetS()) > 80 {
		t.Fatalf("why: %q", v.GetS())
	}
}

// A connection's counts and newest values outlast its reconnects (its book is its connection id's), and a read of a
// trap point is what the notifications set.
func TestTrapsOutlastAReconnect(t *testing.T) {
	port := freePort(t)
	cfg := Config{Version: "v2c", Community: "public", TrapPort: port}
	c, r := subscribed(t, cfg, "dev-1", item(1, "trap:"+linkDown, pb.WireType_UINT32))
	trap := gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: linkDown},
		{Name: ifIndex, Type: gosnmp.Integer, Value: 2}}}
	if _, err := sender(t, port, "127.0.0.1", gosnmp.Version2c, "public").SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r.next(t, 1); u(v) != 1 {
		t.Fatalf("count: %v", v)
	}
	vals, err := c.Read(context.Background(), []*pb.Item{item(7, "trap:"+linkDown+"/"+ifIndex, pb.WireType_INT32)})
	if err != nil || vals[0].GetI() != 2 {
		t.Fatalf("a read of a trap point: %v %v", vals, err)
	}
	_, r2 := subscribed(t, cfg, "dev-1", item(1, "trap:"+linkDown, pb.WireType_UINT32))
	if v := r2.vals[0]; u(v) != 1 {
		t.Fatalf("the count after a reconnect: %v", v)
	}
}

// Trap point addresses: normalized, and a count is a number.
func TestTrapAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"trap:.1.3.6.1.6.3.1.1.5.3":          "trap:1.3.6.1.6.3.1.1.5.3",
		" TRAP:* ":                           "trap:*",
		"trap:*/.1.3.6.1.6.3.1.1.4.1.0":      "trap:*/1.3.6.1.6.3.1.1.4.1.0",
		"Trap:Dropped":                       "trap:dropped",
		"trap:1.3.6.1.4.1.9.0.1/1.3.6.1.2.1": "trap:1.3.6.1.4.1.9.0.1/1.3.6.1.2.1",
	} {
		got, err := Protocol{}.Validate(&pb.Item{Address: in, WireType: pb.WireType_UINT32})
		if err != nil || got != want {
			t.Errorf("%q: %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, bad := range []string{"trap:", "trap:1", "trap:*/x", "trap:1.3.6/", "trap:dropped/1.3.6"} {
		if _, err := (Protocol{}).Validate(&pb.Item{Address: bad, WireType: pb.WireType_UINT32}); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
	if _, err := (Protocol{}).Validate(&pb.Item{Address: "trap:*", WireType: pb.WireType_STRING}); err == nil {
		t.Error("a count read as text")
	}
	if _, err := (Protocol{}).Validate(&pb.Item{Address: "trap:dropped", WireType: pb.WireType_STRING}); err != nil {
		t.Errorf("why the last was dropped, as text: %v", err)
	}
}

// Two devices at one address, one SNMPv2c and one SNMPv3: a notification goes to the one it is for, and one neither
// takes is counted on the device of its kind only.
func TestTwoDevicesAtOneAddress(t *testing.T) {
	port := freePort(t)
	_, r2 := subscribed(t, Config{Version: "v2c", Community: "public", TrapPort: port}, "",
		item(1, "trap:*", pb.WireType_UINT32), item(2, "trap:dropped", pb.WireType_UINT32))
	_, r3 := subscribed(t, Config{Version: "v3", User: "modbee", Security: "authNoPriv", AuthProto: "SHA", AuthPass: "modbee auth pw", TrapPort: port}, "",
		item(1, "trap:*", pb.WireType_UINT32), item(2, "trap:dropped", pb.WireType_UINT32))
	trap := gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{{Name: snmpTrapOID, Type: gosnmp.ObjectIdentifier, Value: linkDown}}}
	if _, err := sender(t, port, "127.0.0.1", gosnmp.Version2c, "public").SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r2.next(t, 1); u(v) != 1 {
		t.Fatalf("the v2c device's trap: %v", v)
	}
	if _, err := sender(t, port, "127.0.0.1", gosnmp.Version2c, "wrong").SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r2.next(t, 2); u(v) != 1 {
		t.Fatalf("the v2c device's drop: %v", v)
	}
	usm := &gosnmp.UsmSecurityParameters{UserName: "modbee", AuthenticationProtocol: gosnmp.SHA, AuthenticationPassphrase: "modbee auth pw"}
	if _, err := v3sender(t, port, gosnmp.AuthNoPriv, usm, 1, 10).SendTrap(trap); err != nil {
		t.Fatal(err)
	}
	if v := r3.next(t, 1); u(v) != 1 {
		t.Fatalf("the v3 device's trap: %v", v)
	}
	r3.none(t, 2, 100*time.Millisecond)
	r2.none(t, 1, 0)
}

func TestShortReasons(t *testing.T) {
	for in, want := range map[string]string{
		"ok":                            "ok",
		strings.Repeat("a", 80):         strings.Repeat("a", 80),
		strings.Repeat("a", 81):         strings.Repeat("a", 77) + "...",
		strings.Repeat("a", 76) + "ééa": strings.Repeat("a", 76) + "...",
	} {
		if got := short(in); got != want || len(got) > maxWhy {
			t.Errorf("short(%q) = %q", in, got)
		}
	}
}
