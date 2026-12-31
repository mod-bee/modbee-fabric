// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/ua"
	"github.com/otfabric/go-opcua/uacp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

type Config struct {
	EndpointURL    string `json:"endpointUrl"`
	SecurityPolicy string `json:"securityPolicy"`
	SecurityMode   string `json:"securityMode"`
	// ECCSignLegacyKeys derives an ECC Sign channel's keys with the key lengths older stacks use (go-opcua's
	// ECCSignLegacyKeyLength), for a server built on one; otherwise as OPC UA Part 6 says.
	ECCSignLegacyKeys bool `json:"eccSignLegacyKeys"`
	// Encoding of an opc.wss / opc.https endpoint: "binary" (UA Binary, the default) or "json" (UA JSON).
	Encoding string `json:"encoding"`
	// TLSCertificate (PEM) is the certificate an opc.wss / opc.https server's TLS certificate is checked against (its
	// CA, or itself); empty: the system's trusted roots.
	TLSCertificate string `json:"tlsCertificate"`
	// Connect "direct" (the default) dials the server; "reverse" waits for the server to dial the gateway on
	// ReverseListen (host:port), from behind a firewall or NAT. ServerURI, when set, is the ApplicationUri the server
	// must announce (needed when several servers dial one port).
	Connect       string `json:"connect"`
	ReverseListen string `json:"reverseListen"`
	ServerURI     string `json:"serverUri"`
	// CertificateSource "self" (the default) is a self-signed certificate the gateway makes; "gds" has a Global
	// Discovery Server issue it (and its trust list decides which servers are trusted).
	CertificateSource string `json:"certificateSource"`
	GDSEndpointURL    string `json:"gdsEndpointUrl"`
	GDSUsername       string `json:"gdsUsername"`
	GDSPassword       string `json:"gdsPassword"`

	Auth                 string `json:"auth"`
	Username             string `json:"username"`
	Password             string `json:"password"`
	UserCertificate      string `json:"userCertificate"`
	UserKey              string `json:"userKey"`
	IssuedToken          string `json:"issuedToken"`
	PublishingIntervalMs int    `json:"publishingIntervalMs"`
	TimeoutMs            int    `json:"timeoutMs"`
}

// transportProfile is the transport an endpoint URL and encoding name; "" for an endpoint URL go-opcua cannot dial.
func transportProfile(endpointURL, encoding string) string {
	u, err := url.Parse(endpointURL)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "opc.tcp":
		return ua.TransportProfileUATCP
	case "opc.wss":
		if encoding == "json" {
			return ua.TransportProfileWSSJSON
		}
		return ua.TransportProfileWSS
	case "opc.https", "https":
		if encoding == "json" {
			return ua.TransportProfileHTTPSJSON
		}
		return ua.TransportProfileHTTPS
	}
	return ""
}

func (c *Config) tlsConfig() (*tls.Config, error) {
	if strings.TrimSpace(c.TLSCertificate) == "" {
		return nil, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(c.TLSCertificate)) {
		return nil, errors.New("the TLS certificate is not PEM")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

// reverse listeners are shared: several connections may wait on one port, each for its own server.
var (
	reverseMu sync.Mutex
	reverses  = map[string]*sharedListener{}
)

type sharedListener struct {
	l    *uacp.ReverseListener
	refs int
}

func listenReverse(ctx context.Context, addr string) (*uacp.ReverseListener, func(), error) {
	reverseMu.Lock()
	defer reverseMu.Unlock()
	s := reverses[addr]
	if s == nil {
		l, err := uacp.ListenReverse(ctx, addr, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("listening for the server on %s: %w", addr, err)
		}
		s = &sharedListener{l: l}
		reverses[addr] = s
	}
	s.refs++
	var once sync.Once
	return s.l, func() {
		once.Do(func() {
			reverseMu.Lock()
			defer reverseMu.Unlock()
			if s.refs--; s.refs == 0 {
				delete(reverses, addr)
				_ = s.l.Close()
			}
		})
	}, nil
}

func (p *Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	profile := transportProfile(c.EndpointURL, c.Encoding)
	if profile == "" {
		return nil, errors.New("the endpoint URL must start with opc.tcp://, opc.wss:// or opc.https://")
	}
	policy, mode := c.SecurityPolicy, c.SecurityMode
	if policy == "" {
		policy = "Basic256Sha256"
	}
	if !knownPolicy(policy) {
		return nil, fmt.Errorf("security policy %q is not one OPC UA defines (%s)", policy, strings.Join(Policies, ", "))
	}
	if mode == "" {
		mode = "SignAndEncrypt"
	}
	if policy == "None" {
		mode = "None"
	} else if mode == "None" {
		// A security policy without signing protects nothing: refuse it rather than connect less safely than asked.
		return nil, fmt.Errorf("security policy %s needs mode Sign or SignAndEncrypt", policy)
	}
	timeout := time.Duration(max(c.TimeoutMs, 1000)) * time.Millisecond
	if c.TimeoutMs == 0 {
		timeout = 5 * time.Second
	}
	tlsCfg, err := c.tlsConfig()
	if err != nil {
		return nil, err
	}
	// What reaches the server: the endpoint URL, or the server dialling in on a shared reverse listener.
	var reach []opcua.Option
	release := func() {}
	if tlsCfg != nil {
		reach = append(reach, opcua.TLSConfig(tlsCfg))
	}
	if c.Connect == "reverse" {
		if c.ReverseListen == "" {
			return nil, errors.New("a reverse connection names the address the gateway listens on (host:port)")
		}
		l, done, err := listenReverse(ctx, c.ReverseListen)
		if err != nil {
			return nil, err
		}
		release = done
		var ro []opcua.ReverseConnectOption
		if c.ServerURI != "" {
			ro = append(ro, opcua.ReverseServerURI(c.ServerURI))
		}
		reach = append(reach, opcua.ReverseConnectListener(l, ro...), opcua.DialTimeout(max(timeout, 30*time.Second)))
	}
	cn, err := p.dial(ctx, &c, policy, mode, profile, timeout, reach)
	if err != nil {
		release()
		return nil, err
	}
	cn.release = release
	return cn, nil
}

// eccSignLegacy are the ECC policies whose Sign channels older stacks key differently.
var eccSignLegacy = map[string]bool{"ECC_nistP256": true, "ECC_nistP384": true, "ECC_brainpoolP256r1": true, "ECC_brainpoolP384r1": true}

func (p *Protocol) dial(ctx context.Context, c *Config, policy, mode, profile string, timeout time.Duration, reach []opcua.Option) (*conn, error) {
	line := opcua.DefaultDialer()
	within := line.Dialer.Timeout
	line.Dialer = drv.LineDialer(ctx).NetDialer()
	line.Dialer.Timeout = within
	opts := append([]opcua.Option{
		opcua.Dialer(line),
		opcua.ApplicationURI(appURI),
		opcua.ApplicationName(appName),
		opcua.RequestTimeout(timeout),
		// the server's state read every 5 s, whatever else is sent: a read without an answer within the timeout is a
		// lost connection (a server gone without closing it, which a Publish waiting for a keep-alive notices only
		// minutes later), and a server that shuts down is left and come back to as it says (Part 5 6.3.1)
		opcua.MonitorServerState(0, nil),
		opcua.SecurityPolicy(ua.SecurityPolicyURIPrefix + policy),
		opcua.SecurityModeString(mode),
	}, reach...)
	if c.ECCSignLegacyKeys && mode == "Sign" && eccSignLegacy[policy] {
		opts = append(opts, opcua.ECCSignLegacyKeyLength())
	}
	if uri := ua.SecurityPolicyURIPrefix + policy; ua.IsObsoleteSecurityPolicy(uri) {
		// The connection names the deprecated policy itself: that choice is the administrative intervention the
		// client asks for before it speaks one.
		opts = append(opts, opcua.AllowObsoleteSecurityPolicies(uri))
	}
	var trusted []*x509.Certificate
	gds := c.CertificateSource == "gds"
	if policy != "None" {
		var der []byte
		var key crypto.Signer
		var err error
		if gds {
			der, key, trusted, err = p.enrolled(ctx, c, policy)
		} else {
			der, key, err = p.clientIdentity(policy)
		}
		if err != nil {
			return nil, err
		}
		opts = append(opts, opcua.Certificate(der), opcua.PrivateKeySigner(key))
		if issuers := issuersOf(der, trusted); len(issuers) > 0 {
			// A server that holds only the GDS's root (or none of its CAs) builds the chain from what is sent.
			opts = append(opts, opcua.IssuerCertificates(issuers...))
		}
	}
	tok := ua.UserTokenTypeAnonymous
	switch c.Auth {
	case "username":
		tok = ua.UserTokenTypeUserName
		opts = append(opts, opcua.AuthUsername(c.Username, c.Password))
	case "certificate":
		tok = ua.UserTokenTypeCertificate
		der, err := pemDER(c.UserCertificate, "user certificate")
		if err != nil {
			return nil, err
		}
		key, err := userKey(c.UserKey)
		if err != nil {
			return nil, err
		}
		opts = append(opts, opcua.AuthCertificate(der), opcua.AuthPrivateKeySigner(key))
	case "issuedToken":
		tok = ua.UserTokenTypeIssuedToken
		if c.IssuedToken == "" {
			return nil, errors.New("sign-in by an issued token needs the token")
		}
		opts = append(opts, opcua.AuthIssuedToken([]byte(c.IssuedToken)))
	default:
		opts = append(opts, opcua.AuthAnonymous())
	}
	// The endpoint's own description says which user token policies it offers; go-opcua picks from it. An endpoint, or a
	// sign-in, the server does not offer is said so, with what it does offer: sent anyway, the server only answers
	// "the user identity token is not valid".
	eps, err := opcua.GetEndpoints(ctx, c.EndpointURL, reach...)
	if err != nil {
		return nil, fmt.Errorf("the server's endpoints: %w", err)
	}
	ep := endpointFor(eps, policy, mode, profile)
	if ep == nil {
		return nil, fmt.Errorf("the server has no %s endpoint with security %s / %s (it offers: %s)", transportName(profile), policy, mode, offeredEndpoints(eps))
	}
	if !offersToken(ep, tok) {
		return nil, fmt.Errorf("the server does not take sign-in by %s on its %s / %s endpoint (it takes: %s)", signIn(tok), policy, mode, offeredTokens(ep))
	}
	opts = append(opts, opcua.SecurityFromEndpoint(ep, tok))
	switch {
	case policy == "None":
		opts = append(opts, opcua.InsecureNoSecurity()) // the connection's own choice: no certificates are exchanged
	case gds:
		opts = append(opts, opcua.TrustedCertificates(trusted...)) // the GDS's trust list decides
	default:
		cert, err := p.trust(c.EndpointURL, ep.ServerCertificate)
		if err != nil {
			return nil, err
		}
		opts = append(opts, opcua.TrustedCertificates(cert))
	}
	w := newWatch()
	cl, err := opcua.NewClient(c.EndpointURL, append(opts, opcua.WithConnStateHandler(w.state))...)
	if err != nil {
		return nil, err
	}
	if err := cl.Connect(ctx); err != nil {
		var unknown x509.UnknownAuthorityError
		if gds && errors.As(err, &unknown) {
			return nil, fmt.Errorf("the server's certificate is not on the trust list of the GDS at %s: have the GDS trust it, or issue it: %w", c.GDSEndpointURL, err)
		}
		return nil, err
	}
	w.up.Store(true)
	conn := newConn(cl, *c, w)
	conn.readLimits(ctx)
	return conn, nil
}

// endpointFor is the endpoint with this security policy and mode on this transport, or nil.
func endpointFor(eps []*ua.EndpointDescription, policy, mode, profile string) *ua.EndpointDescription {
	for _, ep := range eps {
		tp := ep.TransportProfileURI
		if tp == "" {
			tp = ua.TransportProfileUATCP
		}
		if tp == profile && strings.HasSuffix(ep.SecurityPolicyURI, "#"+policy) && strings.EqualFold(ep.SecurityMode.String(), "MessageSecurityMode"+mode) {
			return ep
		}
	}
	return nil
}

func transportName(profile string) string {
	switch profile {
	case ua.TransportProfileWSS:
		return "opc.wss"
	case ua.TransportProfileWSSJSON:
		return "opc.wss (UA JSON)"
	case ua.TransportProfileHTTPS:
		return "opc.https"
	case ua.TransportProfileHTTPSJSON:
		return "opc.https (UA JSON)"
	}
	return "opc.tcp"
}

// offeredEndpoints: the security policy / mode pairs a server offers, for a message (None / None, Basic256Sha256 /
// Sign), each with its transport when it is not opc.tcp.
func offeredEndpoints(eps []*ua.EndpointDescription) string {
	seen, out := map[string]bool{}, []string{}
	for _, ep := range eps {
		s := ep.SecurityPolicyURI[strings.LastIndex(ep.SecurityPolicyURI, "#")+1:] + " / " + strings.TrimPrefix(ep.SecurityMode.String(), "MessageSecurityMode")
		if ep.TransportProfileURI != "" && ep.TransportProfileURI != ua.TransportProfileUATCP {
			s += " (" + transportName(ep.TransportProfileURI) + ")"
		}
		if !seen[s] {
			seen[s], out = true, append(out, s)
		}
	}
	return strings.Join(out, ", ")
}

func offersToken(ep *ua.EndpointDescription, tok ua.UserTokenType) bool {
	for _, t := range ep.UserIdentityTokens {
		if t.TokenType == tok {
			return true
		}
	}
	return false
}

// offeredTokens: the sign-ins an endpoint takes, in the connection form's words.
func offeredTokens(ep *ua.EndpointDescription) string {
	out := []string{}
	for _, t := range ep.UserIdentityTokens {
		out = append(out, signIn(t.TokenType))
	}
	return strings.Join(out, ", ")
}

func signIn(tok ua.UserTokenType) string {
	switch tok {
	case ua.UserTokenTypeAnonymous:
		return "anonymous"
	case ua.UserTokenTypeUserName:
		return "user name and password"
	case ua.UserTokenTypeCertificate:
		return "certificate"
	case ua.UserTokenTypeIssuedToken:
		return "issued token"
	}
	return strings.TrimPrefix(tok.String(), "UserTokenType")
}

// issuersOf is the CAs of a trust list a GDS-issued certificate is sent with: each CA there, when one of them signed
// the certificate (the client then sends the chain that starts at it); none for a certificate none of them signed.
func issuersOf(der []byte, trusted []*x509.Certificate) [][]byte {
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil
	}
	var cas [][]byte
	signed := false
	for _, t := range trusted {
		if !t.IsCA || t.Equal(leaf) {
			continue
		}
		cas = append(cas, t.Raw)
		if leaf.CheckSignatureFrom(t) == nil {
			signed = true
		}
	}
	if !signed {
		return nil
	}
	return cas
}
