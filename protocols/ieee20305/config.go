// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
)

const (
	profileCSIP    = "csip"
	profileCSIPAUS = "csip-aus"
)

// Config is a connection's settings (the field catalog's `ieee20305` rows).
type Config struct {
	// URL is the server's DeviceCapability: https://host:port/dcap.
	URL string `json:"url"`
	// Profile: csip (IEEE 2030.5 as CSIP has it, the default) or csip-aus (with the Australian extension).
	Profile string `json:"profile"`
	// CertPem and KeyPem are the device's certificate (its LFDI and SFDI) and key; CaPem the CA of the server's.
	CertPem string `json:"certPem"`
	KeyPem  string `json:"keyPem"`
	CaPem   string `json:"caPem"`
	// CCM8Only: offer only TLS_ECDHE_ECDSA_WITH_AES_128_CCM_8, the suite IEEE 2030.5 mandates; off: AES-128-GCM after it.
	CCM8Only bool `json:"ccm8Only"`
	// PIN is the registration PIN the server must hold for the device; 0: not checked.
	PIN int `json:"pin"`
	// PollSeconds overrides the server's poll rates; 0: the server's.
	PollSeconds int `json:"pollSeconds"`
	// Notifications: poll (default) or subscribe (the server calls NotifyURL, served on NotifyPort).
	Notifications string `json:"notifications"`
	NotifyPort    int    `json:"notifyPort"`
	NotifyURL     string `json:"notifyUrl"`
	NotifyCertPem string `json:"notifyCertPem"`
	NotifyKeyPem  string `json:"notifyKeyPem"`
	// MirrorSeconds: how often the readings written to mirror points are posted; 0: no MirrorUsagePoint.
	MirrorSeconds     int    `json:"mirrorSeconds"`
	MirrorDescription string `json:"mirrorDescription"`
	// MirrorRole: site (the premises' connection point, the default) or der (the DER's own meter).
	MirrorRole string `json:"mirrorRole"`
	TimeoutMs  int    `json:"timeoutMs"`
}

func parseConfig(s string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	return c, c.check()
}

func (c *Config) check() error {
	u, err := url.Parse(strings.TrimSpace(c.URL))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("the server URL %q is not an https URL (https://server.example.com/dcap)", c.URL)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/dcap"
	}
	c.URL = u.String()
	switch c.Profile {
	case "":
		c.Profile = profileCSIP
	case profileCSIP, profileCSIPAUS:
	default:
		return fmt.Errorf("profile %q: csip or csip-aus", c.Profile)
	}
	if c.PIN < 0 || c.PIN > 999999 {
		return errors.New("the PIN is up to six digits")
	}
	switch c.Notifications {
	case "":
		c.Notifications = "poll"
	case "poll":
	case "subscribe":
		if c.NotifyPort < 1 || c.NotifyPort > 65535 {
			return errors.New("notifications need the port the server's notifications arrive at (1–65535)")
		}
		if n, err := url.Parse(c.NotifyURL); err != nil || n.Scheme != "https" || n.Host == "" {
			return fmt.Errorf("the notification URL %q is not an https URL the server can reach (https://gateway.example.com:8472/notify)", c.NotifyURL)
		}
		if (c.NotifyCertPem == "") != (c.NotifyKeyPem == "") {
			return errors.New("the notification certificate needs its key, and the key its certificate")
		}
	default:
		return fmt.Errorf("notifications %q: poll or subscribe", c.Notifications)
	}
	if c.MirrorSeconds < 0 || c.MirrorSeconds > 86400 {
		return errors.New("the mirror's post rate is 0 (no mirror) to 86400 seconds")
	}
	if c.MirrorDescription == "" {
		c.MirrorDescription = "ModBee gateway"
	}
	if len(c.MirrorDescription) > 32 {
		return errors.New("the mirror's description is up to 32 characters")
	}
	switch c.MirrorRole {
	case "":
		c.MirrorRole = "site"
	case "site", "der":
	default:
		return fmt.Errorf("mirror role %q: site or der", c.MirrorRole)
	}
	if c.PollSeconds < 0 || c.PollSeconds > 86400 {
		return errors.New("the poll rate is 0 (the server's) to 86400 seconds")
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = 10000
	}
	if _, _, err := c.tls(); err != nil {
		return err
	}
	return nil
}

// tls is the device's certificate (with its parsed leaf) and the roots its server's certificate must chain to.
func (c *Config) tls() (tls.Certificate, *x509.CertPool, error) {
	if strings.TrimSpace(c.CertPem) == "" || strings.TrimSpace(c.KeyPem) == "" {
		return tls.Certificate{}, nil, errors.New("IEEE 2030.5 needs the device's certificate and key: the server knows the device by them")
	}
	pair, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("the device certificate and key: %w", err)
	}
	if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("the device certificate: %w", err)
	}
	if strings.TrimSpace(c.CaPem) == "" {
		return pair, nil, nil
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(c.CaPem)) {
		return tls.Certificate{}, nil, errors.New("the server's CA holds no PEM certificate")
	}
	return pair, roots, nil
}

// readingDef is how a mirror reading is described to the server (IEEE 2030.5 ReadingType codes).
type readingDef struct {
	uom, kind, flow, accumulation uint8
	multiplier                    int8
}

// The readings a mirror point may be: uom 38 W, 63 var, 61 VA, 29 V, 5 A, 33 Hz, 65 cos, 72 Wh, 0 none (a percentage);
// kind 37 power, 12 energy, 0 not applicable; flow 1 forward (imported), 19 reverse (exported); accumulation 12
// instantaneous, 3 cumulative. Energy is kept in Wh, a power factor and a percentage in hundredths.
var readings = map[string]readingDef{
	"power":           {uom: 38, kind: 37, flow: 1, accumulation: 12},
	"reactive-power":  {uom: 63, kind: 37, flow: 1, accumulation: 12},
	"apparent-power":  {uom: 61, kind: 37, flow: 1, accumulation: 12},
	"voltage":         {uom: 29, kind: 0, flow: 0, accumulation: 12, multiplier: -1},
	"current":         {uom: 5, kind: 0, flow: 0, accumulation: 12, multiplier: -2},
	"frequency":       {uom: 33, kind: 0, flow: 0, accumulation: 12, multiplier: -2},
	"power-factor":    {uom: 65, kind: 0, flow: 0, accumulation: 12, multiplier: -2},
	"energy-import":   {uom: 72, kind: 12, flow: 1, accumulation: 3},
	"energy-export":   {uom: 72, kind: 12, flow: 19, accumulation: 3},
	"state-of-charge": {uom: 0, kind: 0, flow: 0, accumulation: 12, multiplier: -2},
}

var readingNames = []string{"power", "reactive-power", "apparent-power", "voltage", "current", "frequency", "power-factor", "energy-import", "energy-export", "state-of-charge"}

func roundTo(v float64, multiplier int8) int64 {
	return int64(math.Round(v / math.Pow10(int(multiplier))))
}
