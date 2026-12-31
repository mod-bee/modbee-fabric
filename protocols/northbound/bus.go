// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

const (
	versionEvery = time.Second
	statusEvery  = 5 * time.Second
	busEvery     = time.Second
	configBudget = 10 * time.Second
	writeBudget  = 5 * time.Second
)

// WriteTag writes a value to a tag through core's one write path: checked, read back, audited as client's.
func (c *Core) WriteTag(ctx context.Context, tagID string, v any, client string) error {
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return err
	}
	if !out.OK {
		return errors.New(out.Error)
	}
	return nil
}

// Inbox are the values received for tags, on their way through core: one at a time, so that core never gets a row's older
// value after its newer one, and only the newest of each row (K) that waits.
type Inbox[K comparable] struct {
	// Write writes one. It says itself what went wrong.
	Write func(ctx context.Context, row K, value any, from string)

	mu      sync.Mutex
	queue   []received[K]
	at      map[K]int
	writing bool
}

type received[K comparable] struct {
	row   K
	value any
	from  string
}

// Put adds a row's value, after the ones that wait, or in place of the same row's.
func (b *Inbox[K]) Put(row K, value any, from string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i, ok := b.at[row]; ok {
		b.queue[i] = received[K]{row, value, from}
	} else {
		if b.at == nil {
			b.at = map[K]int{}
		}
		b.at[row] = len(b.queue)
		b.queue = append(b.queue, received[K]{row, value, from})
	}
	if !b.writing {
		b.writing = true
		go b.write()
	}
}

func (b *Inbox[K]) write() {
	for {
		b.mu.Lock()
		batch := b.queue
		b.queue, b.at = nil, nil
		b.writing = len(batch) > 0
		b.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		for _, r := range batch {
			ctx, cancel := context.WithTimeout(context.Background(), writeBudget)
			b.Write(ctx, r.row, r.value, r.from)
			cancel()
		}
	}
}

// BusRole is a server role on a bus, which is opened and closed under it. RunBus calls SetConfig, Start, Up and Stop one
// at a time.
type BusRole[C any] interface {
	SetConfig(C) error
	Version() int // the config's
	SetValues([]Value)
	SetStale()
	Start() error
	Up() bool // false: the bus went away and was closed
	Stop()
	Fail(format string, a ...any)
}

// RunBus runs a role on a bus as the agent does: core's config first (nothing is sent before it) and again when its
// version changes, the live values, and the bus until ctx ends, opened again every second when it is not there. status is
// posted to core every 5 s; points is how many a config has, for the log.
func RunBus[C any](ctx context.Context, c *Core, s BusRole[C], points func(C) int, status func() any, logf func(string, ...any)) {
	config := func() (C, error) {
		var cfg C
		ctx, cancel := context.WithTimeout(ctx, configBudget)
		defer cancel()
		err := c.Call(ctx, http.MethodGet, "/config", nil, &cfg)
		return cfg, err
	}
	// bus is held by who opens or closes it: a new config joins it again, and so does the loop below when it went away.
	var bus sync.Mutex
	for {
		cfg, err := config()
		if err == nil {
			err = s.SetConfig(cfg)
		}
		if err == nil {
			break
		}
		logf("waiting for gateway-core's config: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go func() {
		t := time.NewTicker(versionEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			var v struct {
				Version int `json:"version"`
			}
			vctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := c.Call(vctx, http.MethodGet, "/version", nil, &v)
			cancel()
			if err != nil || v.Version == s.Version() {
				continue
			}
			cfg, err := config()
			if err == nil {
				bus.Lock()
				if ctx.Err() == nil {
					err = s.SetConfig(cfg)
				}
				bus.Unlock()
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				s.Fail("the new config was not taken: %v", err)
				continue
			}
			logf("config %d taken (%d points)", s.Version(), points(cfg))
		}
	}()
	look, report := time.NewTicker(busEvery), time.NewTicker(statusEvery)
	defer look.Stop()
	defer report.Stop()
	up := false
	for {
		bus.Lock()
		if !up {
			if err := s.Start(); err != nil {
				s.Fail("the bus: %v", err)
			} else {
				up = true
				logf("on the bus")
			}
		} else if !s.Up() {
			up = false
			s.Fail("the bus went away; opening it again")
		}
		bus.Unlock()
		select {
		case <-ctx.Done():
			bus.Lock()
			defer bus.Unlock()
			s.Stop()
			return
		case <-report.C:
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = c.Call(rctx, http.MethodPost, "/status", status(), nil)
			cancel()
		case <-look.C:
		}
	}
}
