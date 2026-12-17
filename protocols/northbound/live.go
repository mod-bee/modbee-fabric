// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Value is a tag's live value as core sends it: the value, its quality (OPC DA codes: 192 good…) and when it was
// read (Unix ms).
type Value struct {
	ID string `json:"id"`
	V  any    `json:"v"`
	Q  int    `json:"q"`
	T  int64  `json:"t"`
}

// liveFrame is the part of a message on /api/v1/live a server reads.
type liveFrame struct {
	Type   string  `json:"type"`
	Values []Value `json:"values"`
}

// liveReadLimit bounds one message: the first one holds every tag's value.
const liveReadLimit = 256 << 20

// Live follows every tag's live value on core's /api/v1/live with the server's token until ctx ends: each message's
// values go to onValues (the first holds them all), and up tells whether the stream is open (false when core went
// away; it reconnects every two seconds).
func (c *Core) Live(ctx context.Context, onValues func([]Value), up func(bool)) {
	url := "ws" + strings.TrimPrefix(c.URL, "http") + "/api/v1/live"
	for ctx.Err() == nil {
		c.liveOnce(ctx, url, onValues, up)
		up(false)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *Core) liveOnce(ctx context.Context, url string, onValues func([]Value), up func(bool)) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	ws, _, err := websocket.Dial(dctx, url, &websocket.DialOptions{HTTPHeader: http.Header{Header: []string{c.Token}}})
	cancel()
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(liveReadLimit)
	sub, _ := json.Marshal(map[string]any{"type": "subscribe", "ids": "*"})
	if err := ws.Write(ctx, websocket.MessageText, sub); err != nil {
		return
	}
	up(true)
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		var f liveFrame
		if json.Unmarshal(data, &f) != nil || f.Type != "values" || len(f.Values) == 0 {
			continue
		}
		onValues(f.Values)
	}
}
