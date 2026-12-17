// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"crypto/tls"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/sec"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The PKI folder (MODBEE_IEC104_PKI) holds:
//   - own/cert.pem, own/key.pem: the gateway's TLS certificate (IEC 62351-3), made at the first start with TLS;
//   - trusted/certs: the controlling stations' certificates an administrator trusted (or an authority's: a station
//     whose certificate it signed is trusted too); rejected/: one that tried and was refused, for an administrator to
//     trust (core moves it to trusted/certs). The folders are read at each connection, so a trust takes effect at once;
//   - sec/cert.pem, sec/key.pem: the gateway's certificate of IEC 62351-5 (P-256), made at the first start with it, and
//     sec/assoc-<group>-<aim>.json, each association's keys (so an association survives a restart).

// tlsConfig is IEC 62351-3's TLS (northbound.TLSConfig): a verified certificate is what lets a connection take its
// redundancy group's events.
func tlsConfig(pki string, logf func(string, ...any)) (*tls.Config, *northbound.TrustStore, error) {
	if pki == "" {
		return nil, nil, errors.New("no PKI folder (MODBEE_IEC104_PKI): TLS needs one for its certificates")
	}
	return northbound.TLSConfig(pki, "controlling station", "Drivers > IEC 60870-5 > IEC 104 server", 0, logf)
}

// unsafeName keeps a file name to what core accepts for a certificate's name.
var unsafeName = regexp.MustCompile(`[^\w.\- ()@]+`)

// ── IEC 62351-5 ─────────────────────────────────────────────────────────────────────────────────────────────────

var roles = map[string]sec.AccessRole{"viewer": sec.RoleViewer, "operator": sec.RoleOperator, "engineer": sec.RoleEngineer, "installer": sec.RoleInstaller}

// secureIdentity is the gateway's IEC 62351-5 identity (P-256), made self-signed when there is none.
func secureIdentity(pki string) (*sec.Identity, error) {
	dir := filepath.Join(pki, "sec")
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if id, err := sec.LoadIdentity(certFile, keyFile); err == nil {
		return id, nil
	}
	host, _ := os.Hostname()
	id, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "ModBee gateway " + host, Organization: []string{"ModBee"}},
		NotAfter: time.Now().AddDate(10, 0, 0)})
	if err != nil {
		return nil, err
	}
	cp, kp, err := id.PEM()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyFile, kp, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(certFile, cp, 0o644); err != nil {
		return nil, err
	}
	return id, nil
}

// security makes an association's endpoint for a controlling station (by its AIM), as the server asks when it first
// hears one: the gateway's identity, the station's certificate pinned (or its authority trusted), its role, its keys
// kept in a file, the statistics reported from the configured IOA on.
func security(cfg Config, pki string, ca asdu.CommonAddr, onEvent func(sec.Event)) (func(group string, aim uint16) (*sec.Endpoint, error), error) {
	if pki == "" {
		return nil, errors.New("no PKI folder (MODBEE_IEC104_PKI): IEC 62351-5 needs one for its certificate and keys")
	}
	id, err := secureIdentity(pki)
	if err != nil {
		return nil, fmt.Errorf("the gateway's IEC 62351-5 certificate: %w", err)
	}
	stations := map[uint16]Station{}
	for _, st := range cfg.Secure.Stations {
		stations[uint16(st.AIM)] = st
	}
	var reports map[sec.Stat]sec.StatisticReport
	if base := cfg.Secure.StatisticsIOA; base > 0 {
		reports = map[sec.Stat]sec.StatisticReport{}
		for s := range sec.NumStats {
			reports[s] = sec.StatisticReport{IOA: asdu.IOA(base + int(s))}
		}
	}
	return func(group string, aim uint16) (*sec.Endpoint, error) {
		st, ok := stations[aim]
		if !ok {
			return nil, fmt.Errorf("no controlling station %d is listed for IEC 62351-5", aim)
		}
		certs, err := sec.ParseCertificates([]byte(st.Certificate))
		if err != nil || len(certs) == 0 {
			return nil, fmt.Errorf("controlling station %d: its certificate is not a PEM certificate", aim)
		}
		var trust sec.Trust
		for _, c := range certs {
			if c.IsCA {
				trust.Authorities = append(trust.Authorities, c)
			} else {
				trust.Fingerprints = append(trust.Fingerprints, sec.Fingerprint(c))
			}
		}
		role, ok := roles[st.Role]
		if !ok {
			return nil, fmt.Errorf("controlling station %d: no role %q", aim, st.Role)
		}
		store := sec.FileStore{Path: filepath.Join(pki, "sec", fmt.Sprintf("assoc-%s-%d.json", unsafeName.ReplaceAllString(group, "_"), aim))}
		return sec.New(sec.Config{
			Role: sec.Controlled, AssociationID: uint16(cfg.Secure.AssociationID), Identity: id, Trust: trust, CommonAddr: ca,
			Roles: []sec.AccessRole{role}, Store: store, Reports: reports, OnEvent: onEvent,
		})
	}, nil
}
