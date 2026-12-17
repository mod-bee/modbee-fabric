// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// modbee-plc-fabric runs the protocols of a ModBee PLC project beside the PLC's Linux runtime (plc.Main).
package main

import (
	"github.com/mod-bee/modbee-fabric/plc"
	_ "github.com/mod-bee/modbee-fabric/plc/roles"
)

var version = "dev"

func main() { plc.Main(version) }
