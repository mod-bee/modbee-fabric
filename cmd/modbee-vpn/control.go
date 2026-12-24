// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// The client and the process that holds a session's network adapter with administrator rights talk over the computer's
// loopback, which every user of the computer can connect to. They know each other by a secret made for that one start:
// 32 random bytes in a file only this user can read. The secret is never sent. Each side sends a random number and
// proves the secret with an HMAC over both numbers, so what was said once is worth nothing later; what follows is
// sealed with keys made from the secret and the numbers.

const (
	secretBytes    = 32
	nonceBytes     = 32
	proofTime      = 10 * time.Second
	writeTime      = 10 * time.Second
	maxNote        = 64 << 10
	strangersAtOne = 32
)

var errStranger = errors.New("the other side does not know the secret")

// channel is the sealed conversation of the two processes.
type channel struct {
	c         net.Conn
	seal, get cipher.AEAD
	sent, got uint64
	mu        sync.Mutex
}

func proof(secret []byte, who string, nonces []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("modbee-vpn " + who))
	m.Write(nonces)
	return m.Sum(nil)
}

func aead(secret, nonces []byte, who string) (cipher.AEAD, error) {
	k, err := hkdf.Key(sha256.New, secret, nonces, "modbee-vpn from "+who, 32)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func newChannel(c net.Conn, secret, nonces []byte, me, other string) (*channel, error) {
	seal, err := aead(secret, nonces, me)
	if err != nil {
		return nil, err
	}
	get, err := aead(secret, nonces, other)
	if err != nil {
		return nil, err
	}
	return &channel{c: c, seal: seal, get: get}, c.SetDeadline(time.Time{})
}

// prove is the adapter process's side: it speaks first and proves itself last.
func prove(c net.Conn, secret []byte) (*channel, error) {
	_ = c.SetDeadline(time.Now().Add(proofTime))
	nonces := make([]byte, 2*nonceBytes)
	if _, err := rand.Read(nonces[:nonceBytes]); err != nil {
		return nil, err
	}
	if _, err := c.Write(nonces[:nonceBytes]); err != nil {
		return nil, err
	}
	said := make([]byte, nonceBytes+sha256.Size)
	if _, err := io.ReadFull(c, said); err != nil {
		return nil, errStranger
	}
	copy(nonces[nonceBytes:], said)
	if !hmac.Equal(said[nonceBytes:], proof(secret, "client", nonces)) {
		return nil, errStranger
	}
	if _, err := c.Write(proof(secret, "adapter", nonces)); err != nil {
		return nil, err
	}
	return newChannel(c, secret, nonces, "adapter", "client")
}

// admit is the client's side.
func admit(c net.Conn, secret []byte) (*channel, error) {
	_ = c.SetDeadline(time.Now().Add(proofTime))
	nonces := make([]byte, 2*nonceBytes)
	if _, err := io.ReadFull(c, nonces[:nonceBytes]); err != nil {
		return nil, errStranger
	}
	if _, err := rand.Read(nonces[nonceBytes:]); err != nil {
		return nil, err
	}
	if _, err := c.Write(append(append([]byte(nil), nonces[nonceBytes:]...), proof(secret, "client", nonces)...)); err != nil {
		return nil, err
	}
	said := make([]byte, sha256.Size)
	if _, err := io.ReadFull(c, said); err != nil || !hmac.Equal(said, proof(secret, "adapter", nonces)) {
		return nil, errStranger
	}
	return newChannel(c, secret, nonces, "client", "adapter")
}

// admitOne waits for the one process that knows the secret and turns the others away; then nobody else is let in.
func admitOne(ctx context.Context, l net.Listener, secret []byte) (*channel, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer l.Close()
	in := make(chan *channel)
	at := make(chan struct{}, strangersAtOne)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case at <- struct{}{}:
			default:
				c.Close()
				continue
			}
			go func() {
				defer func() { <-at }()
				ch, err := admit(c, secret)
				if err != nil {
					c.Close()
					return
				}
				select {
				case in <- ch:
				case <-ctx.Done():
					c.Close()
				}
			}()
		}
	}()
	select {
	case ch := <-in:
		return ch, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func count(a cipher.AEAD, n uint64) []byte {
	return binary.BigEndian.AppendUint64(make([]byte, a.NonceSize()-8), n)
}

func (c *channel) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	msg := binary.BigEndian.AppendUint32(nil, uint32(len(b)+c.seal.Overhead()))
	msg = c.seal.Seal(msg, count(c.seal, c.sent), b, nil)
	c.sent++
	_ = c.c.SetWriteDeadline(time.Now().Add(writeTime))
	_, err = c.c.Write(msg)
	return err
}

func (c *channel) receive(v any) error {
	var size [4]byte
	if _, err := io.ReadFull(c.c, size[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n > maxNote {
		return errors.New("a message too long")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(c.c, b); err != nil {
		return err
	}
	b, err := c.get.Open(b[:0], count(c.get, c.got), b, nil)
	if err != nil {
		return errStranger
	}
	c.got++
	return json.Unmarshal(b, v)
}
