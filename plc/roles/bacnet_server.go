// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/bacnetserver"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The controller as a BACnet/IP server (protocol bacnet-server): a BACnet device whose objects (analog, binary and
// multi-state inputs, outputs and values, character strings, integers) are the program's variables, for building
// management systems; a client's write of a present value (with its priority) goes into the variable where the list
// lets it.
func init() {
	registerServer("bacnet-server", serverKind{start: bacnetStart, again: bacnetAgain,
		held: func(s serving) map[string]any { return s.(*bacnetServing).Commanded() }})
}

type bacnetSettings struct {
	Port           int      `json:"port"`
	Interface      string   `json:"interface"`
	DeviceInstance *uint32  `json:"deviceInstance"`
	DeviceName     string   `json:"deviceName"`
	VendorID       uint16   `json:"vendorId"`
	Description    string   `json:"description"`
	Location       string   `json:"location"`
	Password       string   `json:"password"`
	BBMD           bool     `json:"bbmd"`
	BBMDPeers      []string `json:"bbmdPeers"`
	ForeignDevices bool     `json:"foreignDevices"`
}

type bacnetRow struct {
	ObjectType   string  `json:"objectType"`
	Instance     uint32  `json:"instance"`
	Commandable  bool    `json:"commandable"`
	Units        *uint32 `json:"units"`
	COVIncrement float64 `json:"covIncrement"`
	States       uint32  `json:"states"`
	StateText    string  `json:"stateText"`
	ActiveText   string  `json:"activeText"`
	InactiveText string  `json:"inactiveText"`
	Description  string  `json:"description"`
}

// bacnetCore is gateway-core's internal API as the BACnet server calls it (POST /write, POST /recipients), answered
// in this program: a write goes into the program.
type bacnetCore struct{ t *tags }

func (c bacnetCore) RoundTrip(req *http.Request) (*http.Response, error) {
	answer := func(v any) (*http.Response, error) {
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewReader(b)), Request: req}, nil
	}
	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/write"):
		var w struct {
			TagID  string `json:"tagId"`
			Value  any    `json:"value"`
			Client string `json:"client"`
		}
		if err := json.NewDecoder(req.Body).Decode(&w); err != nil {
			return answer(map[string]any{"ok": false, "error": err.Error()})
		}
		if err := c.t.write(w.TagID, w.Value, w.Client); err != nil {
			// property / write-access-denied (BACnet error class 2, code 40)
			return answer(map[string]any{"ok": false, "errorClass": 2, "errorCode": 40, "error": err.Error()})
		}
		return answer(map[string]any{"ok": true})
	case req.Method == http.MethodPost:
		return answer(map[string]any{"ok": true}) // the recipients a client set: kept by the device for this run
	}
	return answer(map[string]any{})
}

type bacnetServing struct {
	*bacnetserver.Server
	port  int
	iface string
}

func (s *bacnetServing) view() any { return s.Status(context.Background()) }
func (s *bacnetServing) Stop()     { s.Close() }

// bacnetInstance is a device instance of this host's own (its name's hash), as the gateway's: two controllers on one
// network do not start as the same device.
func bacnetInstance() uint32 {
	h, _ := os.Hostname()
	sum := sha256.Sum256([]byte(h))
	return 100000 + binary.BigEndian.Uint32(sum[:4])%4000000
}

func bacnetConfig(n *plc.Node) (bacnetSettings, bacnetserver.Config, []plc.Var, map[string]bool, error) {
	set := bacnetSettings{Port: 47808}
	if err := n.SettingsInto(&set); err != nil {
		return set, bacnetserver.Config{}, nil, nil, err
	}
	inst := bacnetInstance()
	if set.DeviceInstance != nil {
		inst = *set.DeviceInstance
	}
	if set.DeviceName == "" {
		h, _ := os.Hostname()
		set.DeviceName = strings.TrimSpace("ModBee PLC " + h)
	}
	rows, base, err := rowsOf[bacnetRow](n, "objects")
	if err != nil {
		return set, bacnetserver.Config{}, nil, nil, err
	}
	cfg := bacnetserver.Config{Version: 1, Password: set.Password,
		Device: bacnetserver.Device{Instance: inst, VendorID: set.VendorID, Name: set.DeviceName, Description: set.Description, Location: set.Location},
		BBMD:   bacnetserver.BBMD{Enabled: set.BBMD, Peers: set.BBMDPeers, ForeignDevices: set.ForeignDevices}}
	for i, r := range rows {
		v := base[i].Variable
		class := dataClass(v.Type)
		w := base[i].Access == "readwrite"
		typ := r.ObjectType
		if typ == "" || typ == "auto" {
			// as the gateway's: an input when clients only read it, a value otherwise
			typ = map[string]string{"bool": "binary-value", "int": "analog-value", "float": "analog-value", "string": "characterstring-value"}[class]
			if !w {
				typ = map[string]string{"bool": "binary-input", "int": "analog-input", "float": "analog-input", "string": "characterstring-value"}[class]
			}
		}
		units := uint32(95) // no-units
		if r.Units != nil {
			units = *r.Units
		}
		var texts []string
		for _, s := range strings.Split(r.StateText, ",") {
			if s = strings.TrimSpace(s); s != "" {
				texts = append(texts, s)
			}
		}
		states := r.States
		if states == 0 {
			states = uint32(max(len(texts), 2))
		}
		cfg.Points = append(cfg.Points, bacnetserver.Point{TagID: v.Name, Path: v.Name, DataType: class, Description: r.Description,
			ObjectType: typ, Instance: r.Instance, Writable: w, Commandable: r.Commandable && w && strings.HasSuffix(typ, "-value"),
			Units: units, COVIncrement: r.COVIncrement, States: states, StateText: texts, ActiveText: r.ActiveText, InactiveText: r.InactiveText})
	}
	vars, wr := served(base)
	return set, cfg, vars, wr, nil
}

func bacnetStart(_ context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := bacnetConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	core := &northbound.Core{URL: "http://controller", Name: "bacnet-server", HTTP: &http.Client{Transport: bacnetCore{t}}}
	s := bacnetserver.New(core, set.Port, set.Interface, "ModBee PLC", logf)
	if err := s.Apply(cfg); err != nil {
		s.Close()
		return nil, nil, nil, err
	}
	logf("BACnet device %d (%s) on UDP port %d: %d objects", cfg.Device.Instance, cfg.Device.Name, set.Port, len(cfg.Points))
	return &bacnetServing{Server: s, port: set.Port, iface: set.Interface}, vars, w, nil
}

func bacnetAgain(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*bacnetServing)
	set, cfg, vars, w, err := bacnetConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	if set.Port != cur.port || set.Interface != cur.iface {
		return false, nil, nil, nil
	}
	cfg.Version = cur.Version() + 1
	if err := cur.Apply(cfg); err != nil {
		return true, nil, nil, fmt.Errorf("%w", err)
	}
	return true, vars, w, nil
}
