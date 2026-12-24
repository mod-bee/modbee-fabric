// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/mod-bee/modbee-fabric/vpn"
)

// siteLine is a line the device's runtime sends: its settings (first, and whenever they change) or a request as it came
// from the device's $vpn/request.
type siteLine struct {
	Config  *siteConfig     `json:"config,omitempty"`
	Request json.RawMessage `json:"request,omitempty"`
}

type siteConfig struct {
	Allowed  bool          `json:"allowed"`
	Networks []vpn.Network `json:"networks"`
	Ports    []vpn.Port    `json:"ports"`
	Host     string        `json:"host"`
	// Device is the MQTT login's topic prefix; a device with a password needs it.
	Device   string        `json:"device"`
	Password *vpn.Password `json:"password,omitempty"`
}

// runSite is a device's end for a runtime of another language: JSON lines on stdin (siteLine) and stdout ({"answer"} to
// publish on $vpn/response, {"state"} to keep on $vpn/state). What it logs goes to stderr. It ends every session when
// stdin closes. A new password holds for the opens after it, so it needs the program started again.
func runSite(in io.Reader, out io.Writer) error {
	var mu sync.Mutex
	enc := json.NewEncoder(out)
	say := func(v any) { mu.Lock(); defer mu.Unlock(); _ = enc.Encode(v) }
	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }

	var cmu sync.Mutex
	var cfg siteConfig
	offer := func() vpn.Offer {
		cmu.Lock()
		defer cmu.Unlock()
		return vpn.Offer{Allowed: cfg.Allowed, Networks: cfg.Networks, Ports: cfg.Ports, Host: cfg.Host, Device: cfg.Device}
	}
	var c *vpn.Controller
	var asked sync.WaitGroup
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var l siteLine
		if err := json.Unmarshal(lines.Bytes(), &l); err != nil {
			logf("a line that is not JSON: %v", err)
			continue
		}
		if l.Config != nil {
			cmu.Lock()
			cfg = *l.Config
			cmu.Unlock()
			if c == nil {
				var g vpn.Guard
				if cfg.Password != nil {
					pg, err := vpn.NewPasswordGuard(*cfg.Password)
					if err != nil {
						return err
					}
					g = pg
				}
				c = vpn.NewController(offer, g, func(s vpn.State) { say(map[string]any{"state": s}) }, logf)
			}
			c.Changed()
		}
		if len(l.Request) > 0 {
			if c == nil {
				return fmt.Errorf("a request came before the settings")
			}
			req := append([]byte(nil), l.Request...)
			asked.Add(1)
			go func() {
				defer asked.Done()
				say(map[string]any{"answer": json.RawMessage(c.Handle(req))})
			}()
		}
	}
	asked.Wait()
	if c != nil {
		c.Stop()
	}
	return lines.Err()
}
