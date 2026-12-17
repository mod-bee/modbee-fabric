// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/sc"
	"github.com/otfabric/go-bacnet/scws"
)

// overSC is whether the connection's datalink is BACnet/SC (Annex AB): the gateway a node of the site's hub, the device
// found through it by its instance.
func (c Config) overSC() bool { return c.Datalink == "sc" }

func checkHub(u string) error {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "wss" || p.Host == "" {
		return fmt.Errorf("%q is not a hub URI (wss://host:port)", u)
	}
	return nil
}

// scNode is the gateway's BACnet/SC node for the connection: its operational certificate and key, the site's CA, the
// primary and failover hubs. Its Device UUID is the certificate's (a hash of it): the same across restarts while the
// certificate is, as Annex AB.1.5.3 asks of a device's UUID.
func (c Config) scNode() (*sc.Node, error) {
	if strings.TrimSpace(c.SCPrimaryHub) == "" {
		return nil, errors.New("BACnet/SC needs the primary hub's URI")
	}
	for _, u := range []string{c.SCPrimaryHub, c.SCFailoverHub} {
		if u = strings.TrimSpace(u); u != "" {
			if err := checkHub(u); err != nil {
				return nil, err
			}
		}
	}
	pair, err := tls.X509KeyPair([]byte(c.SCCertPem), []byte(c.SCKeyPem))
	if err != nil {
		return nil, fmt.Errorf("the gateway's operational certificate and key: %w", err)
	}
	var issuers []*x509.Certificate
	for rest := []byte(c.SCCaPem); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if cert, err := x509.ParseCertificate(b.Bytes); err == nil {
			issuers = append(issuers, cert)
		}
	}
	if len(issuers) == 0 {
		return nil, errors.New("the site CA is not a PEM certificate")
	}
	sum := sha256.Sum256(pair.Certificate[0])
	var id sc.DeviceUUID
	copy(id[:], sum[:])
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	return sc.NewNode(sc.NodeConfig{DeviceUUID: id, PrimaryHubURI: strings.TrimSpace(c.SCPrimaryHub), FailoverHubURI: strings.TrimSpace(c.SCFailoverHub),
		TLS: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}, Verify: sc.VerifyOptions{Issuers: issuers},
		Dialer: scws.Dialer{}, LegacyHello: c.SCLegacyHello})
}

// findOverSC is the device's target through the hub: the I-Am its Who-Is (by its instance) brought back.
func findOverSC(ctx context.Context, cl *client.Client, node *sc.Node, instance uint32, timeout time.Duration) (client.Target, error) {
	wait, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	if err := node.WaitConnected(wait); err != nil {
		return client.Target{}, fmt.Errorf("no BACnet/SC hub connection: %w", err)
	}
	found, err := cl.Discover(ctx, client.DiscoveryOptions{LowLimit: &instance, HighLimit: &instance, Window: timeout})
	if err != nil {
		return client.Target{}, err
	}
	for _, d := range found {
		if d.Instance == instance {
			t := client.Target{Endpoint: d.ImmediatePeer}
			if d.Address.Scope() != gobacnet.AddressLocalStation {
				t.Address = d.Address
			}
			return t, nil
		}
	}
	return client.Target{}, fmt.Errorf("device %d did not answer a Who-Is through the hub", instance)
}
