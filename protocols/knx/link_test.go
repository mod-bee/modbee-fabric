// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

// The driver against go-knx's own KNXnet/IP server, in the test: TCP tunnelling, KNX IP Secure tunnels (passwords
// typed in, or a keyring), KNX Data Secure groups, and the management points (a device's descriptor and properties,
// the interface's features and properties). knxd, the rig's server, offers none of them.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/client"
	"github.com/otfabric/go-knx/datasecure"
	"github.com/otfabric/go-knx/device"
	"github.com/otfabric/go-knx/keyring"
	"github.com/otfabric/go-knx/secure"
	"github.com/otfabric/go-knx/server"
	"github.com/otfabric/go-knx/tunnel"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

var serverSerial = [6]byte{0x00, 0xFA, 0x01, 0x02, 0x03, 0x04}

// startServer is go-knx's server on loopback with a device whose temperature (1/2/4) reads 21.5.
func startServer(t *testing.T, opts ...server.Option) (*server.Server, string, int) {
	t.Helper()
	opts = append([]server.Option{server.WithListenAddr("127.0.0.1:0"), server.WithDiscovery(false), server.WithName("test interface"),
		server.WithIndividualAddress(knx.MustParseIndividualAddress("1.1.0")), server.WithSerial(serverSerial),
		server.WithTunnelAddresses(knx.MustParseIndividualAddress("1.1.10"), knx.MustParseIndividualAddress("1.1.11"),
			knx.MustParseIndividualAddress("1.1.12"))}, opts...)
	s, err := server.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	dev := device.New("room", knx.MustParseIndividualAddress("1.1.1"))
	temp, _ := device.NewGroupObject("temperature", "9.001", "CRWU", "1/2/4")
	_ = temp.Set(21.5)
	dev.Add(temp)
	s.AddDevice(dev)
	return s, "127.0.0.1", int(s.Addr().Port())
}

func dialConfig(t *testing.T, cfg map[string]any) *conn {
	t.Helper()
	js, _ := json.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, string(js))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func readOne(t *testing.T, c *conn, address string, w pb.WireType) any {
	t.Helper()
	vals, err := c.Read(context.Background(), []*pb.Item{item(address, w)})
	if err != nil {
		t.Fatal(err)
	}
	if vals[0].GetQuality() != drv.QualityGood {
		t.Fatalf("%s reads bad", address)
	}
	v, _ := drv.FromValue(vals[0])
	return v
}

func writeOne(t *testing.T, c *conn, address string, w pb.WireType, v any) string {
	t.Helper()
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(address, w), Value: drv.ToValue(1, v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return st[0].GetError()
}

func TestATunnelOverTCP(t *testing.T) {
	s, host, port := startServer(t)
	priorities := make(chan knx.Priority, 4)
	defer s.Subscribe(func(tg server.Telegram) {
		if tg.Origin == server.FromTunnel && tg.Frame.Destination == uint16(knx.MustParseGroupAddress("1/2/4")) {
			priorities <- tg.Frame.Priority()
		}
	})()
	c := dialConfig(t, map[string]any{"transport": "tunnelTcp", "host": host, "port": port, "heartbeatSeconds": 2, "tunnelAddress": "1.1.12",
		"priority": "urgent"})
	if v := readOne(t, c, "1/2/4:DPT_Value_Temp", pb.WireType_FLOAT64); v != 21.5 {
		t.Fatalf("1/2/4 reads %v", v)
	}
	if e := writeOne(t, c, "1/2/4:DPT_Value_Temp", pb.WireType_FLOAT64, 19.5); e != "" {
		t.Fatal(e)
	}
	// The read and the write went out at the connection's priority.
	for range 2 {
		if p := <-priorities; p != knx.PriorityUrgent {
			t.Fatalf("a telegram at priority %s", p)
		}
	}
	id, err := c.Identity(context.Background())
	if err != nil || !strings.Contains(id, "tunnel 1.1.12 over TCP") || !strings.Contains(id, "test interface") {
		t.Fatalf("identity %q, %v", id, err)
	}
}

func secureServer(t *testing.T) (string, int) {
	t.Helper()
	dev, _ := secure.DeviceAuthenticationCode("trustme")
	u2, _ := secure.UserPasswordKey("secret2")
	u3, _ := secure.UserPasswordKey("secret3")
	_, host, port := startServer(t, server.WithSecure(dev, map[uint8]server.SecureUser{
		2: {Key: u2, Address: knx.MustParseIndividualAddress("1.1.11")}, 3: {Key: u3},
	}))
	return host, port
}

func TestAKNXIPSecureTunnelWithTheUsersPasswords(t *testing.T) {
	host, port := secureServer(t)
	for _, transport := range []string{"tunnelTcp", "tunnelUdp"} {
		c := dialConfig(t, map[string]any{"transport": transport, "host": host, "port": port, "security": "password",
			"userId": 2, "userPassword": "secret2", "deviceAuthentication": "trustme"})
		if v := readOne(t, c, "1/2/4:DPT_Value_Temp", pb.WireType_FLOAT64); v != 21.5 {
			t.Fatalf("%s: 1/2/4 reads %v", transport, v)
		}
		_ = c.Close()
	}
	// A wrong password is said as such; a plain tunnel to a secured interface is refused.
	js := `{"transport":"tunnelTcp","host":"` + host + `","port":` + jsonInt(port) + `,"security":"password","userId":2,"userPassword":"wrong"}`
	if _, err := (Protocol{}).Dial(context.Background(), js); err == nil || !strings.Contains(err.Error(), "KNX IP Secure session was refused") {
		t.Fatalf("a wrong password: %v", err)
	}
	if _, err := (Protocol{}).Dial(context.Background(), `{"transport":"tunnelTcp","host":"`+host+`","port":`+jsonInt(port)+`}`); err == nil {
		t.Fatal("a plain tunnel to a secured interface")
	}
}

func jsonInt(n int) string { b, _ := json.Marshal(n); return string(b) }

// TestAKeyringsTunnelAndDataSecureGroups: the gateway takes its secure tunnel and the Data Secure groups from an ETS
// keyring, and a secured group is carried both ways between it and another secure client.
func TestAKeyringsTunnelAndDataSecureGroups(t *testing.T) {
	a1, a2 := knx.MustParseIndividualAddress("1.1.10"), knx.MustParseIndividualAddress("1.1.11")
	g := knx.MustParseGroupAddress("1/5/1")
	kr := &keyring.Keyring{Project: "test",
		Interfaces: []keyring.Interface{
			{Type: keyring.Tunneling, IndividualAddress: a1, Host: knx.MustParseIndividualAddress("1.1.0"), HasHost: true, UserID: 2,
				Password: "u2", Authentication: "dev", Groups: map[knx.GroupAddress][]knx.IndividualAddress{g: {a2}}},
			{Type: keyring.Tunneling, IndividualAddress: a2, Host: knx.MustParseIndividualAddress("1.1.0"), HasHost: true, UserID: 3,
				Password: "u3", Authentication: "dev", Groups: map[knx.GroupAddress][]knx.IndividualAddress{g: {a1}}},
		},
		GroupKeys: map[knx.GroupAddress]keyring.Key{g: {0xAA, 1, 2, 3}},
		Devices: []keyring.Device{{IndividualAddress: knx.MustParseIndividualAddress("1.1.0"), ToolKey: keyring.Key{0x70, 0x01},
			HasToolKey: true, ManagementPassword: "management", Authentication: "dev"}},
	}
	text, err := kr.Encode("keyring password")
	if err != nil {
		t.Fatal(err)
	}
	dev, _ := secure.DeviceAuthenticationCode("dev")
	users := map[uint8]server.SecureUser{}
	for _, itf := range kr.Interfaces {
		key, _ := secure.UserPasswordKey(itf.Password)
		users[itf.UserID] = server.SecureUser{Key: key, Address: itf.IndividualAddress}
	}
	mk, _ := secure.UserPasswordKey("management")
	users[1] = server.SecureUser{Key: mk}
	_, host, port := startServer(t, server.WithSecure(dev, users), server.WithToolKey(datasecure.Key{0x70, 0x01}))
	cfg := map[string]any{"transport": "tunnelTcp", "host": host, "port": port, "security": "keyring", "keyring": string(text),
		"keyringPassword": "keyring password"}
	// Two tunnels in the keyring: the tunnel address says which one is the gateway's.
	js, _ := json.Marshal(cfg)
	if _, err := (Protocol{}).Dial(context.Background(), string(js)); err == nil || !strings.Contains(err.Error(), "set the tunnel address") {
		t.Fatalf("two tunnels and no tunnel address: %v", err)
	}
	cfg["tunnelAddress"] = "1.1.10"
	c := dialConfig(t, cfg)
	// The interface's own properties as its management user, its device with the keyring's tool key.
	if v := readOne(t, c, "INTERFACE:PROPERTY/11/1/76/1/14", pb.WireType_STRING); v != "test interface" {
		t.Fatalf("friendly name %q", v)
	}
	if v := readOne(t, c, "1.1.0:DESCRIPTOR", pb.WireType_UINT16); v != uint64(0x091A) {
		t.Fatalf("descriptor %v", v)
	}
	if !c.pc.(*linkBus).devices[knx.MustParseIndividualAddress("1.1.0")].Secured() {
		t.Fatal("the device was not managed with its tool key")
	}

	// The other secure client, with the same keyring.
	parsed, err := keyring.Parse(text, "keyring password")
	if err != nil {
		t.Fatal(err)
	}
	cred, _ := parsed.Interface(a2).Credentials()
	tab, _ := parsed.DataSecure(0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	other, err := client.DialTunnel(ctx, host+":"+jsonInt(port), []tunnel.Option{tunnel.WithSecure(cred)}, client.WithDataSecure(tab))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	sub := other.Subscribe(4, g)
	if e := writeOne(t, c, "1/5/1:DPT_Value_Temp", pb.WireType_FLOAT64, 23.5); e != "" {
		t.Fatal(e)
	}
	select {
	case tg := <-sub.C():
		if v, _ := tg.Decode("9.001"); v != 23.5 || !tg.Secure || tg.Source != a1 {
			t.Fatalf("the gateway's write arrived as %v, secure %v, from %s", v, tg.Secure, tg.Source)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the gateway's secured write never arrived")
	}
	got := &collected{last: map[uint32]*pb.Value{}}
	stop, _ := c.Subscribe(context.Background(), []*pb.Item{item("1/5/1:DPT_Value_Temp", pb.WireType_FLOAT64)}, 1000, got.send)
	defer stop()
	if err := other.GroupWrite(ctx, g, 18.25, client.WithDPT("9.001")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the other client's secured write", func() bool {
		v := got.get(1)
		x, _ := drv.FromValue(v)
		return v != nil && v.GetQuality() == drv.QualityGood && x == 18.25
	})
}

func TestTheManagementPoints(t *testing.T) {
	_, host, port := startServer(t)
	c := dialConfig(t, map[string]any{"transport": "tunnelTcp", "host": host, "port": port, "timeoutMs": 1000})
	for _, access := range []string{"connected", "connectionless"} {
		c.pc.(*linkBus).connected = access == "connected"
		clear(c.pc.(*linkBus).devices)
		if v := readOne(t, c, "1.1.0:DESCRIPTOR", pb.WireType_STRING); v != "091A" {
			t.Fatalf("%s: the interface's own device descriptor %v", access, v)
		}
		// The device object's serial number (PID 11): six bytes, read as a number or as they are.
		if v := readOne(t, c, "1.1.0:PROPERTY/0/11", pb.WireType_UINT64); v != uint64(0x00FA01020304) {
			t.Fatalf("%s: serial number %v", access, v)
		}
	}
	if v := readOne(t, c, "1.1.0:PROPERTY/0/11", pb.WireType_BYTES); string(v.([]byte)) != string(serverSerial[:]) {
		t.Fatalf("serial number % x", v)
	}
	// The interface's own: its tunnel's address (a feature), its friendly name (a property of its KNXnet/IP object).
	if v := readOne(t, c, "INTERFACE:FEATURE/IndividualAddress", pb.WireType_STRING); v != "1.1.10" {
		t.Fatalf("the tunnel's address %v", v)
	}
	if v := readOne(t, c, "INTERFACE:FEATURE/BusConnectionStatus", pb.WireType_BOOL); v != true {
		t.Fatalf("bus connection status %v", v)
	}
	if v := readOne(t, c, "INTERFACE:PROPERTY/11/1/76/1/15", pb.WireType_STRING); v != "test interface" {
		t.Fatalf("friendly name %q", v)
	}
	// Element 0 is how many elements a property has.
	if v := readOne(t, c, "INTERFACE:PROPERTY/11/1/76/0", pb.WireType_UINT16); v != uint64(30) {
		t.Fatalf("friendly name elements %v", v)
	}
	if v := readOne(t, c, "1.1.0:PROPERTY/0/11/0", pb.WireType_UINT16); v != uint64(1) {
		t.Fatalf("serial number elements %v", v)
	}
	if e := writeOne(t, c, "INTERFACE:PROPERTY/11/1/76/1/2", pb.WireType_STRING, "AB"); e != "" {
		t.Fatal(e)
	}
	if v := readOne(t, c, "INTERFACE:PROPERTY/11/1/76/1/4", pb.WireType_STRING); v != "ABst" {
		t.Fatalf("friendly name after the write %q", v)
	}
	if e := writeOne(t, c, "INTERFACE:FEATURE/InfoServiceEnable", pb.WireType_BOOL, true); e != "" {
		t.Fatal(e)
	}
	if e := writeOne(t, c, "1.1.0:DESCRIPTOR", pb.WireType_UINT16, 1); !strings.Contains(e, "read only") {
		t.Fatalf("a descriptor written: %q", e)
	}
	// A device nobody answers for is bad, not a failed link.
	vals, err := c.Read(context.Background(), []*pb.Item{item("1.1.99:DESCRIPTOR", pb.WireType_UINT16)})
	if err != nil || vals[0].GetQuality() == drv.QualityGood {
		t.Fatalf("a silent device: %v, %v", vals, err)
	}
	// Subscribed, the management points are asked on the period.
	got := &collected{last: map[uint32]*pb.Value{}}
	stop, _ := c.Subscribe(context.Background(), []*pb.Item{item("1.1.0:DESCRIPTOR", pb.WireType_UINT16)}, 1000, got.send)
	defer stop()
	waitFor(t, "the descriptor reported", func() bool {
		x, _ := drv.FromValue(got.get(1))
		return x == uint64(0x091A)
	})
}

// Behind NAT, a UDP tunnel asks the interface to answer where each datagram came from.
func TestAUDPTunnelBehindNAT(t *testing.T) {
	_, host, port := startServer(t)
	c := dialConfig(t, map[string]any{"host": host, "port": port, "nat": true})
	if v := readOne(t, c, "1/2/4:DPT_Value_Temp", pb.WireType_FLOAT64); v != 21.5 {
		t.Fatalf("1/2/4 reads %v", v)
	}
	if id, _ := c.Identity(context.Background()); !strings.Contains(id, "over UDP") {
		t.Fatalf("identity %q", id)
	}
}
