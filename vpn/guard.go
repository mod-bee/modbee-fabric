// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math/big"
	"sync"
	"time"
)

const (
	nonceLasts = 2 * time.Minute
	noncesHeld = 16
	// signedAs and sealedAs keep a signature made for this from being any other the password's key makes.
	signedAs = "ModBee remote access open\x00"
	extendAs = "ModBee remote access extend\x00"
	sealedAs = "ModBee remote access answer\x00"
)

// Password is what a ModBee PLC keeps of its password, which opens nothing by itself: the salt, the public point (X, Y)
// of the P-256 key the password makes with it, and the secret by which a person's program knows the controller.
type Password struct {
	Salt []byte `json:"salt"`
	Pub  []byte `json:"pub"`
	Peer []byte `json:"peer"`
}

// Challenge is what a person's program needs to sign an open: from the password and the salt it makes the key pair and
// the peer secret, as for the controller's other protected commands.
type Challenge struct {
	Nonce string `json:"nonce"`
	Salt  string `json:"salt"`
}

// PasswordGuard lets only people who know the device's password open sessions.
type PasswordGuard struct {
	pub    *ecdsa.PublicKey
	salt   []byte
	peer   []byte
	mu     sync.Mutex
	nonces map[string]time.Time
	now    func() time.Time
}

// NewPasswordGuard reads what a device keeps of its password.
func NewPasswordGuard(p Password) (*PasswordGuard, error) {
	if len(p.Pub) != 64 || len(p.Salt) != 16 || len(p.Peer) != 32 {
		return nil, errors.New("this is not a controller's password record")
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{4}, p.Pub...))
	if err != nil {
		return nil, errors.New("this is not a controller's password record")
	}
	return &PasswordGuard{pub: pub, salt: p.Salt, peer: p.Peer, nonces: map[string]time.Time{}, now: time.Now}, nil
}

// Challenge makes a nonce for one open or extend.
func (g *PasswordGuard) Challenge() (any, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	n := base64.StdEncoding.EncodeToString(b)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	oldest := ""
	for k, at := range g.nonces {
		if now.Sub(at) > nonceLasts {
			delete(g.nonces, k)
		} else if oldest == "" || at.Before(g.nonces[oldest]) {
			oldest = k
		}
	}
	if len(g.nonces) >= noncesHeld {
		delete(g.nonces, oldest)
	}
	g.nonces[n] = now
	return Challenge{Nonce: n, Salt: base64.StdEncoding.EncodeToString(g.salt)}, nil
}

// SignedText is what the proof of an open is over (its SHA-256 is signed, the signature r and s, 32 bytes each).
func SignedText(nonce, offer string) []byte { return []byte(signedAs + nonce + "\x00" + offer) }

// SignedExtendText is SignedText for an extend.
func SignedExtendText(nonce, offer string) []byte {
	return []byte(extendAs + nonce + "\x00" + offer)
}

// CheckOpen takes each nonce once.
func (g *PasswordGuard) CheckOpen(s Signed) error { return g.check(s, SignedText(s.Nonce, s.Offer)) }

// CheckExtend takes each nonce once.
func (g *PasswordGuard) CheckExtend(s Signed) error {
	return g.check(s, SignedExtendText(s.Nonce, s.Offer))
}

func (g *PasswordGuard) check(s Signed, text []byte) error {
	g.mu.Lock()
	at, ok := g.nonces[s.Nonce]
	delete(g.nonces, s.Nonce)
	g.mu.Unlock()
	if !ok || g.now().Sub(at) > nonceLasts {
		return errors.New("it took too long, try again")
	}
	sig, err := base64.StdEncoding.DecodeString(s.Proof)
	if err != nil || len(sig) != 64 {
		return errors.New("it is not signed")
	}
	h := sha256.Sum256(text)
	if !ecdsa.Verify(g.pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return errors.New("it is wrong")
	}
	return nil
}

// Seal is HMAC-SHA256 with the peer secret over the nonce and the answer.
func (g *PasswordGuard) Seal(answer string, s Signed) (string, error) {
	return SealOf(g.peer, s.Nonce, answer), nil
}

// SealOf is the seal a person's program compares an answer's with.
func SealOf(peer []byte, nonce, answer string) string {
	m := hmac.New(sha256.New, peer)
	m.Write([]byte(sealedAs + nonce + "\x00" + answer))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}
