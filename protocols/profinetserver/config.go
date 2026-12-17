// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package profinetserver is the gateway as a PROFINET IO device (modbee-drivers --server profinet), on go-profinet:
// each mapped tag is a submodule of its own (slot.subslot), an input the IO controller reads (the tag's quality its
// IOPS) or an output it writes (through gateway-core's one write path). The device and its GSDML file are built from
// the map, so a controller imports the file the gateway serves.
package profinetserver

import (
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"

	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/pnio"
)

// Config is what core serves the process (/api/v1/profinet-server/internal/config).
type Config struct {
	Version     int     `json:"version"`
	StationName string  `json:"stationName"`
	VendorID    uint16  `json:"vendorId"`
	DeviceID    uint16  `json:"deviceId"`
	Points      []Point `json:"points"`
	// Product is what the device is (nil: the ModBee gateway).
	Product *Product `json:"product,omitempty"`
}

// Point is one mapped tag: its submodule (slot.subslot), whether the controller reads it (input) or writes it
// (output), and the PROFINET data type it is carried as.
type Point struct {
	TagID     string `json:"tagId"`
	Path      string `json:"path"`
	DataType  string `json:"dataType"`
	Slot      uint16 `json:"slot"`
	Subslot   uint16 `json:"subslot"`
	Direction string `json:"direction"` // input, output
	PNType    string `json:"pnType"`
}

// The PROFINET data types a tag is carried as, with their sizes.
var pnSizes = map[string]int{
	"Boolean": 1, "Unsigned8": 1, "Integer8": 1, "Unsigned16": 2, "Integer16": 2, "Unsigned32": 4, "Integer32": 4,
	"Unsigned64": 8, "Integer64": 8, "Float32": 4, "Float64": 8,
}

const (
	maxSlot        = 0x7FFF
	maxFrameOctets = 1440 // the IO data of one frame (inputs, or outputs), with their status octets
)

func (c Config) check() error {
	if err := dcp.ValidateStationName(c.StationName); err != nil {
		return fmt.Errorf("station name %q: %w", c.StationName, err)
	}
	seen := map[[2]uint16]string{}
	dir := map[uint16]string{}
	in, out := 0, 0
	for _, p := range c.Points {
		if p.Slot < 1 || p.Slot > maxSlot || p.Subslot < 1 || p.Subslot > 0x7FFF {
			return fmt.Errorf("%s: slot %d subslot %d: a slot is 1-32767, a subslot 1-32767", p.Path, p.Slot, p.Subslot)
		}
		n, ok := pnSizes[p.PNType]
		if !ok {
			return fmt.Errorf("%s: %q is not a PROFINET data type the server carries", p.Path, p.PNType)
		}
		if p.Direction != "input" && p.Direction != "output" {
			return fmt.Errorf("%s: direction %q is not input or output", p.Path, p.Direction)
		}
		k := [2]uint16{p.Slot, p.Subslot}
		if other, ok := seen[k]; ok {
			return fmt.Errorf("%s and %s are both in slot %d subslot %d", other, p.Path, p.Slot, p.Subslot)
		}
		seen[k] = p.Path
		if d, ok := dir[p.Slot]; ok && d != p.Direction {
			return fmt.Errorf("slot %d holds inputs and outputs: a slot is one or the other", p.Slot)
		}
		dir[p.Slot] = p.Direction
		// Each submodule's data is followed by its status octet in the frame (and the other way's status octet).
		if p.Direction == "input" {
			in += n + 1
			out++
		} else {
			out += n + 1
			in++
		}
	}
	if in > maxFrameOctets || out > maxFrameOctets {
		return fmt.Errorf("the map's inputs (%d octets) or outputs (%d) pass the %d octets of one frame", in, out, maxFrameOctets)
	}
	return nil
}

func ident(parts ...string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.Join(parts, "|")))
	// Clear of the DAP's 0x00000001 and its interface and ports (0x00008000…).
	return h.Sum32() | 0x10000000
}

// Product is what the device is, as its identity and its GSDML file name it.
type Product struct {
	Name       string `json:"name"`       // ModBee Gateway: the type of station, the DAP's name
	Family     string `json:"family"`     // Gateways
	OrderID    string `json:"orderId"`    // MODBEE-GATEWAY
	MainFamily string `json:"mainFamily"` // the GSDML's main family: Gateway
}

// product is the config's product, the gateway's when it names none.
func (c Config) product() Product {
	p := Product{Name: "ModBee Gateway", Family: "Gateways", OrderID: "MODBEE-GATEWAY", MainFamily: "Gateway"}
	if c.Product != nil {
		if c.Product.Name != "" {
			p.Name = c.Product.Name
		}
		if c.Product.Family != "" {
			p.Family = c.Product.Family
		}
		if c.Product.OrderID != "" {
			p.OrderID = c.Product.OrderID
		}
		if c.Product.MainFamily != "" {
			p.MainFamily = c.Product.MainFamily
		}
	}
	return p
}

// modelOf is the IO device the map describes: the DAP, and in each slot a module whose submodules are the slot's
// points. Ident numbers follow the shape (direction and types), so a controller notices a changed map.
func modelOf(c Config, software pnio.SoftwareRevision, serial string) *model.Device {
	bySlot := map[uint16][]Point{}
	for _, p := range c.Points {
		bySlot[p.Slot] = append(bySlot[p.Slot], p)
	}
	slots := make([]uint16, 0, len(bySlot))
	for s := range bySlot {
		slots = append(slots, s)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	m := &model.Device{
		Identity: model.Identity{VendorID: c.VendorID, DeviceID: c.DeviceID, VendorName: "ModBee", TypeOfStation: c.product().Name,
			Family: c.product().Family, OrderID: c.product().OrderID, SerialNumber: serial, HardwareRevision: 1, SoftwareRevision: software},
		Capabilities: model.Capabilities{MaxARs: 2, MinDeviceInterval: 32, ConformanceClass: "A", Ports: 1, LLDP: true},
		DAP:          model.StandardDAP(c.product().Name, 0x00000001, 1),
	}
	for _, s := range slots {
		ps := bySlot[s]
		sort.Slice(ps, func(i, j int) bool { return ps[i].Subslot < ps[j].Subslot })
		shape := []string{ps[0].Direction}
		mod := model.Module{}
		for _, p := range ps {
			shape = append(shape, fmt.Sprintf("%d:%s", p.Subslot, p.PNType))
			sub := model.Submodule{Name: p.Path, IdentNumber: ident(p.Direction, p.PNType), Subslot: p.Subslot}
			if p.Direction == "input" {
				sub.InputLen = uint16(pnSizes[p.PNType])
			} else {
				sub.OutputLen = uint16(pnSizes[p.PNType])
			}
			mod.Submodules = append(mod.Submodules, sub)
		}
		mod.IdentNumber = ident(shape...)
		mod.Name = fmt.Sprintf("Slot %d: %d inputs", s, len(ps))
		if ps[0].Direction == "output" {
			mod.Name = fmt.Sprintf("Slot %d: %d outputs", s, len(ps))
		}
		m.Slots = append(m.Slots, model.Slot{Number: s, Module: mod})
	}
	return m
}

var errNoValue = errors.New("no value")
