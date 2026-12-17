// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package ipc

import (
	"net"

	"github.com/Microsoft/go-winio"
)

func endpoint(dataDir, name string) string { return pipeName(dataDir, name) }

// Only SYSTEM, the Administrators group and the pipe's owner (the service account) may open it.
const pipeSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;OW)"

func listen(ep string) (net.Listener, error) {
	return winio.ListenPipe(ep, &winio.PipeConfig{SecurityDescriptor: pipeSDDL, InputBufferSize: 65536, OutputBufferSize: 65536})
}

func dial(ep string) (net.Conn, error) { return winio.DialPipe(ep, nil) }
