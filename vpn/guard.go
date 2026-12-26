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
	// forgetWrongs. The wait is everybody's, for over a broker nobody can tell who asks, but for who shows the ticket of a
	// login before: those have a count and a turn of their own.
	freeWrongs   = 2
	lookWait     = time.Second
	forgetWrongs = 10 * time.Minute
	// what a signature is over begins with what it is for, so that it is never any other the password's key makes.
	signedAs = "ModBee remote access open\x00"
	extendAs = "ModBee remote access extend\x00"
	closeAs  = "ModBee remote access close\x00"
	sealedAs = "ModBee remote access answer\x00"
	hiddenAs = "ModBee remote access proof\x00"
	turnAs   = "ModBee remote access turn\x00"
)

var (
	// ErrWrong is a signature that the device's password did not make.
	ErrWrong = errors.New("it is wrong")
	// ErrWait: wrong ones came before, and this one was not looked at. It can be sent again as it is.
	ErrWait = errors.New("wrong passwords were tried at this device just now, so it looks at one a second")
)

// Password is what a ModBee PLC keeps of its password, which opens nothing by itself: the salt, the public point (X, Y)
// of the P-256 key the password makes with it, and the secret by which a person's program knows the controller. Own is the
// private half of the controller's own P-256 key, whose public half that program remembers.
type Password struct {
	Salt []byte `json:"salt"`
	Pub  []byte `json:"pub"`
	Peer []byte `json:"peer"`
	Own  []byte `json:"own"`
}

// Challenge is what a person's program needs to sign an open: from the password and the salt it makes the key pair and
// the peer secret, as for the controller's other protected commands. Nonce goes back as it is. It is the base64 of a
// time (8 bytes), random bytes (16), the device's mark on all the rest (16) and two P-256 points (33 each, compressed): one
// for this once, and the device's own, by which a person's program knows it again. The signature is encrypted to both
// (Noise's pattern KN): whoever carries it cannot try passwords against it, nor who puts a point of his own in their place.
type Challenge struct {
	Nonce string `json:"nonce"`
	Salt  string `json:"salt"`
}

const (
	nonceBytes, markAt, pointAt, ownAt = 106, 24, 40, 73
	// a proof: a point for this once, the signature encrypted, and the ticket's part (Hide)
	hiddenEnd, proofBytes = 33 + 64 + 16, 33 + 64 + 16 + 16 + 16
)

// Ticket is what a right login at the controller (its protocol's AUTH_RESPONSE) left a person's program: the login's proof
// (16 bytes), and the ticket the controller made of it (32), told inside the encrypted session. It opens nothing; with it a
// proof has its turn beside the strangers' ones. The zero value: none.
type Ticket struct{ Login, Ticket []byte }

// mark is over all that is asked: text is what is signed (its use, the nonce and the offer).
func (t Ticket) mark(text, proof []byte) []byte {
	m := hmac.New(sha256.New, t.Ticket)
	m.Write([]byte(turnAs))
	m.Write(text)
	m.Write([]byte{0})
	m.Write(proof)
	return m.Sum(nil)[:16]
}

// PasswordGuard lets only people who know the device's password open sessions. Of a challenge it keeps nothing: any
// number of them take nobody else's.
type PasswordGuard struct {
	pub    *ecdsa.PublicKey
	salt   []byte
	peer   []byte
	own    *ecdh.PrivateKey
	secret []byte // of this start: marks the challenges and makes their points
	mu     sync.Mutex
	used   map[string]time.Time // the nonces that opened something, or were looked at with a ticket
	turns  [2]turn              // everybody's, and that of who has a ticket
	now    func() time.Time
}

type turn struct {
	wrongs        int
	wrong, looked time.Time // the last wrong one, and the last that was looked at
}

// NewPasswordGuard reads what a device keeps of its password.
func NewPasswordGuard(p Password) (*PasswordGuard, error) {
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{4}, p.Pub...))
	own, err2 := ecdh.P256().NewPrivateKey(p.Own)
	if len(p.Salt) != 16 || len(p.Peer) != 32 || err != nil || err2 != nil {
		return nil, errors.New("this is not a controller's password record")
	}
	g := &PasswordGuard{pub: pub, salt: p.Salt, peer: p.Peer, own: own, secret: make([]byte, 32), used: map[string]time.Time{}, now: time.Now}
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
	b = append(b, compressed(g.keyOf(b[8:markAt]).PublicKey())...)
	b = append(b, compressed(g.own.PublicKey())...)
	copy(b[markAt:pointAt], g.mac("nonce", b[:markAt], b[pointAt:]))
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
	if err != nil || len(n) != nonceBytes || !hmac.Equal(n[markAt:pointAt], g.mac("nonce", n[:markAt], n[pointAt:])[:pointAt-markAt]) {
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
	proof, _ := base64.StdEncoding.DecodeString(s.Proof)
	at, ticket := &g.turns[0], g.hasTicket(text, proof)
	if ticket {
		at = &g.turns[1]
	}
	if now.Sub(at.wrong) > forgetWrongs {
		at.wrongs = 0
	}
	if at.wrongs >= freeWrongs && now.Sub(at.looked) < lookWait {
		return ErrWait
	}
	at.looked = now
	if ticket { // right or wrong: who held it back cannot use up that turn with it again and again
		g.used[s.Nonce] = made
	}
	x, sig, ok := g.reveal(n, proof)
	h := sha256.Sum256(text)
	if x == nil || !ok || !ecdsa.Verify(g.pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		at.wrongs++
		at.wrong = now
		return ErrWrong
	}
	at.wrongs = 0
	g.used[s.Nonce] = made
	return nil
}

// hasTicket: the proof comes from who logged in at the controller before, with the password it has now.
func (g *PasswordGuard) hasTicket(text, proof []byte) bool {
	if len(proof) != proofBytes {
		return false
	}
	t := Ticket{Login: proof[hiddenEnd : hiddenEnd+16]}
	m := hmac.New(sha256.New, g.own.Bytes())
	m.Write(g.salt)
	m.Write(t.Login)
	t.Ticket = m.Sum(nil)
	return hmac.Equal(proof[hiddenEnd+16:], t.mark(text, proof[:hiddenEnd+16]))
}

// reveal decrypts a proof: the X both ends share, of both keys of the device, and the signature.
func (g *PasswordGuard) reveal(nonce, p []byte) (x, sig []byte, ok bool) {
	if len(p) != proofBytes {
		return nil, nil, false
	}
	theirs, err := pointOf(p[:33])
	if err != nil {
		return nil, nil, false
	}
	for _, k := range []*ecdh.PrivateKey{g.keyOf(nonce[8:markAt]), g.own} {
		one, err := k.ECDH(theirs)
		if err != nil {
			return nil, nil, false
		}
		x = append(x, one...)
	}
	a, err := proofCipher(x, base64.StdEncoding.EncodeToString(nonce), p[:33])
	if err != nil {
		return nil, nil, false
	}
	sig, err = a.Open(nil, make([]byte, a.NonceSize()), p[33:hiddenEnd], nil)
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

// Hide is what a person's program puts into Proof: a point of its own for this once (33 bytes, compressed), the signature
// encrypted for the two points in the nonce, and the ticket's login with a mark on all of it and on text, which sig is of
// (SignedText and the like). x is what the device's answer is sealed with (SealOf).
func Hide(nonce string, text, sig []byte, ticket Ticket) (proof string, x []byte, err error) {
	n, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil || len(n) != nonceBytes {
		return "", nil, errors.New("this is not a device's challenge")
	}
	mine, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	for _, at := range []int{pointAt, ownAt} {
		theirs, err := pointOf(n[at : at+33])
		if err != nil {
			return "", nil, err
		}
		one, err := mine.ECDH(theirs)
		if err != nil {
			return "", nil, err
		}
		x = append(x, one...)
	}
	point := compressed(mine.PublicKey())
	a, err := proofCipher(x, nonce, point)
	if err != nil {
		return "", nil, err
	}
	if ticket.Login == nil {
		ticket = Ticket{Login: make([]byte, 16), Ticket: make([]byte, 32)}
	}
	p := append(a.Seal(point, make([]byte, a.NonceSize()), sig, nil), ticket.Login...)
	return base64.StdEncoding.EncodeToString(append(p, ticket.mark(text, p)...)), x, nil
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
	proof, _ := base64.StdEncoding.DecodeString(s.Proof)
	x, _, ok := g.reveal(n, proof)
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
