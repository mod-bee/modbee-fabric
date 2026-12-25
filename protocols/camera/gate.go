// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// pullJudged is how long a pull keeps the turn when it is not answered: a camera refuses a sign-in at once, and
	// answers a pull it took when an event comes.
	pullJudged = 300 * time.Millisecond
	// proofLasts is how long after a proven sign-in a refusal is one of rights.
	proofLasts = time.Second
)

// gate lets the requests of one connection that carry the sign-in through one at a time, so that a password changed on
// the camera is refused once, not once by every request under way: many cameras lock an account after three. The next
// one goes when the last was answered; a pull, which waits for events, gives its turn up after pullJudged.
//
// Every refusal has one meaning by the time it is read, as nothing may be tried again to learn it:
//   - a nonce too old, or a clock that moved: each signed request has a challenge, or the clock, read just before it;
//   - a user without the right for an operation: the first use of each operation follows a proof of the sign-in within
//     proofLasts. A refusal of any other is one of the sign-in, and shuts the gate for good.
type gate struct {
	turn chan struct{} // holds one: the turn

	mu     sync.Mutex
	kept   *signIns
	key    [32]byte
	proof  *request           // a request that is refused without a right sign-in; nil: none is known
	proven time.Time          // when the proof was last served
	served map[[2]string]bool // the operations served to this sign-in, by service and name
	on     bool               // the sign-in was taken: refusals are judged here
	why    error              // why the gate is shut
}

func newGate() gate { return gate{turn: make(chan struct{}, 1)} }

// opens starts judging refusals, the sign-in having been taken.
func (g *gate) opens(kept *signIns, key [32]byte, proof *request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.kept, g.key, g.proof, g.proven, g.on, g.served = kept, key, proof, time.Now(), true, map[[2]string]bool{}
}

// shut is why the camera no longer takes the sign-in, or nil.
func (g *gate) shut() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.why
}

// take waits for the turn; the function it returns gives it up, and may be called again.
func (g *gate) take(ctx context.Context) (func(), error) {
	select {
	case g.turn <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-g.turn }) }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("the camera was still busy with the requests before this one: %w", ctx.Err())
	}
}

func (r request) name() [2]string { return [2]string{r.at.Path, r.op} }

// wants is the proof to send before a request, or nil; `proven`: a refusal of the request is one of rights.
func (g *gate) wants(r request) (proof *request, proven bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case !g.on || g.served[r.name()] || g.proof == nil:
		return nil, false
	case time.Since(g.proven) < proofLasts:
		return nil, true
	}
	return g.proof, true
}

// signed sends a request with the sign-in, in its turn.
func (c *client) signed(ctx context.Context, r request) (*node, error) {
	leave, err := c.gate.take(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	proof, proven := c.gate.wants(r)
	if proof != nil {
		if _, err := c.judged(ctx, *proof, false, nil); !taken(err) {
			return nil, err
		}
	}
	var sent func()
	if r.wait > 0 {
		sent = func() { time.AfterFunc(pullJudged, leave) }
	}
	return c.judged(ctx, r, proven, sent)
}

// taken: the camera took the request's sign-in, whatever it then said of the request.
func taken(err error) bool {
	var no *refusal
	return err == nil || answered(err) && !errors.As(err, &no)
}

// judged sends a request with a sign-in that can only be refused for itself, and keeps what the answer says of it.
func (c *client) judged(ctx context.Context, r request, proven bool, sent func()) (*node, error) {
	c.mu.Lock()
	mode, reads := c.mode, c.timed && !c.ours
	c.mu.Unlock()
	var by *challenge
	var err error
	switch {
	case mode == signDigest:
		if by, err = c.challenge(ctx); err != nil {
			return nil, c.judge(r, proven, err)
		}
	case mode == signToken && reads:
		if err = c.clock(ctx); err != nil && !answered(err) {
			return nil, err
		}
	}
	out, err := c.once(ctx, r, mode, by, sent)
	var no *refusal
	if mode == signDigest && errors.As(err, &no) && no.digest != nil && (by == nil || no.digest.stale) {
		// The sign-in was not judged: none was sent, or its nonce was too old.
		out, err = c.once(ctx, r, mode, no.digest, sent)
	}
	return out, c.judge(r, proven, err)
}

// challenge asks for a Digest challenge by a request without a sign-in, which no camera counts as a wrong one. nil: the
// camera asks for no sign-in there.
func (c *client) challenge(ctx context.Context) (*challenge, error) {
	r := op(nil, nsDevice, "GetDeviceInformation", "")
	r.at, r.unsign = c.device, true
	_, err := c.once(ctx, r, signNone, nil, nil)
	var no *refusal
	switch {
	case errors.As(err, &no) && no.locked:
		return nil, no
	case errors.As(err, &no):
		return no.digest, nil
	case err != nil && !answered(err):
		return nil, err
	}
	return nil, nil
}

// judge takes what an answer says of the sign-in, and returns the answer's error as it is.
func (c *client) judge(r request, proven bool, err error) error {
	g := &c.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.on || g.why != nil {
		return err
	}
	isProof := g.proof != nil && g.proof.name() == r.name()
	var no *refusal
	switch {
	case !errors.As(err, &no):
		if taken(err) && isProof {
			g.proven = time.Now()
		}
		if err == nil {
			g.served[r.name()] = true
			if g.proof == nil && r.op == "GetProfiles" {
				g.proof, g.proven = &r, time.Now()
			}
		}
	case proven && !g.proven.IsZero() && !no.locked && !isProof && !g.served[r.name()]:
		// A right this user lacks. No other refusal rests on the same proof.
		g.proven = time.Time{}
	default:
		g.why = c.refusedBecause(no)
		g.kept.refuse(g.key, g.why, no.locked)
	}
	return err
}
