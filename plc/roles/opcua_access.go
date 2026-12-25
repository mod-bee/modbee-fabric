// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
	"github.com/otfabric/go-opcua/uapolicy"
)

// Who may use the OPC UA server: its users (the runtime keeps their passwords as hashes and gives those), the list of
// trusted client certificates, and the certificates it refused, kept so that a person can trust them.

const (
	uaMaxPassword = 1024 // bytes, as the runtime takes them
	// A wrong sign-in is answered later than the one before, up to uaSlowest, until a minute passes without one. A right
	// one is answered at once, so nobody can lock a user out (OPC 10000-4 5.7.3: "Sporadic failures shall not delay
	// connections with valid tokens").
	uaSlowest  = 5 * time.Second
	uaForgiven = time.Minute
	// The new channels, sessions and sign-ins the server works on: this many a second, and a burst (every client coming
	// back after a restart). It bounds the guesses too: each costs one, and addresses that wait take turns.
	uaHandshakes, uaHandshakeBurst = 10, 120

	uaMaxRejected     = 16    // refused certificates kept: the ones seen last
	uaMaxRejectedSize = 8192  // bytes of one (with its issuers)
	uaMaxShown        = 65536 // bytes of what a client shows
	uaSaveGap         = 30 * time.Second
	uaLogLines        = 20 // refusals logged a minute
	uaClientFile      = "opcua-client.pem"
)

type uaUserRow struct {
	Name         string `json:"name"`
	Access       string `json:"access"` // read, readwrite
	PasswordHash string `json:"passwordHash"`
}

type uaUser struct {
	hash            string
	write           bool
	signIns, failed uint64
}

// noPassword takes as long to check as a user's password: a user who is not there cannot be told by the time.
var noPassword = "pbkdf2-sha256$4096$" + strings.Repeat("00", 16) + "$" + strings.Repeat("00", 32)

// passwordMatches checks a password against its stored form, pbkdf2-sha256$<rounds>$<salt>$<hash>, the MQTT broker's.
func passwordMatches(stored, password string) bool {
	p := strings.Split(stored, "$")
	if len(p) != 4 || p[0] != "pbkdf2-sha256" {
		return false
	}
	rounds, err := strconv.Atoi(p[1])
	salt, err2 := hex.DecodeString(p[2])
	want, err3 := hex.DecodeString(p[3])
	if err != nil || err2 != nil || err3 != nil || rounds < 1 || rounds > 10_000_000 || len(want) != sha256.Size {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, rounds, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// signIn is the server's UsernameValidator. The client hears the same, after the same work, whatever was wrong.
func (s *uaServer) signIn(name, password string) error {
	s.mu.Lock()
	hash, live := noPassword, s.live
	u := s.users[name]
	if u != nil && u.hash != "" {
		hash = u.hash
	}
	s.mu.Unlock()
	if len(password) <= uaMaxPassword && passwordMatches(hash, password) && hash != noPassword {
		return nil
	}
	s.mu.Lock()
	if u != nil {
		u.failed++
	}
	s.signInsRefused++
	if time.Since(s.failedAt) > uaForgiven {
		s.failures = 0
	}
	s.failedAt = time.Now()
	wait := min(time.Second<<min(s.failures, 10), uaSlowest)
	s.failures++
	closing := s.closing
	s.mu.Unlock()
	if live != nil {
		select {
		case <-time.After(wait):
		case <-closing:
		}
	}
	return ua.StatusBadUserAccessDenied
}

// userOf is the user of a session; signedIn: it is one of the list's now, or a client without a user that may be here.
func (s *uaServer) userOf(sess *server.Session) (write, signedIn bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := sess.Identity().(*ua.UserNameIdentityToken); ok {
		u := s.users[t.UserName]
		return u != nil && u.write, u != nil
	}
	return s.set.Anonymous && s.set.AnonymousWrite, s.set.Anonymous
}

// uaAccess is the server's AccessController: a user's rights are looked up at each access, so a download that changes
// them holds at once. The variable's own access (AccessLevel) is checked by the library before.
type uaAccess struct{ s *uaServer }

func (a uaAccess) check(sess *server.Session, write bool) ua.StatusCode {
	if sess == nil {
		return ua.StatusOK // the server itself
	}
	if mayWrite, signedIn := a.s.userOf(sess); !signedIn || write && !mayWrite {
		return ua.StatusBadUserAccessDenied
	}
	return ua.StatusOK
}

func (a uaAccess) CheckRead(_ context.Context, sess *server.Session, _ *ua.NodeID) ua.StatusCode {
	return a.check(sess, false)
}

func (a uaAccess) CheckBrowse(_ context.Context, sess *server.Session, _ *ua.NodeID) ua.StatusCode {
	return a.check(sess, false)
}

func (a uaAccess) CheckCall(_ context.Context, sess *server.Session, _ *ua.NodeID) ua.StatusCode {
	return a.check(sess, false)
}

func (a uaAccess) CheckWrite(_ context.Context, sess *server.Session, _ *ua.NodeID) ua.StatusCode {
	return a.check(sess, true)
}

func (a uaAccess) CheckReadAttribute(_ context.Context, sess *server.Session, _ *ua.NodeID, _ ua.AttributeID) ua.StatusCode {
	return a.check(sess, false)
}

func (a uaAccess) CheckWriteAttribute(_ context.Context, sess *server.Session, _ *ua.NodeID, _ ua.AttributeID) ua.StatusCode {
	return a.check(sess, true)
}

// takeUsers replaces the users and ends the sessions of those who are gone or have another password.
func (s *uaServer) takeUsers(rows []uaUserRow) {
	next := map[string]*uaUser{}
	for _, r := range rows {
		if r.Name != "" && next[r.Name] == nil {
			next[r.Name] = &uaUser{hash: r.PasswordHash, write: r.Access == "readwrite"}
		}
	}
	s.mu.Lock()
	var end []*uaSession
	for _, x := range s.sessions {
		if was, is := s.users[x.user], next[x.user]; !x.anonymous && (is == nil || was == nil || is.hash != was.hash) {
			end = append(end, x)
		}
	}
	for name, u := range next {
		if was := s.users[name]; was != nil {
			u.signIns, u.failed = was.signIns, was.failed
		}
	}
	s.users = next
	srv := s.live
	s.mu.Unlock()
	for _, x := range end { // not under mu: the server tells the observer
		s.env.Logf("ended the session of the user %s: gone from the list, or another password", quoted(x.user))
		if srv != nil {
			_ = srv.CloseSession(x.id)
		}
	}
}

// ── sessions and refusals ──────────────────────────────────────────────────────────────────────────────────────

type uaSession struct {
	id                          *ua.NodeID
	user, client, address, mode string
	anonymous                   bool
	since                       time.Time
}

type uaObserver struct {
	server.BaseSessionObserver
	s *uaServer
}

func (o uaObserver) OnSessionActivated(i server.SessionInfo) {
	x := &uaSession{id: i.ID, user: i.User, address: hostOf(i.RemoteAddr), anonymous: i.IdentityType != ua.UserTokenTypeUserName, since: i.Activated,
		mode: map[ua.MessageSecurityMode]string{ua.MessageSecurityModeSign: "signed only", ua.MessageSecurityModeSignAndEncrypt: "encrypted"}[i.SecurityMode]}
	if x.mode == "" {
		x.mode = "none"
	}
	if i.Client != nil && i.Client.ApplicationName != nil {
		x.client = plain(i.Client.ApplicationName.Text)
	}
	o.s.mu.Lock()
	u, live := o.s.users[i.User], o.s.live
	o.s.sessions[i.ID.String()] = x
	if u != nil && !i.Reactivated {
		u.signIns++
	}
	o.s.mu.Unlock()
	if !x.anonymous && u == nil && live != nil { // the user went while the password was checked
		go func() { _ = live.CloseSession(i.ID) }()
	}
}

func (o uaObserver) OnSessionClosed(i server.SessionInfo, _ server.SessionCloseReason) {
	o.s.mu.Lock()
	delete(o.s.sessions, i.ID.String())
	o.s.mu.Unlock()
}

// OnRejected says in the log why a client was refused (the client hears less), and keeps a certificate that only a
// person's trust is missing for.
func (o uaObserver) OnRejected(r server.Rejection) {
	leaf, _ := uapolicy.LeafCertificate(r.ClientCertificate)
	name, why := "a client", fmt.Sprint(r.Status)
	if leaf != nil {
		name = "the client " + quoted(leaf.Subject.CommonName)
	}
	switch {
	case r.Status == ua.StatusBadCertificateUntrusted || r.Status == ua.StatusBadCertificateChainIncomplete:
		if leaf == nil {
			break
		}
		why = "its certificate is not in the list of trusted certificates"
		if r.Status == ua.StatusBadCertificateChainIncomplete {
			why = "its certificate was issued by " + quoted(leaf.Issuer.CommonName) + ", whose certificate is missing (it goes into the client's row, after the client's)"
		}
		if lacks := uaUseLacks(leaf); lacks != "" {
			why = lacks // trusting it would not help
		} else if o.s.keepRejected(r.ClientCertificate, hostOf(r.RemoteAddr), why) {
			why += "; kept on the server's page, under Refused certificates"
		}
	case r.Status == ua.StatusBadCertificateTimeInvalid && leaf != nil:
		why = fmt.Sprintf("its certificate is valid from %s to %s; the controller's clock says %s", day(leaf.NotBefore), day(leaf.NotAfter), time.Now().UTC().Format(time.RFC3339))
	case r.Status == ua.StatusBadCertificateUseNotAllowed && leaf != nil && uaUseLacks(leaf) != "":
		why = uaUseLacks(leaf)
	case r.Status == ua.StatusBadCertificateURIInvalid && r.Session != nil && r.Session.Client != nil:
		why = "its certificate is not for the application it says it is (ApplicationUri " + quoted(r.Session.Client.ApplicationURI) + ")"
	case r.Service == server.RejectedActivateSession && r.Session != nil:
		why = o.s.whySignIn(r)
	}
	o.s.logRefusal(name + " from " + hostOf(r.RemoteAddr) + ": " + why)
}

// uaUseLacks says what the certificate of a client may not be used for although OPC UA needs it ("" = nothing): such a
// certificate is refused also when it is trusted (OPC 10000-6 table 50; what may be suppressed is left out).
func uaUseLacks(c *x509.Certificate) string {
	critical := func(last int) bool { // of 2.5.29.<last>
		return slices.ContainsFunc(c.Extensions, func(e pkix.Extension) bool {
			return e.Critical && e.Id.Equal(asn1.ObjectIdentifier{2, 5, 29, last})
		})
	}
	uses := []struct {
		use  x509.KeyUsage
		name string
	}{
		{x509.KeyUsageDigitalSignature, "digitalSignature"}, {x509.KeyUsageKeyEncipherment, "keyEncipherment"},
		{x509.KeyUsageContentCommitment, "nonRepudiation"}, {x509.KeyUsageDataEncipherment, "dataEncipherment"}, {x509.KeyUsageCertSign, "keyCertSign"},
	}
	if !critical(15) {
		uses = uses[:2] // no channel without these; the others may be missing
	} else if !uapolicy.IsSelfSigned(c) {
		uses = uses[:4]
	}
	var lacks []string
	for _, u := range uses {
		if c.KeyUsage != 0 && c.KeyUsage&u.use == 0 {
			lacks = append(lacks, u.name)
		}
	}
	if critical(37) && !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) && !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageAny) {
		lacks = append(lacks, "clientAuth")
	}
	if len(lacks) == 0 {
		return ""
	}
	return "its certificate is not made for an OPC UA client: its key usage lacks " + strings.Join(lacks, ", ") + "; the client needs a new certificate"
}

func (s *uaServer) whySignIn(r server.Rejection) string {
	switch user := r.Session.User; {
	case r.Session.IdentityType == ua.UserTokenTypeAnonymous && r.Status == ua.StatusBadIdentityTokenRejected:
		return "it signed in without a user, which the server does not allow"
	case r.Session.IdentityType == ua.UserTokenTypeUserName && r.Status == ua.StatusBadIdentityTokenRejected:
		return "the user " + quoted(user) + " signed in over an unencrypted connection, where the server takes no passwords"
	case r.Status == ua.StatusBadUserAccessDenied:
		s.mu.Lock()
		u := s.users[user]
		s.mu.Unlock()
		what := "wrong password"
		if u == nil {
			what = "no such user"
		} else if u.hash == "" {
			what = "this user has no password on the controller yet"
		}
		return "the user " + quoted(user) + ": " + what
	}
	return fmt.Sprint(r.Status)
}

// logRefusal logs at most uaLogLines a minute: anybody can be refused as often as they like.
func (s *uaServer) logRefusal(line string) {
	s.mu.Lock()
	more := 0
	if time.Since(s.logFrom) > time.Minute {
		more, s.logFrom, s.logged = s.logged-uaLogLines, time.Now(), 0
	}
	s.logged++
	say := s.logged <= uaLogLines
	s.mu.Unlock()
	if more > 0 {
		s.env.Logf("%d more refused, not listed", more)
	}
	if say {
		s.env.Logf("refused %s", line)
	}
}

// plain is a name a client gave, safe to show and to log: one short line.
func plain(t string) string {
	t = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, t[:min(len(t), 1024)])
	if r := []rune(t); len(r) > 100 {
		t = string(r[:100]) + "..."
	}
	return t
}

func quoted(t string) string { return `"` + plain(t) + `"` }
func day(t time.Time) string { return t.UTC().Format("2006-01-02") }
func hostOf(a net.Addr) string {
	if a == nil {
		return "?"
	}
	if h, _, err := net.SplitHostPort(a.String()); err == nil {
		return h
	}
	return a.String()
}

// ── certificates ───────────────────────────────────────────────────────────────────────────────────────────────

type uaTrustedRow struct {
	Name    string `json:"name"`
	CertPem string `json:"certPem"`
}

// uaTrust is the list of trusted certificates. The library's own trust list would let in every certificate that a trusted
// one signed; many tools mark a client's own certificate as an issuer's (openssl req -x509), so here only a row that
// begins with a real issuer's certificate does that.
type uaTrust struct {
	clients   map[string]bool     // fingerprints of the clients' own certificates
	issuers   map[string]bool     // of the issuers trusted themselves: the rows that begin with one
	roots     *x509.CertPool      // those of the list that signed themselves
	rootCerts []*x509.Certificate // the same
	others    []*x509.Certificate // the rest of the list
}

// uaTrustList reads the rows: the first certificate of a row is trusted, those after it (its issuers) only complete its
// chain. bad: the rows without a certificate that can be read.
func uaTrustList(rows []uaTrustedRow) (tl *uaTrust, bad []string) {
	tl = &uaTrust{clients: map[string]bool{}, issuers: map[string]bool{}, roots: x509.NewCertPool()}
	for _, r := range rows {
		var certs []*x509.Certificate
		rest := []byte(r.CertPem)
		for {
			var b *pem.Block
			if b, rest = pem.Decode(rest); b == nil {
				break
			}
			if c, err := uapolicy.ParseCertificate(b.Bytes); b.Type == "CERTIFICATE" && err == nil {
				certs = append(certs, c)
			}
		}
		if len(certs) == 0 {
			bad = append(bad, r.Name)
			continue
		}
		// a client's names its application (OPC 10000-6 table 50); without that no client could connect with it
		if first := certs[0]; first.IsCA && len(first.URIs) == 0 {
			tl.issuers[fingerprintOf(first.Raw)] = true
		} else {
			tl.clients[fingerprintOf(first.Raw)] = true
		}
		for _, c := range certs {
			if uapolicy.IsSelfSigned(c) {
				tl.roots.AddCert(c)
				tl.rootCerts = append(tl.rootCerts, c)
			} else {
				tl.others = append(tl.others, c)
			}
		}
	}
	return tl, bad
}

// lacks: a certificate that was trusted is not in this list any more.
func (tl *uaTrust) lacks(was *uaTrust) bool {
	gone := func(old, now map[string]bool) bool {
		for id := range old {
			if !now[id] {
				return true
			}
		}
		return false
	}
	return was != nil && (gone(was.clients, tl.clients) || gone(was.issuers, tl.issuers))
}

// check is the server's ClientCertificateValidator, asked at each new channel, its renewals and each new session: the
// steps of OPC 10000-4 6.1.3 table 100 without the revocation lists, which have no place in the project (a certificate
// is withdrawn by taking its row out). der: the client's certificate, and its issuers' when it sent them.
func (tl *uaTrust) check(der []byte) error {
	if len(der) == 0 {
		return nil // an unencrypted connection shows none
	}
	if len(der) > uaMaxShown {
		return ua.StatusBadCertificateInvalid
	}
	certs, err := uapolicy.ParseCertificates(der)
	if err != nil || len(certs) == 0 {
		return ua.StatusBadCertificateInvalid
	}
	leaf, now := certs[0], time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return ua.StatusBadCertificateTimeInvalid
	}
	roots, anchors := tl.roots, tl.rootCerts
	if uapolicy.IsSelfSigned(leaf) { // its chain is complete, trusted or not
		roots, anchors = x509.NewCertPool(), []*x509.Certificate{leaf}
		roots.AddCert(leaf)
	}
	chains, err := uapolicy.VerifyCertificateChainsAt(append(certs, tl.others...), roots, anchors, now)
	var invalid x509.CertificateInvalidError
	var unknown x509.UnknownAuthorityError
	switch {
	case err == nil:
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return ua.StatusBadCertificateIssuerTimeInvalid
	case errors.Is(err, ua.StatusBadCertificateIssuerUseNotAllowed):
		return ua.StatusBadCertificateIssuerUseNotAllowed
	case errors.As(err, &unknown):
		return ua.StatusBadCertificateChainIncomplete
	default:
		return ua.StatusBadCertificateInvalid
	}
	trusted := tl.clients[fingerprintOf(leaf.Raw)]
	for _, chain := range chains {
		trusted = trusted || slices.ContainsFunc(chain[1:], func(c *x509.Certificate) bool { return tl.issuers[fingerprintOf(c.Raw)] })
	}
	if !trusted {
		return ua.StatusBadCertificateUntrusted
	}
	if uaUseLacks(leaf) != "" {
		return ua.StatusBadCertificateUseNotAllowed
	}
	return nil
}

// uaRejected is a certificate the server refused, with its issuers when the client sent them.
type uaRejected struct {
	DER  []byte    `json:"der"`
	From string    `json:"from"`
	At   time.Time `json:"at"`
	Why  string    `json:"why"`
	id   string    // SHA-256 of the certificate, hex
}

func fingerprintOf(leafDER []byte) string {
	sum := sha256.Sum256(leafDER)
	return hex.EncodeToString(sum[:])
}

// keepRejected keeps a refused certificate; the one seen longest ago goes when there are too many. false: too large.
func (s *uaServer) keepRejected(der []byte, from, why string) bool {
	leaf, err := uapolicy.LeafCertificate(der)
	if err != nil {
		return false
	}
	if len(der) > uaMaxRejectedSize {
		der = leaf.Raw
	}
	if len(der) > uaMaxRejectedSize {
		return false
	}
	x := &uaRejected{DER: der, From: from, At: time.Now(), Why: why, id: fingerprintOf(leaf.Raw)}
	s.mu.Lock()
	defer s.mu.Unlock()
	known := len(s.rejected)
	s.rejected = append(slices.DeleteFunc(s.rejected, func(o *uaRejected) bool { return o.id == x.id }), x)
	if len(s.rejected) == known {
		return true // seen before: not worth a write
	}
	s.rejected = s.rejected[max(0, len(s.rejected)-uaMaxRejected):]
	s.saveRejectedLocked()
	return true
}

func (s *uaServer) rejectedFile() string {
	if s.env.Dir() == "" {
		return ""
	}
	return filepath.Join(s.env.Dir(), "pki", "rejected.json")
}

// saveRejectedLocked writes the list now, or when uaSaveGap has passed since the last time: anybody can send
// certificates, and the storage may be an SD card. The caller holds mu.
func (s *uaServer) saveRejectedLocked() {
	if s.saving != nil {
		return
	}
	s.saving = time.AfterFunc(max(0, uaSaveGap-time.Since(s.savedAt)), s.saveRejected)
}

// saveRejected writes the list if it is due, after a write that is under way.
func (s *uaServer) saveRejected() {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if s.saving == nil { // written meanwhile
		s.mu.Unlock()
		return
	}
	s.saving.Stop()
	s.saving, s.savedAt = nil, time.Now()
	b, err := json.Marshal(s.rejected)
	s.mu.Unlock()
	file := s.rejectedFile()
	if file == "" || err != nil {
		return
	}
	if err = os.MkdirAll(filepath.Dir(file), 0o700); err == nil {
		if err = os.WriteFile(file+".tmp", b, 0o600); err == nil {
			err = os.Rename(file+".tmp", file)
		}
	}
	if err != nil {
		s.env.Logf("the refused certificates are not kept: %v", err)
	}
}

func (s *uaServer) loadRejected() {
	b, err := os.ReadFile(s.rejectedFile())
	if err != nil {
		return // none yet
	}
	var list []*uaRejected
	if err := json.Unmarshal(b, &list); err != nil {
		s.env.Logf("the refused certificates kept cannot be read: %v", err)
		return
	}
	for _, x := range list {
		if x == nil {
			continue
		}
		if leaf, err := uapolicy.LeafCertificate(x.DER); err == nil && len(s.rejected) < uaMaxRejected {
			x.id = fingerprintOf(leaf.Raw)
			s.rejected = append(s.rejected, x)
		}
	}
}

// forget takes refused certificates off the list: those `which` names.
func (s *uaServer) forget(which func(id string) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	had := len(s.rejected)
	s.rejected = slices.DeleteFunc(s.rejected, func(x *uaRejected) bool { return which(x.id) })
	if len(s.rejected) == had {
		return false
	}
	s.saveRejectedLocked()
	return true
}

// Act: "certificate:<fingerprint>" makes a refused certificate a file for the IDE (uaClientFile), which puts it into
// the project's list; "forget:<fingerprint>" and "forget:all" take it, or all, off the list.
func (s *uaServer) Act(_ context.Context, action string) (string, error) {
	what, which, _ := strings.Cut(action, ":")
	switch what {
	case "forget":
		if !s.forget(func(id string) bool { return which == "all" || which == id }) {
			return "", errors.New("this certificate is not among the refused ones any more")
		}
		return "", nil
	case "certificate":
		s.mu.Lock()
		i := slices.IndexFunc(s.rejected, func(x *uaRejected) bool { return x.id == which })
		var der []byte
		if i >= 0 {
			der = s.rejected[i].DER
		}
		s.mu.Unlock()
		if i < 0 {
			return "", errors.New("this certificate is not among the refused ones any more")
		}
		certs, err := uapolicy.ParseCertificates(der)
		if err != nil {
			return "", err
		}
		var out []byte
		for _, c := range certs {
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
		}
		return "", s.env.File(uaClientFile, out)
	}
	return "", fmt.Errorf("the OPC UA server has no action %q", plain(what))
}

// accessStatusLocked adds what the IDE shows of all this. The caller holds mu.
func (s *uaServer) accessStatusLocked(st map[string]any) {
	st["signInsRefused"] = s.signInsRefused
	users := []map[string]any{}
	for _, name := range sortedKeys(s.users) {
		u := s.users[name]
		users = append(users, map[string]any{"name": name, "password": u.hash != "", "logins": u.signIns, "refusals": u.failed})
	}
	st["users"] = users
	sessions := []map[string]any{}
	for _, id := range sortedKeys(s.sessions) {
		x := s.sessions[id]
		sessions = append(sessions, map[string]any{"client": x.client, "user": x.user, "address": x.address, "encryption": x.mode, "since": x.since})
	}
	st["sessions"] = sessions
	rejected := []map[string]any{}
	for _, x := range slices.Backward(s.rejected) {
		leaf, err := uapolicy.LeafCertificate(x.DER)
		if err != nil {
			continue
		}
		r := map[string]any{"fingerprint": x.id, "name": plain(leaf.Subject.CommonName), "from": x.From, "at": x.At, "why": x.Why, "until": day(leaf.NotAfter)}
		if len(leaf.URIs) > 0 {
			r["uri"] = plain(leaf.URIs[0].String())
		}
		rejected = append(rejected, r)
	}
	st["rejected"] = rejected
	if leaf, err := uapolicy.LeafCertificate(s.cert); err == nil {
		st["certificate"] = map[string]any{"fingerprint": fingerprintOf(leaf.Raw), "until": day(leaf.NotAfter)}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
