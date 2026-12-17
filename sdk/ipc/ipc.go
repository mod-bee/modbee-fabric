// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

// Package ipc is the gateway's local IPC: the agent's status API and each driver host's gRPC listen on an endpoint
// only this machine can reach — a Unix socket under <data>/run/ (accessible to its owner only), or a named pipe on
// Windows. An endpoint is a plain path string, which is also what Node's `net.connect` and
// grpc-js's `unix:` target take on both systems.
package ipc

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"path/filepath"
	"strings"
)

// Endpoint names the endpoint for one service of the gateway whose data lives in dataDir.
func Endpoint(dataDir, name string) string { return endpoint(dataDir, name) }

// Listen opens an endpoint made by Endpoint.
func Listen(ep string) (net.Listener, error) { return listen(ep) }

// Dial connects to an endpoint made by Endpoint.
func Dial(ep string) (net.Conn, error) { return dial(ep) }

// pipeName is a named pipe that two installs on one machine never share: pipes are machine-wide, data dirs are not.
func pipeName(dataDir, name string) string {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		abs = dataDir
	}
	sum := sha256.Sum256([]byte(strings.ToLower(abs)))
	return `\\.\pipe\modbee-gw-` + hex.EncodeToString(sum[:4]) + "-" + name
}
