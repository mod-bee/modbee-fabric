// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"net"
	"path/filepath"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/mod-bee/modbee-fabric/protocols/bacnet"
	"github.com/mod-bee/modbee-fabric/protocols/canopen"
	"github.com/mod-bee/modbee-fabric/protocols/dnp3"
	"github.com/mod-bee/modbee-fabric/protocols/iec104"
	"github.com/mod-bee/modbee-fabric/protocols/iec61850"
	"github.com/mod-bee/modbee-fabric/protocols/knx"
	"github.com/mod-bee/modbee-fabric/protocols/logix"
	opcuadrv "github.com/mod-bee/modbee-fabric/protocols/opcua"
	"github.com/mod-bee/modbee-fabric/protocols/profinet"
	"github.com/mod-bee/modbee-fabric/protocols/s7"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The drivers the PLC's client roles run: the gateway's, served by one driver host of the SDK inside this program
// (the host dials, scans, subscribes natively, reconnects and writes as it does for the gateway), spoken to over an
// in-memory driver.proto connection. A package's driver plugin speaks the same driver.proto over a socket.

var (
	hostOnce sync.Once
	hostConn pb.DriverHostClient
	hostErr  error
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
		logix.New(), profinet.New(), bacnet.New(), canopen.New(), s7.New(), dnp3.New(), iec104.New(), iec61850.New(), iec61850.NewGOOSE(),
		logix.New(), profinet.New(), bacnet.New(), canopen.New(), s7.New(), dnp3.New(), iec104.New(),
		iec61850.NewSV(),
		logix.New(), profinet.New(), bacnet.New(), canopen.New(), s7.New(), dnp3.New(), iec104.New(), knx.New(),
	}
}

func setDir(d string) {
	dirMu.Lock()
	if fabricDir == "" {
		fabricDir = d
	}
	dirMu.Unlock()
}

// drivers is the in-process driver host's client, made the first time a role needs it.
func drivers() (pb.DriverHostClient, error) {
	hostOnce.Do(func() {
		dirMu.Lock()
		dir := fabricDir
		dirMu.Unlock()
		h := driver.NewHost("plc", "fabric", builtIn(dir)...)
		lis := bufconn.Listen(1 << 20)
		srv := grpc.NewServer(grpc.MaxRecvMsgSize(64<<20), grpc.MaxSendMsgSize(64<<20))
		pb.RegisterDriverHostServer(srv, h)
		go func() { _ = srv.Serve(lis) }()
		cc, err := grpc.NewClient("passthrough:///drivers",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20), grpc.MaxCallSendMsgSize(64<<20)))
		if err != nil {
			hostErr = err
			return
		}
		hostConn = pb.NewDriverHostClient(cc)
	})
	return hostConn, hostErr
}
