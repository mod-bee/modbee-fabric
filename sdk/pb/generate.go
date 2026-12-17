// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

// Package pb is driver.proto's messages. Its gRPC service is package pbgrpc, so that importing the messages does not
// link gRPC.
package pb

// `go generate ./sdk/pb/...` with protoc (3.21.12), protoc-gen-go (v1.36.12) and protoc-gen-go-grpc (1.6.1) on PATH.
//go:generate protoc -I ../proto --go_out=. --go_opt=paths=source_relative --go_opt=Mdriver.proto=github.com/mod-bee/modbee-fabric/sdk/pb driver.proto
