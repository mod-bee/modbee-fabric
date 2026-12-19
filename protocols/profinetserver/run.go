// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinetserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"time"

	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/l2/osport"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/profinetrpc"
)

const (
	versionEvery  = time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// coreLink is the server's side of core's internal API (/api/v1/profinet-server/internal): the config (station,
// identity, the map), fetched again when its version changes; a controller's write, through core's one write path
// (checked, read back, audited as the PROFINET controller of that station name); its status every 5 s, for the Settings card. The
// values come from core's live values (/api/v1/live).
type coreLink struct{ c *northbound.Core }

// Write: core answers a write it refused (not an output, no such tag, the tag or its device refusing) with ok false,
// and one it could not take then (the tag's connection down, a timeout) with ok false and retry true.
func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) error {
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Retry bool   `json:"retry"`
	}
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return err
	}
	if !out.OK {
		if out.Retry {
			return errors.New(out.Error)
		}
		return refusal(out.Error)
	}
	return nil
}

// refusal is a write core refused: the same write is refused again.
type refusal string

func (r refusal) Error() string { return string(r) }

// refused is whether core refused a write (its answer, or a call it answered with 4xx), so it is not tried again.
func refused(err error) bool {
	var r refusal
	return errors.As(err, &r) || northbound.Refused(err)
}

func (l coreLink) config(ctx context.Context) (Config, error) {
	var cfg Config
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := l.c.Call(ctx, http.MethodGet, "/config", nil, &cfg)
	return cfg, err
}

func (l coreLink) version(ctx context.Context) (int, error) {
	var v struct {
		Version int `json:"version"`
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := l.c.Call(ctx, http.MethodGet, "/version", nil, &v)
	return v.Version, err
}

// OpenInterface opens a network interface for the device: its frames (raw Ethernet: CAP_NET_RAW, which the agent
// gives this server alone) and the address the operating system gave it.
func OpenInterface(name string) (Port, error) {
	if runtime.GOOS != "linux" {
		return Port{}, errors.New("the PROFINET server needs a Linux gateway (raw Ethernet): a gateway on Windows does not offer it")
	}
	if _, err := net.InterfaceByName(name); err != nil {
		return Port{}, fmt.Errorf("interface %q: %w", name, err)
	}
	var suite dcp.IPSuite
	if addr, mask, err := profinetrpc.InterfaceAddr(name); err == nil {
		suite = dcp.IPSuite{Addr: addr, Mask: mask, Gateway: netip.MustParseAddr("0.0.0.0")}
	}
	p, err := osport.Open(name, osport.Options{})
	if err != nil {
		return Port{}, fmt.Errorf("interface %s: %w (raw Ethernet needs CAP_NET_RAW: a Linux service holds it in its unit; in Docker cap_add NET_RAW gives it to a process running as root)", name, err)
	}
	mux := l2.NewMux(p)
	return Port{Mux: mux, IP: suite, Close: func() { _ = mux.Close() }}, nil
}

// Run is the PROFINET server as the agent runs it (modbee-drivers --server profinet): the interface, the map (no device
// answers before it), then the device until ctx ends. It returns an error only when it cannot open the interface.
func Run(ctx context.Context, c *northbound.Core, version, iface, gsdmlPath string, logf func(string, ...any)) error {
	link := coreLink{c}
	report := func(s *Server) {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		_ = c.Call(rctx, http.MethodPost, "/status", s.Status(), nil)
	}
	port, err := OpenInterface(iface)
	if err != nil {
		s := New(link, Port{}, "", version, logf)
		s.Fail("%v", err)
		report(s)
		return err
	}
	defer port.Close()
	s := New(link, port, gsdmlPath, version, logf)
	for {
		cfg, err := link.config(ctx)
		if err == nil {
			if err = s.SetConfig(cfg); err == nil {
				break
			}
		}
		logf("waiting for gateway-core's config: %v", err)
		s.Fail("the config was not taken: %v", err)
		report(s)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	logf("ModBee PROFINET server %s answering on %s as %s", version, iface, s.Status().StationName)
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go follow(ctx, link, s, logf)
	go func() {
		t := time.NewTicker(statusEvery)
		defer t.Stop()
		report(s)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				report(s)
			}
		}
	}()
	s.Run(ctx) // until ctx ends; it closes the device before the interface closes
	return nil
}

// follow takes a new config when its version changes.
func follow(ctx context.Context, link coreLink, s *Server, logf func(string, ...any)) {
	t := time.NewTicker(versionEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		v, err := link.version(ctx)
		if err != nil || v == s.Version() {
			continue
		}
		cfg, err := link.config(ctx)
		if err == nil {
			err = s.SetConfig(cfg)
		}
		if err != nil {
			s.Fail("the new config was not taken: %v", err)
		} else {
			logf("config %d taken (%d points)", cfg.Version, len(cfg.Points))
		}
	}
}
