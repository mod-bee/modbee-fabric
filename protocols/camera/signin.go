// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"crypto/md5"  // #nosec G501 -- HTTP Digest (RFC 2617) is MD5 on most cameras
	"crypto/rand" // the nonces
	"crypto/sha1" // #nosec G505 -- the WS-Security password digest is SHA-1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"
	"sync"
	"time"
)

// challenge is a server's request for a Digest sign-in (RFC 2617, RFC 7616), with how often its nonce was used.
type challenge struct {
	realm, nonce, opaque, algorithm string
	qop                             bool // qop=auth offered
	stale                           bool // the last nonce was too old: the sign-in itself was not judged

	mu sync.Mutex
	nc uint32
}

// hashes are the digest algorithms a sign-in is made with, the one preferred first.
var hashes = []struct {
	name string
	new  func() hash.Hash
}{{"SHA-256", sha256.New}, {"MD5", md5.New}}

// challengeOf is the best Digest challenge among a response's WWW-Authenticate headers, and whether Basic was asked
// for. nil: no Digest this driver can answer.
func challengeOf(headers []string) (best *challenge, basic bool) {
	rank := len(hashes)
	for _, h := range headers {
		for _, c := range splitChallenges(h) {
			if strings.EqualFold(c.scheme, "Basic") {
				basic = true
			}
			if !strings.EqualFold(c.scheme, "Digest") || c.params["nonce"] == "" {
				continue
			}
			alg := c.params["algorithm"]
			if alg == "" {
				alg = "MD5"
			}
			for i, k := range hashes {
				if i < rank && strings.EqualFold(strings.TrimSuffix(strings.ToUpper(alg), "-SESS"), k.name) {
					qop := false
					for _, q := range strings.FieldsFunc(c.params["qop"], func(r rune) bool { return r == ',' || r == ' ' }) {
						qop = qop || strings.EqualFold(q, "auth")
					}
					if c.params["qop"] != "" && !qop {
						continue // auth-int only
					}
					rank = i
					best = &challenge{realm: c.params["realm"], nonce: c.params["nonce"], opaque: c.params["opaque"], algorithm: alg,
						qop: qop, stale: strings.EqualFold(c.params["stale"], "true")}
				}
			}
		}
	}
	return best, basic
}

type rawChallenge struct {
	scheme string
	params map[string]string
}

// splitChallenges reads one WWW-Authenticate header, which may hold several challenges.
func splitChallenges(h string) []rawChallenge {
	var out []rawChallenge
	i := 0
	word := func() string {
		start := i
		for i < len(h) && !strings.ContainsRune(" \t,=\"", rune(h[i])) {
			i++
		}
		return h[start:i]
	}
	skip := func(set string) {
		for i < len(h) && strings.ContainsRune(set, rune(h[i])) {
			i++
		}
	}
	for i < len(h) {
		skip(" \t,")
		at := i
		w := word()
		skip(" \t")
		if i < len(h) && h[i] == '=' && len(out) > 0 {
			i++
			skip(" \t")
			var v strings.Builder
			if i < len(h) && h[i] == '"' {
				for i++; i < len(h) && h[i] != '"'; i++ {
					if h[i] == '\\' && i+1 < len(h) {
						i++
					}
					v.WriteByte(h[i])
				}
				i++
			} else {
				v.WriteString(word())
			}
			out[len(out)-1].params[strings.ToLower(w)] = v.String()
		} else if w != "" {
			out = append(out, rawChallenge{scheme: w, params: map[string]string{}})
		}
		if i == at {
			i++ // a stray character
		}
	}
	return out
}

// answer is the Authorization header that answers the challenge for one request, and how often its nonce has now
// been used.
func (c *challenge) answer(user, password, method, uri string) (string, uint32) {
	c.mu.Lock()
	c.nc++
	nc := c.nc
	c.mu.Unlock()
	cnonce := hex.EncodeToString(random(8))
	return c.header(user, password, method, uri, cnonce, nc), nc
}

func (c *challenge) header(user, password, method, uri, cnonce string, nc uint32) string {
	h := func(s string) string {
		for _, k := range hashes {
			if strings.HasPrefix(strings.ToUpper(c.algorithm), k.name) {
				d := k.new()
				d.Write([]byte(s))
				return hex.EncodeToString(d.Sum(nil))
			}
		}
		return ""
	}
	a1 := h(user + ":" + c.realm + ":" + password)
	if strings.HasSuffix(strings.ToUpper(c.algorithm), "-SESS") {
		a1 = h(a1 + ":" + c.nonce + ":" + cnonce)
	}
	a2 := h(method + ":" + uri)
	var b strings.Builder
	fmt.Fprintf(&b, `Digest username="%s", realm="%s", nonce="%s", uri="%s"`, quoted(user), quoted(c.realm), quoted(c.nonce), quoted(uri))
	if c.qop {
		count := fmt.Sprintf("%08x", nc)
		fmt.Fprintf(&b, `, response="%s", qop=auth, nc=%s, cnonce="%s"`, h(a1+":"+c.nonce+":"+count+":"+cnonce+":auth:"+a2), count, cnonce)
	} else {
		fmt.Fprintf(&b, `, response="%s"`, h(a1+":"+c.nonce+":"+a2))
		if strings.HasSuffix(strings.ToUpper(c.algorithm), "-SESS") {
			fmt.Fprintf(&b, `, cnonce="%s"`, cnonce)
		}
	}
	fmt.Fprintf(&b, `, algorithm=%s`, c.algorithm)
	if c.opaque != "" {
		fmt.Fprintf(&b, `, opaque="%s"`, quoted(c.opaque))
	}
	return b.String()
}

// quoted is a value inside a header's quotes.
func quoted(s string) string {
	s = strings.NewReplacer("\r", "", "\n", "").Replace(s)
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails: it ends the program instead
	return b
}

// WS-Security names (OASIS UsernameToken profile 1.0).
const (
	nsWSSE       = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
	nsWSU        = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"
	passwordType = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"
	nonceType    = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary"
)

// userToken is the WS-Security header that signs a request in: the password as
// Base64(SHA-1(nonce + created + password)), `created` by the camera's clock.
func userToken(user, password string, nonce []byte, created time.Time) string {
	at := created.UTC().Format("2006-01-02T15:04:05.000Z")
	return `<wsse:Security s:mustUnderstand="1" xmlns:wsse="` + nsWSSE + `" xmlns:wsu="` + nsWSU + `"><wsse:UsernameToken><wsse:Username>` +
		esc(user) + `</wsse:Username><wsse:Password Type="` + passwordType + `">` + passwordDigest(nonce, at, password) +
		`</wsse:Password><wsse:Nonce EncodingType="` + nonceType + `">` + base64.StdEncoding.EncodeToString(nonce) +
		`</wsse:Nonce><wsu:Created>` + at + `</wsu:Created></wsse:UsernameToken></wsse:Security>`
}

func passwordDigest(nonce []byte, created, password string) string {
	d := sha1.New() // #nosec G401 -- the profile's digest
	d.Write(nonce)
	d.Write([]byte(created))
	d.Write([]byte(password))
	return base64.StdEncoding.EncodeToString(d.Sum(nil))
}
