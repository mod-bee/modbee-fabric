// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

// The connection's link to the installation (knx.go): a tunnel (UDP or TCP, plain or KNX IP Secure) or routing
// (multicast, plain or secure), carried by go-knx's client, with KNX Data Secure groups when a keyring has their keys.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/apdu"
	"github.com/otfabric/go-knx/client"
	"github.com/otfabric/go-knx/datasecure"
	"github.com/otfabric/go-knx/devmgmt"
	"github.com/otfabric/go-knx/discovery"
	"github.com/otfabric/go-knx/knxnetip"
	"github.com/otfabric/go-knx/tunnel"
)

// bus is what a connection needs of its link: group values as their bytes, and the management of devices and of the
// interface itself (linkBus; a test puts its own in its place).
type bus interface {
	// Read asks the bus for a group's value (A_GroupValue_Read): the first response, or an error when none came.
	Read(ctx context.Context, ga knx.GroupAddress) ([]byte, error)
	// Write sends a group's value; it returns once the link confirmed it.
	Write(ctx context.Context, ga knx.GroupAddress, v apdu.GroupValue) error
	// OnTelegram calls fn for every write and response on the bus, from one goroutine, with when it was received.
	OnTelegram(fn func(ga knx.GroupAddress, data []byte, at time.Time))
	// Done is closed when the link is gone; Err says why.
	Done() <-chan struct{}
	Err() error
	// Describe is the link as it describes itself.
	Describe(ctx context.Context) (string, error)
	manager
	Close() error
}

// manager is the management a link offers: a device's properties and descriptor over the bus (A_PropertyValue_Read
// and _Write, A_DeviceDescriptor_Read), and the KNXnet/IP interface's own features and properties (tunnelling only).
type manager interface {
	Descriptor(ctx context.Context, ia knx.IndividualAddress) (uint16, error)
	PropertyRead(ctx context.Context, ia knx.IndividualAddress, object, pid uint8, start uint16, count uint8) ([]byte, error)
	PropertyWrite(ctx context.Context, ia knx.IndividualAddress, object, pid uint8, start uint16, count uint8, data []byte) error
	FeatureGet(ctx context.Context, f knxnetip.FeatureID) ([]byte, error)
	FeatureSet(ctx context.Context, f knxnetip.FeatureID, data []byte) error
	InterfaceRead(ctx context.Context, objType uint16, instance, pid uint8, start uint16, count uint8) ([]byte, error)
	InterfaceWrite(ctx context.Context, objType uint16, instance, pid uint8, start uint16, count uint8, data []byte) error
}

// errNoTunnel: what only a tunnel offers, asked of routing.
var errNoTunnel = errors.New("the KNXnet/IP interface's own features and properties are reached through a tunnel, not routing")

// linkBus is the bus over go-knx's client: a tunnel (tun set) or routing.
type linkBus struct {
	cl      *client.Client
	tun     *tunnel.Conn // nil for routing
	addr    string       // the interface's control endpoint (tunnelling)
	routing string       // what routing listens on, for its description
	timeout time.Duration
	// connected: devices are managed in a transport connection (as ETS does), else connectionless.
	connected bool
	tools     map[knx.IndividualAddress]datasecure.Key // devices' tool keys (keyring)
	topts     []tunnel.Option                          // the device management connection's: the tunnel's, as the management user when known

	mu      sync.Mutex // one management request at a time
	devices map[knx.IndividualAddress]*client.Device
	dm      *devmgmt.Conn
}

func (b *linkBus) with(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, b.timeout)
}

func (b *linkBus) Read(ctx context.Context, ga knx.GroupAddress) ([]byte, error) {
	ctx, cancel := b.with(ctx)
	defer cancel()
	r, err := b.cl.GroupRead(ctx, ga)
	if err != nil {
		return nil, err
	}
	return r.Value.Data, nil
}

func (b *linkBus) Write(ctx context.Context, ga knx.GroupAddress, v apdu.GroupValue) error {
	ctx, cancel := b.with(ctx)
	defer cancel()
	return b.cl.GroupWrite(ctx, ga, v)
}

func (b *linkBus) OnTelegram(fn func(knx.GroupAddress, []byte, time.Time)) {
	b.cl.OnTelegram(func(t client.Telegram) {
		if t.Service == apdu.GroupValueWriteService || t.Service == apdu.GroupValueResponseService {
			fn(t.Group, t.Value.Data, t.Time)
		}
	})
}

func (b *linkBus) Done() <-chan struct{} { return b.cl.Done() }
func (b *linkBus) Err() error            { return b.cl.Err() }

func (b *linkBus) Close() error {
	b.mu.Lock()
	for _, d := range b.devices {
		_ = d.Close()
	}
	if b.dm != nil {
		_ = b.dm.Close()
	}
	b.mu.Unlock()
	return b.cl.Close()
}

// Describe is the interface as it describes itself (its name, KNX address and medium) with the tunnel's own address,
// or what routing listens on.
func (b *linkBus) Describe(ctx context.Context) (string, error) {
	if b.tun == nil {
		return b.routing, nil
	}
	ctx, cancel := b.with(ctx)
	defer cancel()
	via := "UDP"
	if b.tun.TCP() {
		via = "TCP"
	}
	d, err := discovery.Describe(ctx, b.addr)
	if err != nil {
		return "", err
	}
	info, ok := d.DeviceInfo()
	if !ok {
		return "", errors.New("the interface's description has no device information")
	}
	return fmt.Sprintf("%s (KNX %s) at %s, %s; tunnel %s over %s", nameOf(info), info.Address, b.addr, info.Medium,
		b.tun.IndividualAddress(), via), nil
}

// device is the remote management of a device, with its tool key when the keyring has one; the caller holds mu.
func (b *linkBus) device(ia knx.IndividualAddress) (*client.Device, error) {
	if d := b.devices[ia]; d != nil {
		return d, nil
	}
	var opts []client.DeviceOption
	if b.connected {
		opts = append(opts, client.Connected())
	}
	var d *client.Device
	if k, ok := b.tools[ia]; ok {
		var err error
		if d, err = b.cl.DeviceWithToolKey(ia, k, opts...); err != nil {
			return nil, err
		}
	} else {
		d = b.cl.Device(ia, opts...)
	}
	if b.devices == nil {
		b.devices = map[knx.IndividualAddress]*client.Device{}
	}
	b.devices[ia] = d
	return d, nil
}

func (b *linkBus) Descriptor(ctx context.Context, ia knx.IndividualAddress) (uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, err := b.device(ia)
	if err != nil {
		return 0, err
	}
	ctx, cancel := b.with(ctx)
	defer cancel()
	return d.DescriptorRead(ctx)
}

func (b *linkBus) PropertyRead(ctx context.Context, ia knx.IndividualAddress, object, pid uint8, start uint16, count uint8) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, err := b.device(ia)
	if err != nil {
		return nil, err
	}
	ctx, cancel := b.with(ctx)
	defer cancel()
	return d.PropertyRead(ctx, object, pid, start, count)
}

func (b *linkBus) PropertyWrite(ctx context.Context, ia knx.IndividualAddress, object, pid uint8, start uint16, count uint8, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, err := b.device(ia)
	if err != nil {
		return err
	}
	ctx, cancel := b.with(ctx)
	defer cancel()
	_, err = d.PropertyWrite(ctx, object, pid, start, count, data)
	return err
}

func (b *linkBus) FeatureGet(ctx context.Context, f knxnetip.FeatureID) ([]byte, error) {
	if b.tun == nil {
		return nil, errNoTunnel
	}
	ctx, cancel := b.with(ctx)
	defer cancel()
	return b.tun.FeatureGet(ctx, f)
}

func (b *linkBus) FeatureSet(ctx context.Context, f knxnetip.FeatureID, data []byte) error {
	if b.tun == nil {
		return errNoTunnel
	}
	ctx, cancel := b.with(ctx)
	defer cancel()
	return b.tun.FeatureSet(ctx, f, data)
}

// management is the device management connection to the interface (cEMI M_PropRead/M_PropWrite), opened at its first
// use with the tunnel's own settings; the caller holds mu.
func (b *linkBus) management(ctx context.Context) (*devmgmt.Conn, error) {
	if b.tun == nil {
		return nil, errNoTunnel
	}
	if b.dm != nil {
		select {
		case <-b.dm.Tunnel().Done():
			_ = b.dm.Close()
			b.dm = nil
		default:
			return b.dm, nil
		}
	}
	dm, err := devmgmt.Dial(ctx, b.addr, b.topts...)
	if err != nil {
		return nil, fmt.Errorf("the interface's device management connection: %w", explain(err))
	}
	b.dm = dm
	return dm, nil
}

func (b *linkBus) InterfaceRead(ctx context.Context, objType uint16, instance, pid uint8, start uint16, count uint8) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := b.with(ctx)
	defer cancel()
	dm, err := b.management(ctx)
	if err != nil {
		return nil, err
	}
	return dm.PropRead(ctx, objType, instance, pid, start, count)
}

func (b *linkBus) InterfaceWrite(ctx context.Context, objType uint16, instance, pid uint8, start uint16, count uint8, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := b.with(ctx)
	defer cancel()
	dm, err := b.management(ctx)
	if err != nil {
		return err
	}
	return dm.PropWrite(ctx, objType, instance, pid, start, count, data)
}
