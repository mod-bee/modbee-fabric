// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/gsdml"
	"github.com/otfabric/go-profinet/model"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// layout is a connection's device as its GSDML file and the chosen configuration describe it: the model the
// controller connects with, the parameter records it writes at start-up, and each submodule's typed IO data.
type layout struct {
	doc    *gsdml.Document
	model  *model.Device
	params []controller.Parameter
	subs   map[slotSub]*submod
	order  []slotSub // slot, then subslot
}

type slotSub struct{ slot, subslot uint16 }

func (s slotSub) String() string { return fmt.Sprintf("%d.%d", s.slot, s.subslot) }

// submod is a plugged submodule: where it is, what it is and its IO data items in frame order.
type submod struct {
	at         slotSub
	api        uint32
	module     string // the module's name
	name       string // the submodule's
	moduleID   uint32
	ident      uint32
	in, out    []dataItem
	inLen      int
	outLen     int
	records    []model.Record
	mayAlarm   bool
	writableIM string // the I&M records a write may change (Writeable_IM_Records)
}

// dataItem is one DataItem of a submodule's IO data: its name, PROFINET data type, place and natural wire type.
type dataItem struct {
	name     string
	dataType string
	offset   int
	size     int
	wire     pb.WireType
	bits     []bitText
}

type bitText struct {
	bit  int
	text string
}

// load builds a connection's layout from its settings.
func load(c Config) (*layout, error) {
	var chosen Layout
	if c.Layout != nil {
		chosen = *c.Layout
	}
	doc, err := gsdml.ParseBytes([]byte(c.GSDML))
	if err != nil {
		return nil, fmt.Errorf("the GSDML file: %w", err)
	}
	conf, err := gsdml.NewConfiguration(doc, chosen.DAP)
	if err != nil {
		return nil, fmt.Errorf("the GSDML file's device access point %q: %w", chosen.DAP, err)
	}
	if len(chosen.Modules) > 0 {
		listed := map[uint16]bool{}
		for _, s := range chosen.Modules {
			listed[s.Slot] = true
		}
		for _, s := range conf.Slots() {
			if s != 0 && !listed[s] {
				if err := conf.Unplug(s); err != nil {
					return nil, fmt.Errorf("slot %d: %w", s, err)
				}
			}
		}
		for _, s := range chosen.Modules {
			// Slot 0 is the device access point's own: only its configurable subslots are chosen.
			if s.Slot != 0 {
				if s.Module == "" {
					if _, plugged := conf.Module(s.Slot); plugged {
						if err := conf.Unplug(s.Slot); err != nil {
							return nil, fmt.Errorf("slot %d: %w", s.Slot, err)
						}
					}
					continue
				}
				if err := conf.Plug(s.Slot, s.Module); err != nil {
					return nil, fmt.Errorf("slot %d: %w", s.Slot, err)
				}
			}
			for _, ss := range s.Submodules {
				var err error
				if ss.Submodule == "" {
					err = conf.ClearSubslot(s.Slot, ss.Subslot)
				} else {
					err = conf.Select(s.Slot, ss.Subslot, ss.Submodule)
				}
				if err != nil {
					return nil, fmt.Errorf("slot %d subslot %d: %w", s.Slot, ss.Subslot, err)
				}
			}
		}
	}
	m, err := conf.Resolve()
	if err != nil {
		return nil, fmt.Errorf("the modules chosen from the GSDML file: %w", err)
	}
	plan, err := gsdml.PlanParameters(doc, m, gsdml.PlanOptions{DAP: chosen.DAP, Defaults: true, Values: chosen.Parameters})
	if err != nil {
		return nil, fmt.Errorf("the parameters: %w", err)
	}
	l := &layout{doc: doc, model: m, subs: map[slotSub]*submod{}}
	for _, w := range plan.Writes {
		l.params = append(l.params, controller.Parameter(w.Write))
	}
	items := itemsOf(doc, chosen.DAP)
	var problems []string
	m.Each(func(p model.PluggedSubmodule) {
		sm := p.Submodule
		s := &submod{at: slotSub{p.Slot, sm.Subslot}, api: sm.API, name: sm.Name, moduleID: p.ModuleIdent, ident: sm.IdentNumber,
			inLen: int(sm.InputLen), outLen: int(sm.OutputLen), records: sm.Records}
		if mod, ok := m.Module(p.Slot); ok {
			s.module = mod.Name
		} else if p.Slot == 0 {
			s.module = m.DAP.Name
		}
		if it, ok := items[identKey{p.ModuleIdent, sm.IdentNumber}]; ok {
			var err error
			if s.in, err = dataItems(doc, it.in); err == nil {
				s.out, err = dataItems(doc, it.out)
			}
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", s.at, err))
			}
			s.mayAlarm, s.writableIM = it.mayAlarm, it.writableIM
		}
		l.subs[s.at] = s
		l.order = append(l.order, s.at)
	})
	if len(problems) > 0 {
		return nil, fmt.Errorf("the GSDML file's IO data: %s", strings.Join(problems, "; "))
	}
	sort.Slice(l.order, func(i, j int) bool {
		a, b := l.order[i], l.order[j]
		return a.slot < b.slot || a.slot == b.slot && a.subslot < b.subslot
	})
	return l, nil
}

type identKey struct{ module, submodule uint32 }

// gsdItem is what a submodule item of the file says beyond the model: its data items and alarm and I&M rights.
type gsdItem struct {
	in, out    []*gsdml.DataItem
	mayAlarm   bool
	writableIM string
}

// itemsOf indexes the file's submodule items by their module's and their own ident numbers: the DAP's and each
// module's virtual submodules, and the SubmoduleList's items under every module (and the DAP) that may use them.
func itemsOf(doc *gsdml.Document, dapID string) map[identKey]gsdItem {
	out := map[identKey]gsdItem{}
	if doc.ProfileBody == nil || doc.ProfileBody.ApplicationProcess == nil {
		return out
	}
	ap := doc.ProfileBody.ApplicationProcess
	put := func(module uint32, ident string, io *gsdml.IOData, alarm, im string) {
		id, err := gsdml.ParseUint32(ident)
		if err != nil {
			return
		}
		g := gsdItem{mayAlarm: gsdml.ParseBool(alarm, false), writableIM: im}
		if io != nil {
			if io.Input != nil {
				g.in = io.Input.DataItems
			}
			if io.Output != nil {
				g.out = io.Output.DataItems
			}
		}
		out[identKey{module, id}] = g
	}
	var listed []*gsdml.SubmoduleItem
	if ap.SubmoduleList != nil {
		listed = ap.SubmoduleList.SubmoduleItems
	}
	useable := func(module uint32) {
		for _, s := range listed {
			put(module, s.SubmoduleIdentNumber, s.IOData, s.MayIssueProcessAlarm, s.WriteableIMRecords)
		}
	}
	virtual := func(module uint32, l *gsdml.VirtualSubmoduleList) {
		if l == nil {
			return
		}
		for _, s := range l.VirtualSubmoduleItems {
			put(module, s.SubmoduleIdentNumber, s.IOData, s.MayIssueProcessAlarm, s.WriteableIMRecords)
		}
	}
	if ap.DeviceAccessPointList != nil {
		for i, d := range ap.DeviceAccessPointList.DeviceAccessPointItems {
			if dapID != "" && d.ID != dapID || dapID == "" && i > 0 {
				continue
			}
			id, err := gsdml.ParseUint32(d.ModuleIdentNumber)
			if err != nil {
				continue
			}
			useable(id)
			virtual(id, d.VirtualSubmoduleList)
		}
	}
	if ap.ModuleList != nil {
		for _, m := range ap.ModuleList.ModuleItems {
			id, err := gsdml.ParseUint32(m.ModuleIdentNumber)
			if err != nil {
				continue
			}
			useable(id)
			virtual(id, m.VirtualSubmoduleList)
		}
	}
	return out
}

// dataItems lays a submodule's DataItems out in frame order (each after the one before, as PROFINET packs them).
func dataItems(doc *gsdml.Document, items []*gsdml.DataItem) ([]dataItem, error) {
	var out []dataItem
	off := 0
	for i, d := range items {
		size, err := gsdml.DataItemSize(d.DataType, d.Length)
		if err != nil {
			return nil, fmt.Errorf("data item %d (%s): %w", i, d.DataType, err)
		}
		it := dataItem{name: doc.Text(d.TextID), dataType: d.DataType, offset: off, size: size, wire: wireOfDataType(d.DataType, size)}
		if gsdml.ParseBool(d.UseAsBits, false) {
			for _, b := range d.BitDataItems {
				n, err := gsdml.ParseUint16(b.BitOffset)
				if err == nil {
					it.bits = append(it.bits, bitText{bit: int(n), text: doc.Text(b.TextID)})
				}
			}
		}
		out = append(out, it)
		off += size
	}
	return out, nil
}

// wireOfDataType is the wire type a PROFINET data type is read as: numbers as themselves, strings as text,
// everything else (octet strings, PROFIsafe trailers, structured types) as bytes.
func wireOfDataType(t string, size int) pb.WireType {
	switch t {
	case "Boolean":
		return pb.WireType_BOOL
	case "Integer8":
		return pb.WireType_INT8
	case "Integer16", "N2", "Integer16_S":
		return pb.WireType_INT16
	case "Integer32", "N4":
		return pb.WireType_INT32
	case "Integer64":
		return pb.WireType_INT64
	case "Unsigned8", "Unsigned8_S":
		return pb.WireType_UINT8
	case "Unsigned16", "Unsigned16_S", "V2", "X2":
		return pb.WireType_UINT16
	case "Unsigned32", "X4":
		return pb.WireType_UINT32
	case "Unsigned64":
		return pb.WireType_UINT64
	case "Float32":
		return pb.WireType_FLOAT32
	case "Float64":
		return pb.WireType_FLOAT64
	case "VisibleString", "61131_STRING", "UnicodeString8":
		return pb.WireType_STRING
	}
	return pb.WireType_BYTES
}

var errNoSubmodule = errors.New("no submodule is plugged there")

func (l *layout) sub(at slotSub) (*submod, error) {
	s, ok := l.subs[at]
	if !ok {
		return nil, fmt.Errorf("slot %d subslot %d: %w", at.slot, at.subslot, errNoSubmodule)
	}
	return s, nil
}

// dap is the subslot that answers for the device (its identification and diagnosis): the DAP's first.
func (l *layout) dap() slotSub {
	for _, at := range l.order {
		if at.slot == 0 {
			return at
		}
	}
	return slotSub{0, 1}
}
