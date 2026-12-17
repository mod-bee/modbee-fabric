// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"errors"
	"fmt"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/iec61850server"
	"github.com/otfabric/go-iec61850/scl"
)

// iec61850SCL is the SCL file of the model the IEC 61850 server serves for a config, for the client's or the system
// configurator's tool: the file iec61850server makes from the map (or the file loaded), read back with go-iec61850's
// SCL parser before it is given, and named as the server names it for MMS file services (<IED>.cid). An IEC 61850
// server role's act can return it as its file.
func iec61850SCL(c iec61850server.Config) (string, []byte, error) {
	text, err := iec61850server.SCL(c, plc.Version)
	if err != nil {
		return "", nil, err
	}
	res, err := scl.ParseBytes([]byte(text), scl.ParseOptions{AssumeSCLNamespace: true, MaxDiagnostics: 16})
	if err != nil {
		return "", nil, fmt.Errorf("the SCL file: %w", err)
	}
	if res.Document == nil || len(res.Document.IEDs) == 0 {
		return "", nil, errors.New("the SCL file has no IED")
	}
	ied := res.Document.IEDs[0].Name
	if c.Source == "file" && c.SCLIED != "" {
		ied = c.SCLIED
	}
	return ied + ".cid", []byte(text), nil
}
