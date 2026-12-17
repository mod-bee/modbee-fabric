// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/client"
)

// Config is a VEN connection's settings (the field catalog's `openadr` rows).
type Config struct {
	URL          string `json:"url"`
	Version      string `json:"version"` // 3.1.0 (default) or 3.0.1
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	TokenURL     string `json:"tokenUrl"` // blank: the VTN's GET /auth/server (3.1.0)
	Scopes       string `json:"scopes"`   // space or comma separated; blank: the VTN's default
	VenName      string `json:"venName"`
	Targets      string `json:"targets"`    // comma separated: what the VEN searches programs and events by
	TargetType   string `json:"targetType"` // 3.0.1: the type of those targets
	// RefreshSeconds: how often programs, events and reports are fetched again. Notifications fetch them at once.
	RefreshSeconds int `json:"refreshSeconds"`
	// Notifications: poll, mqtt (the VTN's broker), webhook (the VTN calls the gateway) or websocket.
	Notifications string `json:"notifications"`
	// MqttLogin: what the gateway logs in to the broker with when it asks for a login: token (the client's OAuth 2
	// token, as OpenADR 3.1.0 has it; the default), secret (the client secret, for a broker that cannot check a token)
	// or password (MqttPassword).
	MqttLogin    string `json:"mqttLogin"`
	MqttUser     string `json:"mqttUser"`
	MqttPassword string `json:"mqttPassword"`
	WebhookPort  int    `json:"webhookPort"`
	WebhookURL   string `json:"webhookUrl"`
	WebhookCert  string `json:"webhookCertPem"`
	WebhookKey   string `json:"webhookKeyPem"`
	CaPem        string `json:"caPem"`
	CertPem      string `json:"certPem"`
	KeyPem       string `json:"keyPem"`
	TimeoutMs    int    `json:"timeoutMs"`
}

func (c *Config) check() error {
	u, err := url.Parse(strings.TrimSpace(c.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("the VTN URL %q is not an http(s) URL (https://vtn.example.com/openadr3/3.1.0)", c.URL)
	}
	c.URL = strings.TrimSuffix(u.String(), "/")
	switch c.Version {
	case "":
		c.Version = string(oadr.Version310)
	case string(oadr.Version310), string(oadr.Version301):
	default:
		return fmt.Errorf("OpenADR %s: the gateway speaks 3.1.0 and 3.0.1", c.Version)
	}
	if strings.TrimSpace(c.VenName) == "" {
		return errors.New("the VEN name is required: it is the name the VTN knows this gateway by")
	}
	if c.ClientID == "" && c.ClientSecret != "" {
		return errors.New("a client secret needs its client ID")
	}
	if c.Version == string(oadr.Version301) && c.ClientID != "" && strings.TrimSpace(c.TokenURL) == "" {
		return errors.New("OpenADR 3.0.1 has no way to find the token URL: give it")
	}
	if c.Version == string(oadr.Version301) && len(c.targets()) > 0 && strings.TrimSpace(c.TargetType) == "" {
		return errors.New("OpenADR 3.0.1 searches by targets of a type: give the target type (GROUP, VEN_NAME, ...)")
	}
	if c.RefreshSeconds <= 0 {
		c.RefreshSeconds = 30
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = 10000
	}
	switch c.Notifications {
	case "":
		c.Notifications = "poll"
	case "poll", "webhook":
	case "mqtt", "websocket":
		if c.Version == string(oadr.Version301) {
			return fmt.Errorf("OpenADR 3.0.1 has no %s notifications: poll, or use webhooks", c.Notifications)
		}
	default:
		return fmt.Errorf("notifications %q: poll, mqtt, webhook or websocket", c.Notifications)
	}
	if c.Notifications == "webhook" {
		if c.WebhookPort <= 0 || c.WebhookPort > 65535 {
			return errors.New("webhook notifications need the port the gateway listens on")
		}
		if u, err := url.Parse(strings.TrimSpace(c.WebhookURL)); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("webhook notifications need the URL the VTN calls the gateway at (https://gateway.example.com:8471/openadr)")
		}
		if (strings.TrimSpace(c.WebhookCert) == "") != (strings.TrimSpace(c.WebhookKey) == "") {
			return errors.New("the webhook's certificate and key go together")
		}
	}
	if (strings.TrimSpace(c.CertPem) == "") != (strings.TrimSpace(c.KeyPem) == "") {
		return errors.New("the gateway's client certificate and key go together")
	}
	return nil
}

func (c Config) targets() []string {
	var out []string
	for _, t := range strings.Split(c.Targets, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (c Config) tlsConfig() (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(c.CaPem) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.CaPem)) {
			return nil, errors.New("the VTN's CA holds no PEM certificate")
		}
		t.RootCAs = pool
	}
	if strings.TrimSpace(c.CertPem) != "" {
		pair, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
		if err != nil {
			return nil, fmt.Errorf("the gateway's client certificate: %w", err)
		}
		t.Certificates = []tls.Certificate{pair}
	}
	return t, nil
}

func (c Config) clientConfig() (client.Config, error) {
	t, err := c.tlsConfig()
	if err != nil {
		return client.Config{}, err
	}
	cc := client.Config{
		BaseURL:    c.URL,
		Version:    oadr.Version(c.Version),
		HTTPClient: &http.Client{Timeout: time.Duration(c.TimeoutMs) * time.Millisecond, Transport: &http.Transport{TLSClientConfig: t, Proxy: http.ProxyFromEnvironment}},
		UserAgent:  "ModBee-Gateway",
	}
	if c.ClientID != "" {
		cc.Credentials = &client.Credentials{ClientID: c.ClientID, ClientSecret: c.ClientSecret, TokenURL: strings.TrimSpace(c.TokenURL),
			Scopes: strings.FieldsFunc(c.Scopes, func(r rune) bool { return r == ' ' || r == ',' })}
	}
	return cc, nil
}
