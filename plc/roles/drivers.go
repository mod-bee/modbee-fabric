// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"path/filepath"
	"sync"

	"github.com/mod-bee/modbee-fabric/protocols/ads"
	"github.com/mod-bee/modbee-fabric/protocols/bacnet"
	"github.com/mod-bee/modbee-fabric/protocols/canopen"
	"github.com/mod-bee/modbee-fabric/protocols/dnp3"
	"github.com/mod-bee/modbee-fabric/protocols/iec101"
	"github.com/mod-bee/modbee-fabric/protocols/iec103"
	"github.com/mod-bee/modbee-fabric/protocols/iec104"
	"github.com/mod-bee/modbee-fabric/protocols/iec61850"
	"github.com/mod-bee/modbee-fabric/protocols/knx"
	"github.com/mod-bee/modbee-fabric/protocols/logix"
	opcuadrv "github.com/mod-bee/modbee-fabric/protocols/opcua"
	"github.com/mod-bee/modbee-fabric/protocols/profinet"
	"github.com/mod-bee/modbee-fabric/protocols/s7"
	"github.com/mod-bee/modbee-fabric/protocols/snmp"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
)

// The drivers the PLC's client roles run: the gateway's, served by one driver host of the SDK inside this program
// (the host dials, scans, subscribes natively, reconnects and writes as it does for the gateway), its driver.proto
// methods called in-process (localHost). A package's driver plugin speaks the same driver.proto over gRPC on a socket.

var (
	hostOnce sync.Once
	host     *localHost
	// fabricDir is the program's folder (the OPC UA client's certificates in pki/opcua), set by the first role made.
	fabricDir string
	dirMu     sync.Mutex
)

// builtIn are the gateway's drivers the PLC offers, by the driver's protocol type.
func builtIn(dir string) []driver.Protocol {
	pki := ""
	if dir != "" {
		pki = filepath.Join(dir, "pki", "opcua")
	}
	opcuadrv.SetApplication("ModBee PLC", "urn:modbee:plc:client", "urn:modbee:plc")
	return []driver.Protocol{
		opcuadrv.New(pki), opcuadrv.NewPubSub(pki),
		logix.New(), profinet.New(), bacnet.New(), canopen.New(), s7.New(), ads.New(), dnp3.New(), iec104.New(),
		iec101.New(), iec103.New(), iec61850.New(), iec61850.NewGOOSE(), iec61850.NewSV(), knx.New(),
		snmp.New(),
	}
}

func setDir(d string) {
	dirMu.Lock()
	if fabricDir == "" {
		fabricDir = d
	}
	dirMu.Unlock()
}

// drivers is the in-process driver host, made the first time a role needs it.
func drivers() *localHost {
	hostOnce.Do(func() {
		dirMu.Lock()
		dir := fabricDir
		dirMu.Unlock()
		host = &localHost{h: driver.NewHost("plc", "fabric", builtIn(dir)...)}
	})
	return host
}
