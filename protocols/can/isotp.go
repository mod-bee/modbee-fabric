// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"context"
	"errors"
	"fmt"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"
)

// tpLink is one ISO-TP link the connection keeps open (go-canbus's userspace ISO-TP on the connection's bus, so it
// works on any transport): it reassembles the messages received on its receive identifier, answering their first
// frames with flow control (none when the connection only listens).
type tpLink struct {
	conn *isotp.Conn
}

// link opens the ISO-TP link of a key once; its messages are the source's frames from then on.
func (c *conn) link(k tpKey) error {
	c.mu.Lock()
	_, open := c.links[k]
	c.mu.Unlock()
	if open {
		return nil
	}
	cfg := isotp.Config{TxID: canbus.ID(k.tx), RxID: canbus.ID(k.rx), ExtendedIDs: k.ext, Addressing: k.mode,
		TxAddress: k.txAddr, RxAddress: k.rxAddr, FD: c.cfg.ISOTPFD, BRS: c.cfg.BRS,
		Padding: c.cfg.ISOTPPadding, ListenOnly: c.cfg.ListenOnly}
	tc, err := isotp.Dial(c.bus, cfg)
	if err != nil {
		return fmt.Errorf("the ISO-TP link %s: %w", k, err)
	}
	c.mu.Lock()
	if _, open := c.links[k]; open || c.run.Err() != nil {
		c.mu.Unlock()
		_ = tc.Close()
		return nil
	}
	c.links[k] = &tpLink{conn: tc}
	c.mu.Unlock()
	go c.messages(k, tc)
	return nil
}

// messages keeps each message a link receives; a transfer that fails (a lost frame, a timeout) is dropped.
func (c *conn) messages(k tpKey, tc *isotp.Conn) {
	for {
		msg, err := tc.Receive(c.run)
		if err != nil {
			if errors.Is(err, canbus.ErrClosed) || c.run.Err() != nil {
				return
			}
			continue
		}
		c.onFrame(source{tp: k, isTP: true}, frame{data: msg, at: time.Now()})
	}
}

// writeMessage sends an ISO-TP message: the value laid over the last message written on the link (zeros if none),
// or a bytes point's bytes. A read of the link after it waits for the device's answer.
func (c *conn) writeMessage(ctx context.Context, p point, v any) error {
	k := p.src.tp
	c.mu.Lock()
	l := c.links[k]
	base := c.sent[k].data
	c.mu.Unlock()
	if l == nil {
		return fmt.Errorf("the ISO-TP link %s is not open", k)
	}
	msg, err := encode(p, base, v, maxMessage)
	if err != nil {
		return err
	}
	if len(msg) == 0 {
		return errors.New("an ISO-TP message carries at least one byte")
	}
	if err := l.conn.Send(ctx, msg); err != nil {
		if errors.Is(err, canbus.ErrClosed) || errors.Is(err, canbus.ErrInterfaceDown) {
			return busFailed{err}
		}
		return fmt.Errorf("sending on %s: %w", k, err)
	}
	c.mu.Lock()
	c.sent[k] = frame{data: msg, at: time.Now()}
	c.mu.Unlock()
	return nil
}
