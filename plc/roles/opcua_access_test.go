// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/ua"
)

// ── what the tests are made with ───────────────────────────────────────────────────────────────────────────────

type uaEnv struct {
	knxEnv
	dir   string
	mu    sync.Mutex
	lines []string
	files map[string][]byte
}

func (e *uaEnv) Dir() string { return e.dir }
func (e *uaEnv) Logf(f string, a ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lines = append(e.lines, fmt.Sprintf(f, a...))
}
func (e *uaEnv) File(name string, data []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.files[name] = data
	return nil
}

// said waits for a line of the log with this in it (the server tells of a refusal from a goroutine of its own).
func (e *uaEnv) said(what string) {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		e.mu.Lock()
		all := strings.Join(e.lines, "\n")
		e.mu.Unlock()
		if strings.Contains(all, what) {
			return
		}
	}
	e.t.Fatalf("the log does not say %q:\n%s", what, strings.Join(e.lines, "\n"))
}

type uaBench struct {
	*uaServer
	env  *uaEnv
	port int
}

func newUaBench(t *testing.T, dir string) *uaBench {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	env := &uaEnv{knxEnv: knxEnv{t: t, values: map[int]any{1: 1.5, 2: int64(7)}, wrote: map[int]any{}}, dir: dir, files: map[string][]byte{}}
	b := &uaBench{&uaServer{env: env}, env, port}
	t.Cleanup(b.Close)
	return b
}

// uaHash is a stored password as the runtime makes them.
func uaHash(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	k, _ := pbkdf2.Key(sha256.New, password, salt, 4096, 32)
	return "pbkdf2-sha256$4096$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(k)
}

func uaRow(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

func (b *uaBench) node(settings string, users []uaUserRow, trusted ...uaTrustedRow) *plc.Node {
	n := &plc.Node{ID: "u", Name: "UA", Type: "opcua-server", Lists: map[string][]json.RawMessage{"variables": {
		json.RawMessage(`{"variable":{"v":1,"name":"Setpoint","type":"LREAL","addr":0},"access":"readwrite"}`),
		json.RawMessage(`{"variable":{"v":2,"name":"Count","type":"DINT","addr":8},"access":"read"}`),
	}}}
	n.Settings = json.RawMessage(fmt.Sprintf(`{"port":%d%s}`, b.port, settings))
	for _, u := range users {
		n.Lists["users"] = append(n.Lists["users"], uaRow(u))
	}
	for _, c := range trusted {
		n.Lists["trusted"] = append(n.Lists["trusted"], uaRow(c))
	}
	return n
}

func (b *uaBench) apply(settings string, users []uaUserRow, trusted ...uaTrustedRow) {
	b.env.t.Helper()
	if err := b.Apply(b.env.t.Context(), b.node(settings, users, trusted...)); err != nil {
		b.env.t.Fatal(err)
	}
}

type uaCert struct {
	der []byte
	key *rsa.PrivateKey
}

func (c uaCert) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.der}))
}
func (c uaCert) id() string { return fingerprintOf(c.der) }

// uaClientCert is a client's certificate: made by itself, or by issuer.
func uaClientCert(t *testing.T, name, uri string, from, until time.Time, issuer *uaCert) uaCert {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(uri)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: from, NotAfter: until,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{u}, BasicConstraintsValid: true, IsCA: uri == ""}
	if uri == "" {
		tmpl.URIs, tmpl.ExtKeyUsage, tmpl.KeyUsage = nil, nil, x509.KeyUsageCertSign|x509.KeyUsageCRLSign
	}
	parent, by := tmpl, key
	if issuer != nil {
		parent, _ = x509.ParseCertificate(issuer.der)
		by = issuer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, by)
	if err != nil {
		t.Fatal(err)
	}
	return uaCert{der, key}
}

// uaMadeCert is a client's certificate made by itself, with these uses; ca: marked as an issuer's, as openssl req -x509 does.
func uaMadeCert(t *testing.T, name string, ca bool, use x509.KeyUsage, ext ...pkix.Extension) uaCert {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("urn:test:client")
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: use, URIs: []*url.URL{u}, BasicConstraintsValid: ca, IsCA: ca, ExtraExtensions: ext}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return uaCert{der, key}
}

// Many clients' certificates are not made as OPC 10000-6 table 50 says: those that can work do once trusted; the others
// are not offered to be trusted, and the log says what is wrong.
func TestUaCertificatesOfOtherTools(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	users := []uaUserRow{{"op", "read", uaHash("s3cret")}}
	login := func(c uaCert) uaLogin { return uaLogin{user: "op", pass: "s3cret", cert: &c} }
	clientAuth := pkix.Extension{Id: []int{2, 5, 29, 37}, Critical: true, Value: []byte{0x30, 0x0a, 6, 8, 0x2b, 6, 1, 5, 5, 7, 3, 2}}
	serverAuth := pkix.Extension{Id: []int{2, 5, 29, 37}, Critical: true, Value: []byte{0x30, 0x0a, 6, 8, 0x2b, 6, 1, 5, 5, 7, 3, 1}}
	plain := pkix.Extension{Id: []int{2, 5, 29, 15}, Value: []byte{3, 2, 5, 0xa0}} // digitalSignature, keyEncipherment; not critical
	signs := pkix.Extension{Id: []int{2, 5, 29, 15}, Value: []byte{3, 2, 7, 0x80}} // digitalSignature
	all := x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign
	for _, x := range []struct {
		cert  uaCert
		lacks string // "" = works once trusted
	}{
		{uaMadeCert(t, "openssl", true, 0), ""},
		{uaMadeCert(t, "no uses", false, 0), ""},
		{uaMadeCert(t, "two uses", false, 0, plain), ""},
		{uaMadeCert(t, "client", false, all, clientAuth), ""},
		{uaMadeCert(t, "signs only", false, 0, signs), "keyEncipherment;"},
		{uaMadeCert(t, "critical", false, x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment), "nonRepudiation, dataEncipherment, keyCertSign;"},
		{uaMadeCert(t, "server", false, all, serverAuth), "clientAuth;"},
	} {
		b.apply(`,"clients":"listed"`, users)
		b.refused(login(x.cert), ua.StatusBadSecurityChecksFailed)
		leaf, _ := x509.ParseCertificate(x.cert.der)
		name := leaf.Subject.CommonName
		if x.lacks == "" {
			b.env.said(`"` + name + `" from 127.0.0.1: its certificate is not in the list of trusted certificates; kept`)
		} else {
			b.env.said(`"` + name + `" from 127.0.0.1: its certificate is not made for an OPC UA client: its key usage lacks ` + x.lacks)
		}
		if kept := strings.Contains(fmt.Sprint(b.status()["rejected"]), x.cert.id()); kept != (x.lacks == "") {
			t.Errorf("%s: kept %v", name, kept)
		}
		b.apply(`,"clients":"listed"`, users, uaTrustedRow{name, x.cert.pem()})
		if x.lacks == "" {
			b.in(login(x.cert))
		} else {
			b.refused(login(x.cert), ua.StatusBadCertificateUseNotAllowed)
		}
	}
}

func goodCert(t *testing.T, name string) uaCert {
	return uaClientCert(t, name, "urn:test:client", time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour), nil)
}

type uaLogin struct {
	user, pass string
	cert       *uaCert // nil: unencrypted
	uri        string
}

func (b *uaBench) dial(l uaLogin) (*opcua.Client, error) {
	opts := []opcua.Option{opcua.AutoReconnect(false), opcua.InsecureSkipVerify(), opcua.InsecureNoSecurity(), opcua.InsecureSkipDiscoveredEndpointsCheck(),
		opcua.ApplicationURI("urn:test:client"), opcua.RequestTimeout(20 * time.Second)}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	addr := fmt.Sprintf("opc.tcp://127.0.0.1:%d", b.port)
	auth := ua.UserTokenTypeAnonymous
	if l.user != "" {
		auth = ua.UserTokenTypeUserName
		opts = append(opts, opcua.AuthUsername(l.user, l.pass))
	}
	want := ua.SecurityPolicyURINone
	if l.cert != nil {
		want = ua.SecurityPolicyURIBasic256Sha256
	}
	eps, err := opcua.GetEndpoints(ctx, addr, opcua.InsecureNoSecurity())
	if err != nil {
		return nil, err
	}
	var ep *ua.EndpointDescription
	for _, x := range eps {
		if x.SecurityPolicyURI == want && x.SecurityMode != ua.MessageSecurityModeSign {
			ep = x
		}
	}
	if ep == nil {
		return nil, errors.New("no such endpoint")
	}
	if l.cert != nil {
		opts = append(opts, opcua.Certificate(l.cert.der), opcua.PrivateKey(l.cert.key))
	}
	opts = append(opts, opcua.SecurityFromEndpoint(ep, auth))
	if l.uri != "" {
		opts = append(opts, opcua.ApplicationURI(l.uri)) // last: the certificate's option sets it too
	}
	c, err := opcua.NewClient(addr, opts...)
	if err != nil {
		return nil, err
	}
	if err := c.Connect(ctx); err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	b.env.t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c, nil
}

func (b *uaBench) in(l uaLogin) *opcua.Client {
	b.env.t.Helper()
	c, err := b.dial(l)
	if err != nil {
		b.env.t.Fatalf("%s is refused: %v", l.user, err)
	}
	return c
}

func (b *uaBench) refused(l uaLogin, status ua.StatusCode) {
	b.env.t.Helper()
	if _, err := b.dial(l); !errors.Is(err, status) {
		b.env.t.Fatalf("%q: not refused with %v but %v", l.user, status, err)
	}
}

func uaWrite(c *opcua.Client, name string, v any) ua.StatusCode {
	res, err := c.Write(context.Background(), &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: uaVarID(name), AttributeID: ua.AttributeIDValue,
		Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(v)}}}})
	if err != nil {
		var s ua.StatusCode
		if errors.As(err, &s) {
			return s
		}
		return ua.StatusBad
	}
	return res.Results[0]
}

func uaRead(c *opcua.Client, name string, a ua.AttributeID) (any, ua.StatusCode) {
	res, err := c.Read(context.Background(), &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: uaVarID(name), AttributeID: a}}})
	if err != nil {
		return nil, ua.StatusBadConnectionClosed
	}
	if res.Results[0].Value == nil {
		return nil, res.Results[0].Status
	}
	return res.Results[0].Value.Value(), res.Results[0].Status
}

func uaVarID(name string) *ua.NodeID { return ua.NewStringNodeID(1, name) }

func (b *uaBench) status() map[string]any {
	j, _ := json.Marshal(b.Status())
	var m map[string]any
	_ = json.Unmarshal(j, &m)
	return m
}

// ended waits until a client's session is no more.
func ended(t *testing.T, c *opcua.Client) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, st := uaRead(c, "Count", ua.AttributeIDValue); st != ua.StatusOK {
			return
		}
	}
	t.Fatal("the session goes on")
}

// ── the threats ────────────────────────────────────────────────────────────────────────────────────────────────

func TestUaPasswordForms(t *testing.T) {
	h := uaHash("s3cret")
	if !passwordMatches(h, "s3cret") || passwordMatches(h, "s3creT") || passwordMatches(h, "") {
		t.Fatal("the password and no other")
	}
	// made by the runtime's mq_auth (PBKDF2-HMAC-SHA256, RFC 7914 11's vector: "passwd", salt "salt", 1 round)
	if !passwordMatches("pbkdf2-sha256$1$73616c74$55ac046e56e3089fec1691c22544b605f94185216dde0465e68b9d57c20dacbc", "passwd") {
		t.Fatal("the vector of RFC 7914")
	}
	for _, bad := range []string{"", "s3cret", "pbkdf2-sha256$$$", "pbkdf2-sha256$0$00$00", "pbkdf2-sha256$99999999$00$" + strings.Repeat("00", 32), "pbkdf2-sha256$1$zz$" + strings.Repeat("00", 32), noPassword} {
		if passwordMatches(bad, "s3cret") {
			t.Fatalf("%q lets somebody in", bad)
		}
	}
}

// Wrong password, unknown user, a user without a password yet, very long ones: one answer to the client, the reason in
// the log; reading and writing by right; anonymous off.
func TestUaUsersAndTheirRights(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	users := []uaUserRow{{"viewer", "read", uaHash("look")}, {"op", "readwrite", uaHash("s3cret")}, {"new", "read", ""}}
	b.apply("", users)
	cert := goodCert(t, "Client")

	op := b.in(uaLogin{user: "op", pass: "s3cret", cert: &cert})
	if st := uaWrite(op, "Setpoint", 42.5); st != ua.StatusOK {
		t.Fatal(st)
	}
	if v, _ := b.env.written(1); v != 42.5 {
		t.Fatalf("written %v", v)
	}
	if st := uaWrite(op, "Count", int32(1)); st != ua.StatusBadNotWritable {
		t.Fatalf("a variable the list lets only be read: %v", st)
	}
	viewer := b.in(uaLogin{user: "viewer", pass: "look", cert: &cert})
	if v, st := uaRead(viewer, "Count", ua.AttributeIDValue); st != ua.StatusOK || v != int32(7) {
		t.Fatal(v, st)
	}
	if st := uaWrite(viewer, "Setpoint", 1.0); st != ua.StatusBadUserAccessDenied {
		t.Fatalf("a user who may only read wrote: %v", st)
	}
	if v, _ := b.env.written(1); v != 42.5 {
		t.Fatalf("written by the viewer: %v", v)
	}

	for _, l := range []uaLogin{{user: "op", pass: "wrong"}, {user: "OP", pass: "s3cret"}, {user: "ghost", pass: "s3cret"}, {user: "new", pass: "x"},
		{user: "op", pass: strings.Repeat("x", 1100)}, {user: strings.Repeat("n", 3000) + "\n2026 forged line", pass: "x"}} {
		b.uaServer.mu.Lock()
		b.failures = 0 // the waits are another test's
		b.uaServer.mu.Unlock()
		l.cert = &cert
		b.refused(l, ua.StatusBadUserAccessDenied)
	}
	b.refused(uaLogin{cert: &cert}, ua.StatusBadIdentityTokenRejected)
	b.env.said(`the user "op": wrong password`)
	b.env.said(`the user "ghost": no such user`)
	b.env.said(`the user "new": this user has no password on the controller yet`)
	b.env.said("it signed in without a user, which the server does not allow")
	b.env.said(strings.Repeat("n", 100) + `...`)
	all := strings.Join(b.env.lines, "\n")
	if strings.Contains(all, "s3cret") || strings.Contains(all, "forged") || strings.Contains(all, "$4096$") {
		t.Fatalf("the log has what it must not:\n%s", all)
	}
	j, _ := json.Marshal(b.Status())
	if strings.Contains(string(j), "pbkdf2") || strings.Contains(string(j), "s3cret") {
		t.Fatalf("the status has a password: %s", j)
	}
	st := b.status()
	if got := fmt.Sprint(st["users"]); !strings.Contains(got, "logins:1 name:op password:true refusals:2") || !strings.Contains(got, "name:new password:false") {
		t.Fatal(got)
	}
	if len(st["sessions"].([]any)) != 2 {
		t.Fatal(st["sessions"])
	}
}

// Guessing is slow, over one connection or many; the right password is not.
func TestUaGuessingIsSlowed(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	b.apply("", []uaUserRow{{"op", "read", uaHash("s3cret")}})
	cert := goodCert(t, "Client")
	from := time.Now()
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { _, _ = b.dial(uaLogin{user: "op", pass: "guess", cert: &cert}) })
	}
	time.Sleep(700 * time.Millisecond) // they wait now
	right := time.Now()
	b.in(uaLogin{user: "op", pass: "s3cret", cert: &cert})
	if d := time.Since(right); d > 700*time.Millisecond {
		t.Fatalf("the right password took %v while others guess", d)
	}
	wg.Wait()
	if d := time.Since(from); d < 3900*time.Millisecond {
		t.Fatalf("three guesses at once took %v", d) // 1, 2 and 4 s
	}
}

// A password goes over an unencrypted connection only where that is allowed, and an unencrypted-only server without
// either does not run.
func TestUaUnencrypted(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	users := []uaUserRow{{"op", "readwrite", uaHash("s3cret")}}
	b.apply(`,"security":"both","anonymous":true`, users)
	anon := b.in(uaLogin{})
	if st := uaWrite(anon, "Setpoint", 1.0); st != ua.StatusBadUserAccessDenied {
		t.Fatalf("a client without a user wrote: %v", st)
	}
	if _, err := b.dial(uaLogin{user: "op", pass: "s3cret"}); err == nil {
		t.Fatal("a password was taken unencrypted")
	}
	// an online change: they may write, in the same session
	b.apply(`,"security":"both","anonymous":true,"anonymousWrite":true`, users)
	if st := uaWrite(anon, "Setpoint", 2.0); st != ua.StatusOK {
		t.Fatal(st)
	}
	b.apply(`,"security":"both"`, users) // neither: nobody could use an unencrypted endpoint, so there is none
	if _, err := b.dial(uaLogin{}); err == nil {
		t.Fatal("without a user, unencrypted")
	}
	b.apply(`,"security":"none","plainPasswords":true`, users)
	if st := uaWrite(b.in(uaLogin{user: "op", pass: "s3cret"}), "Setpoint", 3.0); st != ua.StatusOK {
		t.Fatal(st)
	}
	if err := b.Apply(t.Context(), b.node(`,"security":"none"`, users)); err == nil || b.status()["running"] != false {
		t.Fatal("it runs, and nobody can sign in")
	}
}

// Only those listed: untrusted, expired, not valid yet, of another application, issued by somebody; trusting one that
// was refused, withdrawing it while connected.
func TestUaTrustedCertificates(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	users := []uaUserRow{{"op", "read", uaHash("s3cret")}}
	day := 24 * time.Hour
	now := time.Now()
	good, other := goodCert(t, "Good"), goodCert(t, "Other\nforged")
	old := uaClientCert(t, "Old", "urn:test:client", now.Add(-2*day), now.Add(-day), nil)
	soon := uaClientCert(t, "Soon", "urn:test:client", now.Add(day), now.Add(2*day), nil)
	ca := uaClientCert(t, "CA", "", now.Add(-day), now.Add(day), nil)
	issued := uaClientCert(t, "Issued", "urn:test:client", now.Add(-day), now.Add(day), &ca)
	row := func(name string, c ...uaCert) uaTrustedRow {
		var p string
		for _, x := range c {
			p += x.pem()
		}
		return uaTrustedRow{name, p}
	}
	listed := `,"clients":"listed"`
	list := []uaTrustedRow{row("good", good), row("old", old), row("soon", soon), row("issued", issued, ca)}
	b.apply(listed, users, list...)
	login := func(c uaCert) uaLogin { return uaLogin{user: "op", pass: "s3cret", cert: &c} }

	b.in(login(good))
	b.in(login(issued))
	b.refused(login(other), ua.StatusBadSecurityChecksFailed)
	b.env.said(`the client "Other?forged" from 127.0.0.1: its certificate is not in the list of trusted certificates; kept`)
	b.refused(login(old), ua.StatusBadCertificateTimeInvalid)
	b.env.said(`the client "Old" from 127.0.0.1: its certificate is valid from`)
	b.refused(login(soon), ua.StatusBadCertificateTimeInvalid)
	b.env.said(`the client "Soon"`)
	strange := uaClientCert(t, "Strange", "urn:test:client", now.Add(-2*day), now.Add(-day), nil)
	b.refused(login(strange), ua.StatusBadCertificateTimeInvalid) // not in the list, and expired: not kept
	bad := login(good)
	bad.uri = "urn:somebody:else"
	b.refused(bad, ua.StatusBadCertificateURIInvalid)
	b.env.said(`(ApplicationUri "urn:somebody:else")`)
	// an issuer in a row is no client, nor does it let in others it issued
	sibling := uaClientCert(t, "Sibling", "urn:test:client", now.Add(-day), now.Add(day), &ca)
	b.refused(login(sibling), ua.StatusBadSecurityChecksFailed)
	// nor does a client's own certificate that is marked as an issuer's
	marked := uaMadeCert(t, "Marked", true, x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment|x509.KeyUsageDataEncipherment|
		x509.KeyUsageContentCommitment|x509.KeyUsageCertSign|x509.KeyUsageCRLSign)
	child := uaClientCert(t, "Child", "urn:test:client", now.Add(-day), now.Add(day), &marked)
	b.apply(listed, users, append(list, row("marked", marked))...)
	b.in(login(marked))
	b.refused(login(child), ua.StatusBadSecurityChecksFailed)
	tl, _ := uaTrustList(append(list, row("marked", marked)))
	if err := tl.check(append(slices.Clone(child.der), marked.der...)); err != ua.StatusBadCertificateUntrusted {
		t.Fatalf("with its issuer's after it: %v", err)
	}
	if err := tl.check(append(slices.Clone(issued.der), ca.der...)); err != nil {
		t.Fatalf("a trusted one with its issuer's after it: %v", err)
	}
	b.env.said(`the client "Child" from 127.0.0.1: its certificate is not in the list of trusted certificates`)
	// an issuer's in front does, for as long as it is there and valid
	b.apply(listed, users, append(list, row("everybody of CA", ca))...)
	s := b.in(login(sibling))
	b.refused(login(child), ua.StatusBadSecurityChecksFailed)
	b.apply(listed, users, list...)
	ended(t, s)
	b.refused(login(sibling), ua.StatusBadSecurityChecksFailed)
	oldCA := uaClientCert(t, "Old CA", "", now.Add(-2*day), now.Add(-day), nil)
	late := uaClientCert(t, "Late", "urn:test:client", now.Add(-day), now.Add(day), &oldCA)
	b.apply(listed, users, append(list, row("late", late, oldCA))...)
	if _, err := b.dial(login(late)); err == nil {
		t.Fatal("in with an issuer that has expired")
	}
	b.apply(listed, users, list...)

	rejected := func() string { return fmt.Sprint(b.status()["rejected"]) }
	if r := rejected(); !strings.Contains(r, other.id()) || strings.Contains(r, old.id()) || strings.Contains(r, strange.id()) || !strings.Contains(r, sibling.id()) {
		t.Fatalf("kept: %s", r)
	}
	// as the IDE trusts one
	if _, err := b.Act(t.Context(), "certificate:"+other.id()); err != nil {
		t.Fatal(err)
	}
	if got := string(b.env.files[uaClientFile]); got != other.pem() {
		t.Fatalf("the file: %s", got)
	}
	b.apply(listed, users, append(list, uaTrustedRow{"other", string(b.env.files[uaClientFile])})...)
	c := b.in(login(other))
	if strings.Contains(rejected(), other.id()) {
		t.Fatal("trusted, and still among the refused")
	}
	b.apply(listed, users, list...) // withdrawn while it is connected
	ended(t, c)
	b.refused(login(other), ua.StatusBadSecurityChecksFailed)

	if err := b.Apply(t.Context(), b.node(listed, users, row("good", good), uaTrustedRow{"junk", "no certificate"})); err == nil || !strings.Contains(err.Error(), "junk") {
		t.Fatalf("a row that is no certificate: %v", err)
	}
	b.in(login(good))
	b.apply("", users) // any certificate: also an expired one, but never one of another application
	b.in(login(old))
	b.refused(bad, ua.StatusBadCertificateURIInvalid)
}

// A user who is removed, or gets another password, is out at once; one who loses a right cannot write any more.
func TestUaUsersChangeWhileConnected(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	cert := goodCert(t, "Client")
	op, viewer := uaUserRow{"op", "readwrite", uaHash("s3cret")}, uaUserRow{"viewer", "read", uaHash("look")}
	b.apply("", []uaUserRow{op, viewer})
	o, v := b.in(uaLogin{user: "op", pass: "s3cret", cert: &cert}), b.in(uaLogin{user: "viewer", pass: "look", cert: &cert})
	op.Access = "read"
	b.apply("", []uaUserRow{op, viewer})
	if st := uaWrite(o, "Setpoint", 1.0); st != ua.StatusBadUserAccessDenied {
		t.Fatalf("a right taken away: %v", st)
	}
	b.apply("", []uaUserRow{op})
	ended(t, v)
	b.refused(uaLogin{user: "viewer", pass: "look", cert: &cert}, ua.StatusBadUserAccessDenied)
	if _, st := uaRead(o, "Count", ua.AttributeIDValue); st != ua.StatusOK {
		t.Fatalf("the other user's session ended: %v", st)
	}
	op.PasswordHash = uaHash("another")
	b.apply("", []uaUserRow{op})
	ended(t, o)
	b.in(uaLogin{user: "op", pass: "another", cert: &cert})
}

// The list of refused certificates is bounded in number and size, stays across a restart, and can be emptied.
func TestUaRejectedList(t *testing.T) {
	dir := t.TempDir()
	b := newUaBench(t, dir)
	first := goodCert(t, "Client 0")
	for i := range uaMaxRejected + 4 {
		c := first
		if i > 0 {
			c = goodCert(t, fmt.Sprint("Client ", i))
		}
		if !b.keepRejected(c.der, "10.0.0.1", "x") {
			t.Fatal(i)
		}
		if i > 2 && i < uaMaxRejected+3 {
			b.keepRejected(first.der, "10.0.0.2", "again") // seen all the time: stays
		}
	}
	if len(b.uaServer.rejected) != uaMaxRejected {
		t.Fatalf("%d kept", len(b.uaServer.rejected))
	}
	if got := b.uaServer.rejected[len(b.uaServer.rejected)-2]; got.id != first.id() || got.From != "10.0.0.2" {
		t.Fatalf("the one seen often is gone: %+v", got)
	}
	big := uaClientCert(t, strings.Repeat("x", 9000), "urn:test:client", time.Now(), time.Now().Add(time.Hour), nil)
	if b.keepRejected(big.der, "10.0.0.1", "x") || b.keepRejected([]byte("junk"), "10.0.0.1", "x") {
		t.Fatal("too large, or no certificate, and kept")
	}
	b.Close()
	fi, err := os.Stat(filepath.Join(dir, "pki", "rejected.json"))
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Size() > uaMaxRejected*(uaMaxRejectedSize*4/3+500) {
		t.Fatal(fi, err)
	}

	b = newUaBench(t, dir)
	b.apply(`,"clients":"listed"`, []uaUserRow{{"op", "read", uaHash("x")}})
	if got := b.status()["rejected"].([]any); len(got) != uaMaxRejected {
		t.Fatalf("%d after a restart", len(got))
	}
	if _, err := b.Act(t.Context(), "forget:"+first.id()); err != nil || len(b.uaServer.rejected) != uaMaxRejected-1 {
		t.Fatal(err)
	}
	if _, err := b.Act(t.Context(), "certificate:"+first.id()); err == nil {
		t.Fatal("a certificate that is gone")
	}
	if _, err := b.Act(t.Context(), "forget:all"); err != nil || len(b.uaServer.rejected) != 0 {
		t.Fatal(err)
	}
	if _, err := b.Act(t.Context(), "else"); err == nil {
		t.Fatal("an action it does not have")
	}
}

func TestUaLogIsBounded(t *testing.T) {
	b := newUaBench(t, t.TempDir())
	for range 500 {
		b.logRefusal("a client")
	}
	if len(b.env.lines) != uaLogLines {
		t.Fatalf("%d lines", len(b.env.lines))
	}
	b.logFrom = time.Now().Add(-2 * time.Minute)
	b.logRefusal("a client")
	if b.env.lines[uaLogLines] != "480 more refused, not listed" {
		t.Fatal(b.env.lines[uaLogLines:])
	}
}
