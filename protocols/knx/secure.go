// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

// KNX Secure (knx.go): a KNX IP Secure tunnel or secure routing, and KNX Data Secure groups and devices, from an ETS
// keyring (.knxkeys and its password) or from a tunnel user's passwords / the backbone key typed in.

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/datasecure"
	"github.com/otfabric/go-knx/keyring"
	"github.com/otfabric/go-knx/secure"
)

// The connection's security (Config.Security).
const (
	securityNone     = "none"
	securityKeyring  = "keyring"
	securityPassword = "password"
)

// secrets is what a connection's security gives its link.
type secrets struct {
	// tunnel: the KNX IP Secure tunnel user; nil for a plain tunnel. management: the interface's management user (user
	// 1) for its device management connection, from the keyring; nil: the tunnel user's.
	tunnel     *secure.Credentials
	management *secure.Credentials
	// backbone: the secure routing key and latency tolerance; nil for plain routing.
	backbone *secure.Key
	latency  time.Duration
	// groups: the Data Secure groups (and the devices' tool keys), from a keyring; nil without one.
	groups *datasecure.Table
	tools  map[knx.IndividualAddress]datasecure.Key
}

// sequenceStart is where this gateway's Data Secure sequence numbers start: the milliseconds since 1970, so a
// restarted gateway goes on above every number it sent before (devices refuse a number they have seen) as long as it
// sends fewer than a thousand secured telegrams a second on average.
func sequenceStart() uint64 { return uint64(time.Now().UnixMilli()) }

// secretsOf reads the connection's security settings into what its link uses.
func (c *Config) secretsOf() (secrets, error) {
	switch c.Security {
	case securityKeyring:
		return c.fromKeyring()
	case securityPassword:
		if c.Transport == transportRouting {
			key, err := backboneKey(c.BackboneKey)
			if err != nil {
				return secrets{}, err
			}
			return secrets{backbone: &key}, nil
		}
		if c.UserID < 1 || c.UserID > 127 {
			return secrets{}, fmt.Errorf("the tunnel user is 1 to 127 (%d)", c.UserID)
		}
		cr, err := secure.NewCredentials(uint8(c.UserID), c.UserPassword, c.DeviceAuthentication)
		if err != nil {
			return secrets{}, fmt.Errorf("the tunnel user's passwords: %w", err)
		}
		return secrets{tunnel: &cr}, nil
	}
	return secrets{}, nil
}

// backboneKey is a secure routing backbone key typed as 32 hexadecimal digits.
func backboneKey(s string) (secure.Key, error) {
	var k secure.Key
	b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if err != nil || len(b) != len(k) {
		return k, errors.New("the backbone key is 32 hexadecimal digits (16 bytes), as ETS shows it")
	}
	copy(k[:], b)
	return k, nil
}

// fromKeyring decrypts the keyring and takes from it the tunnel user (the tunnel address's, or the keyring's only
// tunnel), the backbone key for routing, the Data Secure groups and the devices' tool keys.
func (c *Config) fromKeyring() (secrets, error) {
	if strings.TrimSpace(c.Keyring) == "" {
		return secrets{}, errors.New("the keyring is not set: paste the .knxkeys file ETS exported")
	}
	kr, err := keyring.Parse([]byte(c.Keyring), c.KeyringPassword)
	if err != nil {
		return secrets{}, fmt.Errorf("the keyring: %w", err)
	}
	var s secrets
	if c.Transport == transportRouting {
		key, latency, ok := kr.BackboneKey()
		if !ok {
			return secrets{}, errors.New("the keyring has no secure routing backbone: choose no security, or a keyring of a secure IP backbone")
		}
		s.backbone, s.latency = &key, latency
	} else if itf, err := c.tunnelOf(kr); err != nil {
		return secrets{}, err
	} else if itf != nil {
		cr, err := itf.Credentials()
		if err != nil {
			return secrets{}, fmt.Errorf("the keyring's tunnel %s: %w", itf.IndividualAddress, err)
		}
		s.tunnel = &cr
		if d := kr.Device(itf.Host); itf.HasHost && d != nil && d.ManagementPassword != "" {
			auth := d.Authentication
			if auth == "" {
				auth = itf.Authentication
			}
			if m, err := secure.NewCredentials(1, d.ManagementPassword, auth); err == nil {
				s.management = &m
			}
		}
	}
	if len(kr.GroupKeys) > 0 {
		if s.groups, err = kr.DataSecure(sequenceStart()); err != nil {
			return secrets{}, fmt.Errorf("the keyring's Data Secure groups: %w", err)
		}
	}
	for _, d := range kr.Devices {
		if d.HasToolKey {
			if s.tools == nil {
				s.tools = map[knx.IndividualAddress]datasecure.Key{}
			}
			s.tools[d.IndividualAddress] = datasecure.Key(d.ToolKey)
		}
	}
	return s, nil
}

// tunnelOf is the keyring's tunnel the gateway uses: the one with the tunnel address, else its only secure tunnel;
// nil when the keyring has none (a plain tunnel with Data Secure groups).
func (c *Config) tunnelOf(kr *keyring.Keyring) (*keyring.Interface, error) {
	if c.TunnelAddress != "" {
		ia, err := knx.ParseIndividualAddress(c.TunnelAddress)
		if err != nil {
			return nil, err
		}
		itf := kr.Interface(ia)
		if itf == nil || itf.UserID == 0 {
			return nil, fmt.Errorf("the keyring has no secure tunnel %s", ia)
		}
		return itf, nil
	}
	var tunnels []keyring.Interface
	for _, itf := range kr.Interfaces {
		if itf.Type == keyring.Tunneling && itf.UserID != 0 {
			tunnels = append(tunnels, itf)
		}
	}
	switch len(tunnels) {
	case 0:
		return nil, nil
	case 1:
		return &tunnels[0], nil
	}
	names := make([]string, len(tunnels))
	for i, t := range tunnels {
		names[i] = t.IndividualAddress.String()
	}
	return nil, fmt.Errorf("the keyring has %d secure tunnels (%s): set the tunnel address of the one this gateway uses",
		len(tunnels), strings.Join(names, ", "))
}
