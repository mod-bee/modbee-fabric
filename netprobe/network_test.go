// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestHosts(t *testing.T) {
	for _, c := range []struct {
		network, first, last string
		n                    int
	}{
		{"192.168.1.77/24", "192.168.1.1", "192.168.1.254", 254},
		{"10.0.0.0/22", "10.0.0.1", "10.0.3.254", 1022},
		{"10.0.0.8/31", "10.0.0.8", "10.0.0.9", 2},
		{"10.0.0.8/32", "10.0.0.8", "10.0.0.8", 1},
	} {
		got, err := Hosts(netip.MustParsePrefix(c.network))
		if err != nil || len(got) != c.n || got[0] != addr(c.first) || got[len(got)-1] != addr(c.last) {
			t.Errorf("%s: %d addresses, %v", c.network, len(got), err)
		}
	}
	for _, n := range []string{"10.0.0.0/21", "0.0.0.0/0", "fe80::/64"} {
		if _, err := Hosts(netip.MustParsePrefix(n)); err == nil {
			t.Errorf("%s was taken", n)
		}
	}
}

func TestWireTakesTheNarrowestAndTheOneWithACable(t *testing.T) {
	net := func(s string) []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix(s)} }
	all := []Adapter{
		{Name: "wide", On: true, Cable: true, Networks: net("10.0.0.5/8")},
		{Name: "narrow", On: true, Cable: true, Networks: net("10.1.0.5/16")},
		{Name: "pulled", On: true, Networks: net("192.168.1.5/24")},
		{Name: "plugged", On: true, Cable: true, Networks: net("192.168.1.6/24")},
	}
	for to, want := range map[string]string{"10.1.2.3": "narrow", "10.2.2.3": "wide", "192.168.1.9": "plugged"} {
		a, network, ok := wire(all, addr(to))
		if !ok || a.Name != want {
			t.Errorf("%s goes out of %q", to, a.Name)
		}
		if network != network.Masked() {
			t.Errorf("%s: its own address %s was given for the network", to, network)
		}
	}
	if _, _, ok := wire(all, addr("172.16.0.1")); ok {
		t.Error("an address on no network was given one")
	}
	if a, ok := own(all, addr("10.1.0.5")); !ok || a.Name != "narrow" {
		t.Error("its own address was not known")
	}
}

// home is an address of this computer on a network port that is up.
func home(t *testing.T) netip.Prefix {
	all, err := Adapters()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if a.On && a.Cable && len(a.Networks) > 0 && len(a.MAC) == 6 {
			return a.Networks[0]
		}
	}
	t.Skip("this computer is on no network")
	return netip.Prefix{}
}

func TestReachSaysAnOwnAddress(t *testing.T) {
	var got []Step
	if err := Reach(context.Background(), NewBudget(), home(t).Addr(), 502, time.Second, func(s Step) { got = append(got, s) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != StepOwn || got[0].Good {
		t.Fatalf("%+v", got)
	}
}

func TestScanPassesOverItselfAndWhatIsNeverTouched(t *testing.T) {
	mine, b := home(t), NewBudget()
	left := netip.MustParseAddr("192.0.2.1")
	b.SetNever([]netip.Prefix{netip.PrefixFrom(left, 32)})
	asked := 0
	err := Scan(context.Background(), b, []netip.Addr{mine.Addr(), left}, time.Second, func(f Found) { t.Errorf("met %v", f) }, func(n int) { asked = n })
	if err != nil || asked != 2 {
		t.Fatalf("%d done, %v", asked, err)
	}
	if err := Scan(context.Background(), b, make([]netip.Addr, MostScanned+1), time.Second, nil, nil); err != ErrTooMany {
		t.Fatalf("too many: %v", err)
	}
}

func TestScanCalledOff(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer stop()
	list, _ := Hosts(netip.MustParsePrefix("192.0.2.0/24"))
	start := time.Now()
	if err := Scan(ctx, NewBudget(), list, time.Second, func(Found) {}, func(int) {}); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

func TestWhoHasRefusesAnAddressBehindARouter(t *testing.T) {
	if _, _, err := WhoHas(context.Background(), addr("192.0.2.1"), time.Second); err != ErrNotOnWire {
		t.Fatal(err)
	}
}
