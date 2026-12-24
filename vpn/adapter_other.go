// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux && !windows && !darwin

package vpn

import (
	"errors"
	"net/netip"

	"golang.zx2c4.com/wireguard/tun"
)

var errNoAdapter = errors.New("a network adapter for the VPN is made on Linux, Windows and macOS only")

type other struct{}

func thisComputer() computer { return other{} }

func (other) ready() error                              { return errNoAdapter }
func (other) routes() ([]route, error)                  { return nil, errNoAdapter }
func (other) best(netip.Addr) (route, bool, error)      { return route{}, false, errNoAdapter }
func (other) tunnel() (tun.Device, int, error)          { return nil, 0, errNoAdapter }
func (other) address(tun.Device, int, netip.Addr) error { return errNoAdapter }
func (other) add(route) error                           { return errNoAdapter }
func (other) remove(route) error                        { return errNoAdapter }
