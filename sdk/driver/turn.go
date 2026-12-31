// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"sync"
)

// Turn lets one caller at a time through: an integer that is read, changed and written back to set one of its bits must
// not be so twice at once, or one bit undoes the other. The zero Turn is ready to use.
type Turn struct {
	once sync.Once
	ch   chan struct{}
}

// Take waits for the turn, at most as long as ctx; the function it returns gives it back.
func (t *Turn) Take(ctx context.Context) (func(), error) {
	t.once.Do(func() { t.ch = make(chan struct{}, 1) })
	select {
	case t.ch <- struct{}{}:
		return func() { <-t.ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
