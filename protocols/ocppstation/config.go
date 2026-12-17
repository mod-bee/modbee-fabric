// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocppstation

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"strings"

	ocpp "github.com/otfabric/go-ocpp"
)

// Config is the station as core serves it (/api/v1/ocpp-station/internal/config): where it connects, how, what it says
// it is, and its map of gateway tags.
type Config struct {
	// Version changes whenever anything below does.
	Version int `json:"version"`
	// URL is the central system's OCPP endpoint (ws:// or wss://); the station's Identity is added as its last segment.
	URL      string `json:"url"`
	Identity string `json:"identity"`
	// OCPP is the version spoken: "1.6", "2.0.1" or "2.1".
	OCPP string `json:"ocppVersion"`
	// Security is the security profile: none (0), basic (1, ws:// and a password), tls (2, wss:// and a password),
	// mtls (3, wss:// and the station's certificate).
	Security string `json:"security"`
	Password string `json:"password"`
	// CaPem is the central system's CA (empty: the system's); CertPem and KeyPem the station's own certificate (3).
	CaPem   string `json:"caPem"`
	CertPem string `json:"certPem"`
	KeyPem  string `json:"keyPem"`
	// What BootNotification says the station is.
	Vendor          string `json:"vendor"`
	Model           string `json:"model"`
	SerialNumber    string `json:"serialNumber"`
	FirmwareVersion string `json:"firmwareVersion"`
	// MeterIntervalS is how often meter values are sent (the central system may change it: MeterValueSampleInterval,
	// 2.x SampledDataCtrlr TxUpdatedInterval).
	MeterIntervalS int `json:"meterIntervalS"`
	// Connectors is how many connectors (1.6) or EVSEs (2.x) the station has.
	Connectors int     `json:"connectors"`
	Points     []Point `json:"points"`
}

// Point is a gateway tag in the station's map.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	// Connector is the connector (1.6) or EVSE (2.x); 0 is the station as a whole.
	Connector int `json:"connector"`
	// Role is what the tag is to the station: status, meter, transaction, idTag, start, stop, unlock, availability,
	// limit, reset, or config.
	Role string `json:"role"`
	// A meter point's measurand, phase (empty: none) and the unit the tag's value is in.
	Measurand string `json:"measurand,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Unit      string `json:"unit,omitempty"`
	// Key is a config point's configuration key (1.6) or Component/Variable (2.x).
	Key      string `json:"key,omitempty"`
	Writable bool   `json:"writable"`
}

// Roles a point can have; the first group are what the station reports, the second what the central system's requests
// write, config both.
var (
	ReportRoles  = []string{"status", "meter", "transaction", "idTag"}
	CommandRoles = []string{"start", "stop", "unlock", "availability", "limit", "reset"}
)

func (c *Config) version() (ocpp.Version, error) {
	v, ok := ocpp.ParseVersion(c.OCPP)
	if !ok {
		return 0, fmt.Errorf("OCPP %q: 1.6, 2.0.1 or 2.1", c.OCPP)
	}
	return v, nil
}

// endpoint is the URL the station dials: the central system's, its identity escaped as the last segment.
func (c *Config) endpoint() (string, error) {
	u, err := url.Parse(strings.TrimSpace(c.URL))
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
		return "", fmt.Errorf("the central system's address %q is not a ws:// or wss:// URL", c.URL)
	}
	if c.Identity == "" {
		return "", errors.New("the station has no identity")
	}
	tlsOn := c.Security == "tls" || c.Security == "mtls"
	if tlsOn != (u.Scheme == "wss") {
		return "", fmt.Errorf("security profile %s needs a %s URL", map[bool]string{true: "2 or 3", false: "0 or 1"}[tlsOn], map[bool]string{true: "wss://", false: "ws://"}[tlsOn])
	}
	return strings.TrimSuffix(u.String(), "/") + "/" + url.PathEscape(c.Identity), nil
}

func (c *Config) tlsConfig() (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(c.CaPem) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.CaPem)) {
			return nil, errors.New("the central system's CA is not a PEM certificate")
		}
		t.RootCAs = pool
	}
	if c.Security == "mtls" {
		cert, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
		if err != nil {
			return nil, fmt.Errorf("the station's certificate and key: %w", err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	return t, nil
}

func (c *Config) points(connector int, role string) []Point {
	var out []Point
	for _, p := range c.Points {
		if p.Connector == connector && p.Role == role {
			out = append(out, p)
		}
	}
	return out
}

func (c *Config) point(connector int, role string) (Point, bool) {
	ps := c.points(connector, role)
	if len(ps) == 0 {
		return Point{}, false
	}
	return ps[0], true
}

// configPoint is the config point answering key (a 1.6 key, or 2.x Component/Variable).
func (c *Config) configPoint(key string) (Point, bool) {
	for _, p := range c.Points {
		if p.Role == "config" && strings.EqualFold(p.Key, key) {
			return p, true
		}
	}
	return Point{}, false
}
