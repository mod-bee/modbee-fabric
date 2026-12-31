// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/sec"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
)

// Config is an IEC 104 connection's config bag (edge-contract FIELD_PROTOCOLS 'iec-104').
type Config struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// BackupHosts are more paths to the same station ("host" or "host:port", comma separated): with them the connection
	// is a redundancy group, data transfer on one and the others standing by.
	BackupHosts string `json:"backupHosts"`
	// Originator is the originator address the gateway's requests carry (0 to 255).
	Originator int `json:"originator"`

	// The link's parameters, the standard's unless set: k and w frames, t0 (connect), t1 (answer), t2 (acknowledge)
	// and t3 (test the link after) in seconds.
	K          int `json:"k"`
	W          int `json:"w"`
	T0S        int `json:"t0S"`
	T1S        int `json:"t1S"`
	T2S        int `json:"t2S"`
	TestAfterS int `json:"testAfterS"`
	// Retries is how many times a request that is safe to repeat (an interrogation, a read, a test) is sent again.
	Retries int `json:"retries"`
	// App is what the connection runs on its own and how its writes command: interrogations, counters, the clock,
	// commands, the time zone of the time tags and the request timeout.
	iec60870.App

	// TLS (IEC 62351-3).
	TLS        bool   `json:"tls"`
	CaPem      string `json:"caPem"`
	ServerName string `json:"serverName"`
	CertPem    string `json:"certPem"`
	KeyPem     string `json:"keyPem"`

	// Application-layer security (IEC 62351-5 with IEC TS 60870-5-7).
	Secure         bool   `json:"secure"`
	AssociationID  int    `json:"associationId"`
	SecCertPem     string `json:"secCertPem"`
	SecKeyPem      string `json:"secKeyPem"`
	SecTrustPem    string `json:"secTrustPem"`
	SecMac         string `json:"secMac"`         // hmac-sha256, hmac-sha3-256
	SecData        string `json:"secData"`        // mac, aes-256-gcm
	IgnoreValidity bool   `json:"ignoreValidity"` // accept certificates outside their validity period
}

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

// params are the link's parameters: the standard's, with what the connection sets.
func (c Config) params() apci.Params {
	p := apci.DefaultParams()
	if c.K > 0 {
		p.K = c.K
	}
	if c.W > 0 {
		p.W = c.W
	}
	if c.T0S > 0 {
		p.T0 = seconds(c.T0S)
	}
	if c.T1S > 0 {
		p.T1 = seconds(c.T1S)
	}
	if c.T2S > 0 {
		p.T2 = seconds(c.T2S)
	}
	if c.TestAfterS > 0 {
		p.T3 = seconds(c.TestAfterS)
	}
	return p
}

// addrs are the station's addresses: host:port first, then the backup paths.
func (c Config) addrs() ([]string, error) {
	out := []string{net.JoinHostPort(strings.TrimSpace(c.Host), strconv.Itoa(c.Port))}
	for _, h := range strings.Split(c.BackupHosts, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, p, err := net.SplitHostPort(h); err == nil {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				return nil, fmt.Errorf("backup path %q: the port is 1 to 65535", h)
			}
			out = append(out, h)
			continue
		}
		out = append(out, net.JoinHostPort(h, strconv.Itoa(c.Port)))
	}
	return out, nil
}

// options are the library's client options this connection's settings make.
func (c Config) options(ctx context.Context) ([]client.Option, asdu.Params, error) {
	ap := asdu.IEC104
	if c.Originator < 0 || c.Originator > 255 {
		return nil, ap, errors.New("the originator address is 0 to 255")
	}
	loc, err := c.Location()
	if err != nil {
		return nil, ap, err
	}
	ap.Location = loc
	opts := []client.Option{
		client.WithDialer(drv.LineDialer(ctx)),
		client.WithParams(c.params()), client.WithASDUParams(ap), client.WithRequestTimeout(c.Timeout()),
		client.WithOriginator(uint8(c.Originator)),
	}
	if c.Retries > 0 {
		opts = append(opts, client.WithRetry(client.Retry{Attempts: c.Retries + 1}))
	}
	if c.TLS {
		t, err := c.tlsConfig()
		if err != nil {
			return nil, ap, err
		}
		opts = append(opts, client.WithTLS(t))
	}
	if c.Secure {
		ep, err := c.endpoint()
		if err != nil {
			return nil, ap, err
		}
		opts = append(opts, client.WithSecurity(ep))
	}
	return opts, ap, nil
}

// tlsConfig is the TLS of IEC 62351-3: the station's certificate checked against the CA given (else the system's),
// and the gateway's own certificate for a station that asks for one.
func (c Config) tlsConfig() (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: strings.TrimSpace(c.ServerName)}
	if t.ServerName == "" {
		t.ServerName = strings.TrimSpace(c.Host)
	}
	if strings.TrimSpace(c.CaPem) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.CaPem)) {
			return nil, errors.New("the station's CA is not a PEM certificate")
		}
		t.RootCAs = pool
	}
	if strings.TrimSpace(c.CertPem) != "" || strings.TrimSpace(c.KeyPem) != "" {
		pair, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
		if err != nil {
			return nil, fmt.Errorf("the gateway's TLS certificate and key: %w", err)
		}
		t.Certificates = []tls.Certificate{pair}
	}
	return t, nil
}

// endpoint is the controlling station's end of an IEC 62351-5 association: the gateway's certificate and key, the
// station's certificate (pinned) or the authority that signs it, and the algorithms it selects.
func (c Config) endpoint() (*sec.Endpoint, error) {
	if c.AssociationID < 1 || c.AssociationID > 65535 {
		return nil, errors.New("secure authentication: the association ID (AIM) is 1 to 65535")
	}
	id, err := sec.ParseIdentity([]byte(c.SecCertPem), []byte(c.SecKeyPem))
	if err != nil {
		return nil, fmt.Errorf("secure authentication: the gateway's certificate and key: %w", err)
	}
	certs, err := sec.ParseCertificates([]byte(c.SecTrustPem))
	if err != nil || len(certs) == 0 {
		return nil, errors.New("secure authentication: the station's certificate (or the authority that signs it) is not a PEM certificate")
	}
	var trust sec.Trust
	for _, ct := range certs {
		if ct.IsCA {
			trust.Authorities = append(trust.Authorities, ct)
		} else {
			trust.Fingerprints = append(trust.Fingerprints, sec.Fingerprint(ct))
		}
	}
	cfg := sec.Config{Role: sec.Controlling, AssociationID: uint16(c.AssociationID), Identity: id, Trust: trust,
		IgnoreValidity: c.IgnoreValidity, MAC: sec.HMACSHA256.Code}
	switch c.SecMac {
	case "", "hmac-sha256":
	case "hmac-sha3-256":
		cfg.MAC = sec.HMACSHA3_256.Code
	default:
		return nil, fmt.Errorf("secure authentication: no MAC algorithm %q (hmac-sha256 or hmac-sha3-256)", c.SecMac)
	}
	switch c.SecData {
	case "", "mac":
		cfg.DataProtection = cfg.MAC
	case "aes-256-gcm":
		cfg.DataProtection = sec.AES256GCM
	default:
		return nil, fmt.Errorf("secure authentication: no data protection %q (mac or aes-256-gcm)", c.SecData)
	}
	return sec.New(cfg)
}

// check is why the settings cannot make a connection, or nil.
func (c Config) check() error {
	if strings.TrimSpace(c.Host) == "" {
		return errors.New("the station's host is not set")
	}
	return c.App.Check()
}
