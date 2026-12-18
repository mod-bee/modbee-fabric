// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"strings"

	"github.com/otfabric/go-ethernetip/cip"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/ethernetipserver"
	"github.com/mod-bee/modbee-fabric/protocols/logix"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The controller as an EtherNet/IP adapter (protocol ethernetip-adapter): assemblies a scanner (a ControlLogix,
// CompactLogix, another PLC) connects to over Class 1 I/O, laid out of the program's variables; its output and
// configuration assemblies written into the variables. Also Logix tags (read and written by name, as a Logix
// controller's are) and attributes of the controller's own CIP objects.
func init() {
	registerServer("ethernetip-adapter", serverKind{start: eipStart, again: eipAgain,
		held: func(s serving) map[string]any { return s.(*eipServing).Held() }})
}

type eipSettings struct {
	Port           int      `json:"port"`
	IOPort         int      `json:"ioPort"`
	Allow          []string `json:"allow"`
	ProductName    string   `json:"productName"`
	VendorID       *int     `json:"vendorId"`
	DeviceType     *int     `json:"deviceType"`
	ProductCode    *int     `json:"productCode"`
	Major          *int     `json:"major"`
	Minor          int      `json:"minor"`
	SerialNumber   *int64   `json:"serialNumber"`
	Slot           int      `json:"slot"`
	MaxSessions    int      `json:"maxSessions"`
	MaxConnections int      `json:"maxConnections"`
	IdleSeconds    *int     `json:"idleSeconds"`
	RPIMinMs       int      `json:"rpiMinMs"`
	RPIMaxMs       int      `json:"rpiMaxMs"`
	RunIdleOutputs *bool    `json:"runIdleOutputs"`
	RunIdleInputs  bool     `json:"runIdleInputs"`
}

type eipAssemblyRow struct {
	Instance int    `json:"instance"`
	Kind     string `json:"kind"`
	Size     int    `json:"size"`
}

type eipIORow struct {
	Assembly int  `json:"assembly"`
	Offset   int  `json:"offset"`
	Bit      *int `json:"bit"`
}

type eipTagRow struct {
	Name string `json:"name"`
}

type eipObjectRow struct {
	Class     int `json:"class"`
	Instance  int `json:"instance"`
	Attribute int `json:"attribute"`
}

type eipWriter struct{ t *tags }

func (w eipWriter) Write(_ context.Context, tagID string, v any, client string) (*northbound.Value, cip.GeneralStatus, error) {
	if strings.HasPrefix(client, "assembly ") {
		client = "" // an assembly's data: every change of a cyclic connection, not logged one by one
	}
	if err := w.t.write(tagID, v, client); err != nil {
		return nil, ethernetipserver.StatusPrivilege, err
	}
	return nil, ethernetipserver.StatusOK, nil
}

type eipServing struct {
	*ethernetipserver.Server
	port, ioPort int
	cancel       context.CancelFunc
}

func (s *eipServing) view() any { return s.Status() }
func (s *eipServing) Stop() {
	s.Server.Stop()
	s.cancel()
}

// eipSerial is a serial number of this host's own (its name's hash), as the gateway's: two controllers on one network
// do not answer ListIdentity alike.
func eipSerial() int64 {
	h, _ := os.Hostname()
	sum := sha256.Sum256([]byte(h))
	return int64(binary.BigEndian.Uint32(sum[:4]))
}

// eipTagName is a Logix tag name for a variable's path (Main.Pump1.Speed: Main_Pump1_Speed).
func eipTagName(path string) string {
	n := strings.NewReplacer(".", "_", "[", "_", "]", "").Replace(path)
	for strings.Contains(n, "__") {
		n = strings.ReplaceAll(n, "__", "_")
	}
	return strings.Trim(n, "_")
}

func eipConfig(n *plc.Node) (eipSettings, ethernetipserver.Config, []plc.Var, map[string]bool, error) {
	set := eipSettings{Port: 44818, IOPort: 2222, Slot: 0, MaxSessions: 32, MaxConnections: 128, RPIMinMs: 1, RPIMaxMs: 3_600_000}
	fail := func(err error) (eipSettings, ethernetipserver.Config, []plc.Var, map[string]bool, error) {
		return set, ethernetipserver.Config{}, nil, nil, err
	}
	if err := n.SettingsInto(&set); err != nil {
		return fail(err)
	}
	or := func(p *int, d int) int {
		if p == nil {
			return d
		}
		return *p
	}
	serial := eipSerial()
	if set.SerialNumber != nil {
		serial = *set.SerialNumber
	}
	name := set.ProductName
	if name == "" {
		name = "ModBee PLC"
	}
	idle := 120
	if set.IdleSeconds != nil {
		idle = *set.IdleSeconds
	}
	runIdleOut := set.RunIdleOutputs == nil || *set.RunIdleOutputs
	cfg := ethernetipserver.Config{Version: 1, Allow: set.Allow, Slot: set.Slot, MaxSessions: set.MaxSessions, MaxConnections: set.MaxConnections,
		IdleSeconds: idle, RPIMinMs: set.RPIMinMs, RPIMaxMs: set.RPIMaxMs, RunIdleOutputs: runIdleOut, RunIdleInputs: set.RunIdleInputs, Security: "none",
		Identity: ethernetipserver.Identity{VendorID: or(set.VendorID, 0xFFFF), DeviceType: or(set.DeviceType, 12), ProductCode: or(set.ProductCode, 1),
			Major: or(set.Major, 1), Minor: set.Minor, SerialNumber: serial, ProductName: name}}

	// the assemblies: rows of their own (no variable)
	var asmRows []eipAssemblyRow
	if err := n.Rows("assemblies", &asmRows); err != nil {
		return fail(err)
	}
	byInst := map[int]int{}
	for _, a := range asmRows {
		if a.Kind == "" {
			a.Kind = "input"
		}
		if _, dup := byInst[a.Instance]; dup {
			return fail(fmt.Errorf("assembly %d is there twice", a.Instance))
		}
		byInst[a.Instance] = len(cfg.Assemblies)
		cfg.Assemblies = append(cfg.Assemblies, ethernetipserver.Assembly{Instance: a.Instance, Kind: a.Kind, Size: a.Size})
	}
	var all []srvRow
	io, base, err := rowsOf[eipIORow](n, "io")
	if err != nil {
		return fail(err)
	}
	for i, r := range io {
		v := base[i].Variable
		k, ok := byInst[r.Assembly]
		if !ok {
			return fail(fmt.Errorf("%s: no assembly %d in the list of assemblies", v.Name, r.Assembly))
		}
		a := &cfg.Assemblies[k]
		bit := -1
		if r.Bit != nil {
			bit = *r.Bit
		}
		// a scanner writes the variables of its output and configuration assemblies
		w := a.Kind == "output" || a.Kind == "config"
		base[i].Access = map[bool]string{true: "readwrite", false: "read"}[w]
		wire := wireName(v.Type)
		a.Points = append(a.Points, ethernetipserver.IOPoint{TagID: v.Name, Offset: r.Offset, Bit: bit, WireType: wire, Writable: w,
			Path: v.Name, DataType: dataClass(v.Type)})
	}
	all = append(all, base...)
	// an assembly without a size is as long as its points
	for i := range cfg.Assemblies {
		a := &cfg.Assemblies[i]
		if a.Size != 0 || a.Kind == "input-only" || a.Kind == "listen-only" {
			continue
		}
		for _, p := range a.Points {
			w, err := logix.ServedWire(p.WireType)
			if err != nil {
				return fail(fmt.Errorf("%s: %w", p.Path, err))
			}
			a.Size = max(a.Size, p.Offset+logix.ImageSize(w))
		}
	}
	tagRows, tbase, err := rowsOf[eipTagRow](n, "tags")
	if err != nil {
		return fail(err)
	}
	for i, r := range tagRows {
		v := tbase[i].Variable
		name := r.Name
		if name == "" {
			name = eipTagName(v.Name)
		}
		cfg.Tags = append(cfg.Tags, ethernetipserver.TagPoint{TagID: v.Name, Name: name, WireType: wireName(v.Type),
			Writable: tbase[i].Access == "readwrite", Path: v.Name, DataType: dataClass(v.Type)})
	}
	all = append(all, tbase...)
	objRows, obase, err := rowsOf[eipObjectRow](n, "objects")
	if err != nil {
		return fail(err)
	}
	for i, r := range objRows {
		v := obase[i].Variable
		cfg.Objects = append(cfg.Objects, ethernetipserver.ObjectPoint{TagID: v.Name, ClassID: r.Class, Instance: r.Instance, Attribute: r.Attribute,
			WireType: wireName(v.Type), Writable: obase[i].Access == "readwrite", Path: v.Name, DataType: dataClass(v.Type)})
	}
	all = append(all, obase...)
	vars, w := served(all)
	return set, cfg, vars, w, nil
}

func eipStart(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := eipConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := ethernetipserver.New(eipWriter{t}, "", logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	// the scanners in the node's object: an I/O connection open, RUN or idle (its outputs held then), why one was lost
	s.OnScanner(func(c ethernetipserver.ScannerState) {
		plc.ReportState(t.env, "", ioDeviceState(c.Connections, c.Run, c.Lost))
	})
	// the server lives until it is stopped, not until the configuration's context ends
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if err := s.Start(sctx, set.Port, set.IOPort); err != nil {
		cancel()
		return nil, nil, nil, fmt.Errorf("cannot listen on port %d (I/O %d): %w", set.Port, set.IOPort, err)
	}
	logf("EtherNet/IP adapter on port %d (I/O %d): %d assemblies, %d tags, %d attributes", set.Port, set.IOPort, len(cfg.Assemblies), len(cfg.Tags), len(cfg.Objects))
	return &eipServing{Server: s, port: set.Port, ioPort: set.IOPort, cancel: cancel}, vars, w, nil
}

func eipAgain(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*eipServing)
	set, cfg, vars, w, err := eipConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	if set.Port != cur.port || set.IOPort != cur.ioPort {
		return false, nil, nil, nil
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}
