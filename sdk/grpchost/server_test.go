// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package grpchost

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	"github.com/mod-bee/modbee-fabric/sdk/pb/pbgrpc"
)

// plain is a protocol that dials (fail set: refuses to) and neither browses nor finds devices.
type plain struct {
	typ  string
	fail error
}

func (p plain) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: p.typ} }
func (p plain) Validate(*pb.Item) (string, error) { return "", nil }
func (p plain) Dial(context.Context, string) (driver.Conn, error) {
	if p.fail != nil {
		return nil, p.fail
	}
	return conn{}, nil
}

type conn struct{}

func (conn) Identity(context.Context) (string, error) { return "plain", nil }
func (conn) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		out[i] = driver.ToValue(it.GetItemId(), uint64(42), time.Now().UnixMilli())
	}
	return out, nil
}
func (conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: w.GetItem().GetAddress() != "refused", Error: driver.OptionsOf(ctx).GetIdent()}
	}
	return out, nil
}
func (conn) Close() error { return nil }

// dial serves a host over gRPC on an in-memory listener and is its client.
func dial(t *testing.T, h *driver.Host) pbgrpc.DriverHostClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	Register(srv, h)
	go func() { _ = srv.Serve(lis) }()
	cc, err := grpc.NewClient("passthrough:///host",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close(); srv.Stop() })
	return pbgrpc.NewDriverHostClient(cc)
}

// streamErr is the error a server stream ends with (nil: it ended well).
func streamErr[T any](s grpc.ServerStreamingClient[T], err error) error {
	if err != nil {
		return err
	}
	for {
		if _, err := s.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// The host's refusals reach a gRPC caller with the codes and messages driver.proto's callers have always had.
func TestTheHostsRefusalsKeepTheirGRPCCodes(t *testing.T) {
	h := driver.NewHost("fam", "test", plain{typ: "plain"}, plain{typ: "down", fail: errors.New("no route to 10.0.0.9")})
	cl := dial(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, readErr := cl.Read(ctx, &pb.ReadBatch{ConnectionId: "gone"})
	_, writeErr := cl.Write(ctx, &pb.WriteBatch{ConnectionId: "gone"})
	_, testErr := cl.Test(ctx, &pb.ConnectionSpec{Type: "nope"})
	cases := []struct {
		what string
		err  error
		code codes.Code
		msg  string
	}{
		{"browse a protocol that cannot", streamErr(cl.Browse(ctx, &pb.BrowseRequest{Connection: &pb.ConnectionSpec{Type: "plain"}})),
			codes.Unimplemented, "plain cannot be browsed"},
		{"discover with a protocol that cannot", streamErr(cl.Discover(ctx, &pb.DiscoverRequest{Type: "plain"})),
			codes.Unimplemented, "plain does not find devices on the network"},
		{"browse an unknown protocol", streamErr(cl.Browse(ctx, &pb.BrowseRequest{Connection: &pb.ConnectionSpec{Type: "nope"}})),
			codes.InvalidArgument, `this driver host (fam) has no "nope" protocol`},
		{"open an unknown protocol", streamErr(cl.Open(ctx, &pb.ConnectionSpec{ConnectionId: "x", Type: "nope"})),
			codes.InvalidArgument, `this driver host (fam) has no "nope" protocol`},
		{"test an unknown protocol", testErr, codes.InvalidArgument, `this driver host (fam) has no "nope" protocol`},
		{"read a closed connection", readErr, codes.FailedPrecondition, "connection gone is not open on this host"},
		{"write a closed connection", writeErr, codes.FailedPrecondition, "connection gone is not open on this host"},
		{"trace a closed connection", streamErr(cl.Diagnostics(ctx, &pb.DiagRequest{ConnectionId: "gone", LeaseS: 1})),
			codes.FailedPrecondition, "connection gone is not open on this host"},
		{"browse a device that cannot be reached", streamErr(cl.Browse(ctx, &pb.BrowseRequest{Connection: &pb.ConnectionSpec{Type: "down"}})),
			codes.Unavailable, "no route to 10.0.0.9"},
	}
	for _, c := range cases {
		st, ok := status.FromError(c.err)
		if !ok || st.Code() != c.code || st.Message() != c.msg {
			t.Errorf("%s: got %v, want code %s, message %q", c.what, c.err, c.code, c.msg)
		}
	}
}

// An open connection's link state and a subscription's values come back over gRPC.
func TestOpenAndSubscribeOverGRPC(t *testing.T) {
	cl := dial(t, driver.NewHost("fam", "test", plain{typ: "plain"}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	open, err := cl.Open(ctx, &pb.ConnectionSpec{ConnectionId: "c1", Type: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		ev, err := open.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if ev.GetState() == pb.LinkState_UP {
			break
		}
	}
	sub, err := cl.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Send(&pb.SubscriptionCtl{ConnectionId: "c1", ScanClasses: []*pb.ScanClass{{Name: "fast", PeriodMs: 50}},
		Add: []*pb.SubscriptionCtl_Assign{{Item: &pb.Item{ItemId: 7, Address: "x", WireType: pb.WireType_UINT16, Count: 1}, ScanClass: "fast"}}}); err != nil {
		t.Fatal(err)
	}
	b, err := sub.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if b.GetConnectionId() != "c1" || len(b.GetValues()) != 1 || b.GetValues()[0].GetItemId() != 7 || b.GetValues()[0].GetQuality() != driver.QualityGood {
		t.Fatalf("got %v", b)
	}
}

// A protocol without a selection answers a command's steps all the same: the select and the cancel say that the device
// holds nothing, the operate is a write.
func TestACommandsStepsWithoutASelection(t *testing.T) {
	cl := dial(t, driver.NewHost("fam", "test", plain{typ: "plain"}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	open, err := cl.Open(ctx, &pb.ConnectionSpec{ConnectionId: "c1", Type: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	for ev, err := open.Recv(); ev.GetState() != pb.LinkState_UP; ev, err = open.Recv() {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		step    pb.CommandStep
		address string
		want    pb.CommandStage
	}{
		{pb.CommandStep_SELECT, "x", pb.CommandStage_SELECTED}, {pb.CommandStep_CANCEL, "x", pb.CommandStage_CANCELLED},
		{pb.CommandStep_OPERATE, "x", pb.CommandStage_ACCEPTED}, {pb.CommandStep_OPERATE, "refused", pb.CommandStage_FAILED},
	} {
		s, err := cl.Command(ctx, &pb.CommandRequest{ConnectionId: "c1", Step: c.step, Options: &pb.CommandOptions{Ident: "alice"},
			Command: &pb.WriteItem{Item: &pb.Item{ItemId: 1, Address: c.address, WireType: pb.WireType_BOOL, BitIndex: -1}, Value: driver.ToValue(1, true, 0)}})
		if err != nil {
			t.Fatal(err)
		}
		e, err := s.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if e.GetStage() != c.want || e.GetDeviceHeld() {
			t.Errorf("%s of %s: %v", c.step, c.address, e)
		}
		if c.want == pb.CommandStage_FAILED && (e.GetCause().GetScheme() != driver.CauseDriver || e.GetCause().GetText() != "alice") {
			t.Errorf("the refusal carries %v (the write is told who commands)", e.GetCause())
		}
		if _, err := s.Recv(); !errors.Is(err, io.EOF) {
			t.Errorf("%s: then %v", c.step, err)
		}
	}
	none := streamErr(cl.Command(ctx, &pb.CommandRequest{ConnectionId: "c1", Step: pb.CommandStep_SELECT}))
	if status.Code(none) != codes.InvalidArgument {
		t.Errorf("a command of no point: %v", none)
	}
}
