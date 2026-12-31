// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canlink

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/slcan"
)

// An slcan adapter is one serial port or one TCP connection: whoever opens it has it alone. The connections and roles
// of this program that name the same adapter share it, as they share a CAN interface of the operating system: each has
// a port, which gets the bus's frames and those the other ports send. A browse or a test so works beside the
// connection that is open.
var adapters = struct {
	sync.Mutex
	open map[string]*adapter
}{open: map[string]*adapter{}}

type adapter struct {
	name string
	// opening is held while the adapter is being opened or closed, so that the next to open it waits for that.
	opening sync.Mutex
	users   int // ports, and those waiting to be one (guarded by adapters)

	conn *slcan.Conn
	cfg  slcan.Config
	stop context.CancelFunc

	mu    sync.RWMutex
	ports map[*Port]bool
	gone  error
}

// Port is one user's part of a shared slcan adapter.
type Port struct {
	a      *adapter
	rx     chan canbus.Frame
	gone   error // why rx ended, set before it does
	closed chan struct{}
	once   sync.Once

	drops, txFrames, txBytes, rxFrames, rxBytes, rxErrors, txErrors atomic.Uint64
}

// queue is how many frames a port holds for its reader.
const queue = 4096

// share gives a port of the adapter called name, which dial opens when nobody has it open.
func share(name string, cfg slcan.Config, dial func() (canbus.Transport, error)) (canbus.Transport, error) {
	adapters.Lock()
	a := adapters.open[name]
	if a == nil {
		a = &adapter{name: name, ports: map[*Port]bool{}}
		adapters.open[name] = a
	}
	a.users++
	adapters.Unlock()

	a.opening.Lock()
	defer a.opening.Unlock()
	a.mu.RLock()
	lost := a.gone != nil
	a.mu.RUnlock()
	if a.conn != nil && lost {
		a.shut()
	}
	if a.conn == nil {
		t, err := dial()
		if err != nil {
			a.leave()
			return nil, err
		}
		c, ok := t.(*slcan.Conn)
		if !ok {
			a.leave()
			return t, nil
		}
		// Its error and state records come through as error frames.
		if err := c.SetFilters(ErrorFrames); err != nil {
			_ = c.Close()
			a.leave()
			return nil, err
		}
		ctx, stop := context.WithCancel(context.Background())
		a.mu.Lock()
		a.conn, a.cfg, a.stop, a.gone, a.ports = c, cfg, stop, nil, map[*Port]bool{}
		a.mu.Unlock()
		go a.receive(ctx, c)
	} else if err := a.agrees(cfg); err != nil {
		a.leave()
		return nil, err
	}
	p := &Port{a: a, rx: make(chan canbus.Frame, queue), closed: make(chan struct{})}
	a.mu.Lock()
	a.ports[p] = true
	a.mu.Unlock()
	return p, nil
}

// agrees says why somebody with other settings cannot share the open adapter: a bus has one bitrate.
func (a *adapter) agrees(cfg slcan.Config) error {
	switch {
	case cfg.Bitrate != 0 && a.cfg.Bitrate != 0 && cfg.Bitrate != a.cfg.Bitrate:
		return fmt.Errorf("another connection has it open at %d bit/s, not %d: one adapter has one bitrate", a.cfg.Bitrate, cfg.Bitrate)
	case cfg.DataBitrate != 0 && a.cfg.DataBitrate != 0 && cfg.DataBitrate != a.cfg.DataBitrate:
		return fmt.Errorf("another connection has it open at a data bitrate of %d bit/s, not %d: one adapter has one", a.cfg.DataBitrate, cfg.DataBitrate)
	case a.cfg.ListenOnly && !cfg.ListenOnly:
		return errors.New("another connection has it open to listen only, and the adapter then sends nothing")
	}
	return nil
}

// leave takes one user off; the last one closes the adapter. The caller holds opening.
func (a *adapter) leave() {
	adapters.Lock()
	a.users--
	last := a.users == 0
	adapters.Unlock()
	if !last {
		return
	}
	a.shut()
	// Whoever wants it meanwhile waits for opening, and finds it closed.
	adapters.Lock()
	if a.users == 0 {
		delete(adapters.open, a.name)
	}
	adapters.Unlock()
}

func (a *adapter) shut() {
	if a.conn != nil {
		a.stop()
		_ = a.conn.Close()
		a.mu.Lock()
		a.conn = nil
		a.mu.Unlock()
	}
}

func (a *adapter) receive(ctx context.Context, c *slcan.Conn) {
	for {
		var f canbus.Frame
		if err := c.Receive(ctx, &f); err != nil {
			a.mu.Lock()
			if a.conn == c {
				a.gone = err
				for p := range a.ports {
					p.gone = err
					close(p.rx)
				}
				a.ports = map[*Port]bool{}
			}
			a.mu.Unlock()
			return
		}
		a.deliver(&f, nil)
	}
}

func (a *adapter) deliver(f *canbus.Frame, but *Port) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for p := range a.ports {
		if p == but {
			continue
		}
		select {
		case p.rx <- *f:
		default:
			p.drops.Add(1)
		}
	}
}

// State is what the adapter's records say of its controller, with the error counters.
func (p *Port) State() (canbus.State, int, int) {
	if c := p.conn(); c != nil {
		return c.State()
	}
	return canbus.StateDown, 0, 0
}

func (p *Port) conn() *slcan.Conn {
	p.a.mu.RLock()
	defer p.a.mu.RUnlock()
	return p.a.conn
}

func (p *Port) Send(ctx context.Context, f *canbus.Frame) error {
	select {
	case <-p.closed:
		return canbus.ErrClosed
	default:
	}
	c := p.conn()
	if c == nil {
		return canbus.ErrClosed
	}
	if err := c.Send(ctx, f); err != nil {
		p.txErrors.Add(1)
		return err
	}
	p.txFrames.Add(1)
	p.txBytes.Add(uint64(f.Len))
	sent := *f
	sent.Timestamp = time.Now()
	p.a.deliver(&sent, p)
	return nil
}

func (p *Port) Receive(ctx context.Context, f *canbus.Frame) error {
	select {
	case g, open := <-p.rx:
		if !open {
			return p.gone
		}
		*f = g
		if g.Flags&canbus.FlagError != 0 {
			p.rxErrors.Add(1)
		} else {
			p.rxFrames.Add(1)
			p.rxBytes.Add(uint64(g.Len))
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closed:
		return canbus.ErrClosed
	}
}

func (p *Port) Close() error {
	p.once.Do(func() {
		close(p.closed)
		p.a.opening.Lock()
		defer p.a.opening.Unlock()
		p.a.mu.Lock()
		delete(p.a.ports, p)
		p.a.mu.Unlock()
		p.a.leave()
	})
	return nil
}

func (p *Port) Name() string { return p.a.name }

func (p *Port) Capabilities() canbus.Capabilities {
	return canbus.Capabilities{FD: true, ErrorFrames: true, Physical: true}
}

func (p *Port) Stats() canbus.Stats {
	return canbus.Stats{TxFrames: p.txFrames.Load(), TxBytes: p.txBytes.Load(), RxFrames: p.rxFrames.Load(), RxBytes: p.rxBytes.Load(),
		RxErrors: p.rxErrors.Load(), TxErrors: p.txErrors.Load(), Dropped: p.drops.Load()}
}

func (p *Port) Drops() (uint64, canbus.DropReason) { return p.drops.Load(), canbus.DropQueueFull }
