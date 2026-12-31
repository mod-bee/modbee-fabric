// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

// Package pbgrpc is driver.proto's gRPC service (DriverHost), apart from its messages (package pb): a program that
// imports only pb, such as the ModBee PLC's fabric program, does not link gRPC.
//
// driver_grpc.pb.go is generated as if driver.proto belonged to this package (the M option below); the messages it
// names are pb's, under the same names here.
package pbgrpc

//go:generate protoc -I ../../proto --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=Mdriver.proto=github.com/mod-bee/modbee-fabric/sdk/pb/pbgrpc driver.proto

import "github.com/mod-bee/modbee-fabric/sdk/pb"

// The messages driver_grpc.pb.go names.
type (
	AddressCheck     = pb.AddressCheck
	AddressResult    = pb.AddressResult
	BrowseNode       = pb.BrowseNode
	BrowseRequest    = pb.BrowseRequest
	ConnectionRef    = pb.ConnectionRef
	ConnectionSpec   = pb.ConnectionSpec
	DiagEvent        = pb.DiagEvent
	DiagRequest      = pb.DiagRequest
	DiscoverRequest  = pb.DiscoverRequest
	CommandRequest   = pb.CommandRequest
	CommandEvent     = pb.CommandEvent
	DiscoveredDevice = pb.DiscoveredDevice
	DriverCatalog    = pb.DriverCatalog
	Empty            = pb.Empty
	HostHealth       = pb.HostHealth
	LinkEvent        = pb.LinkEvent
	ReadBatch        = pb.ReadBatch
	ReadResult       = pb.ReadResult
	SubscriptionCtl  = pb.SubscriptionCtl
	TestResult       = pb.TestResult
	ValueBatch       = pb.ValueBatch
	WriteBatch       = pb.WriteBatch
	WriteResult      = pb.WriteResult
)
