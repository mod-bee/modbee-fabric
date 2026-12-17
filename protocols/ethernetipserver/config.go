// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ethernetipserver

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/server"

	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/logix"
)

// Config is what core gives the server (GET /api/v1/ethernetip-server/internal/config): the clients it lets in, the
// identity it answers with, its limits, its transport, its assemblies (each with the tags at its offsets) and the
// tags it serves as Logix tags by name.
type Config struct {
	Version        int      `json:"version"`
	Allow          []string `json:"allow"`
	Identity       Identity `json:"identity"`
	Slot           int      `json:"slot"`
	MaxSessions    int      `json:"maxSessions"`
	MaxConnections int      `json:"maxConnections"`
	// MaxConnectionsPerClient bounds the CIP connections of one client address (0: only MaxConnections).
	MaxConnectionsPerClient int `json:"maxConnectionsPerClient"`
	// MaxPacket is the largest encapsulation packet taken, in octets (0: 4096); a larger one closes its session.
	MaxPacket int `json:"maxPacket"`
	// DiscoveryDelayMs bounds the random delay a ListIdentity over UDP may ask for (0: answered at once).
	DiscoveryDelayMs int `json:"discoveryDelayMs"`
	// CloseTimeoutSeconds is how long a stop or a change waits for requests in progress (0: the library's default).
	CloseTimeoutSeconds int    `json:"closeTimeoutSeconds"`
	IdleSeconds         int    `json:"idleSeconds"`
	RPIMinMs            int    `json:"rpiMinMs"`
	RPIMaxMs            int    `json:"rpiMaxMs"`
	RunIdleOutputs      bool   `json:"runIdleOutputs"` // consumed (O->T) data carries the run/idle header
	RunIdleInputs       bool   `json:"runIdleInputs"`  // produced (T->O) data carries it
	Security            string `json:"security"`       // "none" or "tls" (CIP Security: EtherNet/IP over TLS)
	ClientCerts         bool   `json:"clientCertificates"`
	// MulticastInterface is the network interface multicast inputs are produced on ("": the system's choice).
	MulticastInterface string        `json:"multicastInterface"`
	Assemblies         []Assembly    `json:"assemblies"`
	Tags               []TagPoint    `json:"tags"`
	Objects            []ObjectPoint `json:"objects"`
}

// Identity is what the Identity object and ListIdentity report.
type Identity struct {
	VendorID     int    `json:"vendorId"`
	DeviceType   int    `json:"deviceType"`
	ProductCode  int    `json:"productCode"`
	Major        int    `json:"major"`
	Minor        int    `json:"minor"`
	SerialNumber int64  `json:"serialNumber"`
	ProductName  string `json:"productName"`
}

// Assembly is an instance of the Assembly object: input (produced to the originator: the tags' values), output
// (consumed from it: each point written to its tag), config (the configuration data of a Forward_Open, written like
// an output) or a heartbeat of an input-only or listen-only connection (no data).
type Assembly struct {
	Instance int       `json:"instance"`
	Kind     string    `json:"kind"`
	Size     int       `json:"size"`
	Points   []IOPoint `json:"points"`
}

// IOPoint is a tag at an offset of an assembly (a bool may be one bit of an octet), as the gateway's EtherNet/IP
// driver reads the same offset of an I/O image.
type IOPoint struct {
	TagID    string `json:"tagId"`
	Offset   int    `json:"offset"`
	Bit      int    `json:"bit"` // -1: the whole value at the offset
	WireType string `json:"wireType"`
	Writable bool   `json:"writable"` // a point of an output or config assembly whose tag may be written
	Path     string `json:"path"`
	DataType string `json:"dataType"`
}

// TagPoint is a tag served as a Logix tag by name, as the gateway's EtherNet/IP driver reads a tag of that type.
type TagPoint struct {
	TagID    string `json:"tagId"`
	Name     string `json:"name"`
	WireType string `json:"wireType"`
	Writable bool   `json:"writable"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
}

// ObjectPoint is a tag served as an attribute of a CIP object of a class of the person's own: a scanner reads it with
// Get_Attribute_Single (or Get_Attributes_All, Get_Attribute_List) and writes it with Set_Attribute_Single, the value
// laid out as an assembly point of its wire type.
type ObjectPoint struct {
	TagID     string `json:"tagId"`
	ClassID   int    `json:"classId"`
	Instance  int    `json:"instance"`
	Attribute int    `json:"attribute"`
	WireType  string `json:"wireType"`
	Writable  bool   `json:"writable"`
	Path      string `json:"path"`
	DataType  string `json:"dataType"`
}

// vendorClass is whether a class code is one CIP leaves to a vendor's own objects (0x64-0xC7, 0x300-0x4FF): the
// standard classes stay the library's.
func vendorClass(c int) bool { return (c >= 0x64 && c <= 0xC7) || (c >= 0x300 && c <= 0x4FF) }

// objPlaced is an object attribute, its wire type and the value it serves (the last good one, encoded).
type objPlaced struct {
	*ObjectPoint
	wire pb.WireType
	size int
	mu   sync.Mutex
	data []byte
}

func (o *objPlaced) get() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]byte(nil), o.data...)
}

func (o *objPlaced) set(b []byte) {
	o.mu.Lock()
	o.data = append(o.data[:0], b...)
	o.mu.Unlock()
}

// attrKey names an attribute: class, instance, attribute.
type attrKey struct{ class, instance, attribute int }

var kinds = map[string]server.AssemblyKind{
	"input": server.AssemblyInput, "output": server.AssemblyOutput, "config": server.AssemblyConfig,
	"input-only": server.AssemblyInputOnly, "listen-only": server.AssemblyListenOnly,
}

// MaxAssemblySize is the largest assembly the server holds: what a Large_Forward_Open connection carries.
const MaxAssemblySize = 4000

// A Logix tag name: controller scope, or a program's ("Program:Main.Speed").
var tagName = regexp.MustCompile(`^(?:(?i:program):[A-Za-z_][A-Za-z0-9_]{0,39}\.)?[A-Za-z_][A-Za-z0-9_]{0,39}$`)

// ioPlaced is a point and its wire type.
type ioPlaced struct {
	*IOPoint
	wire     pb.WireType
	size     int
	assembly int
}

// tagPlaced is a Logix tag point and its type.
type tagPlaced struct {
	*TagPoint
	wire pb.WireType
	typ  cip.DataType
}

// compiled is a config ready to serve.
type compiled struct {
	cfg    Config
	allow  []*net.IPNet
	asm    map[int]*Assembly
	io     map[int][]*ioPlaced     // by assembly instance
	ioTag  map[string][]*ioPlaced  // by tag id
	tags   map[string]*tagPlaced   // by lower-case name
	tagIDs map[string][]*tagPlaced // by tag id
	objs   map[attrKey]*objPlaced
}

// compile checks a config (core has checked it too) and lays it out.
func compile(c Config) (*compiled, error) {
	out := &compiled{cfg: c, asm: map[int]*Assembly{}, io: map[int][]*ioPlaced{}, ioTag: map[string][]*ioPlaced{},
		tags: map[string]*tagPlaced{}, tagIDs: map[string][]*tagPlaced{}, objs: map[attrKey]*objPlaced{}}
	for _, a := range c.Allow {
		n, err := network(a)
		if err != nil {
			return nil, err
		}
		if n != nil {
			out.allow = append(out.allow, n)
		}
	}
	if c.Security != "" && c.Security != "none" && c.Security != "tls" {
		return nil, fmt.Errorf("%q is not a transport (none, tls)", c.Security)
	}
	if len(c.Identity.ProductName) > 32 {
		return nil, fmt.Errorf("a product name is at most 32 characters")
	}
	for i := range c.Assemblies {
		a := &c.Assemblies[i]
		if err := out.assembly(a); err != nil {
			return nil, err
		}
	}
	for i := range c.Tags {
		p := &c.Tags[i]
		if !tagName.MatchString(p.Name) || strings.Contains(p.Name, "__") || strings.HasSuffix(p.Name, "_") {
			return nil, fmt.Errorf("%s: %q is not a Logix tag name", p.Path, p.Name)
		}
		w, err := logix.ServedWire(p.WireType)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Path, err)
		}
		t, ok := logix.TagType(w)
		if !ok {
			return nil, fmt.Errorf("%s: a %s has no Logix type", p.Path, p.WireType)
		}
		key := strings.ToLower(p.Name)
		if other := out.tags[key]; other != nil {
			return nil, fmt.Errorf("%s and %s are both named %s", other.Path, p.Path, p.Name)
		}
		tp := &tagPlaced{TagPoint: p, wire: w, typ: t}
		out.tags[key] = tp
		out.tagIDs[p.TagID] = append(out.tagIDs[p.TagID], tp)
	}
	for i := range c.Objects {
		o := &c.Objects[i]
		if !vendorClass(o.ClassID) {
			return nil, fmt.Errorf("%s: class 0x%X is not one of a vendor's own (0x64-0xC7, 0x300-0x4FF)", o.Path, o.ClassID)
		}
		if o.Instance < 1 || o.Instance > 0xFFFF || o.Attribute < 1 || o.Attribute > 0xFF {
			return nil, fmt.Errorf("%s: an instance is 1 to 65535 and an attribute 1 to 255", o.Path)
		}
		w, err := logix.ServedWire(o.WireType)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.Path, err)
		}
		size := logix.ImageSize(w)
		if size == 0 || w == pb.WireType_STRING || w == pb.WireType_JSON {
			return nil, fmt.Errorf("%s: an attribute holds numbers and bools, not %s", o.Path, o.WireType)
		}
		k := attrKey{o.ClassID, o.Instance, o.Attribute}
		if other := out.objs[k]; other != nil {
			return nil, fmt.Errorf("%s and %s are both class 0x%X, instance %d, attribute %d", other.Path, o.Path, o.ClassID, o.Instance, o.Attribute)
		}
		out.objs[k] = &objPlaced{ObjectPoint: o, wire: w, size: size, data: make([]byte, size)}
	}
	return out, nil
}

func (out *compiled) assembly(a *Assembly) error {
	kind, ok := kinds[a.Kind]
	if !ok {
		return fmt.Errorf("assembly %d: %q is not a kind (input, output, config, input-only, listen-only)", a.Instance, a.Kind)
	}
	if a.Instance < 1 || a.Instance > 0xFFFF {
		return fmt.Errorf("assembly %d: an instance is 1 to 65535", a.Instance)
	}
	if out.asm[a.Instance] != nil {
		return fmt.Errorf("assembly %d is there twice", a.Instance)
	}
	heartbeat := kind == server.AssemblyInputOnly || kind == server.AssemblyListenOnly
	switch {
	case heartbeat && (a.Size != 0 || len(a.Points) > 0):
		return fmt.Errorf("assembly %d: a heartbeat holds no data", a.Instance)
	case kind == server.AssemblyConfig && (a.Size < 0 || a.Size > MaxAssemblySize):
		return fmt.Errorf("assembly %d: a configuration assembly is 0 to %d octets", a.Instance, MaxAssemblySize)
	case !heartbeat && kind != server.AssemblyConfig && (a.Size < 1 || a.Size > MaxAssemblySize):
		return fmt.Errorf("assembly %d: a size is 1 to %d octets", a.Instance, MaxAssemblySize)
	}
	out.asm[a.Instance] = a
	used := make([]string, a.Size*8) // the path holding each bit
	for i := range a.Points {
		p := &a.Points[i]
		w, err := logix.ServedWire(p.WireType)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Path, err)
		}
		size := logix.ImageSize(w)
		if size == 0 || w == pb.WireType_STRING || w == pb.WireType_JSON {
			return fmt.Errorf("%s: an assembly holds numbers and bools, not %s", p.Path, p.WireType)
		}
		if p.Bit >= 0 && (w != pb.WireType_BOOL || p.Bit > 7) {
			return fmt.Errorf("%s: a bit (0 to 7) is a bool", p.Path)
		}
		if p.Writable && kind == server.AssemblyInput {
			return fmt.Errorf("%s: an input assembly is not written", p.Path)
		}
		first, last := p.Offset*8, (p.Offset+size)*8-1
		if p.Bit >= 0 {
			first, last = p.Offset*8+p.Bit, p.Offset*8+p.Bit
		}
		if p.Offset < 0 || last >= len(used) {
			return fmt.Errorf("%s: offset %d is past the end of assembly %d (%d octets)", p.Path, p.Offset, a.Instance, a.Size)
		}
		for b := first; b <= last; b++ {
			if used[b] != "" {
				return fmt.Errorf("%s overlaps %s in assembly %d at octet %d", p.Path, used[b], a.Instance, b/8)
			}
			used[b] = p.Path
		}
		pl := &ioPlaced{IOPoint: p, wire: w, size: size, assembly: a.Instance}
		out.io[a.Instance] = append(out.io[a.Instance], pl)
		out.ioTag[p.TagID] = append(out.ioTag[p.TagID], pl)
	}
	return nil
}

// shape is what makes the library server again when it changes: the objects it serves and how. The tags behind the
// points, writability and the allowlist are taken without it.
func (c *compiled) shape(port, ioPort int) string {
	type asm struct {
		I, S int
		K    string
	}
	type tag struct{ N, W string }
	type obj struct {
		C, I, A int
		W       string
	}
	s := struct {
		Port, IO                     int
		ID                           Identity
		Slot, MS, MC, Idle, Min, Max int
		MCC, MP, DD, CT              int
		RO, RI, CC                   bool
		Sec, MI                      string
		A                            []asm
		T                            []tag
		O                            []obj
	}{port, ioPort, c.cfg.Identity, c.cfg.Slot, c.cfg.MaxSessions, c.cfg.MaxConnections, c.cfg.IdleSeconds, c.cfg.RPIMinMs,
		c.cfg.RPIMaxMs, c.cfg.MaxConnectionsPerClient, c.cfg.MaxPacket, c.cfg.DiscoveryDelayMs, c.cfg.CloseTimeoutSeconds,
		c.cfg.RunIdleOutputs, c.cfg.RunIdleInputs, c.cfg.ClientCerts, c.cfg.Security, c.cfg.MulticastInterface, nil, nil, nil}
	for _, a := range c.cfg.Assemblies {
		s.A = append(s.A, asm{a.Instance, a.Size, a.Kind})
	}
	for _, t := range c.cfg.Tags {
		s.T = append(s.T, tag{t.Name, t.WireType})
	}
	for _, o := range c.cfg.Objects {
		s.O = append(s.O, obj{o.ClassID, o.Instance, o.Attribute, o.WireType})
	}
	sort.Slice(s.A, func(i, j int) bool { return s.A[i].I < s.A[j].I })
	sort.Slice(s.O, func(i, j int) bool {
		a, b := s.O[i], s.O[j]
		return a.C < b.C || a.C == b.C && (a.I < b.I || a.I == b.I && a.A < b.A)
	})
	b, _ := json.Marshal(s)
	return string(b)
}

// options are the library server's options of a config.
func (c *compiled) options() []server.Option {
	id := c.cfg.Identity
	name := id.ProductName
	if name == "" {
		name = "ModBee Edge Gateway"
	}
	opts := []server.Option{server.WithIdentity(cip.Identity{
		VendorID: uint16(id.VendorID), DeviceType: cip.DeviceType(id.DeviceType), ProductCode: uint16(id.ProductCode),
		Revision: cip.Revision{Major: uint8(id.Major), Minor: uint8(id.Minor)}, SerialNumber: uint32(id.SerialNumber),
		ProductName: name,
	}), server.WithSlot(c.cfg.Slot), server.WithRunIdleHeader(c.cfg.RunIdleOutputs, c.cfg.RunIdleInputs),
		server.WithInactivityTimeout(time.Duration(c.cfg.IdleSeconds) * time.Second),
		// A client may not reset the gateway (the Identity object's Reset): an administrator restarts it.
		server.WithResetHandler(func(uint8) cip.GeneralStatus { return cip.StatusPrivilegeViolation })}
	if c.cfg.MaxSessions > 0 {
		opts = append(opts, server.WithMaxSessions(c.cfg.MaxSessions))
	}
	if c.cfg.MaxConnections > 0 {
		opts = append(opts, server.WithMaxConnections(c.cfg.MaxConnections))
	}
	if c.cfg.MaxConnectionsPerClient > 0 {
		opts = append(opts, server.WithMaxConnectionsPerOriginator(c.cfg.MaxConnectionsPerClient))
	}
	if c.cfg.MaxPacket > 0 {
		opts = append(opts, server.WithMaxPacket(c.cfg.MaxPacket))
	}
	if c.cfg.DiscoveryDelayMs > 0 {
		opts = append(opts, server.WithDiscoveryDelay(time.Duration(c.cfg.DiscoveryDelayMs)*time.Millisecond))
	}
	if c.cfg.CloseTimeoutSeconds > 0 {
		opts = append(opts, server.WithCloseTimeout(time.Duration(c.cfg.CloseTimeoutSeconds)*time.Second))
	}
	if c.cfg.RPIMinMs > 0 && c.cfg.RPIMaxMs >= c.cfg.RPIMinMs {
		opts = append(opts, server.WithRPIRange(time.Duration(c.cfg.RPIMinMs)*time.Millisecond, time.Duration(c.cfg.RPIMaxMs)*time.Millisecond))
	}
	// The TCP/IP Interface object names the host; its address stays the one each session reached (ListIdentity
	// answers with it), right on a gateway with several networks.
	if h, err := os.Hostname(); err == nil {
		opts = append(opts, server.WithInterface(server.Interface{HostName: h}))
	}
	return opts
}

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

// allowed is whether a client's address may open a session.
// writable is whether a client may write a point of the assembly: an output or configuration assembly with a writable
// point (an assembly the map does not have is the library's to refuse).
func (c *compiled) writable(instance uint32) bool {
	for _, a := range c.cfg.Assemblies {
		if uint32(a.Instance) != instance {
			continue
		}
		for _, p := range a.Points {
			if p.Writable {
				return true
			}
		}
		return false
	}
	return true
}

func (c *compiled) allowed(addr net.Addr) bool {
	if len(c.allow) == 0 {
		return true
	}
	var ip net.IP
	switch a := addr.(type) {
	case *net.TCPAddr:
		ip = a.IP
	case *net.UDPAddr:
		ip = a.IP
	default:
		return false
	}
	for _, n := range c.allow {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
