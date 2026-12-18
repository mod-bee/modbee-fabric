// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	iec "github.com/otfabric/go-iec61850"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The kinds of address an IEC 61850 point has: a data attribute or object of one functional constraint, a control
// (operated when written), a data set, a log, a file, the file directory, a file deleted or renamed when written, a
// setting group control block, the server's identity or status.
const (
	kindData = iota
	kindControl
	kindDataSet
	kindJournal
	kindFile
	kindDirectory
	kindDeleteFile
	kindRenameFile
	kindSettingGroup
	kindServer
)

// The functional constraints an object reference names (IEC 61850-8-1).
const fcs = `ST|MX|SP|SV|CF|DC|SG|SE|SR|OR|BL|EX|CO|US|MS|RP|BR|LG|GO`

var (
	nameRe     = `[A-Za-z0-9_]{1,64}`
	dataForm   = regexp.MustCompile(`^(` + nameRe + `)/(` + nameRe + `)((?:\.` + nameRe + `)+)\[(` + fcs + `)\]$`)
	dataSetRe  = regexp.MustCompile(`^dataset:(` + nameRe + `)/(` + nameRe + `)\.(` + nameRe + `)$`)
	journalRe  = regexp.MustCompile(`^journal:(` + nameRe + `)/([A-Za-z0-9_$]{1,64})$`)
	fileRe     = regexp.MustCompile(`^(file|delete-file|rename-file):(\S.*)$`)
	dirRe      = regexp.MustCompile(`^directory:(.*)$`)
	sgRe       = regexp.MustCompile(`^setting-group:(` + nameRe + `)(?:/(active|edit|confirm))?$`)
	serverRe   = regexp.MustCompile(`^server:(identity|status)$`)
	addressFor = "an object reference with its functional constraint (LD/LN.DO.DA[FC], e.g. IEDLD1/MMXU1.TotW.mag.f[MX]), " +
		"a control (IEDLD1/CSWI1.Pos[CO]), dataset:LD/LLN0.name, journal:LD/log, file:name, directory:, delete-file:name, " +
		"rename-file:name, setting-group:LD[/active|/edit|/confirm] or server:identity|status"
)

// address is a parsed point address.
type address struct {
	kind int
	ref  iec.Ref // data and controls: the reference (a control's has no FC)
	ld   string  // data sets, journals, setting groups
	name string  // the data set's LN$name, the journal's name, the file's path, the setting group's part, the server's part
}

func parse(s string) (address, error) {
	if m := dataForm.FindStringSubmatch(s); m != nil {
		ref, err := iec.ParseRefStrict(s)
		if err != nil {
			return address{}, fmt.Errorf("%q: %w", s, err)
		}
		if ref.FC == iec.FCCO {
			ref.FC = ""
			return address{kind: kindControl, ref: ref}, nil
		}
		return address{kind: kindData, ref: ref}, nil
	}
	if m := dataSetRe.FindStringSubmatch(s); m != nil {
		return address{kind: kindDataSet, ld: m[1], name: m[2] + "$" + m[3]}, nil
	}
	if m := journalRe.FindStringSubmatch(s); m != nil {
		return address{kind: kindJournal, ld: m[1], name: m[2]}, nil
	}
	if m := fileRe.FindStringSubmatch(s); m != nil {
		k := map[string]int{"file": kindFile, "delete-file": kindDeleteFile, "rename-file": kindRenameFile}[m[1]]
		return address{kind: k, name: m[2]}, nil
	}
	if m := dirRe.FindStringSubmatch(s); m != nil {
		return address{kind: kindDirectory, name: m[1]}, nil
	}
	if m := sgRe.FindStringSubmatch(s); m != nil {
		return address{kind: kindSettingGroup, ld: m[1], name: m[2]}, nil
	}
	if m := serverRe.FindStringSubmatch(s); m != nil {
		return address{kind: kindServer, name: m[1]}, nil
	}
	if strings.TrimSpace(s) == "" {
		return address{}, errors.New("the address is empty: " + addressFor)
	}
	return address{}, fmt.Errorf("%q is not %s", s, addressFor)
}

// The wire types each kind of address is read or written as.
var (
	anyData  = []pb.WireType{pb.WireType_BOOL, pb.WireType_INT8, pb.WireType_UINT8, pb.WireType_INT16, pb.WireType_UINT16, pb.WireType_INT32, pb.WireType_UINT32, pb.WireType_INT64, pb.WireType_UINT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64, pb.WireType_STRING, pb.WireType_BYTES, pb.WireType_DATETIME, pb.WireType_JSON}
	controls = []pb.WireType{pb.WireType_BOOL, pb.WireType_INT8, pb.WireType_UINT8, pb.WireType_INT16, pb.WireType_UINT16, pb.WireType_INT32, pb.WireType_UINT32, pb.WireType_INT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64, pb.WireType_STRING, pb.WireType_JSON}
	jsonOnly = []pb.WireType{pb.WireType_JSON}
	numbers  = []pb.WireType{pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_INT32, pb.WireType_INT64, pb.WireType_FLOAT64}
	wiresOf  = map[int][]pb.WireType{
		kindData: anyData, kindControl: controls, kindDataSet: jsonOnly, kindJournal: jsonOnly,
		kindFile: {pb.WireType_BYTES, pb.WireType_STRING}, kindDirectory: jsonOnly, kindDeleteFile: {pb.WireType_BOOL},
		kindRenameFile: {pb.WireType_STRING}, kindServer: jsonOnly,
	}
)

func (a address) wires() []pb.WireType {
	if a.kind == kindSettingGroup {
		if a.name == "" {
			return jsonOnly
		}
		if a.name == "confirm" {
			return []pb.WireType{pb.WireType_BOOL}
		}
		return numbers
	}
	return wiresOf[a.kind]
}

// writable: whether a point of this kind can be written.
func (a address) writable() bool {
	switch a.kind {
	case kindData, kindControl, kindDataSet, kindDeleteFile, kindRenameFile:
		return true
	case kindSettingGroup:
		return a.name != ""
	}
	return false
}

// readable: whether a point of this kind can be read (renaming a file is only written; a deleted file reads true
// once it is gone).
func (a address) readable() bool {
	switch a.kind {
	case kindRenameFile:
		return false
	case kindSettingGroup:
		return a.name != "confirm"
	}
	return true
}

// key is the address in its normal form.
func (a address) key() string {
	switch a.kind {
	case kindData:
		return a.ref.String()
	case kindControl:
		return a.ref.String() + "[CO]"
	case kindDataSet:
		ln, name, _ := strings.Cut(a.name, "$")
		return "dataset:" + a.ld + "/" + ln + "." + name
	case kindJournal:
		return "journal:" + a.ld + "/" + a.name
	case kindFile:
		return "file:" + a.name
	case kindDirectory:
		return "directory:" + a.name
	case kindDeleteFile:
		return "delete-file:" + a.name
	case kindRenameFile:
		return "rename-file:" + a.name
	case kindSettingGroup:
		if a.name == "" {
			return "setting-group:" + a.ld
		}
		return "setting-group:" + a.ld + "/" + a.name
	}
	return "server:" + a.name
}

// Command: how a write acts (driver.Commander). A control ([CO]) is operated, a file renamed, a setting group made
// active or taken to edit: each acts with the value written; a file's deletion and the confirmation of an edited
// setting group run when written TRUE (FALSE does nothing). A data attribute's write (a setting, an edited setting
// group's value) and a data set's set a value the server keeps.
func (Protocol) Command(it *pb.Item) drv.Command {
	a, err := parse(it.GetAddress())
	if err != nil {
		return drv.NotCommand
	}
	switch a.kind {
	case kindDeleteFile:
		return drv.Trigger
	case kindSettingGroup:
		if a.name == "confirm" {
			return drv.Trigger
		}
		return drv.Control
	case kindControl, kindRenameFile:
		return drv.Control
	}
	return drv.NotCommand
}
