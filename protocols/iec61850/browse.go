// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850-model/official"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// What browse walks, one level at a time: "" the server (its logical devices, files, identity and status), "LD" a
// logical device (its logical nodes, data sets, logs and setting groups), "LD/LN" a logical node's data objects,
// "LD/LN.DO" a data object's functional constraints (and its control), "LD/LN.DO[FC]" or deeper the attributes.
var (
	browseLD = regexp.MustCompile(`^` + nameRe + `$`)
	browseLN = regexp.MustCompile(`^(` + nameRe + `)/(` + nameRe + `)$`)
	browseDO = regexp.MustCompile(`^(` + nameRe + `)/(` + nameRe + `)\.(` + nameRe + `)$`)
)

// Browse walks the server's data model; a connection with an SCL file and no server answering walks the file's.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	return browse(ctx, c.cl, c.typeOf, req, send)
}

// BrowseModel walks the data model of the connection's SCL file, served in the gateway's own process, when the
// connection has one and browses from it (drv.ModelBrowser): no connection to the IED is needed.
func (Protocol) BrowseModel(ctx context.Context, configJSON string, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) (bool, error) {
	c, err := configOf(configJSON)
	if err != nil || strings.TrimSpace(c.SCL) == "" || c.BrowseFrom == "server" {
		return false, nil
	}
	doc, err := c.sclDoc()
	if err != nil {
		return true, err
	}
	o, err := doc.open(ctx)
	if err != nil {
		return true, err
	}
	defer o.close()
	types := map[string]*mms.TypeSpec{}
	typeOf := func(ctx context.Context, r iec.Ref) (*mms.TypeSpec, error) {
		if ts, ok := types[r.String()]; ok {
			return ts, nil
		}
		ts, err := o.cl.GetVariableType(ctx, r)
		if err == nil {
			types[r.String()] = ts
		}
		return ts, err
	}
	return true, browse(ctx, o.cl, typeOf, req, send)
}

// browser walks one client's model (a live server's or the SCL file's in-process one).
type browser struct {
	cl     *iec.Client
	typeOf func(context.Context, iec.Ref) (*mms.TypeSpec, error)
	ctx    context.Context
	send   func(*pb.BrowseNode) error
	limit  int
	sent   int
}

var errLimit = errors.New("the browse limit is reached")

func (b *browser) node(n *pb.BrowseNode) error {
	if b.limit > 0 && b.sent >= b.limit {
		return errLimit
	}
	b.sent++
	return b.send(n)
}

func browse(ctx context.Context, cl *iec.Client, typeOf func(context.Context, iec.Ref) (*mms.TypeSpec, error), req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	b := &browser{cl: cl, typeOf: typeOf, ctx: ctx, send: send, limit: int(req.GetLimit())}
	from := req.GetFrom()
	var err error
	switch {
	case from == "":
		err = b.server()
	case from == "directory:":
		err = b.files()
	case browseLD.MatchString(from):
		err = b.device(from)
	case strings.HasPrefix(from, "setting-group:"):
		err = b.settingGroup(strings.TrimPrefix(from, "setting-group:"))
	case browseLN.MatchString(from):
		m := browseLN.FindStringSubmatch(from)
		err = b.logicalNode(m[1], m[2])
	case browseDO.MatchString(from):
		m := browseDO.FindStringSubmatch(from)
		err = b.dataObject(iec.Ref{LD: m[1], LN: m[2], Path: []string{m[3]}})
	default:
		a, perr := parse(from)
		if perr != nil || a.kind != kindData {
			return fmt.Errorf("%q is not a logical device, logical node, data object or attribute to browse", from)
		}
		err = b.attributes(a.ref)
	}
	if errors.Is(err, errLimit) {
		return nil
	}
	return err
}

func (b *browser) server() error {
	lds, err := b.cl.ListLogicalDevices(b.ctx)
	if err != nil {
		return err
	}
	for _, ld := range lds {
		if err := b.node(&pb.BrowseNode{Address: ld.Name, Name: ld.Name, HasChildren: true, Description: "Logical device"}); err != nil {
			return err
		}
	}
	for _, n := range []*pb.BrowseNode{
		{Address: "directory:", Name: "Files", HasChildren: true, Readable: true, WireType: pb.WireType_JSON, Count: 1, Description: "The server's files, as a list"},
		{Address: "server:identity", Name: "Identity", Readable: true, WireType: pb.WireType_JSON, Count: 1, Description: "Vendor, model and revision"},
		{Address: "server:status", Name: "Status", Readable: true, WireType: pb.WireType_JSON, Count: 1, Description: "The server's logical and physical status"},
	} {
		if err := b.node(n); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) files() error {
	files, err := b.cl.ListFiles(b.ctx, "")
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := b.node(drv.Described(&pb.BrowseNode{Address: "file:" + f.Name, Name: f.Name, Parent: "directory:", Readable: true, WireType: pb.WireType_BYTES, Count: 1}, drv.Say("{bytes} bytes", "bytes", f.Size))); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) device(ld string) error {
	lns, err := b.cl.ListLogicalNodes(b.ctx, ld)
	if err != nil {
		return err
	}
	for _, ln := range lns {
		if err := b.node(&pb.BrowseNode{Address: ld + "/" + ln.Name, Name: ln.Name, Parent: ld, HasChildren: true, Description: lnText(ln.Name)}); err != nil {
			return err
		}
	}
	if names, err := b.cl.ListDataSets(b.ctx, ld); err == nil {
		for _, n := range names {
			ln, name, ok := strings.Cut(strings.ReplaceAll(n, ".", "$"), "$")
			if !ok {
				continue
			}
			if err := b.node(&pb.BrowseNode{Address: "dataset:" + ld + "/" + ln + "." + name, Name: "Data set " + name, Parent: ld, Readable: true, Writable: true,
				WireType: pb.WireType_JSON, Count: 1, Description: "Every member's value, read and written together"}); err != nil {
				return err
			}
		}
	}
	if names, err := b.cl.ListJournals(b.ctx, ld); err == nil {
		for _, n := range names {
			if err := b.node(&pb.BrowseNode{Address: "journal:" + ld + "/" + n, Name: "Log " + n, Parent: ld, Readable: true, WireType: pb.WireType_JSON, Count: 1,
				Description: "The log's newest entries"}); err != nil {
				return err
			}
		}
	}
	if _, err := b.cl.GetSettingGroupInfo(b.ctx, ld); err == nil {
		if err := b.node(&pb.BrowseNode{Address: "setting-group:" + ld, Name: "Setting groups", Parent: ld, HasChildren: true, Readable: true, WireType: pb.WireType_JSON, Count: 1,
			Description: "The setting group control block"}); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) settingGroup(ld string) error {
	for _, n := range []*pb.BrowseNode{
		{Address: "setting-group:" + ld + "/active", Name: "Active setting group", Readable: true, Writable: true, WireType: pb.WireType_UINT8, Count: 1, Description: "The group in use; written, the server switches to it"},
		{Address: "setting-group:" + ld + "/edit", Name: "Setting group in edit", Readable: true, Writable: true, WireType: pb.WireType_UINT8, Count: 1, Description: "The group whose values the SE points edit (0 releases it)"},
		{Address: "setting-group:" + ld + "/confirm", Name: "Confirm the edit", Writable: true, WireType: pb.WireType_BOOL, Count: 1, Description: "Written true, the edited values take effect"},
	} {
		n.Parent = "setting-group:" + ld
		if err := b.node(n); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) logicalNode(ld, ln string) error {
	dos, err := b.cl.ListDataObjects(b.ctx, ld, ln)
	if err != nil {
		return err
	}
	class := lnClass(ln)
	for _, do := range dos {
		if err := b.node(&pb.BrowseNode{Address: ld + "/" + ln + "." + do.Name, Name: do.Name, Parent: ld + "/" + ln, HasChildren: true, Description: doText(class, do.Name)}); err != nil {
			return err
		}
	}
	return nil
}

// fcNames: how each functional constraint reads to a person.
var fcNames = map[iec.FunctionalConstraint]string{
	iec.FCST: "Status", iec.FCMX: "Measured values", iec.FCSP: "Setpoints", iec.FCSV: "Substitution", iec.FCCF: "Configuration",
	iec.FCDC: "Description", iec.FCSG: "Setting group (active)", iec.FCSE: "Setting group (edit)", iec.FCSR: "Service response",
	iec.FCOR: "Operate received", iec.FCBL: "Blocking", iec.FCEX: "Extended definition", iec.FCUS: "Unicast SV control",
	iec.FCMS: "Multicast SV control", iec.FCRP: "Unbuffered reporting", iec.FCBR: "Buffered reporting", iec.FCLG: "Logging", iec.FCGO: "GOOSE control",
}

// dataObject lists a data object's functional constraints (each readable whole), and its control when it has one.
func (b *browser) dataObject(do iec.Ref) error {
	fcs, err := b.fcsOf(do)
	if err != nil {
		return err
	}
	parent := do.LD + "/" + do.LN + "." + do.Path[0]
	if slices.Contains(fcs, iec.FCCO) {
		ctl := iec.Ref{LD: do.LD, LN: do.LN, Path: []string{do.Path[0], "Oper", "ctlVal"}, FC: iec.FCCO}
		w := pb.WireType_BOOL
		if ts, err := b.typeOf(b.ctx, ctl); err == nil {
			w = wireOf(ts, "ctlVal")
		}
		said := drv.Say("Operated when written; reads its status")
		if m, err := b.cl.ReadCtlModel(b.ctx, iec.Ref{LD: do.LD, LN: do.LN, Path: do.Path}); err == nil {
			said = drv.Say("Operated when written ({model}); reads its status", "model", m.String())
		}
		if err := b.node(drv.Described(&pb.BrowseNode{Address: parent + "[CO]", Name: do.Path[0] + " control", Parent: parent, Readable: true, Writable: true,
			WireType: w, Count: 1}, said)); err != nil {
			return err
		}
	}
	for _, fc := range fcs {
		if fc == iec.FCCO {
			continue
		}
		r := do
		r.FC = fc
		// A folder of typed attributes, opened to pick stVal, q, t…; the group as one JSON value is still an address to type.
		if err := b.node(drv.Described(&pb.BrowseNode{Address: r.String(), Name: string(fc) + " " + fcNames[fc], Parent: parent, HasChildren: true}, drv.Say("The data object's {fc} attributes", "fc", string(fc)))); err != nil {
			return err
		}
	}
	return nil
}

// fcsOf: the functional constraints a data object has on the server.
func (b *browser) fcsOf(do iec.Ref) ([]iec.FunctionalConstraint, error) {
	tree, err := b.cl.TreeWithOptions(b.ctx, iec.TreeOptions{LDFilter: do.LD, MaxDepth: 3, IncludeFCs: true})
	if err != nil {
		return nil, err
	}
	for _, ld := range tree.Children {
		for _, ln := range ld.Children {
			if ln.Name != do.LN {
				continue
			}
			for _, d := range ln.Children {
				if d.Name == do.Path[0] {
					fcs := slices.Clone(d.FCs)
					slices.Sort(fcs)
					return fcs, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("%s has no data object %s", do.LD+"/"+do.LN, do.Path[0])
}

// attributes lists the members of a data object's constraint or of a structured attribute.
func (b *browser) attributes(ref iec.Ref) error {
	ts, err := b.typeOf(b.ctx, ref)
	if err != nil {
		return err
	}
	if ts.Type != mms.ValueTypeStructure {
		return nil
	}
	for _, e := range ts.Elements {
		child, err := ref.Child(e.Name)
		if err != nil {
			continue
		}
		et := e.Type
		structured := et.Type == mms.ValueTypeStructure
		n := &pb.BrowseNode{Address: child.String(), Name: e.Name, Parent: ref.String(), HasChildren: structured, Readable: true,
			Writable: writableFC(ref.FC), WireType: wireOf(&et, e.Name), Count: 1, Description: daText(e.Name)}
		if e.Name == "stVal" && et.Type == mms.ValueTypeBitString && et.Size == 2 || et.Size == -2 && e.Name == "stVal" {
			n.ValueTexts = dbposTexts
		} else if et.Type == mms.ValueTypeInteger && len(child.Path) == 2 {
			n.ValueTexts = enumOf(lnClass(ref.LN), child.Path[0], e.Name)
		}
		if err := b.node(n); err != nil {
			return err
		}
	}
	return nil
}

// writableFC: attributes of these constraints are written (the server still decides).
func writableFC(fc iec.FunctionalConstraint) bool {
	switch fc {
	case iec.FCSP, iec.FCSV, iec.FCCF, iec.FCDC, iec.FCBL, iec.FCSE, iec.FCRP, iec.FCBR, iec.FCLG, iec.FCGO, iec.FCMS, iec.FCUS:
		return true
	}
	return false
}

// wireOf: the wire type an attribute of this MMS type reads as.
func wireOf(ts *mms.TypeSpec, name string) pb.WireType {
	if ts == nil {
		return pb.WireType_JSON
	}
	switch ts.Type {
	case mms.ValueTypeBoolean:
		return pb.WireType_BOOL
	case mms.ValueTypeInteger:
		switch ts.Size {
		case 8:
			return pb.WireType_INT8
		case 16:
			return pb.WireType_INT16
		case 64:
			return pb.WireType_INT64
		}
		return pb.WireType_INT32
	case mms.ValueTypeUnsigned:
		switch ts.Size {
		case 8:
			return pb.WireType_UINT8
		case 16:
			return pb.WireType_UINT16
		}
		return pb.WireType_UINT32
	case mms.ValueTypeFloat, mms.ValueTypeReal:
		if ts.FormatWidth == 64 {
			return pb.WireType_FLOAT64
		}
		return pb.WireType_FLOAT32
	case mms.ValueTypeBitString:
		n := max(ts.Size, -ts.Size)
		switch {
		case name == "q" && n >= 13:
			return pb.WireType_JSON
		case n <= 8:
			return pb.WireType_UINT8
		case n <= 16:
			return pb.WireType_UINT16
		case n <= 32:
			return pb.WireType_UINT32
		case n <= 64:
			return pb.WireType_UINT64
		}
		return pb.WireType_STRING
	case mms.ValueTypeVisibleString, mms.ValueTypeMmsString, mms.ValueTypeObjectIdentifier:
		return pb.WireType_STRING
	case mms.ValueTypeOctetString:
		return pb.WireType_BYTES
	case mms.ValueTypeUTCTime, mms.ValueTypeBinaryTime, mms.ValueTypeGeneralizedTime:
		return pb.WireType_DATETIME
	case mms.ValueTypeBCD:
		return pb.WireType_INT64
	}
	return pb.WireType_JSON
}

// The double-point status in words (Dbpos).
var dbposTexts = &pb.ValueTexts{Mode: "value", Entries: []*pb.ValueText{
	{Value: "0", Text: "Intermediate"}, {Value: "1", Text: "Off"}, {Value: "2", Text: "On"}, {Value: "3", Text: "Bad state"},
}}

// ---- the IEC 61850 information model (go-iec61850-model): titles and enumerations for browse ----------------------

// The model's texts browse shows, taken once from the documented catalog (which is then let go: it holds some
// 20 MiB, the texts a few hundred KiB).
type doInfo struct{ title, cdc, enum string }

var (
	modelOnce sync.Once
	lnTitles  map[string]string
	doTitles  map[string]map[string]doInfo
	enumTexts map[string]*pb.ValueTexts
)

func loadModel() {
	modelOnce.Do(func() {
		// The public texts read afresh, so no cache of the catalog outlives this.
		docs, err := official.PublicDocs()
		if err != nil {
			return
		}
		p, err := official.OpenWithDocs("default", docs)
		if err != nil {
			return
		}
		lnTitles, doTitles, enumTexts = map[string]string{}, map[string]map[string]doInfo{}, map[string]*pb.ValueTexts{}
		for _, ln := range p.ListLogicalNodes() {
			lnTitles[ln.Name] = ln.Doc.Text()
			dos, err := p.DataObjects(ln.Name)
			if err != nil {
				continue
			}
			m := map[string]doInfo{}
			for _, d := range dos {
				if d.DataObject != nil {
					m[d.Name] = doInfo{title: d.Doc.Text(), cdc: d.Type, enum: d.UnderlyingType}
				}
			}
			doTitles[ln.Name] = m
		}
		for _, e := range p.ListEnumerations() {
			vt := &pb.ValueTexts{Mode: "value"}
			for _, l := range e.Literals {
				text := l.Doc.Text()
				if text == "" {
					text = l.Name
				}
				vt.Entries = append(vt.Entries, &pb.ValueText{Value: fmt.Sprint(l.Value), Text: text})
			}
			if len(vt.Entries) > 0 {
				enumTexts[e.Name] = vt
			}
		}
		runtime.GC()
		debug.FreeOSMemory()
	})
}

var lnInst = regexp.MustCompile(`^(.*?)([A-Z][A-Z0-9]{3})(\d*)$`)

// lnClass: a logical node's class (the four letters before its instance number: XCBR of Q0XCBR1).
func lnClass(ln string) string {
	if ln == "LLN0" {
		return "LLN0"
	}
	if m := lnInst.FindStringSubmatch(ln); m != nil {
		return m[2]
	}
	return ""
}

func lnText(ln string) string {
	loadModel()
	return lnTitles[lnClass(ln)]
}

func doText(class, do string) string {
	loadModel()
	d, ok := doTitles[class][strings.TrimRight(do, "0123456789")]
	if !ok {
		return ""
	}
	if d.cdc == "" {
		return d.title
	}
	return strings.TrimSpace(d.title + " (" + d.cdc + ")")
}

// daText: the common data attributes in words.
func daText(name string) string {
	return map[string]string{
		"stVal": "Status value", "q": "Quality", "t": "Time stamp", "mag": "Magnitude", "cVal": "Complex value", "instMag": "Instantaneous magnitude",
		"ctlModel": "Control model", "ctlVal": "Control value", "setVal": "Setting value", "setMag": "Setting magnitude", "actVal": "Binary counter value",
		"units": "Units", "d": "Description", "f": "Floating point value", "i": "Integer value", "range": "Range", "mxVal": "Measured value",
		"stSeld": "Selected", "origin": "Originator", "ctlNum": "Control sequence number", "sboTimeout": "Select timeout", "operTimeout": "Operate timeout",
	}[name]
}

// enumOf: an enumerated status's values in words, from the data object's enumeration in the information model.
func enumOf(class, do, da string) *pb.ValueTexts {
	if class == "" || (da != "stVal" && da != "ctlVal" && da != "setVal") {
		return nil
	}
	loadModel()
	d, ok := doTitles[class][strings.TrimRight(do, "0123456789")]
	if !ok || d.enum == "" {
		return nil
	}
	return enumTexts[d.enum]
}
