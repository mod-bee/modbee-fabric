// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec61850server is the gateway as an IEC 61850 IED (modbee-drivers --server iec61850), on otfabric's
// go-iec61850: an MMS server whose data model is an SCL file a person loaded, or one made from a map of tags to
// logical devices, logical nodes and data objects of a common data class. The tags' live values are the data
// attributes (with their quality and time), a client's write or control goes through core's one write path, and the
// model's data sets, report control blocks, logs, setting groups and GOOSE and Sampled Values control blocks are
// served as the library offers them; GOOSE and SV are published as Ethernet frames or, routed, as R-GOOSE and R-SV
// over UDP. The model as served is written as the gateway's CID file, for the client side to import.
package iec61850server

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"
)

// Config is the server's config as core serves it (/api/v1/iec61850-server/internal/config).
type Config struct {
	Version int `json:"version"`
	// Source is where the data model comes from: "map" (made from Points, DataSets and LDs) or "file" (SCL).
	Source string `json:"source"`
	// IEDName names the IED of a model made from the map (its logical devices' MMS domains begin with it).
	IEDName string `json:"iedName"`
	// SCL is the model's file (ICD, CID, IID or an SCD with the IED), SCLIED and SCLAccessPoint the IED and access
	// point of it the gateway is (blank: the file's only IED, its first access point with a server).
	SCL            string    `json:"scl"`
	SCLIED         string    `json:"sclIed"`
	SCLAccessPoint string    `json:"sclAccessPoint"`
	LDs            []LD      `json:"lds"`
	Points         []Point   `json:"points"`
	DataSets       []DataSet `json:"dataSets"`
	// GOOSE and SV are how the model's GOOSE and Sampled Values control blocks are published (none: not at all).
	GOOSE Bus `json:"goose"`
	SV    Bus `json:"sv"`
	// JournalEntries bounds each log; HistoryHours is how far back a log starts from the gateway's history.
	JournalEntries int `json:"journalEntries"`
	HistoryHours   int `json:"historyHours"`
	// MaxConnections is the clients served at once; AllowedClients the addresses or networks served (blank: any).
	MaxConnections int    `json:"maxConnections"`
	AllowedClients string `json:"allowedClients"`
	// Password is the ACSE password a client must give (blank: none).
	Password string `json:"password"`
	// TLS is MMS over TLS (IEC 62351-4 on IEC 62351-3): the gateway's certificate, and each client's, refused until an
	// administrator trusts it (<dir>/pki).
	TLS bool `json:"tls"`
	// Product is what the IED is named as after the maker ModBee: its SCL type and tool, its LPHD's and its server
	// identity's model ("PLC" from the PLC's fabric program; blank: "Edge Gateway").
	Product string `json:"-"`
}

// product is the name the IED is given after the maker ModBee.
func (c Config) product() string {
	if c.Product == "" {
		return "Edge Gateway"
	}
	return c.Product
}

// LD is a logical device of a model made from the map: its instance name and its setting groups (0: none).
type LD struct {
	Inst          string `json:"inst"`
	Desc          string `json:"desc"`
	SettingGroups int    `json:"settingGroups"`
}

// Point is a tag as one data object: its logical device (instance), logical node (prefix, class and instance:
// XCBR1, Q0XCBR1) and data object. In a model made from the map the row also says the object's common data class and,
// for a control, its control model and the interlocking and synchrocheck nodes that gate it.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	ReadOnly bool   `json:"readOnly"`
	LD       string `json:"ld"`
	LN       string `json:"ln"`
	DO       string `json:"do"`
	CDC      string `json:"cdc"`
	// CtlModel is a control's model: direct-normal, sbo-normal, direct-enhanced or sbo-enhanced.
	CtlModel string `json:"ctlModel"`
	// Interlock and Synchrocheck name a CILO and an RSYN logical node of the same logical device (blank: none).
	Interlock    string `json:"interlock"`
	Synchrocheck string `json:"synchrocheck"`
	// Desc is the object's description (its d); blank: the tag's path.
	Desc string `json:"desc"`
}

// DataSet is a data set of a model made from the map, with the control blocks that send it.
type DataSet struct {
	LD      string   `json:"ld"`
	Name    string   `json:"name"`
	Members []string `json:"members"` // "LN.DO" of points of the same logical device
	// Reports: "none", "unbuffered", "buffered" or "both"; IntgPdMs the integrity period (0: none), BufTimeMs the
	// buffer time.
	Reports   string `json:"reports"`
	IntgPdMs  int    `json:"intgPdMs"`
	BufTimeMs int    `json:"bufTimeMs"`
	Log       bool   `json:"log"`
	GOOSE     *GoCB  `json:"goose"`
	SV        *SVCB  `json:"sv"`
}

// GoCB is a data set's GOOSE control block.
type GoCB struct {
	AppID        int    `json:"appId"`
	MAC          string `json:"mac"`
	VLANID       int    `json:"vlanId"`
	VLANPriority int    `json:"vlanPriority"`
	MinTimeMs    int    `json:"minTimeMs"`
	MaxTimeMs    int    `json:"maxTimeMs"`
	GoID         string `json:"goId"`
}

// SVCB is a data set's Sampled Values control block.
type SVCB struct {
	AppID        int    `json:"appId"`
	MAC          string `json:"mac"`
	VLANID       int    `json:"vlanId"`
	VLANPriority int    `json:"vlanPriority"`
	SmvID        string `json:"smvId"`
	SmpRate      int    `json:"smpRate"`
	NofASDU      int    `json:"nofAsdu"`
}

// Bus is how GOOSE or SV is published: "ethernet" frames on Interface, "udp" (R-GOOSE, R-SV) to Remote signed with the
// key KeyID (hex Key, MAC one of hmac-sha256-80/128/256), or "" (not published).
type Bus struct {
	Transport string `json:"transport"`
	Interface string `json:"interface"`
	Remote    string `json:"remote"`
	TTL       int    `json:"ttl"`
	KeyID     uint32 `json:"keyId"`
	Key       string `json:"key"`
	MAC       string `json:"mac"`
}

var (
	nameRE   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	lnRE     = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_]{0,10})?([A-Z]{4})([0-9]{1,12})?$`)
	doRE     = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,11}$`)
	macRE    = regexp.MustCompile(`^01[-:]0[cC][-:][cC][dD][-:]0[0-9a-fA-F][-:][0-9a-fA-F]{2}[-:][0-9a-fA-F]{2}$`)
	ctlModes = map[string]bool{"direct-normal": true, "sbo-normal": true, "direct-enhanced": true, "sbo-enhanced": true}
)

// SplitLN splits a logical node's name into its prefix, class and instance (Q0XCBR1 → Q0, XCBR, 1; LLN0 → "", LLN0, "").
func SplitLN(ln string) (prefix, class, inst string, ok bool) {
	if ln == "LLN0" {
		return "", "LLN0", "", true
	}
	m := lnRE.FindStringSubmatch(ln)
	if m == nil || m[3] == "" {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

func (c Config) check() error {
	var errs []error
	switch c.Source {
	case "map":
		if !nameRE.MatchString(c.IEDName) {
			errs = append(errs, fmt.Errorf("the IED name %q is letters, digits and _ (starting with a letter)", c.IEDName))
		}
		lds := map[string]bool{}
		for _, ld := range c.LDs {
			if !nameRE.MatchString(ld.Inst) {
				errs = append(errs, fmt.Errorf("the logical device %q is letters, digits and _", ld.Inst))
			}
			if ld.SettingGroups < 0 || ld.SettingGroups > 255 {
				errs = append(errs, fmt.Errorf("%s: setting groups are 0–255", ld.Inst))
			}
			lds[ld.Inst] = true
		}
		for _, p := range c.Points {
			if !lds[p.LD] {
				errs = append(errs, fmt.Errorf("%s: no logical device %q", p.Path, p.LD))
			}
			if _, class, _, ok := SplitLN(p.LN); !ok || class == "LLN0" {
				errs = append(errs, fmt.Errorf("%s: %q is not a logical node's name (prefix, four capitals, instance: GGIO1)", p.Path, p.LN))
			}
			if !doRE.MatchString(p.DO) {
				errs = append(errs, fmt.Errorf("%s: %q is not a data object's name", p.Path, p.DO))
			}
			cdc, ok := cdcs[p.CDC]
			if !ok {
				errs = append(errs, fmt.Errorf("%s: %q is not a common data class the gateway serves", p.Path, p.CDC))
				continue
			}
			if cdc.control && !ctlModes[p.CtlModel] {
				errs = append(errs, fmt.Errorf("%s: the control model %q is not one of direct-normal, sbo-normal, direct-enhanced, sbo-enhanced", p.Path, p.CtlModel))
			}
		}
		for _, ds := range c.DataSets {
			if !lds[ds.LD] || !nameRE.MatchString(ds.Name) {
				errs = append(errs, fmt.Errorf("the data set %s/%s: no such logical device, or not a name", ds.LD, ds.Name))
			}
			if g := ds.GOOSE; g != nil && (!macRE.MatchString(g.MAC) || g.AppID < 0 || g.AppID > 0xffff) {
				errs = append(errs, fmt.Errorf("the data set %s: GOOSE needs a multicast address 01-0C-CD-01-xx-xx and an APPID 0–0xFFFF", ds.Name))
			}
			if v := ds.SV; v != nil && (!macRE.MatchString(v.MAC) || v.AppID < 0 || v.AppID > 0xffff || v.SmpRate < 1 || v.NofASDU < 1 || v.NofASDU > 8) {
				errs = append(errs, fmt.Errorf("the data set %s: Sampled Values need a multicast address 01-0C-CD-04-xx-xx, an APPID, a sample rate and 1–8 ASDUs", ds.Name))
			}
		}
	case "file":
		if strings.TrimSpace(c.SCL) == "" {
			errs = append(errs, errors.New("no SCL file was loaded"))
		}
	default:
		errs = append(errs, fmt.Errorf("the model's source %q is map or file", c.Source))
	}
	for _, b := range []struct {
		name string
		bus  Bus
	}{{"GOOSE", c.GOOSE}, {"Sampled Values", c.SV}} {
		if err := b.bus.check(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.name, err))
		}
	}
	if _, err := allowed(c.AllowedClients); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (b Bus) check() error {
	switch b.Transport {
	case "", "ethernet":
		return nil
	case "udp":
		if _, err := netip.ParseAddrPort(b.Remote); err != nil {
			if _, _, err2 := net.SplitHostPort(b.Remote); err2 != nil {
				return fmt.Errorf("%q is not an address and port", b.Remote)
			}
		}
		if b.KeyID != 0 {
			k, err := hex.DecodeString(b.Key)
			if err != nil || len(k) < 16 {
				return errors.New("the key is hex, at least 16 octets")
			}
		}
		return nil
	}
	return fmt.Errorf("the transport %q is ethernet or udp", b.Transport)
}

// allowed parses the allowed clients: addresses or networks, comma separated (none: any client).
func allowed(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, raw := range strings.Split(list, ",") {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("allowed clients: %q is not an address or network", s)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}
