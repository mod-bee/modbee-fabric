// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

// MostScanned is how many addresses one scan asks at most.
const MostScanned = 1024

// Found is a device a scan met.
type Found struct {
	Addr netip.Addr
	// MAC is known only on this computer's own networks.
	MAC net.HardwareAddr
	// Pings: it answered the ping, in Took. One that does not, and still has its address, is there all the same.
	Pings bool
	Took  time.Duration
}

// ErrTooMany: a scan of more than MostScanned addresses.
var ErrTooMany = errors.New("that is more addresses than one scan may ask")

// Hosts are the addresses of a network a device can have.
func Hosts(network netip.Prefix) ([]netip.Addr, error) {
	network = network.Masked()
	if !network.Addr().Is4() {
		return nil, errors.New("only an IPv4 network can be scanned")
	}
	if network.Bits() < 22 {
		return nil, ErrTooMany
	}
	var out []netip.Addr
	for a := network.Addr(); network.Contains(a); a = a.Next() {
		out = append(out, a)
	}
	// The network's own address and the one for everybody are no device's (a /31 and a /32 have neither).
	if network.Bits() < 31 {
		out = out[1 : len(out)-1]
	}
	return out, nil
}

// Scan pings the addresses one after the other, in the budget's time, a silent one once more, and says each device met
// and how many addresses are done. What is never touched, and this computer itself, is passed over.
func Scan(ctx context.Context, b *Budget, addrs []netip.Addr, wait time.Duration, met func(Found), done func(asked int)) error {
	if len(addrs) > MostScanned {
		return ErrTooMany
	}
	ports, err := Adapters()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		asked int
	)
	over := func(f *Found) {
		mu.Lock()
		defer mu.Unlock()
		if asked++; f != nil {
			met(*f)
		}
		done(asked)
	}
	// Each question waits for its turn here, one at a time: a tool used meanwhile waits behind one of them, not behind all.
	ask := func(to netip.Addr, answered func(Echoed)) error {
		free, err := b.Take(ctx, to)
		if err != nil {
			return err
		}
		wg.Go(func() {
			e, err := Echo(ctx, to, 0, wait)
			free()
			if err != nil {
				stop(err)
				return
			}
			answered(e)
		})
		return nil
	}
	var again []netip.Addr
	round := func(list []netip.Addr, last bool) error {
		for _, to := range list {
			err := ask(to, func(e Echoed) {
				f := Found{Addr: to, Pings: e.Answer == Replied, Took: e.Took}
				a, network, near := wire(ports, to)
				if near {
					var err error
					if f.MAC, err = holder(ctx, a, network.Addr(), to); err != nil {
						stop(err)
						return
					}
				}
				switch {
				case f.Pings || f.MAC != nil:
					over(&f)
				// On an own network nobody having the address is an answer; elsewhere a packet may have been lost.
				case last || near:
					over(nil)
				default:
					mu.Lock()
					again = append(again, to)
					mu.Unlock()
				}
			})
			if errors.As(err, new(ErrNeverTouch)) {
				over(nil)
				continue
			}
			if err != nil {
				wg.Wait()
				return context.Cause(ctx)
			}
		}
		wg.Wait()
		return context.Cause(ctx)
	}
	var list []netip.Addr
	for _, to := range addrs {
		if _, mine := own(ports, to); mine {
			over(nil)
		} else {
			list = append(list, to)
		}
	}
	if err := round(list, false); err != nil {
		return err
	}
	return round(again, true)
}
