// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package adsserver is an ADS device (northbound): tags shown as the variables of a TwinCAT PLC, by the names and types an
// administrator gives them. A Beckhoff controller, TwinCAT itself or any ADS client browses them, reads and writes them by
// name, handle or address, one or many to a request, and is told of their changes.
//
// ADS has no quality: a read of a value that is not good (or while the values from core stopped) is refused with
// adscodec.CodeNotReady, and so is the read of one that does not fit its type; it is never cut. A client's write is
// carried out by the Writer first, and the variable takes the value (the device's read-back) only when that was done; the
// answer waits for it. A variable that is not writable refuses it before the Writer is asked.
//
// Only the clients of the config are let in. ADS has neither a sign-in nor encryption: a client is known by the network
// address it connects from and the AMS Net ID it says it has, which keeps out mistakes and not an attacker on the network.
//
// The state clients read is Run or Stop as SetState says; a client cannot change it, nor reach files, services of the
// system or methods.
package adsserver

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/server"

	"github.com/mod-bee/modbee-fabric/protocols/ads"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// DefaultAMSPort is the first PLC of TwinCAT 3, where clients look for variables.
const DefaultAMSPort = 851

// Config is what the server serves. A new one is taken while clients are connected: a variable whose name and type stay
// keeps its handles and subscriptions, the others' are ended, and clients see the change as TwinCAT shows an online change
// (TwinCAT_SystemInfoVarList._AppInfo.OnlineChangeCnt counts on). A new NetID, AMSPort, Name, Discoverable, Clients or MaxClients starts
// the server again: every client reconnects.
type Config struct {
	Version int `json:"version"`
	// NetID is the device's AMS Net ID, six numbers with dots ("192.168.1.20.1.1"); clients have it in their route.
	NetID string `json:"netId"`
	// AMSPort is the PLC's port in that device; 0: DefaultAMSPort.
	AMSPort int `json:"amsPort"`
	// Name is the device's name, as clients read it (at most 15 characters are shown).
	Name string `json:"name"`
	// Discoverable answers who searches the network for controllers (UDP 48899) with the name and the Net ID. It never adds a
	// route.
	Discoverable bool `json:"discoverable"`
	// Clients are who is let in; none: nobody.
	Clients []Client `json:"clients"`
	// MaxClients is how many are connected at once; 0: 32.
	MaxClients int     `json:"maxClients"`
	Points     []Point `json:"points"`
}

// Client is one that may connect: both have to be right.
type Client struct {
	// Address is the IP address it connects from.
	Address string `json:"address"`
	// NetID is its AMS Net ID.
	NetID string `json:"netId"`
}

// Point is a tag as a variable.
type Point struct {
	TagID string `json:"tagId"`
	// Name is the variable, with the program or the list it is in: MAIN.stMotor.fCurrent, GVL.aValues[3]. Two names that
	// differ in capitals only are one, and one name cannot be a part of another (MAIN.stMotor beside MAIN.stMotor.fCurrent).
	Name string `json:"name"`
	// Type is the IEC type clients see, and the value's layout: one of Types.
	//   TIME is 32 bits: its value is a whole number of milliseconds. LTIME is 64 bits: a whole number of nanoseconds. Both
	//   are as protocols/ads reads them. What a type cannot hold, 49.7 days and up or below 0 for a TIME, reads as not good.
	//   DATE, TIME_OF_DAY and DATE_AND_TIME take and give text: 2026-12-31, 14:30:00, 2026-12-31T14:30:00Z.
	Type string `json:"type"`
	// StringLength is the declared length of a STRING or WSTRING; 0: 80, as in TwinCAT.
	StringLength int `json:"stringLength"`
	// Count is the elements of an array, shown as ARRAY [0..Count-1] OF Type: the tag's value is a list of as many. 0 or 1:
	// one value. A client that writes one element writes the whole list with it changed.
	Count int `json:"count"`
	// Writable lets clients write it.
	Writable bool `json:"writable"`
	// Comment is shown to people who browse.
	Comment string `json:"comment"`
	// Path is the tag's own name, for messages.
	Path string `json:"path"`
}

// Types are the types a Point can have.
var Types = []string{
	"BOOL", "BYTE", "WORD", "DWORD", "LWORD", "SINT", "USINT", "INT", "UINT", "DINT", "UDINT", "LINT", "ULINT",
	"REAL", "LREAL", "STRING", "WSTRING", "TIME", "LTIME", "DATE", "TIME_OF_DAY", "DATE_AND_TIME",
}

// Writer carries out a client's write.
type Writer interface {
	// Write writes a value; client is who asks ("192.168.1.5, AMS 192.168.1.5.1.1"). It answers adscodec.CodeOK with what the
	// device then holds (nil: what was written), or the code the client gets and why, which is only logged.
	Write(ctx context.Context, tagID string, value any, client string) (readBack *northbound.Value, code adscodec.ReturnCode, err error)
}

const (
	defaultMaxClients = 32
	defaultText       = 80
	maxText           = 4096
	maxElements       = 10000
	structure         = 65 // the ADS number of a structure
	// maxName is TwinCAT's longest name of a variable.
	maxName = 255
	// The variables by which clients notice a changed program, as TwinCAT has them.
	appInfo     = "TwinCAT_SystemInfoVarList._AppInfo"
	appInfoType = "PlcAppSystemInfo"
	changeCount = appInfo + ".OnlineChangeCnt"
)

const word = `[A-Za-z_][A-Za-z0-9_]*(?:\[-?\d{1,9}(?:,-?\d{1,9}){0,2}\])?`

// nameForm: a program or a list, and the variable in it.
var nameForm = regexp.MustCompile(`^` + word + `(?:\.` + word + `)+$`)

// placed is a point as the library holds it.
type placed struct {
	*Point
	typ   string // of one value, with a text's length: STRING(80)
	whole string // of the variable: typ, or ARRAY [0..9] OF typ
	size  int    // of one value
}

func (p *placed) array() bool { return p.Count > 1 }
func (p *placed) text() bool  { return strings.HasSuffix(p.Type, "STRING") }
func (p *placed) bytes() int  { return p.size * max(p.Count, 1) }

// encode is a tag's value as the variable's octets.
func (p *placed) encode(v any) ([]byte, error) {
	if !p.array() {
		return ads.Encode(p.typ, v)
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("it is not a list of %d values", p.Count)
	}
	if len(list) != p.Count {
		return nil, fmt.Errorf("the list has %d values, not %d", len(list), p.Count)
	}
	out := make([]byte, 0, p.bytes())
	for _, e := range list {
		b, err := ads.Encode(p.typ, e)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// decode is the variable's octets as a value for the tag.
func (p *placed) decode(b []byte) (any, error) {
	if !p.array() {
		return ads.Decode(p.typ, b)
	}
	out := make([]any, p.Count)
	for i := range out {
		v, err := ads.Decode(p.typ, b[i*p.size:(i+1)*p.size])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// compiled is a config that can be served.
type compiled struct {
	cfg     Config
	addr    ams.Addr
	clients []route
	points  []*placed
	byName  map[string]*placed // in lower case
	byTag   map[string][]*placed
}

type route struct {
	ip netip.Addr
	id ams.NetID
}

func netID(s string) (ams.NetID, error) {
	id, err := ams.ParseNetID(strings.TrimSpace(s))
	if err != nil || id == (ams.NetID{}) {
		return id, fmt.Errorf("%q is not an AMS Net ID: six numbers with dots, 192.168.1.20.1.1", s)
	}
	return id, nil
}

// compile checks a config, or says all that is wrong with it.
func compile(c Config) (*compiled, error) {
	if c.AMSPort == 0 {
		c.AMSPort = DefaultAMSPort
	}
	if c.MaxClients == 0 {
		c.MaxClients = defaultMaxClients
	}
	out := &compiled{cfg: c, byName: map[string]*placed{}, byTag: map[string][]*placed{}}
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	id, err := netID(c.NetID)
	switch {
	case strings.TrimSpace(c.NetID) == "":
		fail("the device has no AMS Net ID")
	case err != nil:
		fail("the device: %w", err)
	}
	if c.AMSPort < 1 || c.AMSPort > 65535 {
		fail("the AMS port %d is not 1 to 65535", c.AMSPort)
	}
	if c.MaxClients < 1 || c.MaxClients > 1024 {
		fail("%d clients at once are not 1 to 1024", c.MaxClients)
	}
	out.addr = ams.Addr{NetID: id, Port: uint16(c.AMSPort)}
	for _, cl := range c.Clients {
		ip, err := netip.ParseAddr(strings.TrimSpace(cl.Address))
		if err != nil {
			fail("the client %q: this is not an IP address", cl.Address)
			continue
		}
		cid, err := netID(cl.NetID)
		if err != nil {
			fail("the client %s: %w", cl.Address, err)
			continue
		}
		if cid == id {
			fail("the client %s has the AMS Net ID of this device: each needs its own", cl.Address)
			continue
		}
		if r := (route{ip.Unmap(), cid}); !slices.Contains(out.clients, r) {
			out.clients = append(out.clients, r)
		}
	}
	for i := range c.Points {
		p := &placed{Point: &c.Points[i]}
		if err := p.check(); err != nil {
			fail("%s: %w", p.who(), err)
			continue
		}
		key := strings.ToLower(p.Name)
		if other := out.byName[key]; other != nil {
			fail("%s: the variable %s is that of %s already", p.who(), p.Name, other.who())
			continue
		}
		out.byName[key] = p
		out.byTag[p.TagID] = append(out.byTag[p.TagID], p)
		out.points = append(out.points, p)
	}
	for _, p := range out.points {
		for i, r := range p.Name {
			if r != '.' && r != '[' {
				continue
			}
			if other := out.byName[strings.ToLower(p.Name[:i])]; other != nil {
				fail("%s: the variable %s would be a part of %s, that of %s", p.who(), p.Name, other.Name, other.who())
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// who names a point to people.
func (p *placed) who() string {
	if p.Path != "" {
		return p.Path
	}
	return p.TagID
}

func (p *placed) check() error {
	switch {
	case !nameForm.MatchString(p.Name) || len(p.Name) > maxName:
		return fmt.Errorf("%q is not a variable's name: the program or the list, then the variable, as in MAIN.fSpeed", p.Name)
	case strings.HasPrefix(strings.ToLower(p.Name), "twincat_systeminfovarlist."):
		return fmt.Errorf("%s belongs to the device itself", p.Name)
	case !slices.Contains(Types, p.Type):
		return fmt.Errorf("%q is not a type the server has", p.Type)
	case p.Count < 0 || p.Count > maxElements:
		return fmt.Errorf("an array has 2 to %d values, not %d", maxElements, p.Count)
	}
	p.typ = p.Type
	if p.text() {
		n := p.StringLength
		if n == 0 {
			n = defaultText
		}
		if n < 1 || n > maxText {
			return fmt.Errorf("a text has 1 to %d characters, not %d", maxText, n)
		}
		p.typ = fmt.Sprintf("%s(%d)", p.Type, n)
	}
	n, err := adscodec.SizeOf(p.typ)
	if err != nil {
		return err
	}
	p.size, p.whole = n, p.typ
	if p.array() {
		p.whole = fmt.Sprintf("ARRAY [0..%d] OF %s", p.Count-1, p.typ)
	}
	return nil
}

// program is what clients browse: the variables, and the device's own one that tells of a change.
func (c *compiled) program() server.Program {
	out := server.Program{Writable: true}
	udint, _ := adscodec.DataTypeID("UDINT")
	out.Types = append(out.Types, adscodec.DataType{Name: appInfoType, Size: 4, DataType: structure,
		Members: []adscodec.DataType{{Name: "OnlineChangeCnt", Type: "UDINT", DataType: udint, Size: 4}}})
	out.Symbols = append(out.Symbols, adscodec.Symbol{Name: appInfo, Type: appInfoType, Size: 4, Flags: adscodec.SymbolFlagReadOnly})
	known := map[string]bool{}
	for _, p := range c.points {
		if p.array() && !known[p.whole] {
			known[p.whole] = true
			id, _ := adscodec.DataTypeID(p.typ)
			out.Types = append(out.Types, adscodec.DataType{Name: p.whole, Type: p.typ, DataType: id, Size: uint32(p.bytes()),
				Dimensions: []adscodec.Dimension{{Length: uint32(p.Count)}}})
		}
		s := adscodec.Symbol{Name: p.Name, Type: p.whole, Size: uint32(p.bytes()), Comment: p.Comment}
		if !p.Writable {
			s.Flags = adscodec.SymbolFlagReadOnly
		}
		out.Symbols = append(out.Symbols, s)
	}
	return out
}

// same: a config the running server can take without its clients connecting again.
func (c *compiled) same(o *compiled) bool {
	return c.addr == o.addr && c.cfg.Name == o.cfg.Name && c.cfg.MaxClients == o.cfg.MaxClients &&
		c.cfg.Discoverable == o.cfg.Discoverable && slices.Equal(c.clients, o.clients)
}
