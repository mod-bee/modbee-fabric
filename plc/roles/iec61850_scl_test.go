// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/protocols/iec61850server"
	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850/scl"
)

func sclMap() iec61850server.Config {
	pt := func(id, ln, do, cdc string) iec61850server.Point {
		return iec61850server.Point{TagID: id, Path: id, LD: "LD0", LN: ln, DO: do, CDC: cdc}
	}
	ctl := pt("Main.Breaker", "XCBR1", "Pos", "DPC")
	ctl.CtlModel = "sbo-enhanced"
	return iec61850server.Config{
		Version: 3, Source: "map", IEDName: "PLC1",
		LDs: []iec61850server.LD{{Inst: "LD0", Desc: "Bay 1", SettingGroups: 2}},
		Points: []iec61850server.Point{
			pt("Main.Running", "GGIO1", "Ind1", "SPS"), pt("Main.Power", "MMXU1", "TotW", "MV"), ctl,
			pt("Main.Trip", "PTOC1", "StrVal", "ASG"),
		},
		DataSets: []iec61850server.DataSet{{LD: "LD0", Name: "dsBay", Members: []string{"GGIO1.Ind1", "MMXU1.TotW"},
			Reports: "both", GOOSE: &iec61850server.GoCB{AppID: 0x10, MAC: "01-0C-CD-01-00-10"}}},
	}
}

// TestTheSCLFileParsesBackAsTheServedModel: the file of a map-made model reads back with go-iec61850's SCL parser
// without errors (the semantic checks too) as one IED with the map's logical device, nodes, data objects, data set
// and control blocks, and the library builds a server model of it.
func TestTheSCLFileParsesBackAsTheServedModel(t *testing.T) {
	name, b, err := iec61850SCL(sclMap())
	if err != nil {
		t.Fatal(err)
	}
	if name != "PLC1.cid" {
		t.Errorf("name %q", name)
	}
	res, err := scl.ParseBytes(b, scl.ParseOptions{ValidateSemantic: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Diagnostics {
		if d.Severity == scl.DiagError {
			t.Errorf("%s %s: %s", d.Code, d.Path, d.Message)
		}
	}
	doc := res.Document
	if len(doc.IEDs) != 1 || doc.IEDs[0].Name != "PLC1" || doc.Header.Version != "3" {
		t.Fatalf("IEDs %+v header %+v", doc.IEDs, doc.Header)
	}
	ap := doc.IEDs[0].AccessPoints
	if len(ap) != 1 || ap[0].Server == nil || len(ap[0].Server.LDevices) != 1 {
		t.Fatalf("access points %+v", ap)
	}
	ld := ap[0].Server.LDevices[0]
	if ld.Inst != "LD0" || ld.LN0 == nil {
		t.Fatalf("logical device %+v", ld)
	}
	lns := map[string]bool{}
	for _, ln := range ld.LNs {
		lns[ln.Prefix+ln.LNClass+ln.Inst] = true
	}
	for _, want := range []string{"LPHD1", "GGIO1", "MMXU1", "XCBR1", "PTOC1"} {
		if !lns[want] {
			t.Errorf("no logical node %s in %v", want, lns)
		}
	}
	if len(ld.LN0.DataSets) != 1 || ld.LN0.DataSets[0].Name != "dsBay" || len(ld.LN0.DataSets[0].FCDAs) != 2 {
		t.Errorf("data sets %+v", ld.LN0.DataSets)
	}
	if len(ld.LN0.Reports) != 2 || len(ld.LN0.GSEControls) != 1 || ld.LN0.SettingControl == nil {
		t.Errorf("control blocks: %d reports, %d GOOSE, setting control %v", len(ld.LN0.Reports), len(ld.LN0.GSEControls), ld.LN0.SettingControl)
	}
	m, err := iec.NewServerModelFromSCL(doc, "PLC1", "S1")
	if err != nil || m == nil {
		t.Fatalf("server model: %v", err)
	}
}

// TestALoadedFileIsGivenAsLoaded: a model from a file is that file, named after the IED served.
func TestALoadedFileIsGivenAsLoaded(t *testing.T) {
	_, made, err := iec61850SCL(sclMap())
	if err != nil {
		t.Fatal(err)
	}
	name, b, err := iec61850SCL(iec61850server.Config{Version: 1, Source: "file", SCL: string(made)})
	if err != nil || name != "PLC1.cid" || string(b) != string(made) {
		t.Errorf("name %q, same file %v, err %v", name, string(b) == string(made), err)
	}
	if _, _, err := iec61850SCL(iec61850server.Config{Source: "file", SCL: "<SCL"}); err == nil {
		t.Error("a broken file was given")
	}
	bad := sclMap()
	bad.Points[0].CDC = "XYZ"
	if _, _, err := iec61850SCL(bad); err == nil {
		t.Error("a map with an unknown class was given")
	}
}
