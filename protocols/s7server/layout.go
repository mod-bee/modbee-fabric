// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7server

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/otfabric/go-s7comm/server"

	"github.com/mod-bee/modbee-fabric/protocols/s7"
)

// Config is what core gives the server (GET /api/v1/s7-server/internal/config): the clients it lets in, how it
// answers (PDU size, clients at once, idle timeout) and its map, tag → S7 address.
type Config struct {
	Version     int      `json:"version"`
	Allow       []string `json:"allow"`
	PDUSize     int      `json:"pduSize"`
	MaxClients  int      `json:"maxClients"`
	IdleSeconds int      `json:"idleSeconds"`
	Points      []Point  `json:"points"`
}

// Point is one row of the map: a tag at an S7 address, laid out as the gateway's S7 driver reads it there.
type Point struct {
	TagID        string `json:"tagId"`
	Address      string `json:"address"`
	WireType     string `json:"wireType"`
	S7Type       string `json:"s7Type"`
	StringLength int    `json:"stringLength"`
	Writable     bool   `json:"writable"`
	Path         string `json:"path"`
	DataType     string `json:"dataType"`
}

// areaKey names one area of memory: a data block by number, or I, Q, M, T, C.
type areaKey struct {
	area server.Area
	db   int
}

func (k areaKey) String() string {
	if k.area == server.AreaDB {
		return fmt.Sprintf("DB%d", k.db)
	}
	return k.area.String()
}

// placed is a point and where its bytes are.
type placed struct {
	*Point
	at  *s7.Served
	key areaKey
}

func (p *placed) start() int { return p.at.Start() }
func (p *placed) end() int   { return p.at.Start() + p.at.Size() }

// compiled is a config ready to serve: the areas to register (their sizes), the points in each by start, and the
// clients let in.
type compiled struct {
	cfg    Config
	allow  []*net.IPNet
	areas  map[areaKey]int // size in bytes
	points map[areaKey][]*placed
	byTag  map[string][]*placed
}

var areaOf = map[string]server.Area{
	"DB": server.AreaDB, "I": server.AreaInputs, "Q": server.AreaOutputs, "M": server.AreaMerkers,
	"T": server.AreaTimers, "C": server.AreaCounters,
}

// compile checks a config (core has checked it too) and lays it out.
func compile(c Config) (*compiled, error) {
	out := &compiled{cfg: c, areas: map[areaKey]int{}, points: map[areaKey][]*placed{}, byTag: map[string][]*placed{}}
	for _, a := range c.Allow {
		n, err := network(a)
		if err != nil {
			return nil, err
		}
		if n != nil {
			out.allow = append(out.allow, n)
		}
	}
	for i := range c.Points {
		p := &c.Points[i]
		at, err := s7.Serve(p.Address, p.WireType, p.S7Type, p.StringLength)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Path, err)
		}
		if p.Writable && !at.Writable() {
			return nil, fmt.Errorf("%s: %s is read only on the wire", p.Path, at)
		}
		k := areaKey{area: areaOf[at.Area()], db: at.DB()}
		pl := &placed{Point: p, at: at, key: k}
		if pl.end() > server.MaxAreaSize {
			return nil, fmt.Errorf("%s: %s is past the end of an area", p.Path, at)
		}
		out.points[k] = append(out.points[k], pl)
		out.byTag[p.TagID] = append(out.byTag[p.TagID], pl)
		out.areas[k] = max(out.areas[k], pl.end())
	}
	for k, list := range out.points {
		sort.Slice(list, func(i, j int) bool {
			if list[i].start() != list[j].start() {
				return list[i].start() < list[j].start()
			}
			return list[i].at.Bit() < list[j].at.Bit()
		})
		for i := 1; i < len(list); i++ {
			a, b := list[i-1], list[i]
			bits := a.at.Bit() >= 0 && b.at.Bit() >= 0 && a.start() == b.start()
			if (bits && a.at.Bit() == b.at.Bit()) || (!bits && b.start() < a.end()) {
				return nil, fmt.Errorf("%s overlaps %s at %s byte %d", b.Path, a.Path, k, b.start())
			}
		}
	}
	return out, nil
}

// network is an allowlist entry as a network (an address is its own /32 or /128); nil for an empty entry.
func network(a string) (*net.IPNet, error) {
	a = strings.TrimSpace(a)
	if a == "" {
		return nil, nil
	}
	if !strings.Contains(a, "/") {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			a += "/32"
		} else {
			a += "/128"
		}
	}
	_, n, err := net.ParseCIDR(a)
	if err != nil {
		return nil, fmt.Errorf("%q is not an address or a network", a)
	}
	return n, nil
}

// allowed is whether a client's address may connect.
func (c *compiled) allowed(addr net.Addr) bool {
	if len(c.allow) == 0 {
		return true
	}
	ta, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	for _, n := range c.allow {
		if n.Contains(ta.IP) {
			return true
		}
	}
	return false
}

// shape is what the library server is made with: when it changes the server is made again (its areas are fixed).
func (c *compiled) shape() string {
	keys := make([]string, 0, len(c.areas))
	for k, n := range c.areas {
		keys = append(keys, fmt.Sprintf("%s:%d", k, n))
	}
	sort.Strings(keys)
	return fmt.Sprintf("%d/%d/%d/%s", c.cfg.PDUSize, c.cfg.MaxClients, c.cfg.IdleSeconds, strings.Join(keys, ","))
}

// touched is the points an item reaches: every point with a byte in [start, start+size), or for a bit item
// (bit ≥ 0) the bool at that bit and any point holding its byte.
func (c *compiled) touched(k areaKey, start, size, bit int) []*placed {
	list := c.points[k]
	i := sort.Search(len(list), func(i int) bool { return list[i].end() > start })
	var out []*placed
	for ; i < len(list) && list[i].start() < start+size; i++ {
		p := list[i]
		if bit >= 0 && p.at.Bit() >= 0 && p.at.Bit() != bit {
			continue
		}
		out = append(out, p)
	}
	return out
}
