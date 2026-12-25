// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"net/netip"
	"time"
)

const (
	// MostHops is how many routers a way is followed through.
	MostHops = 30
	// quiet is after how many hops in a row with no answer the way is given up.
	quiet = 5
)

// Hop is one step of the way: the router that spoke (Echoed.Answer Expired), the end, or nobody (Silent).
type Hop struct {
	Number int
	Echoed
}

// Trace follows the way to an address, one router further each time, and says each step. It ends at the address, where
// somebody says the way ends, or after several steps that nobody answers: many routers never speak.
func Trace(ctx context.Context, b *Budget, to netip.Addr, wait time.Duration, each func(Hop)) error {
	silent := 0
	for n := 1; n <= MostHops && silent < quiet; n++ {
		h := Hop{Number: n}
		for try := 0; try < 2; try++ {
			done, err := b.Take(ctx, to)
			if err != nil {
				return err
			}
			h.Echoed, err = Echo(ctx, to, n, wait)
			done()
			if err != nil {
				return err
			}
			if h.Answer != Silent {
				break
			}
		}
		each(h)
		switch h.Answer {
		case Silent:
			silent++
		case Expired:
			silent = 0
		default:
			return nil
		}
	}
	return nil
}
