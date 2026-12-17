// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config is an OCPP central system's config bag (edge-contract FIELD_PROTOCOLS 'ocpp').
type Config struct {
	// Port is where charging stations connect (ws:// or wss://<gateway>:<port>/<any path>/<identity>); BindAddress the
	// gateway's address it listens on ("": every one).
	Port        int    `json:"port"`
	BindAddress string `json:"bindAddress"`
	// Security is the OCPP security profile: "none" (0: ws://, no password), "basic" (1: ws://, a password), "tls"
	// (2: wss://, a password) or "mtls" (3: wss://, each station's certificate).
	Security string `json:"security"`
	// Password is the HTTP Basic password every station signs in with (profiles 1 and 2).
	Password string `json:"password"`
	// Stations are the identities admitted (comma or space separated); empty: any.
	Stations string `json:"stations"`
	// The gateway's TLS certificate and key (profiles 2 and 3), and for profile 3 the CA that signs the stations'.
	CertPem string `json:"certPem"`
	KeyPem  string `json:"keyPem"`
	CaPem   string `json:"caPem"`
	// Authorization is how an idTag (a token) is answered: "accept" (every one) or "list" (the IDTags only).
	Authorization string `json:"authorization"`
	IDTags        string `json:"idTags"`
	// HeartbeatS is the interval BootNotification's answer gives the station; TimeoutMs how long a command waits for
	// the station's answer.
	HeartbeatS int `json:"heartbeatS"`
	TimeoutMs  int `json:"timeoutMs"`
	// ReservationMinutes is how long a reservation made by writing a connector's reserve point lasts.
	ReservationMinutes int `json:"reservationMinutes"`
}

func parseConfig(configJSON string) (*Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if c.Port == 0 {
		c.Port = 9000
	}
	if c.Port < 1024 || c.Port > 65535 {
		return nil, fmt.Errorf("port %d: a central system listens on a port from 1024 to 65535", c.Port)
	}
	if c.BindAddress != "" && net.ParseIP(c.BindAddress) == nil {
		return nil, fmt.Errorf("listen address %q is not an IP address of this gateway", c.BindAddress)
	}
	switch c.Security {
	case "":
		c.Security = "none"
	case "none", "basic", "tls", "mtls":
	default:
		return nil, fmt.Errorf("security %q: none, basic, tls or mtls", c.Security)
	}
	if (c.Security == "basic" || c.Security == "tls") && c.Password == "" {
		return nil, errors.New("security profile " + c.profile() + " needs the password the stations sign in with")
	}
	if c.tlsOn() && (strings.TrimSpace(c.CertPem) == "" || strings.TrimSpace(c.KeyPem) == "") {
		return nil, errors.New("wss:// needs the gateway's TLS certificate and key")
	}
	if c.Security == "mtls" && strings.TrimSpace(c.CaPem) == "" {
		return nil, errors.New("security profile 3 needs the CA that signs the stations' certificates")
	}
	switch c.Authorization {
	case "":
		c.Authorization = "accept"
	case "accept", "list":
	default:
		return nil, fmt.Errorf("authorization %q: accept or list", c.Authorization)
	}
	if c.HeartbeatS <= 0 {
		c.HeartbeatS = 300
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = 30000
	}
	if c.ReservationMinutes <= 0 {
		c.ReservationMinutes = 60
	}
	return &c, nil
}

func (c *Config) tlsOn() bool { return c.Security == "tls" || c.Security == "mtls" }

func (c *Config) profile() string {
	return map[string]string{"none": "0", "basic": "1", "tls": "2", "mtls": "3"}[c.Security]
}

// listenAddress is the address the central system binds.
func (c *Config) listenAddress() string { return net.JoinHostPort(c.BindAddress, strconv.Itoa(c.Port)) }

// signature names the settings a running central system was started with: another one on the same port starts anew.
func (c *Config) signature() string {
	raw, _ := json.Marshal(c)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

// words splits a list a person typed: commas, spaces or new lines between its entries.
func words(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
}

// admits says whether a station identity may connect.
func (c *Config) admits(id string) bool {
	ids := words(c.Stations)
	return len(ids) == 0 || slices.Contains(ids, id)
}

// accepts answers an idTag: Accepted, or Invalid when it is not on the list.
func (c *Config) accepts(idTag string) bool {
	return c.Authorization == "accept" || slices.Contains(words(c.IDTags), idTag)
}

func (c *Config) tlsConfig() (*tls.Config, error) {
	cert, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
	if err != nil {
		return nil, fmt.Errorf("the gateway's TLS certificate and key: %w", err)
	}
	t := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	if c.Security == "mtls" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.CaPem)) {
			return nil, errors.New("the stations' CA is not a PEM certificate")
		}
		t.ClientCAs, t.ClientAuth = pool, tls.RequireAndVerifyClientCert
	}
	return t, nil
}

func (c *Config) timeout() time.Duration { return time.Duration(c.TimeoutMs) * time.Millisecond }
