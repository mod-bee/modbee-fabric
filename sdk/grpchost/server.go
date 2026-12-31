// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package grpchost

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	"github.com/mod-bee/modbee-fabric/sdk/pb/pbgrpc"
)

// Register serves h's driver.proto (the DriverHost service) on s.
func Register(s grpc.ServiceRegistrar, h *driver.Host) { pbgrpc.RegisterDriverHostServer(s, Server(h)) }

// Server is h as gRPC's DriverHostServer: each call is h's, and h's refusals (driver.HostError) are answered with the
// status code of their kind and their own message.
func Server(h *driver.Host) pbgrpc.DriverHostServer { return &server{h: h} }

type server struct {
	pbgrpc.UnimplementedDriverHostServer
	h *driver.Host
}

var codeOf = map[driver.Kind]codes.Code{
	driver.InvalidArgument:    codes.InvalidArgument,
	driver.FailedPrecondition: codes.FailedPrecondition,
	driver.Unimplemented:      codes.Unimplemented,
	driver.Unavailable:        codes.Unavailable,
	driver.NotYet:             codes.DeadlineExceeded,
}

// toStatus is err as gRPC answers it: a HostError's kind as its code (the message is err's text, as gRPC gives a
// status wrapped in an error); any other error as it is (gRPC: Unknown, or the context's code).
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	var he *driver.HostError
	if errors.As(err, &he) {
		if c, ok := codeOf[he.Kind]; ok {
			return status.Error(c, err.Error())
		}
	}
	return err
}

func unary[T any](r *T, err error) (*T, error) {
	if err != nil {
		return nil, toStatus(err)
	}
	return r, nil
}

func (s *server) Capabilities(ctx context.Context, in *pb.Empty) (*pb.DriverCatalog, error) {
	return unary(s.h.Capabilities(ctx, in))
}

func (s *server) Test(ctx context.Context, in *pb.ConnectionSpec) (*pb.TestResult, error) {
	return unary(s.h.Test(ctx, in))
}

func (s *server) ValidateAddress(ctx context.Context, in *pb.AddressCheck) (*pb.AddressResult, error) {
	return unary(s.h.ValidateAddress(ctx, in))
}

func (s *server) Close(ctx context.Context, in *pb.ConnectionRef) (*pb.Empty, error) {
	return unary(s.h.Close(ctx, in))
}

func (s *server) Read(ctx context.Context, in *pb.ReadBatch) (*pb.ReadResult, error) {
	return unary(s.h.Read(ctx, in))
}

func (s *server) Write(ctx context.Context, in *pb.WriteBatch) (*pb.WriteResult, error) {
	return unary(s.h.Write(ctx, in))
}

func (s *server) Settle(ctx context.Context, in *pb.ConnectionRef) (*pb.Empty, error) {
	return unary(s.h.Settle(ctx, in))
}

func (s *server) Health(ctx context.Context, in *pb.Empty) (*pb.HostHealth, error) {
	return unary(s.h.Health(ctx, in))
}

func (s *server) Browse(in *pb.BrowseRequest, st grpc.ServerStreamingServer[pb.BrowseNode]) error {
	return toStatus(s.h.Browse(in, st))
}

func (s *server) Open(in *pb.ConnectionSpec, st grpc.ServerStreamingServer[pb.LinkEvent]) error {
	return toStatus(s.h.Open(in, st))
}

func (s *server) Diagnostics(in *pb.DiagRequest, st grpc.ServerStreamingServer[pb.DiagEvent]) error {
	return toStatus(s.h.Diagnostics(in, st))
}

func (s *server) Discover(in *pb.DiscoverRequest, st grpc.ServerStreamingServer[pb.DiscoveredDevice]) error {
	return toStatus(s.h.Discover(in, st))
}

func (s *server) Command(in *pb.CommandRequest, st grpc.ServerStreamingServer[pb.CommandEvent]) error {
	return toStatus(s.h.Command(in, st))
}

func (s *server) Subscribe(st grpc.BidiStreamingServer[pb.SubscriptionCtl, pb.ValueBatch]) error {
	return toStatus(s.h.Subscribe(st))
}
