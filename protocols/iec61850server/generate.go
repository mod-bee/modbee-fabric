// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"fmt"
	"html"
	"sort"
	"strconv"
	"strings"
)

// cdc is a common data class a map row may name: whether it is a control or a setting, and its data object type in
// the generated SCL (Edition 2, IEC 61850-7-3) with its value attribute.
type cdc struct {
	control bool
	setting bool
	das     string // the DA elements: {SFC} is the FC of a setting (SP, or SG and SE in a setting group), {QFC} the FC of q and t, {OPER} the Oper type
	qfc     string // the FC of the value's q and t
	oper    string // a control's Oper DAType
}

const (
	daQT = `<DA name="q" bType="Quality" fc="{QFC}" qchg="true"/><DA name="t" bType="Timestamp" fc="{QFC}"/>`
	daD  = `<DA name="d" bType="VisString255" fc="DC"/>`
	daCO = `<DA name="stSeld" bType="BOOLEAN" fc="ST" dchg="true"/>` +
		`<DA name="SBO" bType="VisString129" fc="CO"/><DA name="SBOw" bType="Struct" type="{OPER}" fc="CO"/>` +
		`<DA name="Oper" bType="Struct" type="{OPER}" fc="CO"/><DA name="Cancel" bType="Struct" type="{OPER}Cancel" fc="CO"/>` +
		`<DA name="ctlModel" bType="Enum" type="CtlModels" fc="CF"/><DA name="sboTimeout" bType="INT32U" fc="CF"/>` +
		`<DA name="operTimeout" bType="INT32U" fc="CF"/>`
)

var cdcs = map[string]cdc{
	"SPS": {das: `<DA name="stVal" bType="BOOLEAN" fc="ST" dchg="true"/>` + daQT + daD},
	"DPS": {das: `<DA name="stVal" bType="Dbpos" fc="ST" dchg="true"/>` + daQT + daD},
	"INS": {das: `<DA name="stVal" bType="INT32" fc="ST" dchg="true"/>` + daQT + daD},
	"BCR": {das: `<DA name="actVal" bType="INT64" fc="ST" dchg="true" dupd="true"/>` + daQT + daD},
	"MV":  {qfc: "MX", das: `<DA name="mag" bType="Struct" type="AnalogueValue" fc="MX" dchg="true" dupd="true"/>` + daQT + daD},
	"SPC": {control: true, oper: "OperBOOLEAN", das: `<DA name="stVal" bType="BOOLEAN" fc="ST" dchg="true"/>` + daQT + daCO + daD},
	"DPC": {control: true, oper: "OperBOOLEAN", das: `<DA name="stVal" bType="Dbpos" fc="ST" dchg="true"/>` + daQT + daCO + daD},
	"INC": {control: true, oper: "OperINT32", das: `<DA name="stVal" bType="INT32" fc="ST" dchg="true"/>` + daQT + daCO + daD},
	"APC": {control: true, qfc: "MX", oper: "OperAnalogue", das: `<DA name="mxVal" bType="Struct" type="AnalogueValue" fc="MX" dchg="true"/>` + daQT + daCO + daD},
	"SPG": {setting: true, das: `<DA name="setVal" bType="BOOLEAN" fc="{SFC}" dchg="true"/>` + daD},
	"ING": {setting: true, das: `<DA name="setVal" bType="INT32" fc="{SFC}" dchg="true"/>` + daD},
	"ASG": {setting: true, das: `<DA name="setMag" bType="Struct" type="AnalogueValue" fc="{SFC}" dchg="true"/>` + daD},
}

// CDCNames are the common data classes a map row may name, sorted.
func CDCNames() []string {
	out := make([]string, 0, len(cdcs))
	for k := range cdcs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var ctlModelNames = map[string]string{
	"direct-normal": "direct-with-normal-security", "sbo-normal": "sbo-with-normal-security",
	"direct-enhanced": "direct-with-enhanced-security", "sbo-enhanced": "sbo-with-enhanced-security",
}

// templates are the types every generated model holds besides its data objects'.
const templates = `
    <DOType id="MB_INC_Mod" cdc="INC"><DA name="stVal" bType="INT32" fc="ST" dchg="true"/><DA name="q" bType="Quality" fc="ST" qchg="true"/><DA name="t" bType="Timestamp" fc="ST"/><DA name="ctlModel" bType="Enum" type="CtlModels" fc="CF"/><DA name="d" bType="VisString255" fc="DC"/></DOType>
    <DOType id="MB_INS0" cdc="INS"><DA name="stVal" bType="INT32" fc="ST" dchg="true"/><DA name="q" bType="Quality" fc="ST" qchg="true"/><DA name="t" bType="Timestamp" fc="ST"/></DOType>
    <DOType id="MB_SPS0" cdc="SPS"><DA name="stVal" bType="BOOLEAN" fc="ST" dchg="true"/><DA name="q" bType="Quality" fc="ST" qchg="true"/><DA name="t" bType="Timestamp" fc="ST"/></DOType>
    <DOType id="MB_LPL" cdc="LPL"><DA name="vendor" bType="VisString255" fc="DC"/><DA name="swRev" bType="VisString255" fc="DC"/><DA name="d" bType="VisString255" fc="DC"/><DA name="configRev" bType="VisString255" fc="DC"/><DA name="ldNs" bType="VisString255" fc="EX"/></DOType>
    <DOType id="MB_DPL" cdc="DPL"><DA name="vendor" bType="VisString255" fc="DC"/><DA name="swRev" bType="VisString255" fc="DC"/><DA name="model" bType="VisString255" fc="DC"/></DOType>
    <DAType id="AnalogueValue"><BDA name="f" bType="FLOAT32"/></DAType>
    <DAType id="Originator"><BDA name="orCat" bType="Enum" type="OrCat"/><BDA name="orIdent" bType="Octet64"/></DAType>
    <DAType id="OperBOOLEAN"><BDA name="ctlVal" bType="BOOLEAN"/><BDA name="operTm" bType="Timestamp"/><BDA name="origin" bType="Struct" type="Originator"/><BDA name="ctlNum" bType="INT8U"/><BDA name="T" bType="Timestamp"/><BDA name="Test" bType="BOOLEAN"/><BDA name="Check" bType="Check"/></DAType>
    <DAType id="OperBOOLEANCancel"><BDA name="ctlVal" bType="BOOLEAN"/><BDA name="operTm" bType="Timestamp"/><BDA name="origin" bType="Struct" type="Originator"/><BDA name="ctlNum" bType="INT8U"/><BDA name="T" bType="Timestamp"/><BDA name="Test" bType="BOOLEAN"/></DAType>
    <DAType id="OperINT32"><BDA name="ctlVal" bType="INT32"/><BDA name="operTm" bType="Timestamp"/><BDA name="origin" bType="Struct" type="Originator"/><BDA name="ctlNum" bType="INT8U"/><BDA name="T" bType="Timestamp"/><BDA name="Test" bType="BOOLEAN"/><BDA name="Check" bType="Check"/></DAType>
    <DAType id="OperINT32Cancel"><BDA name="ctlVal" bType="INT32"/><BDA name="operTm" bType="Timestamp"/><BDA name="origin" bType="Struct" type="Originator"/><BDA name="ctlNum" bType="INT8U"/><BDA name="T" bType="Timestamp"/><BDA name="Test" bType="BOOLEAN"/></DAType>
    <DAType id="OperAnalogue"><BDA name="ctlVal" bType="Struct" type="AnalogueValue"/><BDA name="operTm" bType="Timestamp"/><BDA name="origin" bType="Struct" type="Originator"/><BDA name="ctlNum" bType="INT8U"/><BDA name="T" bType="Timestamp"/><BDA name="Test" bType="BOOLEAN"/><BDA name="Check" bType="Check"/></DAType>
    <DAType id="OperAnalogueCancel"><BDA name="ctlVal" bType="Struct" type="AnalogueValue"/><BDA name="operTm" bType="Timestamp"/><BDA name="origin" bType="Struct" type="Originator"/><BDA name="ctlNum" bType="INT8U"/><BDA name="T" bType="Timestamp"/><BDA name="Test" bType="BOOLEAN"/></DAType>
    <EnumType id="CtlModels"><EnumVal ord="0">status-only</EnumVal><EnumVal ord="1">direct-with-normal-security</EnumVal><EnumVal ord="2">sbo-with-normal-security</EnumVal><EnumVal ord="3">direct-with-enhanced-security</EnumVal><EnumVal ord="4">sbo-with-enhanced-security</EnumVal></EnumType>
    <EnumType id="OrCat"><EnumVal ord="0">not-supported</EnumVal><EnumVal ord="1">bay-control</EnumVal><EnumVal ord="2">station-control</EnumVal><EnumVal ord="3">remote-control</EnumVal><EnumVal ord="4">automatic-bay</EnumVal><EnumVal ord="5">automatic-station</EnumVal><EnumVal ord="6">automatic-remote</EnumVal><EnumVal ord="7">maintenance</EnumVal><EnumVal ord="8">process</EnumVal></EnumType>
`

func attr(s string) string { return html.EscapeString(s) }

// macDashes writes a MAC address as SCL does (01-0C-CD-01-00-01).
func macDashes(s string) string { return strings.ToUpper(strings.ReplaceAll(s, ":", "-")) }

// memberFCDA is the FCDA of a data set member ("LN.DO" or "LN.DO.DA…") of the logical device ld: the DA's FC is the
// FC the point's class holds it in.
func memberFCDA(ld string, m string, byRef map[string]Point, groups bool) (string, error) {
	parts := strings.Split(m, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("the member %q is LN.DO or LN.DO.DA", m)
	}
	ln, do, da := parts[0], parts[1], strings.Join(parts[2:], ".")
	prefix, class, inst, ok := SplitLN(ln)
	if !ok {
		return "", fmt.Errorf("the member %q: %q is not a logical node", m, ln)
	}
	fc := ""
	if ln == "LLN0" && (do == "Mod" || do == "Beh" || do == "Health") {
		fc = "ST"
	} else {
		p, found := byRef[ld+"/"+ln+"."+do]
		if !found {
			return "", fmt.Errorf("the member %q is no point of %s", m, ld)
		}
		fc = fcOfMember(p.CDC, da, groups)
	}
	da = attr(da)
	if da != "" {
		da = ` daName="` + da + `"`
	}
	return fmt.Sprintf(`<FCDA ldInst="%s" prefix="%s" lnClass="%s" lnInst="%s" doName="%s"%s fc="%s"/>`, attr(ld), attr(prefix), class, inst, attr(do), da, fc), nil
}

// fcOfMember is the FC a class holds a member's attribute in (its value's FC for the whole object).
func fcOfMember(c, da string, groups bool) string {
	switch {
	case da == "d":
		return "DC"
	case c == "MV" || (c == "APC" && (da == "" || strings.HasPrefix(da, "mxVal") || da == "q" || da == "t")):
		return "MX"
	case cdcs[c].setting && groups:
		return "SG"
	case cdcs[c].setting:
		return "SP"
	}
	return "ST"
}

// SCL is the SCL file of the model a config serves: the file loaded (source "file") or the one made from the map, as
// the server serves it (its MMS file <IED>.cid); swRev is the software revision the made file names.
func SCL(c Config, swRev string) (string, error) {
	if err := c.check(); err != nil {
		return "", err
	}
	if c.Source == "map" {
		return generate(c, swRev)
	}
	return c.SCL, nil
}

// generate is the SCL (an ICD of IEC 61850-6 Edition 2) of a model made from the map: its logical devices with LLN0
// (Mod, Beh, Health, NamPlt), LPHD1 (the gateway as a proxy) and the points' logical nodes, the data sets with their
// report, log, GOOSE and Sampled Values control blocks, setting groups, and the GOOSE and SV addresses.
func generate(c Config, swRev string) (string, error) {
	var b strings.Builder
	byRef := map[string]Point{}
	lns := map[string]map[string][]Point{} // ld → ln → points
	for _, p := range c.Points {
		key := p.LD + "/" + p.LN + "." + p.DO
		if _, dup := byRef[key]; dup {
			return "", fmt.Errorf("%s is mapped twice", key)
		}
		byRef[key] = p
		if lns[p.LD] == nil {
			lns[p.LD] = map[string][]Point{}
		}
		lns[p.LD][p.LN] = append(lns[p.LD][p.LN], p)
	}
	ied := attr(c.IEDName)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<SCL xmlns="http://www.iec.ch/61850/2003/SCL" version="2007" revision="B" release="4">` + "\n")
	fmt.Fprintf(&b, `  <Header id="%s" version="%d" revision="0" toolID="ModBee %s %s" nameStructure="IEDName"/>`+"\n", ied, c.Version, attr(c.product()), attr(swRev))
	// The GOOSE and SV addresses.
	var comm strings.Builder
	for i, ds := range c.DataSets {
		n := fmt.Sprintf("%02d", i+1)
		if g := ds.GOOSE; g != nil {
			fmt.Fprintf(&comm, `        <GSE ldInst="%s" cbName="gcb%s"><Address><P type="MAC-Address">%s</P><P type="APPID">%04X</P><P type="VLAN-ID">%03X</P><P type="VLAN-PRIORITY">%d</P></Address>`,
				attr(ds.LD), n, macDashes(g.MAC), g.AppID, g.VLANID, g.VLANPriority)
			fmt.Fprintf(&comm, `<MinTime unit="s" multiplier="m">%d</MinTime><MaxTime unit="s" multiplier="m">%d</MaxTime></GSE>`+"\n", orDefault(g.MinTimeMs, 10), orDefault(g.MaxTimeMs, 1000))
		}
		if v := ds.SV; v != nil {
			fmt.Fprintf(&comm, `        <SMV ldInst="%s" cbName="msvcb%s"><Address><P type="MAC-Address">%s</P><P type="APPID">%04X</P><P type="VLAN-ID">%03X</P><P type="VLAN-PRIORITY">%d</P></Address></SMV>`+"\n",
				attr(ds.LD), n, macDashes(v.MAC), v.AppID, v.VLANID, v.VLANPriority)
		}
	}
	fmt.Fprintf(&b, "  <Communication>\n    <SubNetwork name=\"StationBus\" type=\"8-MMS\">\n      <ConnectedAP iedName=\"%s\" apName=\"S1\">\n%s      </ConnectedAP>\n    </SubNetwork>\n  </Communication>\n", ied, comm.String())
	fmt.Fprintf(&b, `  <IED name="%s" manufacturer="ModBee" type="%s" configVersion="%d">`+"\n", ied, attr(c.product()), c.Version)
	b.WriteString(`    <Services><DynAssociation/><GetDirectory/><GetDataObjectDefinition/><DataObjectDirectory/><GetDataSetValue/><SetDataSetValue/><DataSetDirectory/><ReadWrite/><GetCBValues/><ConfLNs fixPrefix="true" fixLnInst="true"/><GOOSE max="64"/><GSSE max="0"/><FileHandling/></Services>` + "\n")
	b.WriteString("    <AccessPoint name=\"S1\">\n      <Server>\n        <Authentication none=\"true\"/>\n")
	var types strings.Builder
	for _, ld := range c.LDs {
		groups := ld.SettingGroups > 0
		fmt.Fprintf(&b, "        <LDevice inst=\"%s\" desc=\"%s\">\n", attr(ld.Inst), attr(ld.Desc))
		b.WriteString(`          <LN0 lnClass="LLN0" inst="" lnType="MB_LLN0">` + "\n")
		b.WriteString(`            <DOI name="Mod"><DAI name="stVal"><Val>1</Val></DAI><DAI name="ctlModel"><Val>status-only</Val></DAI><DAI name="d"><Val>` + attr(ld.Desc) + `</Val></DAI></DOI>` +
			`<DOI name="Beh"><DAI name="stVal"><Val>1</Val></DAI></DOI><DOI name="Health"><DAI name="stVal"><Val>1</Val></DAI></DOI>` +
			`<DOI name="NamPlt"><DAI name="vendor"><Val>ModBee</Val></DAI><DAI name="swRev"><Val>` + attr(swRev) + `</Val></DAI><DAI name="configRev"><Val>` + strconv.Itoa(c.Version) + `</Val></DAI><DAI name="ldNs"><Val>IEC 61850-7-4:2007B</Val></DAI></DOI>` + "\n")
		var cbs strings.Builder
		for i, ds := range c.DataSets {
			if ds.LD != ld.Inst {
				continue
			}
			n := fmt.Sprintf("%02d", i+1)
			fmt.Fprintf(&b, `            <DataSet name="%s">`, attr(ds.Name))
			for _, m := range ds.Members {
				f, err := memberFCDA(ld.Inst, m, byRef, groups)
				if err != nil {
					return "", fmt.Errorf("the data set %s: %w", ds.Name, err)
				}
				b.WriteString(f)
			}
			b.WriteString("</DataSet>\n")
			period := ""
			if ds.IntgPdMs > 0 {
				period = ` period="true"`
			}
			rc := func(name string, buffered bool) {
				fmt.Fprintf(&cbs, `            <ReportControl name="%s" datSet="%s" confRev="1" buffered="%t" bufTime="%d" intgPd="%d" indexed="true">`+
					`<TrgOps dchg="true" qchg="true" dupd="true" gi="true"%s/><OptFields seqNum="true" timeStamp="true" dataSet="true" reasonCode="true" dataRef="true" entryID="%t" configRef="true" bufOvfl="%t"/><RptEnabled max="4"/></ReportControl>`+"\n",
					name, attr(ds.Name), buffered, ds.BufTimeMs, ds.IntgPdMs, period, buffered, buffered)
			}
			if ds.Reports == "unbuffered" || ds.Reports == "both" {
				rc("urcb"+n, false)
			}
			if ds.Reports == "buffered" || ds.Reports == "both" {
				rc("brcb"+n, true)
			}
			if ds.Log {
				fmt.Fprintf(&cbs, `            <LogControl name="log%s" datSet="%s" logName="GeneralLog" logEna="true" reasonCode="true" intgPd="%d"><TrgOps dchg="true" qchg="true" dupd="true"%s/></LogControl>`+"\n",
					n, attr(ds.Name), ds.IntgPdMs, period)
			}
			if g := ds.GOOSE; g != nil {
				id := g.GoID
				if id == "" {
					id = c.IEDName + ld.Inst + "/LLN0$GO$gcb" + n
				}
				fmt.Fprintf(&cbs, `            <GSEControl name="gcb%s" appID="%s" datSet="%s" confRev="1" type="GOOSE"/>`+"\n", n, attr(id), attr(ds.Name))
			}
			if v := ds.SV; v != nil {
				id := v.SmvID
				if id == "" {
					id = c.IEDName + ld.Inst + "/LLN0$MS$msvcb" + n
				}
				fmt.Fprintf(&cbs, `            <SampledValueControl name="msvcb%s" smvID="%s" datSet="%s" confRev="1" smpRate="%d" nofASDU="%d" multicast="true" smpMod="SmpPerPeriod"><SmvOpts refreshTime="true" sampleSynchronized="true" sampleRate="true" dataSet="true"/></SampledValueControl>`+"\n",
					n, attr(id), attr(ds.Name), v.SmpRate, v.NofASDU)
			}
		}
		b.WriteString(cbs.String())
		if groups {
			fmt.Fprintf(&b, `            <SettingControl numOfSGs="%d" actSG="1"/>`+"\n", ld.SettingGroups)
		}
		b.WriteString("            <Log name=\"GeneralLog\"/>\n          </LN0>\n")
		b.WriteString(`          <LN lnClass="LPHD" inst="1" lnType="MB_LPHD"><DOI name="PhyNam"><DAI name="vendor"><Val>ModBee</Val></DAI><DAI name="swRev"><Val>` + attr(swRev) +
			`</Val></DAI><DAI name="model"><Val>` + attr(c.product()) + `</Val></DAI></DOI><DOI name="PhyHealth"><DAI name="stVal"><Val>1</Val></DAI></DOI><DOI name="Proxy"><DAI name="stVal"><Val>true</Val></DAI></DOI></LN>` + "\n")
		names := make([]string, 0, len(lns[ld.Inst]))
		for ln := range lns[ld.Inst] {
			names = append(names, ln)
		}
		sort.Strings(names)
		for _, ln := range names {
			prefix, class, inst, _ := SplitLN(ln)
			typeID := "MB_" + ld.Inst + "_" + ln
			fmt.Fprintf(&b, `          <LN prefix="%s" lnClass="%s" inst="%s" lnType="%s">`, attr(prefix), class, inst, attr(typeID))
			fmt.Fprintf(&types, `    <LNodeType id="%s" lnClass="%s"><DO name="Beh" type="MB_INS0"/>`, attr(typeID), class)
			for _, p := range lns[ld.Inst][ln] {
				d := p.Desc
				if d == "" {
					d = p.Path
				}
				doType := "MB_" + p.CDC
				if cdcs[p.CDC].setting && groups {
					doType += "_SG"
				}
				fmt.Fprintf(&types, `<DO name="%s" type="%s"/>`, attr(p.DO), doType)
				fmt.Fprintf(&b, `<DOI name="%s"><DAI name="d"><Val>%s</Val></DAI>`, attr(p.DO), attr(d))
				if cdcs[p.CDC].control {
					fmt.Fprintf(&b, `<DAI name="ctlModel"><Val>%s</Val></DAI><DAI name="sboTimeout"><Val>30000</Val></DAI><DAI name="operTimeout"><Val>10000</Val></DAI>`, ctlModelNames[p.CtlModel])
				}
				b.WriteString(`</DOI>`)
			}
			b.WriteString(`<DOI name="Beh"><DAI name="stVal"><Val>1</Val></DAI></DOI></LN>` + "\n")
			types.WriteString("</LNodeType>\n")
		}
		b.WriteString("        </LDevice>\n")
	}
	b.WriteString("      </Server>\n    </AccessPoint>\n  </IED>\n  <DataTypeTemplates>\n")
	b.WriteString(`    <LNodeType id="MB_LLN0" lnClass="LLN0"><DO name="Mod" type="MB_INC_Mod"/><DO name="Beh" type="MB_INS0"/><DO name="Health" type="MB_INS0"/><DO name="NamPlt" type="MB_LPL"/></LNodeType>` + "\n")
	b.WriteString(`    <LNodeType id="MB_LPHD" lnClass="LPHD"><DO name="PhyNam" type="MB_DPL"/><DO name="PhyHealth" type="MB_INS0"/><DO name="Proxy" type="MB_SPS0"/></LNodeType>` + "\n")
	b.WriteString(types.String())
	for _, name := range CDCNames() {
		d := cdcs[name]
		fmt.Fprintf(&b, "    <DOType id=\"MB_%s\" cdc=\"%s\">%s</DOType>\n", name, name, d.expand("SP"))
		if d.setting {
			fmt.Fprintf(&b, "    <DOType id=\"MB_%s_SG\" cdc=\"%s\">%s</DOType>\n", name, name, d.expand("SG"))
		}
	}
	b.WriteString(templates)
	b.WriteString("  </DataTypeTemplates>\n</SCL>\n")
	return b.String(), nil
}

// expand is the class's DA elements with the setting's FC sfc: SP, or SG with the same attribute again as SE (the
// edit group's value; IEC 61850-6 Table 47).
func (d cdc) expand(sfc string) string {
	das := d.das
	if sfc == "SG" {
		i := strings.Index(das, `fc="{SFC}"`)
		start := strings.LastIndex(das[:i], "<DA ")
		end := i + strings.Index(das[i:], "/>") + 2
		das = das[:end] + strings.Replace(das[start:end], `fc="{SFC}"`, `fc="SE"`, 1) + das[end:]
	}
	qfc := d.qfc
	if qfc == "" {
		qfc = "ST"
	}
	return strings.NewReplacer("{SFC}", sfc, "{QFC}", qfc, "{OPER}", d.oper).Replace(das)
}

func orDefault(v, d int) int {
	if v <= 0 {
		return d
	}
	return v
}
