// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"errors"
	"fmt"
	"strings"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850/scl"
)

// sclMaxBytes is the largest SCL file the server takes.
const sclMaxBytes = 64 << 20

// leaf is one data attribute the server keeps from a tag: its store key and basic type.
type leaf struct {
	key   string
	bType string
}

// binding is a point as the model serves it: its data object, the attribute that carries the tag's value (with its
// quality and time when the object has them), and, for a control, how it is operated; for a setting in a setting
// group, its edit attribute too.
type binding struct {
	Point
	ldName  string // the logical device's MMS domain
	doRef   string // LN.DO, as RegisterControl takes it
	value   leaf
	q, t    *leaf
	control bool
	ctlType string // the basic type of Oper.ctlVal (BOOLEAN, INT32, FLOAT32 of an AnalogueValue)
	ctl     iec.CtlModel
	sg      bool   // a setting of a setting group: value is its FC=SG attribute
	seKey   string // its FC=SE attribute
}

// model is a parsed SCL file with the IED and access point the gateway serves.
type model struct {
	text string
	doc  *scl.SCL
	ied  *scl.IED
	ap   string
	lds  map[string]string // logical device instance → MMS domain
}

func parseModel(text, iedName, apName string) (*model, error) {
	res, err := scl.ParseBytes([]byte(text), scl.ParseOptions{MaxBytes: sclMaxBytes, AssumeSCLNamespace: true, MaxDiagnostics: 64})
	if err != nil {
		return nil, fmt.Errorf("the SCL file: %w", err)
	}
	if res.Document == nil {
		return nil, errors.New("the SCL file holds no document")
	}
	doc := res.Document
	var ied *scl.IED
	for i := range doc.IEDs {
		if iedName == "" || doc.IEDs[i].Name == iedName {
			if ied != nil {
				return nil, errors.New("the SCL file has several IEDs: pick the one the gateway is")
			}
			ied = &doc.IEDs[i]
		}
	}
	if ied == nil {
		return nil, fmt.Errorf("the SCL file has no IED %q", iedName)
	}
	m := &model{text: text, doc: doc, ied: ied, lds: map[string]string{}}
	for _, ap := range ied.AccessPoints {
		if ap.Server == nil || (apName != "" && ap.Name != apName) {
			continue
		}
		m.ap = ap.Name
		for _, ld := range ap.Server.LDevices {
			name := ld.LdName
			if name == "" {
				name = ied.Name + ld.Inst
			}
			m.lds[ld.Inst] = name
		}
		break
	}
	if m.ap == "" {
		return nil, fmt.Errorf("the IED %s has no access point %q with a server", ied.Name, apName)
	}
	return m, nil
}

// findLN is a logical node of a logical device of the served access point.
func (m *model) findLN(ldInst, ln string) (*scl.LN, error) {
	for _, ap := range m.ied.AccessPoints {
		if ap.Name != m.ap || ap.Server == nil {
			continue
		}
		for i := range ap.Server.LDevices {
			ld := &ap.Server.LDevices[i]
			if ld.Inst != ldInst {
				continue
			}
			if ln == "LLN0" && ld.LN0 != nil {
				return ld.LN0, nil
			}
			for j := range ld.LNs {
				n := &ld.LNs[j]
				if n.Prefix+n.LNClass+n.Inst == ln {
					return n, nil
				}
			}
			return nil, fmt.Errorf("%s has no logical node %s", ldInst, ln)
		}
	}
	return nil, fmt.Errorf("the IED has no logical device %s", ldInst)
}

// daOf is the attribute name.path of a data object type with its FC, its basic type ("" when absent).
func (m *model) daOf(dot *scl.DOType, fc string, path ...string) string {
	for _, da := range dot.DAs {
		if da.Name != path[0] || da.FC != fc {
			continue
		}
		bType, typ := da.BType, da.Type
		for _, p := range path[1:] {
			dat := m.doc.FindDAType(typ)
			if dat == nil {
				return ""
			}
			found := false
			for _, bda := range dat.BDAs {
				if bda.Name == p {
					bType, typ, found = bda.BType, bda.Type, true
					break
				}
			}
			if !found {
				return ""
			}
		}
		return bType
	}
	return ""
}

// valueAttrs are where a data object keeps its value, in the order looked for: a status, a measurement, a
// controllable analogue's, a counter, a setting.
var valueAttrs = []struct {
	fc   string
	path []string
}{
	{"ST", []string{"stVal"}}, {"MX", []string{"mag", "f"}}, {"MX", []string{"mag", "i"}}, {"MX", []string{"mxVal", "f"}},
	{"MX", []string{"mxVal", "i"}}, {"ST", []string{"actVal"}}, {"MX", []string{"instMag", "f"}}, {"MX", []string{"instMag", "i"}},
	{"MX", []string{"cVal", "mag", "f"}}, {"SG", []string{"setVal"}}, {"SG", []string{"setMag", "f"}}, {"SG", []string{"setMag", "i"}},
	{"SP", []string{"setVal"}}, {"SP", []string{"setMag", "f"}}, {"SP", []string{"setMag", "i"}},
}

// bind finds a point's data object in the model and the attributes that carry it.
func (m *model) bind(p Point) (binding, error) {
	b := binding{Point: p}
	domain, ok := m.lds[p.LD]
	if !ok {
		return b, fmt.Errorf("%s: the IED has no logical device %s", p.Path, p.LD)
	}
	ln, err := m.findLN(p.LD, p.LN)
	if err != nil {
		return b, fmt.Errorf("%s: %w", p.Path, err)
	}
	lnt := m.doc.FindLNodeType(ln.LNType)
	if lnt == nil {
		return b, fmt.Errorf("%s: the type %s of %s is not in the file", p.Path, ln.LNType, p.LN)
	}
	var dot *scl.DOType
	for _, do := range lnt.DOs {
		if do.Name == p.DO {
			dot = m.doc.FindDOType(do.Type)
		}
	}
	if dot == nil {
		return b, fmt.Errorf("%s: %s has no data object %s", p.Path, p.LN, p.DO)
	}
	b.ldName, b.doRef = domain, p.LN+"."+p.DO
	key := func(fc string, path []string) string {
		return domain + "/" + p.LN + "$" + fc + "$" + p.DO + "$" + strings.Join(path, "$")
	}
	for _, v := range valueAttrs {
		if bt := m.daOf(dot, v.fc, v.path...); bt != "" {
			b.value = leaf{key: key(v.fc, v.path), bType: bt}
			fc := v.fc
			if fc == "SG" {
				b.sg = true
				b.seKey = key("SE", v.path)
			}
			if fc == "ST" || fc == "MX" {
				if bt := m.daOf(dot, fc, "q"); bt != "" {
					b.q = &leaf{key: key(fc, []string{"q"}), bType: bt}
				}
				if bt := m.daOf(dot, fc, "t"); bt != "" {
					b.t = &leaf{key: key(fc, []string{"t"}), bType: bt}
				}
			}
			break
		}
	}
	if b.value.key == "" {
		return b, fmt.Errorf("%s: %s.%s (%s) has no value attribute the gateway carries (stVal, mag, mxVal, actVal, setVal, setMag)", p.Path, p.LN, p.DO, dot.CDC)
	}
	if ct := m.daOf(dot, "CO", "Oper", "ctlVal"); ct != "" {
		b.control = true
		b.ctlType = ct
		if ct == "Struct" {
			b.ctlType = m.daOf(dot, "CO", "Oper", "ctlVal", "f")
			if b.ctlType == "" {
				b.ctlType = m.daOf(dot, "CO", "Oper", "ctlVal", "i")
			}
		}
		b.ctl = m.ctlModel(ln, dot, p)
	}
	return b, nil
}

// ctlModel is a control's model: the row's in a model made from the map, else the file's CF ctlModel value (the
// instance's, else the type's), direct with normal security when it has none.
func (m *model) ctlModel(ln *scl.LN, dot *scl.DOType, p Point) iec.CtlModel {
	name := ctlModelNames[p.CtlModel]
	if name == "" {
		for _, doi := range ln.DOIs {
			if doi.Name != p.DO {
				continue
			}
			for _, dai := range doi.DAIs {
				if dai.Name == "ctlModel" {
					name = daiValue(dai)
				}
			}
		}
	}
	if name == "" {
		for _, da := range dot.DAs {
			if da.Name == "ctlModel" && len(da.Vals) > 0 {
				name = da.Vals[0].Value
			}
		}
	}
	switch name {
	case "status-only", "0":
		return iec.CtlModelStatusOnly
	case "sbo-with-normal-security", "2":
		return iec.CtlModelSBONormal
	case "direct-with-enhanced-security", "3":
		return iec.CtlModelDirectEnhanced
	case "sbo-with-enhanced-security", "4":
		return iec.CtlModelSBOEnhanced
	}
	return iec.CtlModelDirectNormal
}

func daiValue(dai scl.DAI) string {
	if len(dai.Vals) > 0 {
		return dai.Vals[0].Value
	}
	return dai.Val
}
