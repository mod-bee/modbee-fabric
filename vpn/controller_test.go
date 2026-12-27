// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeEnd struct {
	mu     sync.Mutex
	up     bool
	closed bool
	more   uint64
}

func (f *fakeEnd) Link() Link {
	f.mu.Lock()
	defer f.mu.Unlock()
	return Link{Up: f.up, Received: 7 + f.more, Sent: 9}
}
func (f *fakeEnd) Connections() int { return 0 }
func (f *fakeEnd) Close()           { f.mu.Lock(); f.closed = true; f.mu.Unlock() }
func (f *fakeEnd) set(up bool)      { f.mu.Lock(); f.up = up; f.mu.Unlock() }

type rig struct {
	c     *Controller
	offer Offer
	ends  []*fakeEnd
	cfgs  []SiteConfig
	mu    sync.Mutex
	said  []State
	at    time.Time
}

func newRig(g Guard) *rig {
	r := &rig{at: time.Unix(1e9, 0), offer: Offer{Allowed: true, Host: "broker.example", Networks: []Network{{CIDR: "192.168.1.0/24"}}, Ports: []Port{{Port: 5020, Name: "PLC"}}}}
	r.c = NewController(func() Offer { r.mu.Lock(); defer r.mu.Unlock(); return r.offer }, g, func(s State) { r.mu.Lock(); r.said = append(r.said, s); r.mu.Unlock() }, nil)
	r.c.open = func(c SiteConfig) (siteEnd, error) {
		e := &fakeEnd{}
		r.ends, r.cfgs = append(r.ends, e), append(r.cfgs, c)
		return e, nil
	}
	r.c.now = func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.at }
	return r
}

func (r *rig) pass(d time.Duration) { r.mu.Lock(); r.at = r.at.Add(d); r.mu.Unlock() }

// until waits for a State in which ok holds.
func (r *rig) until(t *testing.T, what string, ok func(State) bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		r.mu.Lock()
		for _, s := range r.said {
			if ok(s) {
				r.mu.Unlock()
				return
			}
		}
		r.mu.Unlock()
	}
	t.Fatalf("the device never said %s", what)
}

func (r *rig) ask(t *testing.T, cmd string, args any) (Answer, json.RawMessage) {
	t.Helper()
	a, _ := json.Marshal(args)
	q, _ := json.Marshal(Request{Cmd: cmd, Args: a, CorrID: "c1"})
	var out struct {
		Answer
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(r.c.Handle(q), &out); err != nil || out.CorrID != "c1" {
		t.Fatalf("%s: answered %+v, %v", cmd, out, err)
	}
	return out.Answer, out.Result
}

func anOpen(id string) Open {
	k, _ := NewKey()
	return Open{Session: id, Server: ":51820", PeerKey: k.Public().String(), Address: "100.64.0.1", PeerAddress: "100.64.0.2", Seconds: 3600, Who: "Ana"}
}

func ended(id, reason string) func(State) bool {
	return func(s State) bool {
		for _, x := range s.Sessions {
			if x.Session == id && x.State == StateEnded && x.Reason == reason {
				return true
			}
		}
		return false
	}
}

func TestASessionOpensConnectsAndEndsWhenItsTimeIsOver(t *testing.T) {
	r := newRig(nil)
	a, res := r.ask(t, "open", anOpen("s1"))
	var o Opened
	if err := json.Unmarshal(res, &o); err != nil || !a.OK || o.Networks[0].CIDR != "192.168.1.0/24" || o.Ports[0].Port != 5020 {
		t.Fatalf("open: %+v %+v %v", a, o, err)
	}
	if k, err := ParseKey(o.Key); err != nil || k != r.cfgs[0].Key.Public() {
		t.Fatal("the answer does not carry the session's public key")
	}
	if r.cfgs[0].Server != "broker.example:51820" {
		t.Fatalf("a server given as a port alone is at the broker's address, not %s", r.cfgs[0].Server)
	}
	r.ends[0].set(true)
	r.until(t, "it is connected", func(s State) bool { return len(s.Sessions) == 1 && s.Sessions[0].State == StateConnected })
	r.pass(50 * time.Minute)
	if a, _ := r.ask(t, "extend", Extend{Session: "s1", Seconds: 3600}); !a.OK {
		t.Fatal(a.Error)
	}
	r.pass(30 * time.Minute)
	time.Sleep(1200 * time.Millisecond)
	if r.c.Open() != 1 {
		t.Fatal("an extended session ended at its first end")
	}
	r.pass(31 * time.Minute)
	r.until(t, "its time was over", ended("s1", EndTime))
	if !r.ends[0].closed {
		t.Fatal("the tunnel stayed open")
	}
}

func TestASessionNobodyComesToEnds(t *testing.T) {
	r := newRig(nil)
	r.ask(t, "open", anOpen("s1"))
	r.pass(11 * time.Minute)
	r.until(t, "the other end was away", ended("s1", EndIdle))
}

// Somebody who takes a WireGuard file from a gateway's page needs minutes to put it into his program, so a session waits
// for him, but it does not keep out who comes meanwhile.
func TestASessionNobodyCameToGivesItsPlaceToTheNext(t *testing.T) {
	r := newRig(nil)
	stays := anOpen("stays")
	stays.Stays = true
	for _, o := range []Open{stays, anOpen("met"), anOpen("first"), anOpen("second")} {
		if a, _ := r.ask(t, "open", o); !a.OK {
			t.Fatal(a.Error)
		}
		r.pass(time.Second)
	}
	r.ends[1].set(true)
	r.until(t, "one is connected", func(s State) bool {
		return slices.ContainsFunc(s.Sessions, func(x SessionState) bool { return x.Session == "met" && x.State == StateConnected })
	})
	r.ends[1].set(false) // its network is gone for now
	r.pass(70 * time.Second)
	if a, _ := r.ask(t, "open", anOpen("early")); a.Code != CodeBusy {
		t.Fatalf("a gateway that starts again keeps a session waiting for a minute, and it lost its place: %+v", a)
	}
	r.pass(20 * time.Second)
	for _, x := range []struct{ next, gone string }{{"third", "first"}, {"fourth", "second"}} {
		if a, _ := r.ask(t, "open", anOpen(x.next)); !a.OK {
			t.Fatalf("%s: %+v", x.next, a)
		}
		r.until(t, x.gone+" gave its place", ended(x.gone, EndIdle))
	}
	if a, _ := r.ask(t, "open", anOpen("fifth")); a.Code != CodeBusy {
		t.Fatalf("one who was connected, one who stays and two who have only just come lost a place: %+v", a)
	}
	if r.ends[0].closed || r.ends[1].closed || !r.ends[2].closed || !r.ends[3].closed {
		t.Fatal("another tunnel was closed than those nobody came to")
	}
}

func TestASessionThatStaysWaitsForItsPersonUntilItsTimeIsOver(t *testing.T) {
	r := newRig(nil)
	o := anOpen("s1")
	o.Stays, o.Seconds = true, MaxSeconds
	if a, _ := r.ask(t, "open", o); !a.OK {
		t.Fatalf("not opened: %s", a.Error)
	}
	r.pass(20 * time.Hour)
	time.Sleep(3 * lookEvery)
	if a, _ := r.ask(t, "extend", Extend{Session: "s1", Seconds: MaxSeconds}); !a.OK {
		t.Fatalf("no more time: %s", a.Error)
	}
	r.pass(20 * time.Hour)
	time.Sleep(3 * lookEvery)
	if s := r.c.State().Sessions; len(s) != 1 || s[0].State == StateEnded {
		t.Fatalf("it did not wait: %+v", s)
	}
	r.pass(5 * time.Hour)
	r.until(t, "its time was over", ended("s1", EndTime))
}

func TestWhatADeviceRefuses(t *testing.T) {
	r := newRig(nil)
	with := func(f func(*Open)) Open { o := anOpen("x"); f(&o); return o }
	for name, c := range map[string]struct {
		o    Open
		code string
	}{
		"another network":        {with(func(o *Open) { o.Networks = []string{"10.0.0.0/8"} }), CodeInvalid},
		"an address of a plant":  {with(func(o *Open) { o.Address = "192.168.1.5" }), CodeInvalid},
		"no key":                 {with(func(o *Open) { o.PeerKey = "x" }), CodeInvalid},
		"a session without end":  {with(func(o *Open) { o.Seconds = 0 }), CodeInvalid},
		"a session of two days":  {with(func(o *Open) { o.Seconds = 2 * MaxSeconds }), CodeInvalid},
		"no server":              {with(func(o *Open) { o.Server = "" }), CodeInvalid},
		"the same address twice": {with(func(o *Open) { o.PeerAddress = o.Address }), CodeInvalid},
	} {
		if a, _ := r.ask(t, "open", c.o); a.OK || a.Code != c.code || a.Error == "" {
			t.Errorf("%s: %+v", name, a)
		}
	}
	plain, _ := json.Marshal(anOpen("x"))
	for _, more := range []string{`"Networks":[]`, `"networks":null`, `"ports":null`, `"only":["10.0.0.1"]`} {
		if a, _ := r.ask(t, "open", json.RawMessage(string(plain[:len(plain)-1])+","+more+"}")); a.OK || a.Code != CodeInvalid {
			t.Errorf("an open with %s: %+v", more, a)
		}
	}
	if len(r.ends) != 0 {
		t.Error("a refused session opened a tunnel")
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		if a, _ := r.ask(t, "open", anOpen(id)); !a.OK {
			t.Fatal(a.Error)
		}
	}
	if a, _ := r.ask(t, "open", anOpen("e")); a.Code != CodeBusy {
		t.Errorf("a fifth person: %+v", a)
	}
	r.mu.Lock()
	r.offer.Allowed = false
	r.mu.Unlock()
	r.c.Changed()
	r.until(t, "switching it off ended the sessions", ended("a", EndStopped))
	if a, _ := r.ask(t, "open", anOpen("f")); a.Code != CodeOff || r.c.Open() != 0 {
		t.Errorf("switched off: %+v, %d open", a, r.c.Open())
	}
	if a, _ := r.ask(t, "close", Close{Session: "a"}); a.Code != CodeNoSession {
		t.Errorf("ending an ended session: %+v", a)
	}
	if a, _ := r.ask(t, "rubbish", nil); a.Code != CodeInvalid {
		t.Errorf("an unknown command: %+v", a)
	}
}

func TestASessionEndsWhenItsNetworkIsOfferedNoMore(t *testing.T) {
	r := newRig(nil)
	all, some, none := anOpen("all"), anOpen("some"), anOpen("none")
	some.Networks, none.Networks = []string{"192.168.1.10/32"}, []string{}
	for _, o := range []Open{all, some, none} {
		if a, _ := r.ask(t, "open", o); !a.OK {
			t.Fatal(a.Error)
		}
	}
	if n := len(r.cfgs[2].Networks); n != 0 {
		t.Errorf("no network asked for reaches %d", n)
	}
	r.c.Changed()
	if r.c.Open() != 3 {
		t.Errorf("a change of something else left %d open", r.c.Open())
	}
	r.mu.Lock()
	r.offer.Networks = []Network{{CIDR: "192.168.1.0/28"}}
	r.mu.Unlock()
	r.c.Changed()
	r.until(t, "the session on the whole network ended", ended("all", EndStopped))
	if r.c.Open() != 2 {
		t.Errorf("%d open", r.c.Open())
	}
}

func ownKey() []byte { k, _ := ecdh.P256().GenerateKey(rand.Reader); return k.Bytes() }

func hide(t *testing.T, nonce string, sig []byte) (string, []byte) {
	t.Helper()
	proof, x, err := Hide(nonce, nil, sig, Ticket{})
	if err != nil {
		t.Fatal(err)
	}
	if len(nonce) > 200 || len(proof) > 200 { // what a gateway passes on
		t.Fatalf("a nonce of %d and a proof of %d characters", len(nonce), len(proof))
	}
	return proof, x
}

// guarded is a device with a password, and its password's key.
func guarded(t *testing.T) (*rig, *PasswordGuard, func(what func(nonce, offer string) []byte, v any) Signed) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	point, _ := key.PublicKey.Bytes()
	g, err := NewPasswordGuard(Password{Salt: make([]byte, 16), Pub: point[1:], Peer: []byte(strings.Repeat("p", 32)), Own: ownKey()})
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(g)
	g.now = r.c.now
	r.offer.Device = "line-1/plc-7"
	return r, g, func(what func(nonce, offer string) []byte, v any) Signed {
		c, _ := g.Challenge()
		n := c.(Challenge).Nonce
		b, _ := json.Marshal(v)
		sig := make([]byte, 64)
		if what != nil {
			h := sha256.Sum256(what(n, string(b)))
			a, b, _ := ecdsa.Sign(rand.Reader, key, h[:])
			a.FillBytes(sig[:32])
			b.FillBytes(sig[32:])
		}
		proof, _ := hide(t, n, sig)
		return Signed{Offer: string(b), Nonce: n, Proof: proof}
	}
}

func TestWrongPasswordsWaitAndTheRightOneStillGetsIn(t *testing.T) {
	r, g, sign := guarded(t)
	var said []string
	r.c.logf = func(f string, a ...any) { said = append(said, fmt.Sprintf(f, a...)) }
	mine := anOpen("s1")
	mine.Device = "line-1/plc-7"
	good := sign(SignedText, mine)
	// a stranger's challenges do not take the place of the engineer's
	for range 1000 {
		_, _ = g.Challenge()
	}
	looked := 0
	for range 1000 { // ten seconds of a hundred a second
		if a, _ := r.ask(t, "open", sign(nil, mine)); a.Code == CodePassword {
			looked++
		} else if a.Code != CodeWait {
			t.Fatalf("%+v", a)
		}
		r.pass(10 * time.Millisecond)
	}
	if looked > 12 {
		t.Errorf("%d of 1000 wrong ones were looked at in 10 s", looked)
	}
	if len(said) != 1 {
		t.Errorf("the log says %q", said)
	}
	if a, _ := r.ask(t, "open", good); a.Code != CodeWait && !a.OK {
		t.Fatalf("the right one: %+v", a)
	} else if !a.OK {
		r.pass(time.Second)
		if a, _ := r.ask(t, "open", good); !a.OK {
			t.Fatalf("the right one a second later, the same: %+v", a)
		}
	}
	if a, _ := r.ask(t, "open", good); a.Code != CodePassword {
		t.Fatalf("again: %+v", a)
	}
}

func TestTheProofShowsNobodyTheSignature(t *testing.T) {
	_, g, sign := guarded(t)
	s := sign(SignedText, anOpen("s1"))
	b, _ := base64.StdEncoding.DecodeString(s.Proof)
	h := sha256.Sum256(SignedText(s.Nonce, s.Offer))
	for i := 0; i+64 <= len(b); i++ {
		if ecdsa.Verify(g.pub, h[:], new(big.Int).SetBytes(b[i:i+32]), new(big.Int).SetBytes(b[i+32:i+64])) {
			t.Fatal("the signature is in the proof")
		}
	}
	if err := g.CheckOpen(s); err != nil {
		t.Fatal(err)
	}
	// Another start of the device knows nothing of it.
	other, _, _ := guarded(t)
	if err := other.c.guard.CheckOpen(s); err == nil || errors.Is(err, ErrWrong) {
		t.Fatal(err)
	}
}

func TestOnlyWhoKnowsThePasswordEndsALiveSession(t *testing.T) {
	was := knockAfter
	knockAfter = 3 * time.Second
	defer func() { knockAfter = was }()
	r, _, sign := guarded(t)
	open := func(id string) {
		o := anOpen(id)
		o.Device = "line-1/plc-7"
		if a, _ := r.ask(t, "open", sign(SignedText, o)); !a.OK {
			t.Fatalf("%+v", a)
		}
		r.ends[len(r.ends)-1].set(true)
	}
	open("s1")
	if _, res := r.ask(t, "get", nil); strings.Contains(string(res), "Ana") {
		t.Errorf("anybody reads who is in: %s", res)
	}
	if a, _ := r.ask(t, "close", Close{Session: "s1"}); !a.OK {
		t.Fatalf("%+v", a)
	}
	for range 4 { // it is alive: something comes
		r.ends[0].mu.Lock()
		r.ends[0].more++
		r.ends[0].mu.Unlock()
		time.Sleep(lookEvery + 100*time.Millisecond)
		r.pass(2 * time.Second)
	}
	if r.c.Open() != 1 {
		t.Fatal("somebody without the password ended a live session")
	}
	r.pass(4 * time.Second)
	time.Sleep(lookEvery + 100*time.Millisecond)
	if r.c.Open() != 1 {
		t.Fatal("it ended at its first silence, long after somebody had asked for its end in vain")
	}
	_, _ = r.ask(t, "close", Close{Session: "s1"})
	r.until(t, "it ends once its other end is silent", ended("s1", EndClosed))
	open("s2")
	for _, bad := range []Signed{sign(nil, Close{Session: "s2", Device: "line-1/plc-7"}), sign(SignedExtendText, Close{Session: "s2", Device: "line-1/plc-7"}), sign(SignedCloseText, Close{Session: "s2", Device: "line-1/plc-8"})} {
		if a, _ := r.ask(t, "close", bad); a.OK || r.c.Open() != 1 {
			t.Fatalf("%+v", a)
		}
		r.pass(time.Second)
	}
	if a, _ := r.ask(t, "close", sign(SignedCloseText, Close{Session: "s2", Device: "line-1/plc-7"})); !a.OK || r.c.Open() != 0 {
		t.Fatalf("a signed close: %+v", a)
	}
	open("s3")
	if !r.c.Close("s3") || r.c.Open() != 0 {
		t.Fatal("the device itself cannot end it")
	}
}

func TestALiveSessionKeepsItsPlaceWhateverIsAskedUnsigned(t *testing.T) {
	r, _, sign := guarded(t)
	open := func(id string) Answer {
		o := anOpen(id)
		o.Device = "line-1/plc-7"
		a, _ := r.ask(t, "open", sign(SignedText, o))
		return a
	}
	for i := range defaultSessions {
		if a := open(fmt.Sprint("s", i)); !a.OK {
			t.Fatalf("%+v", a)
		}
		r.ends[i].set(true)
	}
	_, _ = r.ask(t, "close", Close{Session: "s0"})
	if a := open("one more"); a.Code != CodeBusy {
		t.Fatalf("a stranger's close gave a live session's place to the next: %+v", a)
	}
}

func TestWhoLoggedInBeforeHasATurnBesideTheStrangers(t *testing.T) {
	_, g, sign := guarded(t)
	o := anOpen("s1")
	o.Device = "line-1/plc-7"
	// what the controller made of a login (its protocol.cpp ticketOf)
	login := []byte("the login's 16 B")
	m := hmac.New(sha256.New, g.own.Bytes())
	m.Write(g.salt)
	m.Write(login)
	mine := Ticket{Login: login, Ticket: m.Sum(nil)}
	with := func(s Signed, by Ticket) Signed { // the same proof, with a ticket
		p, _ := base64.StdEncoding.DecodeString(s.Proof)
		p = append(p[:hiddenEnd], by.Login...)
		s.Proof = base64.StdEncoding.EncodeToString(append(p, by.mark(SignedText(s.Nonce, s.Offer), p)...))
		return s
	}
	for range 5 {
		if err := g.CheckOpen(sign(nil, o)); errors.Is(err, ErrWrong) {
			continue
		}
		good := sign(SignedText, o)
		if err := g.CheckOpen(good); !errors.Is(err, ErrWait) {
			t.Fatalf("without a ticket: %v", err)
		}
		if err := g.CheckOpen(with(good, Ticket{Login: login, Ticket: make([]byte, 32)})); !errors.Is(err, ErrWait) {
			t.Fatalf("with one that is not right: %v", err)
		}
		if err := g.CheckOpen(with(good, mine)); err != nil {
			t.Fatalf("with a ticket: %v", err)
		}
	}
	// one that somebody held back is worth nothing with another offer, nor a second time: neither takes the ticket's turn
	held := with(sign(SignedText, o), mine)
	other := held
	other.Offer = `{"session":"s2"}`
	for range 9 {
		if err := g.CheckOpen(other); errors.Is(err, ErrWrong) && g.turns[1].wrongs > 0 {
			t.Fatal("another offer counts as a wrong password of somebody with a ticket")
		}
	}
	wrong := with(sign(nil, o), mine)
	for i := range 9 {
		if err := g.CheckOpen(wrong); errors.Is(err, ErrWrong) != (i == 0) || errors.Is(err, ErrWait) {
			t.Fatalf("the same wrong one again, %d: %v", i, err)
		}
	}
	if err := g.CheckOpen(held); err != nil {
		t.Fatalf("the one held back: %v", err)
	}
	// it opens nothing, and those who guess with one wait for each other
	for i := range 3 {
		if err := g.CheckOpen(with(sign(nil, o), mine)); i < freeWrongs && !errors.Is(err, ErrWrong) || i == freeWrongs && !errors.Is(err, ErrWait) {
			t.Fatalf("a wrong one with a ticket, %d: %v", i, err)
		}
	}
}

func TestAPointInTheMiddleReadsNoSignature(t *testing.T) {
	// somebody who carries the messages puts his point in the place of the one for this once: it takes the device's own too
	_, g, _ := guarded(t)
	c, _ := g.Challenge()
	n, _ := base64.StdEncoding.DecodeString(c.(Challenge).Nonce)
	his, _ := ecdh.P256().GenerateKey(rand.Reader)
	copy(n[pointAt:], compressed(his.PublicKey()))
	proof, _ := hide(t, base64.StdEncoding.EncodeToString(n), make([]byte, 64))
	p, _ := base64.StdEncoding.DecodeString(proof)
	theirs, _ := pointOf(p[:33])
	x, _ := his.ECDH(theirs)
	for _, x := range [][]byte{x, append(x[:32:32], x...), append(x[:32:32], make([]byte, 32)...)} {
		a, _ := proofCipher(x, base64.StdEncoding.EncodeToString(n), p[:33])
		if _, err := a.Open(nil, make([]byte, a.NonceSize()), p[33:hiddenEnd], nil); err == nil {
			t.Fatal("he read the signature")
		}
	}
}

func TestAChallengeWhosePointSomebodyChangedIsNotTaken(t *testing.T) {
	_, g, _ := guarded(t)
	c, _ := g.Challenge()
	n, _ := base64.StdEncoding.DecodeString(c.(Challenge).Nonce)
	his, _ := ecdh.P256().GenerateKey(rand.Reader)
	copy(n[pointAt:], compressed(his.PublicKey()))
	err := g.CheckOpen(Signed{Offer: "{}", Nonce: base64.StdEncoding.EncodeToString(n), Proof: "AAAA"})
	if err == nil || errors.Is(err, ErrWrong) {
		t.Fatalf("it was looked at: %v", err)
	}
}

func TestADeviceWithAPasswordTakesOnlySignedOpens(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	point, _ := key.PublicKey.Bytes()
	peer := []byte(strings.Repeat("p", 32))
	g, err := NewPasswordGuard(Password{Salt: make([]byte, 16), Pub: point[1:], Peer: peer, Own: ownKey()})
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(g)
	r.offer.Device = "line-1/plc-7"
	mine := func(id string) Open { o := anOpen(id); o.Device = "line-1/plc-7"; return o }
	challenge := func() string {
		_, res := r.ask(t, "challenge", nil)
		var c Challenge
		if json.Unmarshal(res, &c) != nil || c.Nonce == "" {
			t.Fatal("no challenge")
		}
		return c.Nonce
	}
	var x []byte
	signText := func(nonce, offer string, text []byte) Signed {
		h := sha256.Sum256(text)
		a, b, _ := ecdsa.Sign(rand.Reader, key, h[:])
		sig := make([]byte, 64)
		a.FillBytes(sig[:32])
		b.FillBytes(sig[32:])
		var proof string
		proof, x = hide(t, nonce, sig)
		return Signed{Offer: offer, Nonce: nonce, Proof: proof}
	}
	sign := func(nonce, offer string) Signed { return signText(nonce, offer, SignedText(nonce, offer)) }
	if a, _ := r.ask(t, "open", anOpen("s0")); a.Code != CodePassword {
		t.Fatalf("an unsigned open: %+v", a)
	}
	b, _ := json.Marshal(mine("s1"))
	good := sign(challenge(), string(b))
	other, _ := json.Marshal(mine("s1"))
	if a, _ := r.ask(t, "open", Signed{Offer: string(other), Nonce: good.Nonce, Proof: good.Proof}); a.Code != CodePassword {
		t.Fatalf("an open changed on its way: %+v", a)
	}
	good = sign(challenge(), string(b))
	a, res := r.ask(t, "open", good)
	var s Sealed
	if !a.OK || json.Unmarshal(res, &s) != nil || s.Seal != SealOf(peer, x, good.Nonce, s.Answer) {
		t.Fatalf("a signed open: %+v %+v", a, s)
	}
	if a, _ := r.ask(t, "open", good); a.Code != CodePassword {
		t.Fatalf("the same open again: %+v", a)
	}
	// More time is signed too, for this device, and an open's signature is not one for it.
	more, _ := json.Marshal(Extend{Session: "s1", Seconds: 7200, Device: "line-1/plc-7"})
	if a, _ := r.ask(t, "extend", Extend{Session: "s1", Seconds: 7200}); a.Code != CodePassword {
		t.Fatalf("an unsigned extend: %+v", a)
	}
	if a, _ := r.ask(t, "extend", sign(challenge(), string(more))); a.Code != CodePassword {
		t.Fatalf("an extend signed as an open: %+v", a)
	}
	n := challenge()
	if a, _ := r.ask(t, "extend", signText(n, string(more), SignedExtendText(n, string(more)))); !a.OK {
		t.Fatalf("a signed extend: %+v", a)
	}
	// Signed for another controller with the same password, or for none.
	for _, name := range []string{"line-1/plc-8", ""} {
		o := mine("s2")
		o.Device = name
		elsewhere, _ := json.Marshal(o)
		if a, _ := r.ask(t, "open", sign(challenge(), string(elsewhere))); a.Code != CodeInvalid {
			t.Fatalf("an open for %q: %+v", name, a)
		}
	}
	late := sign(challenge(), string(b))
	g.now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	if a, _ := r.ask(t, "open", late); a.Code != CodePassword {
		t.Fatalf("a late open: %+v", a)
	}
}

func TestASessionDoesNotOpenOnceSwitchedOffMeanwhile(t *testing.T) {
	r := newRig(nil)
	// The switch goes off between the controller's look at it and the session being on its list, unseen by Changed.
	looks := 0
	r.c.offer = func() Offer {
		looks++
		o := r.offer
		o.Allowed = looks <= 2
		return o
	}
	if a, _ := r.ask(t, "open", anOpen("s1")); a.OK || a.Code != CodeOff {
		t.Fatalf("open: %+v", a)
	}
	if r.c.Open() != 0 || len(r.ends) != 0 {
		t.Fatalf("%d sessions, %d tunnels", r.c.Open(), len(r.ends))
	}
}

func TestASessionEndsWithAPortThatIsOfferedNoMore(t *testing.T) {
	r := newRig(nil)
	if a, _ := r.ask(t, "open", anOpen("s1")); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	r.mu.Lock()
	r.offer.Ports = nil
	r.mu.Unlock()
	r.c.Changed()
	r.until(t, "that it ended", ended("s1", EndStopped))
}

func TestASessionReachesOnlyThePortsItIsAskedFor(t *testing.T) {
	r := newRig(nil)
	r.offer.Ports = append(r.offer.Ports, Port{Port: 8080, Name: "Pages"})
	one, none, other := anOpen("one"), anOpen("none"), anOpen("other")
	one.Ports, none.Ports, other.Ports = []uint16{8080}, []uint16{}, []uint16{22}
	for i, want := range [][]Port{{{Port: 8080, Name: "Pages"}}, {}} {
		a, res := r.ask(t, "open", []Open{one, none}[i])
		var o Opened
		if err := json.Unmarshal(res, &o); err != nil || !a.OK || !slices.Equal(o.Ports, want) || !slices.Equal(r.cfgs[i].Ports, want) {
			t.Fatalf("answered %+v %+v, opened with %+v: %v", a, o.Ports, r.cfgs[i].Ports, err)
		}
	}
	if a, _ := r.ask(t, "open", other); a.OK || a.Code != CodeInvalid {
		t.Fatalf("a port that is not offered: %+v", a)
	}
	// A port neither asked for is no longer offered: both go on.
	r.mu.Lock()
	r.offer.Ports = r.offer.Ports[1:]
	r.mu.Unlock()
	r.c.Changed()
	if n := r.c.Open(); n != 2 {
		t.Fatalf("%d open", n)
	}
}
