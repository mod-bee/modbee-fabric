// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Commands takes what core holds, answers each with the handler's result or its refusal (404 for ErrNotFound), with
// the server's token on every call.
func TestCommands(t *testing.T) {
	var mu sync.Mutex
	queue := []Command{
		{ID: "a", Kind: "disconnect", Args: json.RawMessage(`{"id":"7"}`)},
		{ID: "b", Kind: "disconnect", Args: json.RawMessage(`{"id":"8"}`)},
		{ID: "c", Kind: "reboot", Args: json.RawMessage(`{}`)},
	}
	answers := map[string]map[string]any{}
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(Header) != "tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/x-server/internal/commands":
			if r.URL.Query().Get("waitMs") == "" {
				t.Errorf("no wait asked")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": queue})
			queue = nil
		case r.Method == http.MethodPost:
			var a map[string]any
			_ = json.NewDecoder(r.Body).Decode(&a)
			answers[r.URL.Path[len("/api/v1/x-server/internal/commands/"):]] = a
			if len(answers) == 3 {
				close(done)
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	c := &Core{URL: srv.URL, Token: "tok", Name: "x-server", HTTP: &http.Client{Timeout: 5 * time.Second}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Commands(ctx, func(_ context.Context, cmd Command) (any, error) {
		var args struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(cmd.Args, &args)
		switch {
		case cmd.Kind != "disconnect":
			return nil, ErrUnknownCommand
		case args.ID == "7":
			return map[string]any{"ended": true}, nil
		default:
			return nil, fmt.Errorf("connection %s: %w", args.ID, ErrNotFound)
		}
	})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("not every command answered")
	}
	mu.Lock()
	defer mu.Unlock()
	if a := answers["a"]; a["ok"] != true || a["result"].(map[string]any)["ended"] != true {
		t.Fatalf("a: %v", a)
	}
	if b := answers["b"]; b["ok"] != false || b["status"] != float64(404) || b["error"] != "connection 8: not found" {
		t.Fatalf("b: %v", b)
	}
	if c := answers["c"]; c["ok"] != false || c["status"] != float64(400) {
		t.Fatalf("c: %v", c)
	}
}
