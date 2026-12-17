// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/gds"
	"github.com/otfabric/go-opcua/ua"
	"github.com/otfabric/go-opcua/uapolicy"
)

// A connection whose certificate comes from a Global Discovery Server (the pull model) is enrolled once per GDS and
// key family: the gateway registers itself, asks for a certificate for a key it made (the key never leaves the
// gateway), waits for the GDS to issue it and reads the trust list. Kept in <pkiDir>/gds/<gds>-<family>.der, .key
// and .trust (the trusted CAs and certificates, PEM), and asked for again a day before it expires. A request the
// GDS's administrator has not approved yet is kept too (.request, its application and request ids, and
// .request.key), so that each attempt waits for that same request rather than asking again.

var certificateTypes = map[string]*ua.NodeID{
	"rsa": gds.RsaSha256ApplicationCertificateType, "nistP256": gds.EccNistP256ApplicationCertificateType,
	"nistP384": gds.EccNistP384ApplicationCertificateType, "curve25519": gds.EccCurve25519ApplicationCertificateType,
	"brainpoolP256r1": gds.EccBrainpoolP256r1ApplicationCertificateType,
	"brainpoolP384r1": gds.EccBrainpoolP384r1ApplicationCertificateType, "curve448": gds.EccCurve448ApplicationCertificateType,
}

type enrollment struct {
	der     []byte
	key     crypto.Signer
	trusted []*x509.Certificate
}

var (
	enrollMu  sync.Mutex
	enrollMem = map[string]*enrollment{}
)

func (p *Protocol) enrollFile(gdsURL, family string) string {
	host := gdsURL
	if u, err := url.Parse(gdsURL); err == nil && u.Host != "" {
		host = u.Host
	}
	sum := sha256.Sum256([]byte(gdsURL))
	name := strings.Trim(unsafeName.ReplaceAllString(host, "-"), "-") + fmt.Sprintf("-%x-%s", sum[:4], family)
	return filepath.Join(p.pkiDir, "gds", name)
}

func (e *enrollment) current() bool {
	c, err := uapolicy.ParseCertificate(e.der)
	return err == nil && time.Until(c.NotAfter) > 24*time.Hour
}

// enrolled is the GDS-issued certificate and key for the policy's key family, with the GDS's trust list.
func (p *Protocol) enrolled(ctx context.Context, c *Config, policy string) ([]byte, crypto.Signer, []*x509.Certificate, error) {
	if c.GDSEndpointURL == "" {
		return nil, nil, nil, errors.New("a certificate from a GDS needs the GDS's endpoint URL")
	}
	family := keyFamily(policy)
	enrollMu.Lock()
	defer enrollMu.Unlock()
	base := p.enrollFile(c.GDSEndpointURL, family)
	if e := p.loadEnrollment(base); e != nil && e.current() {
		return e.der, e.key, e.trusted, nil
	}
	e, err := p.enroll(ctx, c, family, base)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the certificate from the GDS at %s: %w", c.GDSEndpointURL, err)
	}
	p.saveEnrollment(base, e)
	return e.der, e.key, e.trusted, nil
}

func (p *Protocol) loadEnrollment(base string) *enrollment {
	if p.pkiDir == "" {
		return enrollMem[base]
	}
	der, err1 := os.ReadFile(base + ".der")
	kb, err2 := os.ReadFile(base + ".key")
	tb, err3 := os.ReadFile(base + ".trust")
	if err1 != nil || err2 != nil || err3 != nil {
		return nil
	}
	key, err := uapolicy.ParsePrivateKey(kb)
	if err != nil || !uapolicy.KeyMatchesCertificate(key, der) {
		return nil
	}
	e := &enrollment{der: der, key: key}
	for rest := tb; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if cert, err := uapolicy.ParseCertificate(b.Bytes); err == nil {
			e.trusted = append(e.trusted, cert)
		}
	}
	return e
}

func (p *Protocol) saveEnrollment(base string, e *enrollment) {
	if p.pkiDir == "" {
		enrollMem[base] = e
		return
	}
	kb, err := uapolicy.MarshalPrivateKey(e.key)
	if err != nil || os.MkdirAll(filepath.Dir(base), 0o700) != nil {
		return
	}
	var trust bytes.Buffer
	for _, t := range e.trusted {
		_ = pem.Encode(&trust, &pem.Block{Type: "CERTIFICATE", Bytes: t.Raw})
	}
	_ = os.WriteFile(base+".der", e.der, 0o644)
	_ = os.WriteFile(base+".key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
	_ = os.WriteFile(base+".trust", trust.Bytes(), 0o644)
}

// enroll asks the GDS, over a signed and encrypted session with the gateway's self-signed certificate of the same key
// family (the GDS's own certificate trusted on first use, as any server's), signed in as the GDS user.
func (p *Protocol) enroll(ctx context.Context, c *Config, family, base string) (*enrollment, error) {
	policy := "Basic256Sha256"
	for _, pol := range Policies {
		if keyFamily(pol) == family && pol != "None" {
			policy = pol
			break
		}
	}
	der, key, err := p.clientIdentity(policy)
	if err != nil {
		return nil, err
	}
	eps, err := opcua.GetEndpoints(ctx, c.GDSEndpointURL)
	if err != nil {
		return nil, fmt.Errorf("its endpoints: %w", err)
	}
	ep, err := opcua.SelectEndpoint(eps, "", ua.MessageSecurityModeSignAndEncrypt, der)
	if err != nil {
		return nil, fmt.Errorf("no signed and encrypted endpoint for the gateway's certificate: %w", err)
	}
	gdsCert, err := p.trust(c.GDSEndpointURL, ep.ServerCertificate)
	if err != nil {
		return nil, err
	}
	tok := ua.UserTokenTypeAnonymous
	auth := opcua.AuthAnonymous()
	if c.GDSUsername != "" {
		tok, auth = ua.UserTokenTypeUserName, opcua.AuthUsername(c.GDSUsername, c.GDSPassword)
	}
	cl, err := opcua.NewClient(c.GDSEndpointURL, opcua.ApplicationURI(appURI), opcua.ApplicationName("ModBee Gateway"),
		opcua.Certificate(der), opcua.PrivateKeySigner(key), auth, opcua.SecurityFromEndpoint(ep, tok),
		opcua.TrustedCertificates(gdsCert), opcua.AutoReconnect(false))
	if err != nil {
		return nil, err
	}
	if err := cl.Connect(ctx); err != nil {
		return nil, err
	}
	defer func() { _ = cl.Close(context.Background()) }()
	pc := gds.NewPullClient(cl)
	pr := p.loadPending(base)
	if pr == nil {
		if pr, err = p.request(ctx, pc, family); err != nil {
			return nil, err
		}
		p.savePending(base, pr)
	}
	res, err := pc.WaitForCertificate(ctx, pr.appID, pr.reqID, time.Second)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("the GDS has not issued the certificate yet: its administrator approves the gateway's request %s, which the gateway waits for", pr.reqID)
		}
		if errors.Is(err, ua.StatusBadRequestNotAllowed) || errors.Is(err, ua.StatusBadInvalidArgument) || errors.Is(err, ua.StatusBadNotFound) {
			p.dropPending(base) // refused, or unknown to the GDS: the next attempt asks again
		}
		return nil, err
	}
	p.dropPending(base)
	if !uapolicy.KeyMatchesCertificate(pr.key, res.Certificate) {
		return nil, errors.New("the certificate the GDS issued is not for the gateway's key")
	}
	e := &enrollment{der: res.Certificate, key: pr.key}
	trust, err := pc.ReadTrustList(ctx, pr.appID, nil)
	if err != nil {
		return nil, fmt.Errorf("its trust list: %w", err)
	}
	if trust != nil {
		for _, d := range trust.TrustedCertificates {
			if cert, err := uapolicy.ParseCertificate(d); err == nil {
				e.trusted = append(e.trusted, cert)
			}
		}
	}
	for _, d := range res.IssuerCertificates {
		if cert, err := uapolicy.ParseCertificate(d); err == nil {
			e.trusted = append(e.trusted, cert)
		}
	}
	return e, nil
}

// pending is a certificate request the GDS has not answered yet: the application and request ids, and the key the
// request is for.
type pending struct {
	appID, reqID *ua.NodeID
	key          crypto.Signer
}

var pendingMem = map[string]*pending{}

// request registers the gateway with the GDS (when it is not yet) and asks for a certificate for a new key of the
// family, signed by the GDS's CA (the key stays on the gateway).
func (p *Protocol) request(ctx context.Context, pc *gds.PullClient, family string) (*pending, error) {
	found, err := pc.FindApplications(ctx, appURI)
	if err != nil {
		return nil, fmt.Errorf("finding the gateway's record: %w", err)
	}
	var appID *ua.NodeID
	if len(found) > 0 {
		appID = found[0].ApplicationID
	} else if appID, err = pc.RegisterApplication(ctx, &gds.ApplicationRecord{ApplicationURI: appURI, ApplicationType: ua.ApplicationTypeClient,
		ApplicationNames: []*ua.LocalizedText{ua.NewLocalizedText("ModBee Gateway")}, ProductURI: "urn:modbee:edge-gateway"}); err != nil {
		return nil, fmt.Errorf("registering the gateway: %w", err)
	}
	nk, err := newKeyFor(family)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	csr, err := gds.NewCertificateRequest(nk, appURI, "CN=ModBee Gateway "+host+",O=ModBee", []string{host})
	if err != nil {
		return nil, err
	}
	reqID, err := pc.StartSigningRequest(ctx, appID, nil, certificateTypes[family], csr)
	if err != nil {
		return nil, fmt.Errorf("asking for a certificate: %w", err)
	}
	return &pending{appID: appID, reqID: reqID, key: nk}, nil
}

func (p *Protocol) loadPending(base string) *pending {
	if p.pkiDir == "" {
		return pendingMem[base]
	}
	ids, err1 := os.ReadFile(base + ".request")
	kb, err2 := os.ReadFile(base + ".request.key")
	if err1 != nil || err2 != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(ids)), "\n")
	if len(lines) != 2 {
		return nil
	}
	appID, err1 := ua.ParseNodeID(lines[0])
	reqID, err2 := ua.ParseNodeID(lines[1])
	key, err3 := uapolicy.ParsePrivateKey(kb)
	if err1 != nil || err2 != nil || err3 != nil {
		return nil
	}
	return &pending{appID: appID, reqID: reqID, key: key}
}

func (p *Protocol) savePending(base string, r *pending) {
	if p.pkiDir == "" {
		pendingMem[base] = r
		return
	}
	kb, err := uapolicy.MarshalPrivateKey(r.key)
	if err != nil || os.MkdirAll(filepath.Dir(base), 0o700) != nil {
		return
	}
	_ = os.WriteFile(base+".request.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
	_ = os.WriteFile(base+".request", []byte(r.appID.String()+"\n"+r.reqID.String()+"\n"), 0o600)
}

func (p *Protocol) dropPending(base string) {
	if p.pkiDir == "" {
		delete(pendingMem, base)
		return
	}
	_ = os.Remove(base + ".request")
	_ = os.Remove(base + ".request.key")
}

// newKeyFor is a new key of the family (RSA 2048 for the RSA policies).
func newKeyFor(family string) (crypto.Signer, error) {
	if family == "rsa" {
		return rsaKey()
	}
	return newKey(family)
}
