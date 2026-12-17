// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

// What a driver host says about its connections, for the gateway's Logs page.
//
// The log: structured lines on stderr (log/slog's text form: `level=WARN msg="read failed" connection=… error=…`) —
// a link going up or down with why, a read or write the device failed — each (connection, message) at most once per
// LogEvery, so a scan failing every 100 ms is one line, not thousands. The agent stamps each line with its time.
//
// The trace: what went to a device and what came back, for one connection while a lease on it lasts (Diagnostics).
// The host notes every dial, read and write itself; a driver adds its wire frames with Trace. Nothing is gathered
// while no lease is held.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// LogEvery is how often one connection's same message may be logged again.
const LogEvery = 30 * time.Second

// MaxLease is the longest a trace runs on one request.
const MaxLease = time.Hour

var logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
	Level: slog.LevelInfo,
	// The agent stamps each line as it arrives: no second time.
	ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if len(groups) == 0 && a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	},
}))

var (
	logMu   sync.Mutex
	logLast = map[string]time.Time{}
)

// say logs a connection's message unless the same one was logged within LogEvery.
func say(level slog.Level, connection, msg string, attrs ...any) {
	key := connection + "\x00" + msg
	now := time.Now()
	logMu.Lock()
	if at, ok := logLast[key]; ok && now.Sub(at) < LogEvery {
		logMu.Unlock()
		return
	}
	logLast[key] = now
	if len(logLast) > 10_000 {
		for k, at := range logLast {
			if now.Sub(at) >= LogEvery {
				delete(logLast, k)
			}
		}
	}
	logMu.Unlock()
	logger.Log(context.Background(), level, msg, append([]any{"connection", connection}, attrs...)...)
}

// ── the trace ──

type tracer struct {
	ch    chan *pb.DiagEvent
	until time.Time
}

var (
	traceMu sync.Mutex
	traces  = map[string]map[*tracer]struct{}{}
)

// Tracing says whether anyone follows this connection now (a driver can skip building a frame's note when not).
func Tracing(connection string) bool {
	traceMu.Lock()
	defer traceMu.Unlock()
	return len(traces[connection]) > 0
}

// Trace notes one exchange with the device on a traced connection: direction "tx" (sent), "rx" (received) or ""
// (a note), the bytes on the wire when the driver has them, and words. A no-op while nobody traces the connection.
func Trace(connection, direction string, frame []byte, note string) {
	traceMu.Lock()
	set := traces[connection]
	if len(set) == 0 {
		traceMu.Unlock()
		return
	}
	now := time.Now()
	ev := &pb.DiagEvent{AtMs: now.UnixMilli(), Direction: direction, Frame: frame, Note: note}
	for t := range set {
		if now.After(t.until) {
			continue
		}
		select {
		case t.ch <- ev:
		default: // a slow reader misses frames, never stalls the device
		}
	}
	traceMu.Unlock()
}

// follow starts a trace of one connection for `lease`; the stop ends it early.
func follow(connection string, lease time.Duration) (*tracer, func()) {
	if lease <= 0 || lease > MaxLease {
		lease = MaxLease
	}
	t := &tracer{ch: make(chan *pb.DiagEvent, 1024), until: time.Now().Add(lease)}
	traceMu.Lock()
	if traces[connection] == nil {
		traces[connection] = map[*tracer]struct{}{}
	}
	traces[connection][t] = struct{}{}
	traceMu.Unlock()
	return t, func() {
		traceMu.Lock()
		delete(traces[connection], t)
		if len(traces[connection]) == 0 {
			delete(traces, connection)
		}
		traceMu.Unlock()
	}
}

// addresses names a read's or write's points for a note (the first few, then how many more).
func addresses(items []*pb.Item) string {
	var b strings.Builder
	for i, it := range items {
		if i == 4 {
			fmt.Fprintf(&b, " … +%d", len(items)-4)
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(it.GetAddress())
	}
	return b.String()
}
