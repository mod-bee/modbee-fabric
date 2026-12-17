// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/sc"
	"github.com/otfabric/go-bacnet/scws"
)

// The device's datalinks: BACnet/IP (Annex J, UDP) and BACnet Secure Connect (Annex AB, TLS WebSockets to a hub).
const (
	datalinkIP = "ip"
	datalinkSC = "sc"
)

// SC is the device's BACnet/SC node: the hubs it connects to, its Device UUID, its operational certificate and key and
// the site's issuer (CA) certificate; and the hub function the gateway may host itself.
type SC struct {
	// PrimaryHub and FailoverHub are wss:// URIs. A blank primary with the hub function on is the gateway's own hub.
	PrimaryHub  string `json:"primaryHub"`
	FailoverHub string `json:"failoverHub"`
	// DeviceUUID is the device's Device UUID (32 hex digits, dashes allowed): core makes it once and keeps it.
	DeviceUUID string `json:"deviceUuid"`
	CertPem    string `json:"certPem"`
	KeyPem     string `json:"keyPem"`
	CaPem      string `json:"caPem"`
	// Hub hosts a hub function on HubPort (TCP, every address of the interface setting).
	Hub     bool `json:"hub"`
	HubPort int  `json:"hubPort"`
	// LegacyHello leaves the Hello header option out of the node's Connect-Request and the hub's Connect-Accept, for a
	// hub or nodes that predate protocol revision 29.
	LegacyHello bool `json:"legacyHello"`
}

func (c Config) datalink() string {
	if c.Datalink == "" {
		return datalinkIP
	}
	return c.Datalink
}

// checkDatalink is check's part for the datalink.
func (c Config) checkDatalink() error {
	switch c.datalink() {
	case datalinkIP:
		return nil
	case datalinkSC:
	default:
		return fmt.Errorf("%q is not a datalink (ip or sc)", c.Datalink)
	}
	if c.SC == nil {
		return errors.New("BACnet/SC needs its settings")
	}
	if c.BBMD.Enabled {
		return errors.New("a BBMD is a BACnet/IP function: BACnet/SC reaches every node through its hub")
	}
	s := *c.SC
	if _, err := s.uuid(); err != nil {
		return err
	}
	if _, _, err := s.credentials(); err != nil {
		return err
	}
	if s.Hub && (s.HubPort < 1 || s.HubPort > 65535) {
		return fmt.Errorf("the hub function's port %d is not 1–65535", s.HubPort)
	}
	if s.PrimaryHub == "" && !s.Hub {
		return errors.New("BACnet/SC needs a primary hub, or the hub function on")
	}
	for _, u := range []string{s.PrimaryHub, s.FailoverHub} {
		if u == "" {
			continue
		}
		if p, err := url.Parse(u); err != nil || p.Scheme != "wss" || p.Host == "" {
			return fmt.Errorf("%q is not a hub URI (wss://host:port)", u)
		}
	}
	return nil
}

func (s SC) uuid() (sc.DeviceUUID, error) {
	var u sc.DeviceUUID
	b, err := hex.DecodeString(strings.ReplaceAll(s.DeviceUUID, "-", ""))
	if err != nil || len(b) != len(u) {
		return u, fmt.Errorf("the Device UUID %q is not 32 hex digits", s.DeviceUUID)
	}
	copy(u[:], b)
	if u.IsZero() {
		return u, errors.New("the Device UUID is zero")
	}
	return u, nil
}

// credentials are the operational certificate with its key, and the issuer certificates of the site's CA.
func (s SC) credentials() (tls.Certificate, []*x509.Certificate, error) {
	pair, err := tls.X509KeyPair([]byte(s.CertPem), []byte(s.KeyPem))
	if err != nil {
		return pair, nil, fmt.Errorf("the operational certificate and its key: %w", err)
	}
	var issuers []*x509.Certificate
	rest := []byte(s.CaPem)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return pair, nil, fmt.Errorf("the issuer certificate: %w", err)
		}
		issuers = append(issuers, c)
	}
	if len(issuers) == 0 {
		return pair, nil, errors.New("the issuer (CA) certificate is not a PEM certificate")
	}
	return pair, issuers, nil
}

// scLink is the device's BACnet/SC datalink: its node, and the hub function when the gateway hosts one.
type scLink struct {
	node *sc.Node
	hub  *sc.Hub
}

func (l *scLink) close() {
	if l.node != nil {
		_ = l.node.Close()
	}
	if l.hub != nil {
		_ = l.hub.Close()
	}
}

// openSC starts the hub function (when on) and the node; the node connects in the background and reconnects as
// Annex AB says, so a hub that is not answering yet is no error here.
func openSC(s SC, iface string, observe func(sc.Fact)) (*scLink, error) {
	u, err := s.uuid()
	if err != nil {
		return nil, err
	}
	pair, issuers, err := s.credentials()
	if err != nil {
		return nil, err
	}
	base := func() *tls.Config {
		return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}
	}
	verify := sc.VerifyOptions{Issuers: issuers}
	l := &scLink{}
	primary := s.PrimaryHub
	if s.Hub {
		host := ""
		if iface != "" {
			_, addr, err := interfaceOf(iface)
			if err != nil {
				return nil, err
			}
			host = addr.String()
		}
		l.hub, err = sc.NewHub(sc.HubConfig{DeviceUUID: u, TLS: base(), Verify: verify, Observer: observe, LegacyHello: s.LegacyHello,
			Listener: scws.Listener{Address: net.JoinHostPort(host, strconv.Itoa(s.HubPort))}})
		if err != nil {
			return nil, listenError{fmt.Errorf("cannot open the hub function's TCP port %d: %w", s.HubPort, err)}
		}
		if primary == "" {
			if host == "" {
				host = "127.0.0.1"
			}
			primary = "wss://" + net.JoinHostPort(host, strconv.Itoa(s.HubPort))
		}
	}
	l.node, err = sc.NewNode(sc.NodeConfig{DeviceUUID: u, PrimaryHubURI: primary, FailoverHubURI: s.FailoverHub, TLS: base(), Verify: verify,
		Dialer: scws.Dialer{}, Observer: observe, LegacyHello: s.LegacyHello})
	if err != nil {
		l.close()
		return nil, err
	}
	return l, nil
}

// SCStatus is the BACnet/SC datalink as the card shows it: the hub connection (primary, failover or not-connected),
// the hub's URI and the node's VMAC; with the hub function, the nodes connected to it.
type SCStatus struct {
	Hub      string `json:"hub"`
	HubURI   string `json:"hubUri"`
	VMAC     string `json:"vmac"`
	HubNodes *int   `json:"hubNodes"`
}

func (l *scLink) status() *SCStatus {
	st := &SCStatus{Hub: l.node.Status().String(), VMAC: l.node.VMAC().String()}
	if c, ok := l.node.Connection(); ok {
		st.HubURI = c.URI
	}
	if l.hub != nil {
		n := len(l.hub.Connections())
		st.HubNodes = &n
	}
	return st
}

// peerText names a peer of the device: its VMAC on BACnet/SC, its address on BACnet/IP.
func peerText(ep bip.Endpoint, overSC bool) string {
	if overSC {
		if v, ok := sc.VMACOf(ep); ok {
			return "VMAC " + v.String()
		}
	}
	return ep.String()
}

// where says where the device is reached, for the log: its UDP port, or its BACnet/SC hubs.
func (s *Server) where(port int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cfg.SC; s.cfg.datalink() == datalinkSC && c != nil {
		hub := c.PrimaryHub
		if hub == "" {
			hub = "its own"
		}
		if c.Hub {
			return fmt.Sprintf("over BACnet/SC (hub %s, hub function on TCP port %d)", hub, c.HubPort)
		}
		return fmt.Sprintf("over BACnet/SC (hub %s)", hub)
	}
	return fmt.Sprintf("on UDP port %d", port)
}
