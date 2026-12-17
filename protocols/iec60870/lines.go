// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"io"
	"sync"
)

// Lines are a serial-line driver's open connections by their settings. A serial line has one controlling station: a
// second Dial with the same settings (a browse or a test while the connection runs) shares the open connection instead
// of opening the line again, and the line closes with its last user.
type Lines[C io.Closer] struct {
	mu   sync.Mutex
	open map[string]*line[C]
}

type line[C io.Closer] struct {
	c     C
	users int
}

// Join is the open connection with these settings and the func that releases it, or ok false; one that failed is not
// joined (the new Dial opens the line again).
func (l *Lines[C]) Join(key string, failed func(C) bool) (c C, release func() error, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ln, ok := l.open[key]
	if !ok || failed(ln.c) {
		return c, nil, false
	}
	ln.users++
	return ln.c, l.releaser(key, ln), true
}

// Add keeps a new connection under its settings; the func releases it (the last release closes it).
func (l *Lines[C]) Add(key string, c C) func() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open == nil {
		l.open = map[string]*line[C]{}
	}
	ln := &line[C]{c: c, users: 1}
	l.open[key] = ln
	return l.releaser(key, ln)
}

func (l *Lines[C]) releaser(key string, ln *line[C]) func() error {
	var once sync.Once
	return func() error {
		var err error
		once.Do(func() {
			l.mu.Lock()
			ln.users--
			last := ln.users == 0
			if last && l.open[key] == ln {
				delete(l.open, key)
			}
			l.mu.Unlock()
			if last {
				err = ln.c.Close()
			}
		})
		return err
	}
}
