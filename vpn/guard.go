// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math/big"
	"sync"
	"time"
)

const (
	nonceLasts = 2 * time.Minute
	// freeWrongs wrong signatures are looked at as they come; from then on one in lookWait, until none was wrong for
	// forgetWrongs. The wait is everybody's: over a broker nobody can tell who asks.
	freeWrongs   = 2
	lookWait     = time.Second
	forgetWrongs = 10 * time.Minute
	// what a signature is over begins with what it is for, so that it is never any other the password's key makes.
	signedAs = "ModBee remote access open\x00"
	extendAs = "ModBee remote access extend\x00"
	closeAs  = "ModBee remote access close\x00"
	sealedAs = "ModBee remote access answer\x00"
	hiddenAs = "ModBee remote access proof\x00"
)

var (
	// ErrWrong is a signature that the device's password did not make.
	ErrWrong = errors.New("it is wrong")
	// ErrWait: wrong ones came before, and this one was not looked at. It can be sent again as it is.
	ErrWait = errors.New("wrong passwords were tried at this device just now, so it looks at one a second")
)

// Password is what a ModBee PLC keeps of its password, which opens nothing by itself: the salt, the public point (X, Y)
// of the P-256 key the password makes with it, and the secret by which a person's program knows the controller.
type Password struct {
	Salt []byte `json:"salt"`
	Pub  []byte `json:"pub"`
	Peer []byte `json:"peer"`
}

// Challenge is what a person's program needs to sign an open: from the password and the salt it makes the key pair and
// the peer secret, as for the controller's other protected commands. Nonce goes back as it is. It is the base64 of a
// time (8 bytes), random bytes (16), the device's mark on both (16) and a P-256 point (33, compressed) of the device, to
// which the signature is encrypted: whoever carries it cannot try passwords against it.
type Challenge struct {
	Nonce string `json:"nonce"`
	Salt  string `json:"salt"`
}

const nonceBytes, markAt, pointAt = 73, 24, 40

// PasswordGuard lets only people who know the device's password open sessions. Of a challenge it keeps nothing: any
// number of them take nobody else's.
type PasswordGuard struct {
	pub    *ecdsa.PublicKey
	salt   []byte
	peer   []byte
	secret []byte // of this start: marks the challenges and makes their points
	mu     sync.Mutex
	used   map[string]time.Time // the nonces that opened something
	wrongs int
	wrong  time.Time // the last wrong one
	looked time.Time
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
	g := &PasswordGuard{pub: pub, salt: p.Salt, peer: p.Peer, secret: make([]byte, 32), used: map[string]time.Time{}, now: time.Now}
	_, err = rand.Read(g.secret)
	return g, err
}

func (g *PasswordGuard) mac(what string, parts ...[]byte) []byte {
	m := hmac.New(sha256.New, g.secret)
	m.Write([]byte(what))
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

// keyOf is the key pair of a challenge, made again when it comes back.
func (g *PasswordGuard) keyOf(random []byte) *ecdh.PrivateKey {
	for i := byte(0); ; i++ { // (nearly every number is one of the curve's)
		if k, err := ecdh.P256().NewPrivateKey(g.mac("key", random, []byte{i})); err == nil {
			return k
		}
	}
}

// Challenge makes a nonce for one open, extend or close.
func (g *PasswordGuard) Challenge() (any, error) {
	b := make([]byte, pointAt, nonceBytes)
	binary.BigEndian.PutUint64(b, uint64(g.now().UnixMilli()))
	if _, err := rand.Read(b[8:markAt]); err != nil {
		return nil, err
	}
	copy(b[markAt:], g.mac("nonce", b[:markAt]))
	b = append(b, compressed(g.keyOf(b[8:markAt]).PublicKey())...)
	return Challenge{Nonce: base64.StdEncoding.EncodeToString(b), Salt: base64.StdEncoding.EncodeToString(g.salt)}, nil
}

// SignedText is what the proof of an open is over (its SHA-256 is signed, the signature r and s, 32 bytes each).
func SignedText(nonce, offer string) []byte { return []byte(signedAs + nonce + "\x00" + offer) }

// SignedExtendText is SignedText for an extend.
func SignedExtendText(nonce, offer string) []byte {
	return []byte(extendAs + nonce + "\x00" + offer)
}

// SignedCloseText is SignedText for a close.
func SignedCloseText(nonce, offer string) []byte {
	return []byte(closeAs + nonce + "\x00" + offer)
}

// CheckOpen takes each nonce once.
func (g *PasswordGuard) CheckOpen(s Signed) error { return g.check(s, SignedText(s.Nonce, s.Offer)) }

// CheckExtend takes each nonce once.
func (g *PasswordGuard) CheckExtend(s Signed) error {
	return g.check(s, SignedExtendText(s.Nonce, s.Offer))
}

// CheckClose takes each nonce once.
func (g *PasswordGuard) CheckClose(s Signed) error {
	return g.check(s, SignedCloseText(s.Nonce, s.Offer))
}

func (g *PasswordGuard) check(s Signed, text []byte) error {
	late := errors.New("it took too long, try again")
	n, err := base64.StdEncoding.DecodeString(s.Nonce)
	if err != nil || len(n) != nonceBytes || !hmac.Equal(n[markAt:pointAt], g.mac("nonce", n[:markAt])[:pointAt-markAt]) {
		return late // not this device's, or of its last start
	}
	now := g.now()
	made := time.UnixMilli(int64(binary.BigEndian.Uint64(n)))
	g.mu.Lock()
	defer g.mu.Unlock() // one at a time
	for k, at := range g.used {
		if now.Sub(at) > nonceLasts {
			delete(g.used, k)
		}
	}
	if _, was := g.used[s.Nonce]; was || now.Sub(made) > nonceLasts || made.After(now) {
		return late
	}
	if now.Sub(g.wrong) > forgetWrongs {
		g.wrongs = 0
	}
	if g.wrongs >= freeWrongs && now.Sub(g.looked) < lookWait {
		return ErrWait
	}
	g.looked = now
	x, sig, ok := g.reveal(n, s.Proof)
	h := sha256.Sum256(text)
	if x == nil || !ok || !ecdsa.Verify(g.pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		g.wrongs++
		g.wrong = now
		return ErrWrong
	}
	g.wrongs = 0
	g.used[s.Nonce] = made
	return nil
}

// reveal decrypts a proof: the X both ends share, and the signature.
func (g *PasswordGuard) reveal(nonce []byte, proof string) (x, sig []byte, ok bool) {
	p, err := base64.StdEncoding.DecodeString(proof)
	if err != nil || len(p) != 33+64+16 {
		return nil, nil, false
	}
	theirs, err := pointOf(p[:33])
	if err != nil {
		return nil, nil, false
	}
	if x, err = g.keyOf(nonce[8:markAt]).ECDH(theirs); err != nil {
		return nil, nil, false
	}
	a, err := proofCipher(x, base64.StdEncoding.EncodeToString(nonce), p[:33])
	if err != nil {
		return nil, nil, false
	}
	sig, err = a.Open(nil, make([]byte, a.NonceSize()), p[33:], nil)
	return x, sig, err == nil
}

// proofCipher hides the signature of one proof: AES-256-GCM, its number 0, for the key is used once.
func proofCipher(x []byte, nonce string, point []byte) (cipher.AEAD, error) {
	h := sha256.New()
	h.Write([]byte(hiddenAs + nonce + "\x00"))
	h.Write(point)
	h.Write(x)
	b, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Hide is what a person's program puts into Proof: a point of its own for this once (33 bytes, compressed), and the
// signature encrypted for the point in the nonce. x is what the device's answer is sealed with (SealOf).
func Hide(nonce string, sig []byte) (proof string, x []byte, err error) {
	n, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil || len(n) != nonceBytes {
		return "", nil, errors.New("this is not a device's challenge")
	}
	theirs, err := pointOf(n[pointAt:])
	if err != nil {
		return "", nil, err
	}
	own, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	if x, err = own.ECDH(theirs); err != nil {
		return "", nil, err
	}
	point := compressed(own.PublicKey())
	a, err := proofCipher(x, nonce, point)
	if err != nil {
		return "", nil, err
	}
	return base64.StdEncoding.EncodeToString(a.Seal(point, make([]byte, a.NonceSize()), sig, nil)), x, nil
}

func compressed(k *ecdh.PublicKey) []byte {
	b := k.Bytes()
	return append([]byte{2 | b[64]&1}, b[1:33]...)
}

func pointOf(b []byte) (*ecdh.PublicKey, error) {
	x, y := elliptic.UnmarshalCompressed(elliptic.P256(), b)
	if x == nil {
		return nil, errors.New("this is no point of the curve")
	}
	return (&ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}).ECDH()
}

// Seal proves an answer to the program whose proof s is: only the two of them know its X.
func (g *PasswordGuard) Seal(answer string, s Signed) (string, error) {
	n, err := base64.StdEncoding.DecodeString(s.Nonce)
	if err != nil || len(n) != nonceBytes {
		return "", errors.New("this is not a challenge of this device")
	}
	x, _, ok := g.reveal(n, s.Proof)
	if !ok {
		return "", errors.New("there is no proof")
	}
	return SealOf(g.peer, x, s.Nonce, answer), nil
}

// SealOf is the seal a person's program compares an answer's with: HMAC-SHA256 with the peer secret over the shared X,
// the nonce and the answer.
func SealOf(peer, x []byte, nonce, answer string) string {
	m := hmac.New(sha256.New, peer)
	m.Write([]byte(sealedAs))
	m.Write(x)
	m.Write([]byte(nonce + "\x00" + answer))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}
