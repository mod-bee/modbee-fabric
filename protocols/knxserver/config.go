// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knxserver

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/datasecure"
	"github.com/otfabric/go-knx/keyring"
	"github.com/otfabric/go-knx/secure"
	"github.com/otfabric/go-knx/server"

	knxdrv "github.com/mod-bee/modbee-fabric/protocols/knx"
)

// Config is what core serves (/api/v1/knx-server/internal/config): the interface's settings, its security and the map.
type Config struct {
	Version int `json:"version"`
	// Name is the friendly name a search response and a description give.
	Name string `json:"name"`
	// Address is the gateway's individual address on the KNX network: its own device, and the source of what it sends.
	Address string `json:"address"`
	// TunnelAddresses are the individual addresses a tunnelling client gets, one per client at once.
	TunnelAddresses []string `json:"tunnelAddresses"`
	// Allow lists the addresses or networks that may connect (and, with routing, send indications); empty: any.
	Allow []string `json:"allow"`
	// Discovery: it answers search requests to the multicast group (unicast searches are always answered).
	Discovery bool `json:"discovery"`
	// TCP: tunnelling over TCP (KNXnet/IP core v2) beside UDP; a secure server needs it.
	TCP bool `json:"tcp"`
	// Routing: KNXnet/IP routing on the multicast group (another KNX IP router's line, or a visualisation).
	Routing        bool   `json:"routing"`
	MulticastGroup string `json:"multicastGroup"`
	// Interface is the network interface it announces and joins the multicast group on ("": the system's choice).
	Interface string `json:"interface"`
	// Security: none, password (the passwords and keys typed in) or keyring (an ETS keyring and its password, the
	// interface being the one whose host is Address).
	Security             string  `json:"security"`
	DeviceAuthentication string  `json:"deviceAuthentication"`
	Users                []User  `json:"users"`
	BackboneKey          string  `json:"backboneKey"`
	LatencyMs            int     `json:"latencyMs"`
	ToolKey              string  `json:"toolKey"`
	Keyring              string  `json:"keyring"`
	KeyringPassword      string  `json:"keyringPassword"`
	Points               []Point `json:"points"`
}

// User is a KNX IP Secure tunnelling user: its ID (1 is the management user), its password, and the tunnelling address
// it is bound to ("": any free one).
type User struct {
	ID       int    `json:"id"`
	Password string `json:"password"`
	Address  string `json:"address"`
}

// Point is a row of the map: a tag as a group object.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	// Address is the group address and its datapoint type, as the KNX driver writes it (1/2/3:DPT_Value_Temp).
	Address string `json:"address"`
	// Writable: a client's group write reaches the tag through core's write path; otherwise it is refused.
	Writable bool `json:"writable"`
	// Transmit: a change of the tag's value is sent as a group write (the T flag); otherwise it is only answered.
	Transmit bool `json:"transmit"`
	// Read: a group read is answered with the tag's value (the R flag); nil: answered, false: left to another device.
	Read *bool `json:"read,omitempty"`
	// Update: another device's group response reaches the tag through core's write path, as a write does (the U flag).
	Update bool `json:"update,omitempty"`
	// Deadband: a transmitting row of a number's datapoint type sends a change only once the value has moved at least
	// this much, in the datapoint type's unit, from the value last sent (or a client's write the group object took);
	// 0: every change. Refused on a datapoint type that is not a number.
	Deadband float64 `json:"deadband,omitempty"`
	// MinIntervalMs: a transmitting row sends at most one group write every this many milliseconds; a change inside
	// the interval waits, and when the interval ends the newest value goes (0: no interval).
	MinIntervalMs int `json:"minIntervalMs,omitempty"`
}

// maxIntervalMs is the longest minimum interval a row may have (an hour).
const maxIntervalMs = 3_600_000

// limited is whether the row has a deadband or a minimum interval.
func (p Point) limited() bool { return p.Deadband > 0 || p.MinIntervalMs > 0 }

// interval is the row's minimum interval between its group writes.
func (p Point) interval() time.Duration { return time.Duration(p.MinIntervalMs) * time.Millisecond }

// answers is whether the row answers a group read (the R flag; on unless set off).
func (p Point) answers() bool { return p.Read == nil || *p.Read }

// Security settings.
const (
	securityNone     = "none"
	securityPassword = "password"
	securityKeyring  = "keyring"
)

// object is a mapped group object: its row, how its value is carried.
type object struct {
	pt  Point
	srv *knxdrv.Served
}

// compiled is a config checked and ready: what the library server is made with, and the map.
type compiled struct {
	cfg     Config
	addr    knx.IndividualAddress
	tunnels []knx.IndividualAddress
	allow   []netip.Prefix
	// secure tunnelling (nil: plain), secure routing, the device's tool key.
	device   *secure.Key
	users    map[uint8]server.SecureUser
	backbone *secure.Key
	latency  time.Duration
	tool     *datasecure.Key
	objects  []*object
}

func (c Config) compile() (*compiled, error) {
	out := &compiled{cfg: c}
	var err error
	if out.addr, err = knx.ParseIndividualAddress(strings.TrimSpace(c.Address)); err != nil {
		return nil, fmt.Errorf("the gateway's individual address: %w", err)
	}
	for _, a := range c.Allow {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		p, err := prefixOf(a)
		if err != nil {
			return nil, err
		}
		out.allow = append(out.allow, p)
	}
	switch c.Security {
	case "", securityNone:
	case securityPassword:
		err = out.fromPasswords()
	case securityKeyring:
		err = out.fromKeyring()
	default:
		err = fmt.Errorf("%q is not a security setting (none, password, keyring)", c.Security)
	}
	if err != nil {
		return nil, err
	}
	if out.tunnels == nil {
		for _, a := range c.TunnelAddresses {
			ia, err := knx.ParseIndividualAddress(strings.TrimSpace(a))
			if err != nil {
				return nil, fmt.Errorf("tunnelling address %q: %w", a, err)
			}
			out.tunnels = append(out.tunnels, ia)
		}
	}
	if len(out.tunnels) == 0 {
		return nil, errors.New("the server needs at least one tunnelling address")
	}
	for _, ia := range out.tunnels {
		if ia == out.addr {
			return nil, fmt.Errorf("the tunnelling address %s is the gateway's own", ia)
		}
	}
	if out.device != nil && !c.TCP {
		return nil, errors.New("KNX IP Secure tunnelling needs TCP")
	}
	if out.backbone != nil && !c.Routing {
		out.backbone = nil
	}
	groups := map[knx.GroupAddress]string{}
	for _, p := range c.Points {
		s, err := knxdrv.Serve(p.Address, p.DataType)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Path, err)
		}
		if p.Deadband < 0 || math.IsNaN(p.Deadband) || math.IsInf(p.Deadband, 0) {
			return nil, fmt.Errorf("%s: the deadband is a number of 0 or more (%v)", p.Path, p.Deadband)
		}
		if p.Deadband > 0 && !s.Numeric() {
			return nil, fmt.Errorf("%s: a deadband is for a number, and %s is not one", p.Path, s.Type())
		}
		if p.MinIntervalMs < 0 || p.MinIntervalMs > maxIntervalMs {
			return nil, fmt.Errorf("%s: the minimum interval is 0 to %d ms (%d)", p.Path, maxIntervalMs, p.MinIntervalMs)
		}
		if other, dup := groups[s.Group()]; dup {
			return nil, fmt.Errorf("%s: group address %s is %s's already", p.Path, s.Group(), other)
		}
		groups[s.Group()] = p.Path
		out.objects = append(out.objects, &object{pt: p, srv: s})
	}
	return out, nil
}

// prefixOf is an allowlist entry as a network (an address is its own /32 or /128).
func prefixOf(a string) (netip.Prefix, error) {
	if strings.Contains(a, "/") {
		p, err := netip.ParsePrefix(a)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q is not an address or a network", a)
		}
		return p.Masked(), nil
	}
	ip, err := netip.ParseAddr(a)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an address or a network", a)
	}
	return netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()), nil
}

// allowed is whether a peer may connect or send.
func (c *compiled) allowed(remote netip.AddrPort) bool {
	if len(c.allow) == 0 {
		return true
	}
	ip := remote.Addr().Unmap()
	return slices.ContainsFunc(c.allow, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func keyOf(name, s string) (*[16]byte, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if s == "" {
		return nil, nil
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		return nil, fmt.Errorf("the %s is 16 bytes in hexadecimal (32 digits)", name)
	}
	var k [16]byte
	copy(k[:], b)
	return &k, nil
}

func (c *compiled) fromPasswords() error {
	cfg := c.cfg
	if len(cfg.Users) > 0 || cfg.DeviceAuthentication != "" {
		if cfg.DeviceAuthentication == "" {
			return errors.New("KNX IP Secure tunnelling needs the device authentication password")
		}
		dev, err := secure.DeviceAuthenticationCode(cfg.DeviceAuthentication)
		if err != nil {
			return err
		}
		c.device = &dev
		c.users = map[uint8]server.SecureUser{}
		for _, u := range cfg.Users {
			if u.ID < 1 || u.ID > 127 {
				return fmt.Errorf("a tunnelling user's ID is 1 to 127 (%d)", u.ID)
			}
			if _, dup := c.users[uint8(u.ID)]; dup {
				return fmt.Errorf("tunnelling user %d is listed twice", u.ID)
			}
			k, err := secure.UserPasswordKey(u.Password)
			if err != nil {
				return err
			}
			su := server.SecureUser{Key: k}
			if a := strings.TrimSpace(u.Address); a != "" {
				if su.Address, err = knx.ParseIndividualAddress(a); err != nil {
					return fmt.Errorf("tunnelling user %d: %w", u.ID, err)
				}
			}
			c.users[uint8(u.ID)] = su
		}
		if len(c.users) == 0 {
			return errors.New("KNX IP Secure tunnelling needs at least one user")
		}
	}
	bb, err := keyOf("backbone key", cfg.BackboneKey)
	if err != nil {
		return err
	}
	if bb != nil {
		k := secure.Key(*bb)
		c.backbone = &k
		c.latency = time.Duration(cfg.LatencyMs) * time.Millisecond
	}
	tk, err := keyOf("tool key", cfg.ToolKey)
	if err != nil {
		return err
	}
	if tk != nil {
		k := datasecure.Key(*tk)
		c.tool = &k
	}
	return nil
}

// fromKeyring takes the interface whose host is the gateway's address from an ETS keyring: its tunnelling addresses and
// their users, the device authentication password, the management user's password and the tool key of the device, and
// the backbone key.
func (c *compiled) fromKeyring() error {
	kr, err := keyring.Parse([]byte(c.cfg.Keyring), c.cfg.KeyringPassword)
	if err != nil {
		return fmt.Errorf("the keyring: %w", err)
	}
	c.users = map[uint8]server.SecureUser{}
	for _, it := range kr.Tunnels(c.addr) {
		c.tunnels = append(c.tunnels, it.IndividualAddress)
		if it.UserID == 0 {
			continue
		}
		if it.Authentication != "" && c.device == nil {
			dev, err := secure.DeviceAuthenticationCode(it.Authentication)
			if err != nil {
				return err
			}
			c.device = &dev
		}
		k, err := secure.UserPasswordKey(it.Password)
		if err != nil {
			return err
		}
		c.users[it.UserID] = server.SecureUser{Key: k, Address: it.IndividualAddress}
	}
	if len(c.tunnels) == 0 {
		return fmt.Errorf("the keyring has no tunnelling interface on device %s (the gateway's individual address)", c.addr)
	}
	if d := kr.Device(c.addr); d != nil {
		if d.ManagementPassword != "" {
			k, err := secure.UserPasswordKey(d.ManagementPassword)
			if err != nil {
				return err
			}
			c.users[1] = server.SecureUser{Key: k}
		}
		if d.HasToolKey {
			k := datasecure.Key(d.ToolKey)
			c.tool = &k
		}
	}
	if len(c.users) == 0 {
		c.users, c.device = nil, nil
	} else if c.device == nil {
		return fmt.Errorf("the keyring gives device %s no device authentication password", c.addr)
	}
	if k, latency, ok := kr.BackboneKey(); ok {
		c.backbone, c.latency = &k, latency
	}
	return nil
}

// shape is what the library server is made with: when it changes the server is made again (its options are fixed).
func (c *compiled) shape() string {
	cfg := c.cfg
	cfg.Version, cfg.Points, cfg.Allow = 0, nil, nil
	return fmt.Sprintf("%+v", cfg)
}

// options are the library server's options for this config.
func (c *compiled) options(listen string) ([]server.Option, error) {
	cfg := c.cfg
	name := cfg.Name
	if name == "" {
		name = "ModBee gateway"
	}
	opts := []server.Option{
		server.WithName(name), server.WithListenAddr(listen), server.WithIndividualAddress(c.addr),
		server.WithTunnelAddresses(c.tunnels...), server.WithDiscovery(cfg.Discovery), server.WithTCP(cfg.TCP),
		server.WithRouting(cfg.Routing),
	}
	if cfg.MulticastGroup != "" {
		opts = append(opts, server.WithMulticastGroup(cfg.MulticastGroup))
	}
	if cfg.Interface != "" {
		name, err := knxdrv.InterfaceName(cfg.Interface)
		if err != nil {
			return nil, err
		}
		opts = append(opts, server.WithInterface(name))
	}
	if c.device != nil {
		opts = append(opts, server.WithSecure(*c.device, c.users))
	}
	if c.backbone != nil {
		opts = append(opts, server.WithSecureRouting(*c.backbone, c.latency))
	}
	if c.tool != nil {
		opts = append(opts, server.WithToolKey(*c.tool))
	}
	return opts, nil
}
