// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// Command is an action a person took on the running server in core (end a client's connection…): core holds it until
// the process takes it from /internal/commands, and waits for its answer at /internal/commands/<id>.
type Command struct {
	ID   string          `json:"id"`
	Kind string          `json:"kind"`
	Args json.RawMessage `json:"args"`
}

// ErrNotFound is a command's answer when what it names is not there (a connection that already closed): core
// answers the person with 404.
var ErrNotFound = errors.New("not found")

// ErrUnknownCommand is the answer to a command kind the server does not take.
var ErrUnknownCommand = errors.New("this server does not take that command")

// commandWaitMs is how long core holds a /commands request open when it has no command (below the HTTP client's
// timeout).
const commandWaitMs = "10000"

// CommandHandler carries out one command: its result (shown to the person), or why not (ErrNotFound for 404).
type CommandHandler func(ctx context.Context, cmd Command) (any, error)

// Commands takes core's commands until ctx ends, one at a time, and answers each with handle's result: it asks core
// for the next ones (core holds the request until one comes, or answers none after a few seconds) and, when core is
// away, asks again every two seconds.
func (c *Core) Commands(ctx context.Context, handle CommandHandler) {
	for ctx.Err() == nil {
		var out struct {
			Commands []Command `json:"commands"`
		}
		err := c.Call(ctx, http.MethodGet, "/commands?waitMs="+commandWaitMs, nil, &out)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		for _, cmd := range out.Commands {
			c.answer(ctx, cmd, handle)
		}
	}
}

func (c *Core) answer(ctx context.Context, cmd Command, handle CommandHandler) {
	result, err := handle(ctx, cmd)
	body := map[string]any{"ok": err == nil}
	if err != nil {
		body["error"] = err.Error()
		if errors.Is(err, ErrNotFound) {
			body["status"] = http.StatusNotFound
		} else {
			body["status"] = http.StatusBadRequest
		}
	} else {
		body["result"] = result
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = c.Call(actx, http.MethodPost, "/commands/"+url.PathEscape(cmd.ID), body, nil)
}
