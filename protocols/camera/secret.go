// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"crypto/md5"  // #nosec G501 -- a form cameras write the password in, not a protection
	"crypto/sha1" // #nosec G505 -- as above
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// secretMark stands where an address or a text of the camera's held the password.
const secretMark = "{password}"

// mask takes a password out of what a camera says. In its place stands how to make it again:
//
//	{password}                               the password (escaped as an address needs it)
//	{md5:password}                           a hash of it in hex; also sha1 and sha256
//	{md5:user:password}                      a hash of user:password
//	{md5:user:realm=IP%20Camera:password}    a hash of user:realm:password, with the realm the camera signs in by
//
// The hash's name in capitals ({MD5:password}) stands for hex in capitals.
type mask struct {
	realm string
	find  *regexp.Regexp // nil: there is no password
	marks map[string]string
	short bool // the password is part of ordinary words: it is taken out where it stands alone
}

// maskOf is the mask of a sign-in; without a realm, the hashes that hold one are not known.
func maskOf(user, password, realm string) *mask {
	m := &mask{realm: realm, marks: map[string]string{}, short: len(password) <= 3}
	if password == "" {
		return m
	}
	texts := [][2]string{{"password", password}}
	if user != "" {
		texts = append(texts, [2]string{"user:password", user + ":" + password})
		if realm != "" {
			texts = append(texts, [2]string{"user:realm=" + strings.ReplaceAll(url.QueryEscape(realm), "+", "%20") + ":password", user + ":" + realm + ":" + password})
		}
	}
	var forms []string
	for _, t := range texts {
		five, one, two := md5.Sum([]byte(t[1])), sha1.Sum([]byte(t[1])), sha256.Sum256([]byte(t[1])) // #nosec G401
		for name, sum := range map[string][]byte{"md5": five[:], "sha1": one[:], "sha256": two[:]} {
			h := hex.EncodeToString(sum)
			m.marks[h] = "{" + name + ":" + t[0] + "}"
			m.marks[strings.ToUpper(h)] = "{" + strings.ToUpper(name) + ":" + t[0] + "}"
			forms = append(forms, "(?i:"+h+")")
		}
	}
	// The hashes come first: a password may be a part of one.
	for _, p := range []string{url.QueryEscape(password), url.PathEscape(password), password} {
		forms = append(forms, regexp.QuoteMeta(p))
	}
	m.find = regexp.MustCompile(strings.Join(forms, "|"))
	return m
}

// hide is a text without the password, in one pass: what is put in is not looked at again.
func (m *mask) hide(s string) string {
	if m.find == nil {
		return s
	}
	var out strings.Builder
	at := 0
	for _, f := range m.find.FindAllStringIndex(s, -1) {
		found := s[f[0]:f[1]]
		mark := m.marks[found]
		if mark == "" {
			mark = m.marks[strings.ToLower(found)]
		}
		if mark == "" {
			before, _ := utf8.DecodeLastRuneInString(s[:f[0]])
			after, _ := utf8.DecodeRuneInString(s[f[1]:])
			if m.short && (wordy(before) || wordy(after)) {
				continue
			}
			mark = secretMark
		}
		out.WriteString(s[at:f[0]])
		out.WriteString(mark)
		at = f[1]
	}
	out.WriteString(s[at:])
	return out.String()
}

func wordy(r rune) bool { return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsNumber(r)) }

// hide is a text of the camera's without the password in any form the mask knows.
func (c *client) hide(s string) string { return c.secret.Load().hide(s) }

// knows adds the realm the camera signs in by to what is hidden.
func (c *client) knows(realm string) {
	if realm != "" && c.secret.Load().realm != realm {
		c.secret.Store(maskOf(c.cfg.User, c.cfg.Password, realm))
	}
}
