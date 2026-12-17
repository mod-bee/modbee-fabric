// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-iec61850/rsession"
	"github.com/otfabric/go-iec61850/sv"
)

// openGOOSE and openSV open a network interface for GOOSE and SV frames (raw Ethernet).
var (
	openGOOSE = goose.Open
	openSV    = sv.Open
)

// hasBlocks tells whether the model has GOOSE (GSEControl) or Sampled Values (SampledValueControl) control blocks.
func (m *model) hasBlocks() (gse, smv bool) {
	for _, ap := range m.ied.AccessPoints {
		if ap.Name != m.ap || ap.Server == nil {
			continue
		}
		for _, ld := range ap.Server.LDevices {
			if ld.LN0 != nil {
				gse = gse || len(ld.LN0.GSEControls) > 0
				smv = smv || len(ld.LN0.SMVControls) > 0
			}
		}
	}
	return gse, smv
}

// macAlgorithm is a signature's name as rsession takes it.
func macAlgorithm(name string) rsession.MACAlgorithm {
	switch name {
	case "hmac-sha256-80":
		return rsession.MACHMACSHA256_80
	case "hmac-sha256-256":
		return rsession.MACHMACSHA256_256
	}
	return rsession.MACHMACSHA256_128
}

// routed opens a bus as R-GOOSE or R-SV over UDP (si), signed with its key (none: unsecured).
func routed(b Bus, si rsession.SessionID) (*rsession.Transport, error) {
	cfg := rsession.Config{SI: si, MulticastTTL: b.TTL}
	ap, err := netip.ParseAddrPort(b.Remote)
	if err != nil {
		addrs, rerr := net.ResolveUDPAddr("udp", b.Remote)
		if rerr != nil {
			return nil, fmt.Errorf("%q: %w", b.Remote, rerr)
		}
		ap = addrs.AddrPort()
	}
	cfg.RemoteAddr = ap
	if b.KeyID == 0 {
		cfg.Insecure = true
	} else {
		material, err := hex.DecodeString(b.Key)
		if err != nil {
			return nil, errors.New("the key is not hex")
		}
		keys, err := rsession.NewKeyRing(rsession.Key{ID: b.KeyID, Material: material, MAC: macAlgorithm(b.MAC)})
		if err != nil {
			return nil, err
		}
		cfg.Keys = keys
	}
	return rsession.Open(cfg)
}

// ethernet is why a gateway cannot send Ethernet frames, or nil.
func ethernet(what, iface string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("%s as Ethernet frames needs a Linux gateway: on this gateway publish it routed, over UDP", what)
	}
	if strings.TrimSpace(iface) == "" {
		return fmt.Errorf("%s as Ethernet frames needs the network interface it is sent on", what)
	}
	return nil
}

// startPublishers publishes the model's GOOSE and SV control blocks on their buses (a bus not set: not published).
// The library sends a GOOSE state again on every change of its data set with the retransmission of IEC 61850-8-1
// (MinTime doubling to MaxTime), and SV at the control block's sample rate; a client enables, disables and
// reconfigures them through the GoCB and MSVCB over MMS.
func (s *Server) startPublishers(c Config, r *running) error {
	gse, smv := r.model.hasBlocks()
	var errs []error
	if gse && c.GOOSE.Transport != "" {
		var tr goose.Transport
		var err error
		if c.GOOSE.Transport == "udp" {
			tr, err = routed(c.GOOSE, rsession.SIGOOSE)
		} else if err = ethernet("GOOSE", c.GOOSE.Interface); err == nil {
			tr, err = openGOOSE(c.GOOSE.Interface, goose.TransportOptions{})
			if err != nil {
				err = fmt.Errorf("%w (raw Ethernet: the gateway gives its IEC 61850 server CAP_NET_RAW; in Docker add cap_add NET_RAW)", err)
			}
		}
		if err == nil {
			var e *iec.GOOSEEngine
			if e, err = r.srv.EnableGOOSE(iec.GOOSEOptions{Transport: tr}); err == nil {
				r.goose = e.ControlBlocks()
				r.closers = append(r.closers, e.Stop, func() { _ = tr.Close() })
			} else {
				_ = tr.Close()
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("GOOSE is not published: %w", err))
		}
	}
	if smv && c.SV.Transport != "" {
		var tr sv.Transport
		var err error
		if c.SV.Transport == "udp" {
			tr, err = routed(c.SV, rsession.SISV)
		} else if err = ethernet("Sampled Values", c.SV.Interface); err == nil {
			tr, err = openSV(c.SV.Interface, sv.TransportOptions{})
			if err != nil {
				err = fmt.Errorf("%w (raw Ethernet: the gateway gives its IEC 61850 server CAP_NET_RAW; in Docker add cap_add NET_RAW)", err)
			}
		}
		if err == nil {
			var e *iec.SVEngine
			if e, err = r.srv.EnableSV(iec.SVOptions{Transport: tr}); err == nil {
				r.sv = e.ControlBlocks()
				r.closers = append(r.closers, e.Stop, func() { _ = tr.Close() })
			} else {
				_ = tr.Close()
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("Sampled Values are not published: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (r *running) stopPublishers() {
	for _, c := range r.closers {
		c()
	}
	r.closers = nil
}
