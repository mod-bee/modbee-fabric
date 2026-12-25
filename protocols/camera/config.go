// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Modes: how the gateway talks to the camera.
const (
	modeONVIF = "onvif"
	modeRTSP  = "rtsp"
)

// devicePath is where every ONVIF device answers its device service.
const devicePath = "/onvif/device_service"

// Config is a camera connection's config bag (the field catalog's `camera` rows).
type Config struct {
	Host  string `json:"host"`
	Port  int    `json:"port"`
	HTTPS bool   `json:"https"`
	// CaPem: the authority that signed the camera's certificate, or the camera's own certificate (then taken as it is,
	// whatever name it carries). Blank: the authorities the gateway's system trusts.
	CaPem    string `json:"caPem"`
	User     string `json:"user"`
	Password string `json:"password"`
	// Mode: onvif (the default), or rtsp for a camera without ONVIF, whose streams are MainURL and SmallURL.
	Mode     string `json:"mode"`
	MainURL  string `json:"mainUrl"`
	SmallURL string `json:"smallUrl"`
	// MainProfile, SmallProfile: the tokens of the camera's media profiles; blank: the largest and the smallest picture.
	MainProfile  string `json:"mainProfile"`
	SmallProfile string `json:"smallProfile"`
	// Fixed: the camera neither turns nor zooms, whatever it says: many fixed ones tell of a motor they do not have.
	Fixed bool `json:"fixed"`
	// Path: the device service's path, for a camera that has it elsewhere than the standard says.
	Path      string `json:"path"`
	TimeoutMs int    `json:"timeoutMs"`
}

// parseConfig reads the settings and says in words what they lack.
func parseConfig(configJSON string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	c.User = strings.TrimSpace(c.User)
	if c.User == "" && c.Password != "" {
		return c, errors.New("a password needs its user: set the user name of the camera's account")
	}
	switch c.Mode = strings.TrimSpace(c.Mode); c.Mode {
	case "", modeONVIF:
		c.Mode = modeONVIF
		return c, c.checkONVIF()
	case modeRTSP:
		return c, c.checkRTSP()
	}
	return c, fmt.Errorf("%q is not a way to reach a camera (onvif, rtsp)", c.Mode)
}

func (c *Config) checkONVIF() error {
	c.Host = strings.Trim(strings.TrimSpace(c.Host), "[]")
	switch {
	case c.Host == "":
		return errors.New("the camera's host is not set")
	case strings.ContainsAny(c.Host, "/@?# \t") || strings.Count(c.Host, ":") == 1:
		return errors.New("the host is the camera's address or name alone (192.168.1.64): its port has a setting of its own")
	case c.Port < 0 || c.Port > 65535:
		return fmt.Errorf("%d is not a port (1 to 65535)", c.Port)
	}
	if c.Port == 0 {
		c.Port = 80
		if c.HTTPS {
			c.Port = 443
		}
	}
	c.Path = strings.TrimSpace(c.Path)
	if c.Path == "" {
		c.Path = devicePath
	}
	if !strings.HasPrefix(c.Path, "/") {
		c.Path = "/" + c.Path
	}
	c.MainProfile, c.SmallProfile = strings.TrimSpace(c.MainProfile), strings.TrimSpace(c.SmallProfile)
	_, err := c.tls("")
	return err
}

func (c *Config) checkRTSP() error {
	c.MainURL, c.SmallURL = strings.TrimSpace(c.MainURL), strings.TrimSpace(c.SmallURL)
	if c.MainURL == "" {
		return errors.New("a camera without ONVIF needs the address of its stream (rtsp://192.168.1.64:554/stream1)")
	}
	for _, s := range []struct{ name, v string }{{"main", c.MainURL}, {"small", c.SmallURL}} {
		if s.v == "" {
			continue
		}
		u, err := url.Parse(s.v)
		// The address itself is left out of what is said: it may hold a password.
		if err != nil || (u.Scheme != "rtsp" && u.Scheme != "rtsps") || u.Hostname() == "" {
			return fmt.Errorf("the %s stream's address is not an RTSP address (rtsp://192.168.1.64:554/stream1)", s.name)
		}
		if u.User != nil {
			return fmt.Errorf("the %s stream's address holds a sign-in, which everyone who sees the address would read: put it in the user and password settings", s.name)
		}
	}
	_, err := c.tls("")
	return err
}

// timeout is how long one request may take (5 seconds unless set, at least half a second, at most a minute).
func (c Config) timeout() time.Duration {
	if c.TimeoutMs <= 0 {
		return 5 * time.Second
	}
	return min(max(time.Duration(c.TimeoutMs)*time.Millisecond, 500*time.Millisecond), time.Minute)
}

// address is the camera as host:port, for people.
func (c Config) address() string {
	if c.Mode == modeRTSP {
		if u, err := url.Parse(c.MainURL); err == nil {
			return u.Host
		}
	}
	return net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
}

// device is the URL of the camera's device service.
func (c Config) device() *url.URL {
	u := &url.URL{Scheme: "http", Host: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), Path: c.Path}
	if c.HTTPS {
		u.Scheme = "https"
	}
	return u
}

// tls is how a camera's certificate is checked: against the system's authorities, or CaPem. A camera mostly signs its
// own, for a name nobody calls it by: a certificate that is one of CaPem's is the camera's whatever it says.
// `server` is the name or address it is reached by.
func (c Config) tls(server string) (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: server}
	if strings.TrimSpace(c.CaPem) == "" {
		return t, nil
	}
	certs, err := certificates(c.CaPem)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	for _, k := range certs {
		roots.AddCert(k)
	}
	// The check below is the whole of the standard one, after the camera's own certificate was looked for.
	t.InsecureSkipVerify = true // #nosec G402 -- VerifyConnection checks the chain and the name
	t.VerifyConnection = func(s tls.ConnectionState) error {
		if len(s.PeerCertificates) == 0 {
			return errors.New("the camera showed no certificate")
		}
		leaf := s.PeerCertificates[0]
		for _, k := range certs {
			if bytes.Equal(k.Raw, leaf.Raw) {
				return nil
			}
		}
		between := x509.NewCertPool()
		for _, k := range s.PeerCertificates[1:] {
			between.AddCert(k)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: between, DNSName: server}); err != nil {
			return &tls.CertificateVerificationError{UnverifiedCertificates: s.PeerCertificates, Err: err}
		}
		return nil
	}
	return t, nil
}
