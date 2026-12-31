// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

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

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"
)

// Config is an IEC 61850 MMS connection's config bag (edge-contract FIELD_PROTOCOLS 'iec-61850').
type Config struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	TimeoutMs int    `json:"timeoutMs"`
	// IEDName is put before every logical device the gateway names (servers of Edition 1 that list bare instances);
	// empty: the logical devices as the server lists them.
	IEDName string `json:"iedName"`
	// MaxPDUSize is the MMS PDU size proposed (0: 65000).
	MaxPDUSize int `json:"maxPduSize"`

	// ISO addressing of the server (called) and of the gateway (calling): empty takes the SCL's when an SCL file is
	// given, else the values IEDs are commonly configured for.
	RemoteAPTitle     string `json:"remoteApTitle"`
	RemoteAEQualifier int    `json:"remoteAeQualifier"`
	RemotePSelector   string `json:"remotePSelector"`
	RemoteSSelector   string `json:"remoteSSelector"`
	RemoteTSelector   string `json:"remoteTSelector"`
	LocalAPTitle      string `json:"localApTitle"`
	LocalAEQualifier  int    `json:"localAeQualifier"`
	LocalPSelector    string `json:"localPSelector"`
	LocalSSelector    string `json:"localSSelector"`
	LocalTSelector    string `json:"localTSelector"`

	// Password is sent in the association request (ACSE password authentication).
	Password string `json:"password"`

	// TLS (IEC 62351-4 / 62351-3): the server's certificate checked against the CA given (else the system's).
	TLS        bool   `json:"tls"`
	CaPem      string `json:"caPem"`
	ServerName string `json:"serverName"`
	CertPem    string `json:"certPem"`
	KeyPem     string `json:"keyPem"`

	// SCL is the IED's configuration file (ICD, CID, IID or an SCD with it): its data model is browsed without a
	// connection, and its access point's ISO addressing is used where the fields above are empty.
	SCL            string `json:"scl"`
	SCLIED         string `json:"sclIed"`
	SCLAccessPoint string `json:"sclAccessPoint"`
	// BrowseFrom is where browse reads the data model when an SCL file is given: "scl" (the file, no connection) or
	// "server" (the live server).
	BrowseFrom string `json:"browseFrom"`

	// Reports: "auto" (the server's report control blocks whose data sets hold subscribed points report them) or
	// "off" (every point is read at its scan rate).
	Reports       string `json:"reports"`
	ReportPrefer  string `json:"reportPrefer"` // buffered, unbuffered
	TrgDchg       *bool  `json:"trgDchg"`
	TrgQchg       *bool  `json:"trgQchg"`
	TrgDupd       bool   `json:"trgDupd"`
	TrgIntegrity  bool   `json:"trgIntegrity"`
	TrgGI         *bool  `json:"trgGi"`
	IntegrityMs   int    `json:"integrityPeriodMs"` // 0: as the control block has it
	BufferTimeMs  int    `json:"bufferTimeMs"`      // 0: as the control block has it
	ReserveURCB   *bool  `json:"reserveUrcb"`
	ResumeBuffer  *bool  `json:"resumeBuffered"` // a buffered block resumes from the last entry received
	PointQuality  *bool  `json:"pointQuality"`   // a point takes the quality and time of its data object
	ControlOrCat  string `json:"orCat"`
	ControlIdent  string `json:"orIdent"`
	ControlCheckI bool   `json:"interlockCheck"`
	ControlCheckS bool   `json:"synchroCheck"`
	ControlTest   bool   `json:"controlTest"`
}

func on(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

// defaultTimeout: how long the server has to answer when the connection sets none.
const defaultTimeout = 5 * time.Second

func (c Config) timeout() time.Duration {
	if c.TimeoutMs <= 0 {
		return defaultTimeout
	}
	return time.Duration(c.TimeoutMs) * time.Millisecond
}

func (c Config) addr() string {
	port := c.Port
	if port == 0 {
		port = 102
	}
	return net.JoinHostPort(strings.TrimSpace(c.Host), strconv.Itoa(port))
}

func (c Config) check() error {
	if strings.TrimSpace(c.Host) == "" {
		return errors.New("the connection has no host")
	}
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("port %d is not 1 to 65535", c.Port)
	}
	switch c.Reports {
	case "", "auto", "off":
	default:
		return fmt.Errorf("reports %q is not auto or off", c.Reports)
	}
	switch c.BrowseFrom {
	case "", "scl", "server":
	default:
		return fmt.Errorf("browseFrom %q is not scl or server", c.BrowseFrom)
	}
	switch c.ReportPrefer {
	case "", "buffered", "unbuffered":
	default:
		return fmt.Errorf("reportPrefer %q is not buffered or unbuffered", c.ReportPrefer)
	}
	if _, err := orCat(c.ControlOrCat); err != nil {
		return err
	}
	if c.IntegrityMs < 0 || c.BufferTimeMs < 0 {
		return errors.New("the integrity period and buffer time are 0 or more milliseconds")
	}
	return nil
}

// dialOptions builds the library's options: ISO addressing (fields, else the SCL's access point), password, TLS.
func (c Config) dialOptions(ctx context.Context, doc *sclDoc) (iec.DialOptions, error) {
	o := iec.DialOptions{IEDName: c.iedName(), Cache: iec.CacheLazy}
	o.MMS.MMS.MaxPDUSize = c.MaxPDUSize
	o.Dialer = drv.LineDialer(ctx).DialContext
	o.MMS.RequestTimeout = c.timeout()
	if doc != nil && doc.ap != nil {
		if err := iec.ApplySCLAddress(&o.MMS, *doc.ap); err != nil {
			return o, fmt.Errorf("the SCL file's ISO addressing: %w", err)
		}
	}
	sel := func(field, s string, into *[]byte) error {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		b, err := iec.ParseSelector(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("%s %q: %w", field, s, err)
		}
		*into = b
		return nil
	}
	title := func(field, s string, into *mms.APTitle) error {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		t, err := iec.ParseAPTitle(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("%s %q: %w", field, s, err)
		}
		*into = t
		return nil
	}
	for _, err := range []error{
		sel("the server's T-selector", c.RemoteTSelector, &o.MMS.Transport.RemoteTSelector),
		sel("the server's S-selector", c.RemoteSSelector, &o.MMS.ISO.RemoteSSelector),
		sel("the server's P-selector", c.RemotePSelector, &o.MMS.ISO.RemotePSelector),
		title("the server's AP title", c.RemoteAPTitle, &o.MMS.ISO.RemoteAPTitle),
		sel("the gateway's T-selector", c.LocalTSelector, &o.MMS.Transport.LocalTSelector),
		sel("the gateway's S-selector", c.LocalSSelector, &o.MMS.ISO.LocalSSelector),
		sel("the gateway's P-selector", c.LocalPSelector, &o.MMS.ISO.LocalPSelector),
		title("the gateway's AP title", c.LocalAPTitle, &o.MMS.ISO.LocalAPTitle),
	} {
		if err != nil {
			return o, err
		}
	}
	if c.RemoteAEQualifier != 0 {
		o.MMS.ISO.RemoteAEQualifier = c.RemoteAEQualifier
	}
	if c.LocalAEQualifier != 0 {
		o.MMS.ISO.LocalAEQualifier = c.LocalAEQualifier
	}
	if c.Password != "" {
		o.MMS.ISO.Password = []byte(c.Password)
	}
	if c.TLS {
		t, err := c.tlsConfig()
		if err != nil {
			return o, err
		}
		o.ISO = append(o.ISO, iso.WithTLSConfig(t))
	}
	return o, nil
}

// tlsConfig is the TLS of IEC 62351-4 (on IEC 62351-3): the server's certificate checked against the CA given (else
// the system's), the gateway's own certificate when the server asks for one.
func (c Config) tlsConfig() (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: strings.TrimSpace(c.ServerName)}
	if t.ServerName == "" {
		t.ServerName = strings.TrimSpace(c.Host)
	}
	if strings.TrimSpace(c.CaPem) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.CaPem)) {
			return nil, errors.New("the server's CA is not a PEM certificate")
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

func (c Config) iedName() string { return strings.TrimSpace(c.IEDName) }

// The originator categories of a control (IEC 61850-7-3 orCat).
var orCats = map[string]iec.OrCat{
	"not-supported": iec.OrCatNotSupported, "bay-control": iec.OrCatBayControl, "station-control": iec.OrCatStationControl,
	"remote-control": iec.OrCatRemoteControl, "automatic-bay": iec.OrCatAutomaticBay, "automatic-station": iec.OrCatAutomaticStation,
	"automatic-remote": iec.OrCatAutomaticRemote, "maintenance": iec.OrCatMaintenance, "process": iec.OrCatProcess,
}

func orCat(s string) (iec.OrCat, error) {
	if s == "" {
		return iec.OrCatRemoteControl, nil
	}
	c, ok := orCats[s]
	if !ok {
		return 0, fmt.Errorf("originator category %q is not one of bay-control, station-control, remote-control, automatic-bay, automatic-station, automatic-remote, maintenance, process, not-supported", s)
	}
	return c, nil
}
