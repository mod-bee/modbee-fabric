// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/netprobe"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "network", func(a string) error {
		_, err := addressOf(a)
		return err
	})
}

// plant is a network that is not there: who answers what.
type plant struct {
	mu    sync.Mutex
	on    map[string]bool     // answers a ping
	macs  map[string][]string // who has the address, answering a ping or not
	ports map[string]bool     // address:port that is open
	cable bool
	asked []time.Time
	to    map[string]int
}

func newPlant() *plant {
	return &plant{on: map[string]bool{}, macs: map[string][]string{}, ports: map[string]bool{}, cable: true, to: map[string]int{}}
}

func (p *plant) set(f func()) { p.mu.Lock(); defer p.mu.Unlock(); f() }

func (p *plant) count(to netip.Addr) {
	p.asked = append(p.asked, time.Now())
	p.to[to.String()]++
}

func (p *plant) wire() wire {
	hw := func(to netip.Addr) (out []net.HardwareAddr) {
		for _, m := range p.macs[to.String()] {
			a, _ := net.ParseMAC(m)
			out = append(out, a)
		}
		return out
	}
	return wire{
		adapters: func() ([]netprobe.Adapter, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			return []netprobe.Adapter{{Index: 2, Name: "eth1", On: true, Cable: p.cable, Networks: []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24")}}}, nil
		},
		echo: func(ctx context.Context, to netip.Addr) (netprobe.Echoed, error) {
			p.mu.Lock()
			p.count(to)
			on := p.on[to.String()]
			p.mu.Unlock()
			if !on {
				time.Sleep(answerWait)
				return netprobe.Echoed{Answer: netprobe.Silent}, ctx.Err()
			}
			time.Sleep(3 * time.Millisecond)
			return netprobe.Echoed{Answer: netprobe.Replied, From: to, Took: 3 * time.Millisecond}, nil
		},
		try: func(_ context.Context, to netip.Addr, port uint16) (netprobe.Tried, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.count(to)
			if p.ports[fmt.Sprintf("%s:%d", to, port)] {
				return netprobe.Tried{Port: port, Answer: netprobe.Open}, nil
			}
			return netprobe.Tried{Port: port, Answer: netprobe.Refused}, nil
		},
		who: func(_ context.Context, _ []netprobe.Adapter, to netip.Addr) (net.HardwareAddr, bool, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if all := hw(to); len(all) > 0 {
				return all[0], true, nil
			}
			return nil, true, nil
		},
		whoAll: func(_ context.Context, to netip.Addr) ([]net.HardwareAddr, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			return hw(to), nil
		},
		neighbours: func() (out []netprobe.Neighbour, _ error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			for a := range p.macs {
				to := netip.MustParseAddr(a)
				out = append(out, netprobe.Neighbour{Addr: to, MAC: hw(to)[0]})
			}
			return out, nil
		},
	}
}

// watched is a dialled network whose points report into last, by address.
type watched struct {
	t    *testing.T
	c    *conn
	mu   sync.Mutex
	last map[string]*pb.Value
}

func watch(t *testing.T, p *plant, config string, points ...string) *watched {
	t.Helper()
	c, err := (&Protocol{wire: p.wire()}).Dial(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	w := &watched{t: t, c: c.(*conn), last: map[string]*pb.Value{}}
	t.Cleanup(func() { _ = c.Close() })
	items := make([]*pb.Item, len(points))
	for i, a := range points {
		items[i] = &pb.Item{ItemId: uint32(i + 1), Address: a}
	}
	stop, err := w.c.Subscribe(t.Context(), items, 1000, func(vals []*pb.Value) {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, v := range vals {
			w.last[points[v.GetItemId()-1]] = v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return w
}

func (w *watched) is(point string, want any) {
	w.t.Helper()
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	v := w.last[point]
	if want == nil {
		if v != nil && v.GetQuality() == drv.QualityGood {
			w.t.Fatalf("%s is %v, want nothing known", point, v)
		}
		return
	}
	if v == nil || v.GetQuality() != drv.QualityGood {
		w.t.Fatalf("%s is %v, want %v", point, v, want)
	}
	if got, _ := drv.FromValue(v); got != want {
		w.t.Fatalf("%s is %v, want %v", point, got, want)
	}
}

const usual = `{"network":"192.168.1.0/24"}`

func TestADeviceIsOfflineAfterThreeMissedAndOnlineAfterTwoGood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.on["192.168.1.10"] = true
		const online = "ping/192.168.1.10/online"
		w := watch(t, p, usual, online, "ping/192.168.1.10/ms")
		time.Sleep(time.Second)
		w.is(online, true)
		w.is("ping/192.168.1.10/ms", 3.0)

		// One lost packet is no lost device.
		p.set(func() { p.on["192.168.1.10"] = false })
		time.Sleep(40 * time.Second)
		w.is(online, true)
		time.Sleep(60 * time.Second)
		w.is(online, false)
		w.is("ping/192.168.1.10/ms", nil)

		// The first good answer is not believed yet, and asked after soon.
		p.set(func() { p.on["192.168.1.10"] = true })
		time.Sleep(settle + every(w) + time.Second)
		w.is(online, true)
	})
}

func every(w *watched) time.Duration { return w.c.cfg.every }

func TestADeviceNeverThereIsKnownSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watch(t, newPlant(), usual, "ping/192.168.1.10/online")
		w.is("ping/192.168.1.10/online", nil)
		time.Sleep(20 * time.Second)
		w.is("ping/192.168.1.10/online", false)
	})
}

func TestADeviceThatAnswersNoPingIsThereByItsAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.macs["192.168.1.10"] = []string{"00:0e:8c:01:02:03"}
		w := watch(t, p, usual, "ping/192.168.1.10/online", "ping/192.168.1.10/ms", "holder/192.168.1.10")
		time.Sleep(3 * time.Second)
		w.is("ping/192.168.1.10/online", true)
		w.is("ping/192.168.1.10/ms", nil)
		w.is("holder/192.168.1.10", "00:0e:8c:01:02:03")
	})
}

func TestTwoDevicesOnOneAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.on["192.168.1.10"] = true
		p.macs["192.168.1.10"] = []string{"00:0e:8c:01:02:03"}
		w := watch(t, p, usual, "holder/192.168.1.10")
		time.Sleep(3 * time.Second)
		w.is("holder/192.168.1.10", "00:0e:8c:01:02:03")
		// A second one: heard when everybody is asked again.
		p.set(func() { p.macs["192.168.1.10"] = []string{"00:0e:8c:01:02:03", "00:00:bc:01:02:03"} })
		time.Sleep(confirms + time.Minute)
		w.is("holder/192.168.1.10", "00:00:bc:01:02:03,00:0e:8c:01:02:03")
		// Its end is known sooner.
		p.set(func() { p.macs["192.168.1.10"] = []string{"00:00:bc:01:02:03"} })
		time.Sleep(disputed + time.Minute)
		w.is("holder/192.168.1.10", "00:00:bc:01:02:03")
		// Another device in its place is known with the next answer.
		p.set(func() { p.macs["192.168.1.10"] = []string{"00:30:de:01:02:03"} })
		time.Sleep(every(w) + 3*time.Second)
		w.is("holder/192.168.1.10", "00:30:de:01:02:03")
	})
}

func TestAPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.ports["192.168.1.10:502"] = true
		w := watch(t, p, usual, "port/192.168.1.10:502/open")
		time.Sleep(time.Second)
		w.is("port/192.168.1.10:502/open", true)
		p.set(func() { p.ports["192.168.1.10:502"] = false })
		time.Sleep(100 * time.Second)
		w.is("port/192.168.1.10:502/open", false)
	})
}

// 200 devices at the 5 a second that are set: never faster, everyone asked, and each less often rather than faster.
func TestThePaceHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		var points []string
		for i := range 200 {
			a := fmt.Sprintf("192.168.1.%d", i+10)
			p.on[a] = i%2 == 0
			points = append(points, "ping/"+a+"/online")
		}
		watch(t, p, `{"network":"192.168.1.0/24","rate":5}`, points...)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		p.mu.Lock()
		defer p.mu.Unlock()
		for i := 5; i < len(p.asked); i++ {
			if p.asked[i].Sub(p.asked[i-5]) < 990*time.Millisecond {
				t.Fatalf("six devices were asked within %s", p.asked[i].Sub(p.asked[i-5]))
			}
		}
		if len(p.to) != 200 {
			t.Fatalf("%d of 200 devices were asked", len(p.to))
		}
		for a, n := range p.to {
			if n < 5 {
				t.Errorf("%s was asked %d times in 5 minutes", a, n)
			}
		}
	})
}

func TestEverybodyIsAskedInTheirTimeHoweverManyTheyAre(t *testing.T) {
	c, err := parseConfig(`{"network":"10.0.0.0/22","everyS":30}`)
	if err != nil {
		t.Fatal(err)
	}
	for devices, want := range map[int]int{0: 5, 40: 5, 480: 24, 5000: 50} {
		if got := c.pace(devices); got != want {
			t.Errorf("%d devices: %d a second, want %d", devices, got, want)
		}
	}
	c.Rate = 2
	if got := c.pace(480); got != 2 {
		t.Errorf("a pace that is set: %d a second, want 2", got)
	}
}

func TestNothingIsSentToWhatIsNeverTouched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.on["192.168.1.10"] = true
		w := watch(t, p, `{"network":"192.168.1.0/24","never":["192.168.1.10/32"]}`, "ping/192.168.1.10/online", "ping/10.0.0.1/online")
		time.Sleep(5 * time.Minute)
		w.is("ping/192.168.1.10/online", nil)
		w.is("ping/10.0.0.1/online", nil)
		if _, err := w.c.Read(t.Context(), []*pb.Item{{ItemId: 1, Address: "ping/192.168.1.10/online"}}); err != nil {
			t.Fatal(err)
		}
		if len(p.asked) > 0 {
			t.Fatalf("%v were asked", p.to)
		}
	})
}

func TestItsOwnCableOutSaysNothingOfTheDevices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.on["192.168.1.10"] = true
		w := watch(t, p, usual, "ping/192.168.1.10/online")
		time.Sleep(time.Second)
		p.set(func() { p.cable, p.on["192.168.1.10"] = false, false })
		time.Sleep(looks)
		var why *drv.Problem
		select {
		case err := <-w.c.Failed():
			if !errors.As(err, &why) || why.Key != problemNoCable || why.Values["port"] != "eth1" {
				t.Fatal(err)
			}
		default:
			t.Fatal("the connection goes on")
		}
		w.is("ping/192.168.1.10/online", true)
		if _, err := (&Protocol{wire: p.wire()}).Dial(t.Context(), usual); !errors.As(err, &why) || why.Key != problemNoCable {
			t.Fatal(err)
		}
		if _, err := (&Protocol{wire: p.wire()}).Dial(t.Context(), `{"network":"10.1.0.0/24"}`); !errors.As(err, &why) || why.Key != problemNoAddress {
			t.Fatal(err)
		}
	})
}

func TestWhoIsHeardIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.macs["192.168.1.20"] = []string{"00:0e:8c:01:02:03"}
		p.macs["10.0.0.1"] = []string{"00:0e:8c:01:02:04"} // of another network
		w := watch(t, p, usual, "seen")
		list := func() []Device {
			synctest.Wait()
			w.mu.Lock()
			defer w.mu.Unlock()
			var out []Device
			if err := json.Unmarshal([]byte(w.last["seen"].GetS()), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		if got := list(); len(got) != 1 || got[0].Addr != "192.168.1.20" || !strings.Contains(strings.ToLower(got[0].Maker), "siemens") {
			t.Fatal(got)
		}
		p.set(func() { p.macs["192.168.1.7"] = []string{"02:00:00:00:00:01"} })
		time.Sleep(looks + time.Second)
		if got := list(); len(got) != 2 || got[0].Addr != "192.168.1.7" || got[0].Maker != "" {
			t.Fatal(got)
		}
		if len(p.asked) > 0 {
			t.Fatal("listening sends nothing")
		}
	})
}

// A change of the points makes the subscription anew: what is known of the devices stays known.
func TestANewSubscriptionKnowsWhatIsKnown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlant()
		p.on["192.168.1.10"] = true
		w := watch(t, p, usual, "ping/192.168.1.10/online")
		time.Sleep(time.Second)
		var first []*pb.Value
		stop, err := w.c.Subscribe(t.Context(), []*pb.Item{{ItemId: 7, Address: "ping/192.168.1.10/online"}}, 1000, func(v []*pb.Value) { first = append(first, v...) })
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		if len(first) != 1 || first[0].GetItemId() != 7 || !first[0].GetB() {
			t.Fatal(first)
		}
	})
}
