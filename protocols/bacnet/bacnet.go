// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package bacnet is the gateway's BACnet/IP driver: a building controller's objects and their properties, otfabric's
// go-bacnet on the wire. A point is `object-type,instance/property` (analog-value,1/present-value) or by numbers
// (2,1/85), with an array index (priority-array[8]); json reads any property whole and writes it back in the same
// shape. A log's log-buffer reads its newest records, and `object,instance/@service` stands for a BACnet service (the
// device's clock, its alarms and events, a file's contents …). Reads and writes go together (ReadPropertyMultiple,
// WritePropertyMultiple); subscriptions are change-of-value subscriptions. A device behind a BACnet router (an MS/TP
// trunk, say) is reached through it: the host is the router's, with the device's network and address.
package bacnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/sc"

	"github.com/mod-bee/modbee-fabric/internal/bacnetport"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Config is a BACnet connection's config bag (edge-contract FIELD_PROTOCOLS 'bacnet').
type Config struct {
	// Datalink is "ip" (BACnet/IP, the default: the device at Host) or "sc" (BACnet/SC: the gateway a node of the
	// site's hub, the device found through it by DeviceInstance).
	Datalink      string `json:"datalink"`
	SCPrimaryHub  string `json:"scPrimaryHub"`
	SCFailoverHub string `json:"scFailoverHub"`
	SCCertPem     string `json:"scCertPem"`
	SCKeyPem      string `json:"scKeyPem"`
	SCCaPem       string `json:"scCaPem"`
	// SCLegacyHello leaves the Hello header option out of the node's Connect-Request, for a hub that predates protocol
	// revision 29.
	SCLegacyHello  bool   `json:"scLegacyHello"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	DeviceInstance *int   `json:"deviceInstance"`
	WritePriority  *int   `json:"writePriority"`
	TimeoutMs      int    `json:"timeoutMs"`
	// Reach is "direct" (the default: the device is at Host) or "router" (Host is a BACnet router, and the device is
	// at DeviceAddress on network Network behind it).
	Reach         string `json:"reach"`
	Network       int    `json:"network"`
	DeviceAddress string `json:"deviceAddress"`
	// LocalPort is the port the gateway sends from: "any" (the default) or "standard" (47808, for a device that
	// answers only there; one connection per gateway can hold it).
	LocalPort string `json:"localPort"`
	// Subscribe is "cov" (the default: change-of-value subscriptions, polling what the device does not report) or
	// "poll" (every point read at its scan rate).
	Subscribe string `json:"subscribe"`
	// CovLifetimeS is how long a COV subscription lasts on the device before the gateway renews it (at half of it).
	CovLifetimeS int `json:"covLifetimeS"`
	// CovConfirmed asks for confirmed notifications, which the gateway acknowledges.
	CovConfirmed bool `json:"covConfirmed"`
	// DeviceManagement lets @communication-control and @reinitialize act; Password is the device's, for them.
	DeviceManagement bool   `json:"deviceManagement"`
	Password         string `json:"password"`
	// NetworkManagement lets @bdt and @fdt change a BBMD's tables.
	NetworkManagement bool `json:"networkManagement"`
	// NotificationClasses: the notification classes the gateway adds itself to as a recipient, for the device's event
	// notifications (@events), as "1, 2".
	NotificationClasses string `json:"notificationClasses"`
}

// perRequest: properties to one ReadPropertyMultiple (edge-contract limits.propertiesPerRequest).
const perRequest = 40

// defaultTimeout: how long a device has to answer when the connection sets none.
const defaultTimeout = 5 * time.Second

// localAddr is the address the gateway sends from.
func (c Config) localAddr() (string, error) {
	switch c.LocalPort {
	case "", "any":
		return "0.0.0.0:0", nil
	case "standard":
		return "0.0.0.0:47808", nil
	}
	return "", fmt.Errorf("%q is not a gateway port (any or standard)", c.LocalPort)
}

var (
	msTP     = regexp.MustCompile(`^\d{1,3}$`)
	remoteIP = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}:\d{1,5}$`)
)

// route is the device's BACnet address behind a router: its network and its station address there (one octet for an
// MS/TP station, the six of ip:port for a BACnet/IP device on another IP network). A direct device has none.
func (c Config) route() (gobacnet.Address, bool, error) {
	switch c.Reach {
	case "", "direct":
		return gobacnet.Address{}, false, nil
	case "router":
	default:
		return gobacnet.Address{}, false, fmt.Errorf("%q is not a way to reach a device (direct or router)", c.Reach)
	}
	if c.Network < 1 || c.Network > 65534 {
		return gobacnet.Address{}, false, errors.New("the device's network number is 1 to 65534")
	}
	a := strings.TrimSpace(c.DeviceAddress)
	var mac []byte
	switch {
	case msTP.MatchString(a):
		n, _ := strconv.Atoi(a)
		if n > 254 {
			return gobacnet.Address{}, false, errors.New("an MS/TP address is 0 to 254")
		}
		mac = []byte{byte(n)}
	case remoteIP.MatchString(a):
		ap, err := netip.ParseAddrPort(a)
		if err != nil || !ap.Addr().Is4() {
			return gobacnet.Address{}, false, fmt.Errorf("%q is not a device address (an MS/TP address such as 12, or ip:port)", c.DeviceAddress)
		}
		ip := ap.Addr().As4()
		mac = append(ip[:], byte(ap.Port()>>8), byte(ap.Port()))
	default:
		return gobacnet.Address{}, false, fmt.Errorf("%q is not a device address (an MS/TP address such as 12, or ip:port)", c.DeviceAddress)
	}
	m, err := gobacnet.NewMAC(mac)
	if err != nil {
		return gobacnet.Address{}, false, err
	}
	return gobacnet.RemoteStation(uint16(c.Network), m), true, nil
}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

// classes is the notification classes the connection receives events of.
func (c Config) classes() ([]uint32, error) {
	var out []uint32
	for _, f := range strings.FieldsFunc(c.NotificationClasses, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		n, err := strconv.ParseUint(f, 10, 32)
		if err != nil || n > gobacnet.MaxObjectInstance {
			return nil, fmt.Errorf("%q is not a notification class instance", f)
		}
		out = append(out, uint32(n))
	}
	return out, nil
}

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "bacnet", Label: "BACnet/IP", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

// target is where a connection's requests go: the device, or the router in front of it with the device's route.
func (c Config) target() (client.Target, error) {
	ip := net.ParseIP(strings.TrimSpace(c.Host))
	if ip == nil {
		addrs, err := net.LookupIP(strings.TrimSpace(c.Host))
		if err != nil || len(addrs) == 0 {
			return client.Target{}, fmt.Errorf("%q does not resolve to an address", c.Host)
		}
		ip = addrs[0]
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return client.Target{}, fmt.Errorf("%q is not an IPv4 address (BACnet/IP runs on IPv4)", c.Host)
	}
	if c.Port < 1 || c.Port > 65535 {
		return client.Target{}, fmt.Errorf("port %d is out of range", c.Port)
	}
	t := client.Target{Endpoint: bip.NewEndpoint(netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip4)), uint16(c.Port)))}
	addr, routed, err := c.route()
	if err != nil {
		return client.Target{}, err
	}
	if routed {
		t.Address = addr
	}
	return t, nil
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	var (
		node  *sc.Node
		t     client.Target
		local string
		err   error
	)
	switch {
	case c.overSC():
		if c.DeviceInstance == nil || *c.DeviceInstance < 0 || *c.DeviceInstance > gobacnet.MaxObjectInstance-1 {
			return nil, errors.New("BACnet/SC finds the device by its instance: set the device instance")
		}
		if node, err = c.scNode(); err != nil {
			return nil, err
		}
	case c.Datalink != "" && c.Datalink != "ip":
		return nil, fmt.Errorf("%q is not a datalink (ip or sc)", c.Datalink)
	default:
		if strings.TrimSpace(c.Host) == "" {
			return nil, errors.New("the controller's host is not set")
		}
		if c.Port == 0 {
			c.Port = 47808
		}
		if local, err = c.localAddr(); err != nil {
			return nil, err
		}
		if t, err = c.target(); err != nil {
			return nil, err
		}
	}
	timeout := defaultTimeout
	if c.TimeoutMs > 0 {
		timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	classes, err := c.classes()
	if err != nil {
		return nil, err
	}
	// timeoutMs is how long the device has to answer a request: no retransmission on top.
	opts := []client.Option{client.WithTransactionOptions(timeout, 0, timeout)}
	var releasePort func()
	if node != nil {
		opts = append(opts, client.WithTransport(node))
	} else {
		opts = append(opts, client.WithLocalAddr(local))
		if c.LocalPort == "standard" {
			// the program's BACnet sockets share the port with its restart listeners (SO_REUSEADDR); one of them on
			// every address of it
			if releasePort, err = bacnetport.Hold(47808, "another BACnet connection or the BACnet server"); err != nil {
				return nil, fmt.Errorf("the gateway's BACnet port 47808 is taken (another connection sends from it, or the gateway's BACnet server answers on it): %w", err)
			}
			opts = append(opts, client.WithReuseAddr())
		}
	}
	if c.DeviceManagement {
		opts = append(opts, client.WithDeviceManagementEnabled(client.DeviceManagementConfirm))
	}
	if c.NetworkManagement {
		opts = append(opts, client.WithNetworkManagementEnabled(client.NetworkManagementConfirm))
	}
	cn := &conn{cfg: c, target: t, failed: make(chan error, 1), done: make(chan struct{}), sent: map[string]any{},
		listeners: map[*listener]struct{}{}, events: map[string]any{}, asking: map[string]asker{}, runs: map[*covRun]struct{}{},
		releasePort: releasePort}
	opts = append(opts, client.WithEventNotificationHandler(cn.onEvent), client.WithWhoAmIHandler(cn.onWhoAmI),
		client.WithUnsubscribedCOVHandler(cn.onUnsubscribedCOV))
	cl, err := client.New(opts...)
	if err != nil {
		if node != nil {
			_ = node.Close()
		}
		if releasePort != nil {
			releasePort()
		}
		if c.LocalPort == "standard" {
			return nil, fmt.Errorf("the gateway's BACnet port 47808 is taken (another connection sends from it, or the gateway's BACnet server answers on it): %w", err)
		}
		return nil, err
	}
	cn.cl = cl
	if node != nil {
		if cn.target, err = findOverSC(ctx, cl, node, uint32(*c.DeviceInstance), timeout); err != nil {
			_ = cn.Close()
			return nil, err
		}
	}
	// BACnet/IP is UDP: opening it proves nothing. The link is up only when the device answers.
	if _, err := cn.Identity(ctx); err != nil {
		_ = cn.Close()
		return nil, err
	}
	cn.audits = cl.OpenAuditStream(64)
	go cn.readAudits()
	// sent from another port, the client does not hear the restart notifications broadcast to the BACnet port
	if node == nil && c.LocalPort != "standard" {
		cn.stopRestarts, _ = hearRestarts(c.Port, cn)
	}
	if err := cn.register(ctx, classes); err != nil {
		_ = cn.Close()
		return nil, err
	}
	return cn, nil
}
