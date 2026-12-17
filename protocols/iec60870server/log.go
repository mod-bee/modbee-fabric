// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870server

import (
	"context"
	"log/slog"
	"sort"
)

// LogHandler passes the library's warnings and errors to a server's log.
func LogHandler(logf func(string, ...any)) slog.Handler { return logHandler{logf} }

type logHandler struct{ logf func(string, ...any) }

func (h logHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (h logHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make([]string, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a.Key+"="+a.Value.String())
		return true
	})
	sort.Strings(attrs)
	h.logf("%s %v", r.Message, attrs)
	return nil
}
func (h logHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h logHandler) WithGroup(string) slog.Handler      { return h }
