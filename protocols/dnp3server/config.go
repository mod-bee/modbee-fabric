// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/link"
	"github.com/otfabric/go-dnp3/secauth"
	"github.com/otfabric/go-dnp3/server"
)

// Config is what core serves on /config: the outstation's settings and its point map, with the keys it uses.
type Config struct {
	Version           int             `json:"version"`
	Transport         string          `json:"transport"`
	DialMaster        string          `json:"dialMaster"`
	Serial            dnp3.SerialLine `json:"serial"`
	LinkConfirmed     bool            `json:"linkConfirmed"`
	Address           int             `json:"address"`
	Masters           []int           `json:"masters"`
	Allow             []string        `json:"allow"`
	SelfAddress       bool            `json:"selfAddress"`
	Unsolicited       Unsolicited     `json:"unsolicited"`
	TimeSyncMinutes   int             `json:"timeSyncMinutes"`
	EventLimit        int             `json:"eventLimit"`
	CommandEventClass int             `json:"commandEventClass"`
	SecureAuth        *SecureAuth     `json:"secureAuth"`
	TLS               *TLS            `json:"tls"`
	Identity          Identity        `json:"identity"`
	Limits            Limits          `json:"limits"`
	Points            []Point         `json:"points"`
}

// Unsolicited is when the outstation reports events unasked.
type Unsolicited struct {
	Enabled    bool  `json:"enabled"`
	Classes    []int `json:"classes"`
	HoldTimeMs int   `json:"holdTimeMs"`
	HoldCount  int   `json:"holdCount"`
	Retries    int   `json:"retries"`
}

// SecureAuth is DNP3 Secure Authentication v5: the user without a role and the update key its master shares (User 0:
// no such user, only Users), and the users with a role, each with its own update key.
type SecureAuth struct {
	User            int      `json:"user"`
	UpdateKey       string   `json:"updateKey"`
	MAC             string   `json:"mac"`
	Aggressive      bool     `json:"aggressive"`
	StatisticsClass int      `json:"statisticsClass"`
	Users           []SAUser `json:"users"`
}

// SAUser is a Secure Authentication user with a role of IEEE 1815 Table 7-12 and its own update key.
type SAUser struct {
	User      int    `json:"user"`
	Role      string `json:"role"`
	UpdateKey string `json:"updateKey"`
}

// roles are the roles of Table 7-12 a user may have, by the names core keeps.
var roles = map[string]secauth.Role{
	"viewer": secauth.RoleViewer, "operator": secauth.RoleOperator, "engineer": secauth.RoleEngineer,
	"installer": secauth.RoleInstaller, "secadm": secauth.RoleSecAdm, "secaud": secauth.RoleSecAud,
	"rbacmnt": secauth.RoleRBACMnt, "singleuser": secauth.RoleSingleUser,
}

var errUpdateKey = errors.New("the update key is 32 or 64 hexadecimal digits (16 or 32 octets)")

func updateKey(s string) ([]byte, error) {
	key, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil || (len(key) != 16 && len(key) != 32) {
		return nil, errUpdateKey
	}
	return key, nil
}

// users are the users with a role as the outstation provisions them, refused when one is not valid or none can be
// verified (no user without a role and no user with one).
func (sa *SecureAuth) users() ([]server.User, error) {
	if sa.User == 0 && len(sa.Users) == 0 {
		return nil, errors.New("secure authentication needs a user: the user without a role, or users with a role")
	}
	seen := map[int]bool{sa.User: sa.User != 0}
	out := make([]server.User, 0, len(sa.Users))
	for _, u := range sa.Users {
		if u.User < 1 || u.User > 65535 {
			return nil, fmt.Errorf("user %d is not 1-65535", u.User)
		}
		if seen[u.User] {
			return nil, fmt.Errorf("user %d is set twice", u.User)
		}
		seen[u.User] = true
		role, ok := roles[u.Role]
		if !ok {
			return nil, fmt.Errorf("user %d: %q is not a role of IEEE 1815 Table 7-12", u.User, u.Role)
		}
		key, err := updateKey(u.UpdateKey)
		if err != nil {
			return nil, fmt.Errorf("user %d: %w", u.User, err)
		}
		out = append(out, server.User{Number: uint16(u.User), Role: role, UpdateKey: key})
	}
	return out, nil
}

// classify gives a request Secure Authentication verifies for a user with a role the permissions of Table 7-12 it
// needs besides those the library requires itself (controls: operate controls; files: transfer data files): a freeze
// or an octet string's value operates controls; a restart, the application functions and a deadband write change the
// configuration; the time, the restart indication, unsolicited responses and class assignment are monitoring data.
func classify(req server.Request) (secauth.Permissions, bool) {
	switch req.Function {
	case app.FuncImmediateFreeze, app.FuncImmediateFreezeNoAck, app.FuncFreezeClear, app.FuncFreezeClearNoAck,
		app.FuncFreezeAtTime, app.FuncFreezeAtTimeNoAck:
		return secauth.PermOperateControls, true
	case app.FuncColdRestart, app.FuncWarmRestart, app.FuncInitializeData, app.FuncInitializeApplication,
		app.FuncStartApplication, app.FuncStopApplication, app.FuncSaveConfiguration, app.FuncActivateConfig:
		return secauth.PermChangeConfig, true
	case app.FuncEnableUnsolicited, app.FuncDisableUnsolicited, app.FuncAssignClass, app.FuncRecordCurrentTime:
		return secauth.PermMonitorData, true
	case app.FuncWrite:
		var need secauth.Permissions
		for _, h := range req.Headers {
			switch uint8(h.GV >> 8) {
			case 50, 80:
				need |= secauth.PermMonitorData
			case 34:
				need |= secauth.PermChangeConfig
			case 110:
				need |= secauth.PermOperateControls
			case 70:
			default:
				return 0, false
			}
		}
		return need, true
	}
	return 0, false
}

// TLS is the outstation's certificate and key, and the CA a master's certificate chains to (PEM).
type TLS struct {
	CertPem string `json:"certPem"`
	KeyPem  string `json:"keyPem"`
	CaPem   string `json:"caPem"`
}

// Limits bound what masters may take of the outstation; 0 is the library's default (16 connections, 2 of them per
// source address, 16 associations, 2 per source, a SELECT valid 10 s, a confirmation awaited 5 s, 16 controls per
// request, 2048-octet fragments).
type Limits struct {
	MaxConnections           int `json:"maxConnections"`
	MaxConnectionsPerSource  int `json:"maxConnectionsPerSource"`
	MaxAssociations          int `json:"maxAssociations"`
	MaxAssociationsPerSource int `json:"maxAssociationsPerSource"`
	SelectTimeoutMs          int `json:"selectTimeoutMs"`
	ConfirmTimeoutMs         int `json:"confirmTimeoutMs"`
	MaxControls              int `json:"maxControls"`
	MaxFragmentTx            int `json:"maxFragmentTx"`
	MaxFragmentRx            int `json:"maxFragmentRx"`
}

// options are the limits that are set, as the library's options (which refuse a combination that does not hold).
func (l Limits) options() []server.Option {
	var o []server.Option
	set := func(n int, opt func(int) server.Option) {
		if n > 0 {
			o = append(o, opt(n))
		}
	}
	set(l.MaxConnections, server.WithMaxConnections)
	set(l.MaxConnectionsPerSource, server.WithMaxConnectionsPerSource)
	set(l.MaxAssociations, server.WithMaxAssociations)
	set(l.MaxAssociationsPerSource, server.WithMaxAssociationsPerSource)
	set(l.MaxControls, server.WithMaxControls)
	if l.SelectTimeoutMs > 0 {
		o = append(o, server.WithSelectTimeout(time.Duration(l.SelectTimeoutMs)*time.Millisecond))
	}
	if l.ConfirmTimeoutMs > 0 {
		o = append(o, server.WithConfirmTimeout(time.Duration(l.ConfirmTimeoutMs)*time.Millisecond))
	}
	if l.MaxFragmentTx > 0 || l.MaxFragmentRx > 0 {
		o = append(o, server.WithMaxFragment(nonZeroInt(l.MaxFragmentTx, 2048), nonZeroInt(l.MaxFragmentRx, 2048)))
	}
	return o
}

func nonZeroInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// Identity is what the device attributes say of the gateway.
type Identity struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Point is one row of the map: a tag served as one DNP3 point.
type Point struct {
	TagID           string  `json:"tagId"`
	Path            string  `json:"path"`
	DataType        string  `json:"dataType"`
	Type            string  `json:"type"`
	Index           uint32  `json:"index"`
	Station         *int    `json:"station"`
	Class           int     `json:"class"`
	StaticVariation int     `json:"staticVariation"`
	EventVariation  int     `json:"eventVariation"`
	Deadband        float64 `json:"deadband"`
	Frozen          bool    `json:"frozen"`
	Writable        bool    `json:"writable"`
}

// pointTypes are the map's types as go-dnp3's.
var pointTypes = map[string]server.PointType{
	"binary-input": server.BinaryInput, "double-bit": server.DoubleBitInput, "binary-output": server.BinaryOutput,
	"counter": server.Counter, "analog-input": server.AnalogInput, "analog-output": server.AnalogOutput, "octet-string": server.OctetString,
}

// The static variation of a frozen counter (g21) and a frozen analog input (g31) that matches its source's (g20, g30):
// the same width and flags, a frozen counter with its time of freeze.
var (
	frozenCounterStatic = map[int]uint8{0: 5, 1: 5, 2: 6, 5: 9, 6: 10}
	frozenAnalogStatic  = map[int]uint8{0: 1, 1: 1, 2: 2, 3: 5, 4: 6, 5: 7, 6: 8}
)

// stationKey is everything of the config but its points, its version and its Secure Authentication users with a role:
// a change of it serves the outstation anew.
func (c Config) stationKey() string {
	c.Version, c.Points = 0, nil
	if c.SecureAuth != nil {
		sa := *c.SecureAuth
		sa.Users = nil
		c.SecureAuth = &sa
	}
	b, _ := json.Marshal(c)
	return string(b)
}

// stations are the link addresses the map serves, the main one first.
func (c Config) stations() []int {
	out := []int{c.Address}
	seen := map[int]bool{c.Address: true}
	for _, p := range c.Points {
		if p.Station != nil && !seen[*p.Station] {
			seen[*p.Station] = true
			out = append(out, *p.Station)
		}
	}
	return out
}

func (p Point) station(main int) int {
	if p.Station != nil {
		return *p.Station
	}
	return main
}

var macs = map[string]app.MACAlgorithm{
	"": app.MACHMACSHA256Trunc16, "hmac-sha256-16": app.MACHMACSHA256Trunc16, "hmac-sha256-8": app.MACHMACSHA256Trunc8,
	"hmac-sha1-10": app.MACHMACSHA1Trunc10, "hmac-sha1-8": app.MACHMACSHA1Trunc8,
}

func classOf(n int) server.Class {
	if n < 0 || n > 3 {
		return 0
	}
	return server.Class(n)
}

// options are one outstation's go-dnp3 options: its address (and, for the main outstation only, the self address: a
// frame to it is answered by one station), its link layer, the masters it answers and lets in, unsolicited responses,
// time synchronization, event buffers, device attributes, Secure Authentication, and the TLS of a dialed connection (a
// listener's TLS is its listener's).
func (c Config) options(address int, h server.Handler, m *stats) ([]server.Option, error) {
	opts := []server.Option{server.WithAddress(link.Address(address)), server.WithHandler(h), server.WithMetrics(m),
		server.WithSelfAddress(c.SelfAddress && address == c.Address)}
	if c.Transport == "serial" && c.LinkConfirmed {
		opts = append(opts, server.WithLink(server.Link{Confirmed: true}))
	}
	if len(c.Masters) > 0 {
		as := make([]link.Address, len(c.Masters))
		for i, a := range c.Masters {
			as[i] = link.Address(a)
		}
		opts = append(opts, server.WithMasters(as...))
	}
	if len(c.Allow) > 0 {
		prefixes, err := prefixesOf(c.Allow)
		if err != nil {
			return nil, err
		}
		opts = append(opts, server.WithMasterIPs(prefixes...))
	}
	if u := c.Unsolicited; u.Enabled {
		cl := make([]server.Class, 0, len(u.Classes))
		for _, n := range u.Classes {
			cl = append(cl, classOf(n))
		}
		opts = append(opts, server.WithUnsolicited(server.Unsolicited{Enabled: true, Classes: cl,
			HoldTime: time.Duration(u.HoldTimeMs) * time.Millisecond, HoldCount: u.HoldCount, Retries: u.Retries}))
	}
	if c.TimeSyncMinutes > 0 {
		opts = append(opts, server.WithTimeSync(time.Duration(c.TimeSyncMinutes)*time.Minute))
	}
	if c.EventLimit > 0 {
		limits := map[server.PointType]int{}
		for _, t := range []server.PointType{server.BinaryInput, server.DoubleBitInput, server.BinaryOutput, server.Counter,
			server.FrozenCounter, server.AnalogInput, server.FrozenAnalogInput, server.AnalogOutput, server.OctetString} {
			limits[t] = c.EventLimit
		}
		opts = append(opts, server.WithEventLimits(limits))
	}
	opts = append(opts, server.WithAttributes(c.attributes()))
	opts = append(opts, c.Limits.options()...)
	if sa := c.SecureAuth; sa != nil {
		mac, ok := macs[sa.MAC]
		if !ok {
			return nil, fmt.Errorf("MAC %q is not hmac-sha256-16, hmac-sha256-8, hmac-sha1-10 or hmac-sha1-8", sa.MAC)
		}
		users, err := sa.users()
		if err != nil {
			return nil, err
		}
		user := secauth.User{MAC: mac}
		if sa.User != 0 {
			if user.UpdateKey, err = updateKey(sa.UpdateKey); err != nil {
				return nil, err
			}
			user.Number = uint16(sa.User)
		}
		opts = append(opts, server.WithSecureAuthentication(server.SecureAuth{
			User: user, Users: users, Classify: classify, NoAggressiveMode: !sa.Aggressive,
			StatisticsClass: classOf(sa.StatisticsClass)}))
	}
	if c.DialMaster != "" && c.TLS != nil {
		tc, err := c.tlsConfig(false)
		if err != nil {
			return nil, err
		}
		opts = append(opts, server.WithTLS(tc))
	}
	return opts, nil
}

// attributes are the device attributes of set 0 the outstation answers: who made it, what it is, its software and
// its name (the gateway's host name).
func (c Config) attributes() map[uint8]app.Attribute {
	return map[uint8]app.Attribute{
		252: app.StringAttribute("ModBee"),
		250: app.StringAttribute("ModBee Edge Gateway"),
		242: app.StringAttribute(nonEmpty(c.Identity.Version, "dev")),
		247: app.StringAttribute(nonEmpty(c.Identity.Name, "modbee-gateway")),
	}
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// prefixesOf reads the allowlist: addresses (a /32 or /128) and networks.
func prefixesOf(allow []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(allow))
	for _, a := range allow {
		a = strings.TrimSpace(a)
		if strings.Contains(a, "/") {
			p, err := netip.ParsePrefix(a)
			if err != nil {
				return nil, fmt.Errorf("%q is not a network", a)
			}
			out = append(out, p.Masked())
			continue
		}
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address", a)
		}
		out = append(out, netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
	}
	return out, nil
}

// tlsConfig is the outstation's side of IEC 62351-3: its certificate, and the CA a master's must chain to. Listening,
// it asks every master for its certificate; dialing its master, it checks the master's name.
func (c Config) tlsConfig(listening bool) (*tls.Config, error) {
	t := c.TLS
	if t == nil {
		return nil, errors.New("TLS needs the outstation's certificate, its key and the CA")
	}
	cert, err := tls.X509KeyPair([]byte(t.CertPem), []byte(t.KeyPem))
	if err != nil {
		return nil, fmt.Errorf("the outstation's certificate and key: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(t.CaPem)) {
		return nil, errors.New("the CA is not a PEM certificate")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	if listening {
		tc.ClientCAs, tc.ClientAuth = pool, tls.RequireAndVerifyClientCert
		return tc, nil
	}
	tc.RootCAs = pool
	if host, _, err := net.SplitHostPort(c.DialMaster); err == nil {
		tc.ServerName = host
	}
	return tc, nil
}
