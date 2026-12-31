// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Protocol is one connection type a driver host serves ("modbus-tcp", "s7", "opc-ua", a plugin's).
type Protocol interface {
	Info() *pb.ProtocolInfo
	// Validate checks an item's address (with its wire type and count) and returns it normalised.
	Validate(it *pb.Item) (string, error)
	// Dial opens a connection from its config bag (JSON).
	Dial(ctx context.Context, configJSON string) (Conn, error)
}

// Command is how a write of an item acts on its device (Commander).
type Command uint8

const (
	// NotCommand: a write sets a value the device keeps (a register, a property, a setpoint, an output).
	NotCommand Command = iota
	// Control: the value written is a command the device carries out once (on or off, open or close, a time to set,
	// a name to take, a node to boot); a value of its own each time.
	Control
	// Trigger: a write runs a function, and a BOOL written only says to run it (an interrogation, a poll, a freeze, a
	// reset of counters); another type carries what to run it with.
	Trigger
)

// Commander is a Protocol some of whose items act when written instead of setting a value the device keeps. A host
// that keeps an output image (the PLC's client roles, which send the program's values) sends such an item only when
// the program changes it: never its start value, never again after a reconnect; a Trigger's BOOL only when it turns
// TRUE.
type Commander interface {
	Command(it *pb.Item) Command
}

// Conn is one open connection to a device.
type Conn interface {
	// Identity: what the device says it is, for Test (may be "" when the protocol cannot say).
	Identity(ctx context.Context) (string, error)
	// Read reads items, one value per item (a failed item carries a bad quality). A non-nil error means the
	// connection itself failed: the host reconnects.
	Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error)
	Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error)
	Close() error
}

// BitWriter is a Conn whose device can change one bit of an integer itself, nothing else touched. `done` false: this device
// cannot, or not this point, and nothing was written; the host then writes the integer whole. A Conn that writes bits by
// addresses of their own answers for them in Write (AloneWriter).
type BitWriter interface {
	WriteBit(ctx context.Context, it *pb.Item, on bool) (st *pb.WriteStatus, done bool, err error)
}

// AloneWriter is a Conn whose Write heeds WriteItem.alone for the bits its protocol addresses itself (a BOOL item with a bit
// index). For a Conn that does not say so, the host refuses to write such a bit alone.
type AloneWriter interface{ WritesAlone() }

// Planner is a Conn that prepares the read of a fixed set of items once (their addresses parsed, their requests
// packed) and reads by that plan at every scan. The host plans a scan class's items when the class starts and again
// whenever the connection is dialled anew; a Conn that is not a Planner is asked to Read the items each scan.
type Planner interface {
	Plan(items []*pb.Item) ReadPlan
}

// ReadPlan reads the items it was made for: one value per item, in their order, as Conn.Read does.
type ReadPlan interface {
	Read(ctx context.Context) ([]*pb.Value, error)
}

// PartsReader is a ReadPlan that reads in parts (many requests to the device): each part's values are handed to
// `part` as its request answers, so a value waits for its own request, not for the whole scan. `part` gets a slice of
// its own, which it may change. The values returned are every value, as Read returns them.
type PartsReader interface {
	ReadParts(ctx context.Context, part func(vals []*pb.Value)) ([]*pb.Value, error)
}

// Discoverer is a Protocol that can find its devices on the network: each found device as connection settings to
// start from. `req.ConfigJson` holds the protocol's own discovery settings (a port, a BBMD).
type Discoverer interface {
	Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error
}

// ModelBrowser is a Protocol that can walk a device's address space from its connection settings alone (an IEC 61850
// connection's SCL file), with no connection to the device. handled is false when the settings hold no such model: the
// host then connects and browses the device.
type ModelBrowser interface {
	BrowseModel(ctx context.Context, configJSON string, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) (handled bool, err error)
}

// Browser is a Conn that can walk the device's address space.
type Browser interface {
	Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error
}

// Subscriber is a Conn with native subscriptions (OPC UA monitored items): the host asks it to report changes of
// these items at about this period instead of polling them. `report` is called with changed values; the returned
// stop ends the subscription.
type Subscriber interface {
	Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (stop func(), err error)
}

// Cyclic is a Subscriber of cyclic I/O data (PROFINET IO, EtherNet/IP implicit I/O): each report is a batch of its own
// (one cycle's changes), which the host sends on at once instead of gathering reports for a while, so that a cycle's
// inputs reach the core with the cycle and not up to gatherWindow later. Cyclic says whether this connection's are.
type Cyclic interface {
	Subscriber
	Cyclic() bool
}

// Runner is a Conn that follows the RUN and STOP of the application it serves (a PLC program): a PROFINET IO
// controller's outputs, which in STOP its devices replace with their substitute values. The host tells a connection
// dialled while the application stops through Dial's context (AppStopped), and every connection of its at each change
// (Host.SetRun). A connection is in RUN until told otherwise.
type Runner interface {
	SetRun(run bool)
}

// Recoverer is a Watcher that recovers on its own from the loss of its device (an OPC UA client restores its session
// and its subscriptions, with the notifications sent meanwhile): Recovering yields the loss, with why, and nil once the
// connection is back. Meanwhile the host shows the link RECONNECTING and the items of its native subscriptions
// NOT_CONNECTED, reads and writes nothing through it, and keeps it and its subscriptions; once it is back, the link is UP
// and the items are read once (what did not change meanwhile is not notified again). Failed still ends it.
type Recoverer interface {
	Watcher
	Recovering() <-chan error
}

// Watcher is a Conn that can tell on its own that it has failed (a station silent past its idle time, a client that
// lost its session): the host closes it and redials, as it does after a failed read. Without it a connection read only
// through native subscriptions would never be found dead.
type Watcher interface {
	// Failed yields once, with why, when the connection has failed.
	Failed() <-chan error
}
