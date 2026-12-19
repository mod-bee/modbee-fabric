// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package northbound is what the gateway's northbound servers (Modbus, OPC UA…) share: each is a process the agent
// runs from the release when an administrator switches it on (modbee-drivers --server <name>), configured only by its
// MODBEE_* environment, that talks only to gateway-core on this box — its internal API with the service token core
// gave it (header x-modbee-service), and core's live values over /api/v1/live — and stops when its stdin closes.
package northbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Header carries a server's service token on every call to core.
const Header = "x-modbee-service"

// Core is a server's link to gateway-core: its internal API under /api/v1/<name>/internal.
type Core struct {
	URL   string
	Token string
	// Name is the server's API name in core (modbus-server, opcua-server).
	Name string
	HTTP *http.Client
}

// Error is core's answer to a call it refused: its HTTP status and message.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("gateway-core answered %d: %s", e.Status, e.Message)
}

// Refused is whether core refused the call (an Error below 500: the tag is read only, the value out of range, no
// such tag): the same call is refused again. An error that did not reach core, or a 5xx, may pass later.
func Refused(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status < 500
}

// Call sends one request to the server's internal API (path under /internal) and decodes the answer into out.
func (c *Core) Call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+"/api/v1/"+c.Name+"/internal"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set(Header, c.Token)
	req.Header.Set("x-modbee-gw", "1")
	req.Header.Set("content-type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Message any `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := fmt.Sprint(e.Message)
		if list, ok := e.Message.([]any); ok {
			parts := make([]string, len(list))
			for i, p := range list {
				parts[i] = fmt.Sprint(p)
			}
			msg = strings.Join(parts, " ")
		}
		return &Error{Status: res.StatusCode, Message: msg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Env is a setting the agent passed: fallback when it is not set, and the process ends (exit 2) when there is
// neither — it was not started by the agent.
func Env(k, fallback, server string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	if fallback == "" {
		fmt.Fprintf(os.Stderr, "%s is not set: the %s is started by the gateway's agent\n", k, server)
		os.Exit(2)
	}
	return fallback
}

// Port is a port setting (Env), the process ending (exit 2) when it is not one.
func Port(k, fallback, server string) int {
	raw := Env(k, fallback, server)
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		fmt.Fprintf(os.Stderr, "%s %q is not a port\n", k, raw)
		os.Exit(2)
	}
	return p
}

// Count is a whole-number setting the agent may pass (0 or more): fallback when it is not set or not one.
func Count(k string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n >= 0 {
		return n
	}
	return fallback
}

// FromEnv is the link to core the agent configured: MODBEE_GW_CORE_URL and the server's token variable.
func FromEnv(name, tokenVar, server string) *Core {
	return &Core{URL: Env("MODBEE_GW_CORE_URL", "", server), Token: Env(tokenVar, "", server), Name: name, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// UntilStdinCloses is a context that ends when stdin closes (how the agent stops what it runs).
func UntilStdinCloses(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	return ctx, cancel
}
