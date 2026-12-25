// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"
)

func ping(t *testing.T, to string, hops int) Echoed {
	t.Helper()
	e, err := Echo(context.Background(), netip.MustParseAddr(to), hops, time.Second)
	if errors.Is(err, ErrNotAllowed) {
		t.Skip("no ping on this computer")
	}
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEchoAnswers(t *testing.T) {
	if e := ping(t, "127.0.0.1", 0); e.Answer != Replied || e.From != netip.MustParseAddr("127.0.0.1") || e.Took <= 0 {
		t.Fatalf("%+v", e)
	}
}

func TestEchoTakesOnlyIPv4(t *testing.T) {
	if _, err := Echo(context.Background(), netip.MustParseAddr("::1"), 0, time.Second); err == nil {
		t.Fatal("an IPv6 address was taken")
	}
}

func TestEchoCalledOff(t *testing.T) {
	ping(t, "127.0.0.1", 0)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	// TEST-NET-1: nobody answers there.
	if _, err := Echo(ctx, netip.MustParseAddr("192.0.2.1"), 0, 30*time.Second); err == nil {
		t.Skip("this computer has no way there and says so at once")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("it went on for %s", d)
	}
}

func TestUnreachable(t *testing.T) {
	for code, want := range map[byte]Answer{0: NoWay, 1: NoHost, 7: NoHost, 9: Forbidden, 10: Forbidden, 13: Forbidden, 5: NoWay} {
		if got := unreachable(code); got != want {
			t.Errorf("code %d: %s, want %s", code, got, want)
		}
	}
}
