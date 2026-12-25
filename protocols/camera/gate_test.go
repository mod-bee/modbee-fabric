// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// busy uses a connection in every way at once until it ends or `stop` is closed.
func busy(c *conn, stop chan struct{}) *sync.WaitGroup {
	var all sync.WaitGroup
	for i := range 12 {
		all.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				switch i % 4 {
				case 0:
					_, _ = c.Read(ctx, []*pb.Item{item1(1, "ptz/pan", pb.WireType_FLOAT64), item1(2, "output/R1", pb.WireType_BOOL)})
				case 1:
					_ = c.Browse(ctx, &pb.BrowseRequest{From: "ptz"}, func(*pb.BrowseNode) error { return nil })
				case 2:
					_, _ = c.Write(ctx, []*pb.WriteItem{{Item: item1(1, "ptz/move", pb.WireType_JSON), Value: drv.ToValue(1, `{"pan":0.1}`, 0)}})
				case 3:
					_, _ = c.Write(ctx, []*pb.WriteItem{{Item: item1(1, "output/R1", pb.WireType_BOOL), Value: drv.ToValue(1, true, 0)}})
				}
				cancel()
			}
		})
	}
	return &all
}

// A password changed on the camera while reads, writes, browses, the motor and the events all run: the camera refuses
// one sign-in, whenever the change falls, and none after it, also when the gateway dials again.
func TestAPasswordChangedUnderLoadIsRefusedOnce(t *testing.T) {
	for name, x := range map[string]struct {
		o    standin.Options
		most int
	}{
		"digest":                        {standin.Options{SignIn: "digest"}, 1},
		"digest, one use, never stale":  {standin.Options{SignIn: "digest", OneUseNonce: true, NeverStale: true}, 1},
		"token":                         {standin.Options{SignIn: "token"}, 1},
		"token, far clock":              {standin.Options{SignIn: "token", ClockOff: -3 * time.Hour}, 1},
		"token, says what it is freely": {standin.Options{SignIn: "token", OpenInfo: true}, 1},
		// The pull under way is given up as good after pullJudged, and one other request goes.
		"digest, refuses after a second": {standin.Options{SignIn: "digest", SlowRefusal: time.Second}, 2},
		"token, refuses after a second":  {standin.Options{SignIn: "token", SlowRefusal: time.Second}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seen := map[int]int{}
			for range 6 {
				x.o.LongestPull = time.Second // many pulls, so that the change falls on some
				r := newRig(t, x.o)
				c := r.dial(t)
				w := subscribe(t, c, "motion", "online")
				eventually(t, "running", w.is("motion", false))
				stop := make(chan struct{})
				all := busy(c, stop)
				// Past the first use of every operation.
				time.Sleep(proofLasts + 200*time.Millisecond + rand.N(400*time.Millisecond))
				if n := r.State().Wrong; n != 0 {
					t.Fatalf("%d wrong sign-ins before the change", n)
				}
				r.Change(func(o *standin.Options) { o.Password = "another" })
				select {
				case err := <-c.Failed():
					if key, _ := drv.Explain(err); key != problemSignIn {
						t.Errorf("%q %v", key, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the connection goes on")
				}
				time.Sleep(200 * time.Millisecond) // the others still try
				close(stop)
				all.Wait()
				_ = c.Close()
				for range 3 {
					_ = r.refused(t)
				}
				n := r.State().Wrong
				seen[n]++
				if n < 1 || n > x.most {
					t.Errorf("%d refused sign-ins, at most %d", n, x.most)
				}
			}
			t.Logf("refused sign-ins: times seen %v", seen)
		})
	}
}

// A camera that takes its time to refuse: the pull's turn passes on after pullJudged, one request goes beside it, and
// no other before that one is answered.
func TestASlowRefusalOfAPull(t *testing.T) {
	r := newRig(t, standin.Options{SignIn: "token", SlowRefusal: time.Second})
	c := r.dial(t)
	r.Change(func(o *standin.Options) { o.Password = "another" })
	ask := op(nil, nsDevice, "GetDeviceInformation", "")
	var all sync.WaitGroup
	pull := ask
	pull.wait = 10 * time.Second
	all.Go(func() { _, _ = c.c.call(context.Background(), pull) })
	time.Sleep(50 * time.Millisecond)
	for range 10 {
		all.Go(func() { _, _ = c.c.call(context.Background(), ask) })
	}
	all.Wait()
	if n := r.State().Wrong; n != 2 {
		t.Errorf("%d refused sign-ins, want 2", n)
	}
}

// Changed while the gateway was away: a sign-in the camera took before is sent the way it was taken, once.
func TestAPasswordChangedBetweenConnectionsIsRefusedOnce(t *testing.T) {
	for _, o := range []standin.Options{{SignIn: "digest"}, {SignIn: "token", ClockOff: 2 * time.Hour}} {
		r := newRig(t, o)
		_ = r.dial(t).Close()
		before := r.State().Wrong
		r.Change(func(o *standin.Options) { o.Password = "another" })
		for range 3 {
			_ = r.refused(t)
		}
		if n := r.State().Wrong - before; n != 1 {
			t.Errorf("%s: %d refused sign-ins", o.SignIn, n)
		}
	}
}

// The first use of an operation is the one refusal that may be of rights: a change that falls between it and the proof
// before it costs one more.
func TestAPasswordChangedBeforeAFirstUse(t *testing.T) {
	for _, sign := range []string{"digest", "token"} {
		r := newRig(t, standin.Options{SignIn: sign})
		c := r.dial(t)
		if _, err := c.c.information(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		r.Change(func(o *standin.Options) { o.Password = "another" })
		for range 5 {
			for address, v := range map[string]*pb.Value{"ptz/preset": drv.ToValue(1, "1", 0), "ptz/stop": drv.ToValue(1, true, 0)} {
				_, _ = c.Write(context.Background(), []*pb.WriteItem{{Item: item1(1, address, typeOf(address)), Value: v}})
			}
		}
		if n := r.State().Wrong; n != 2 || c.c.gate.shut() == nil {
			t.Errorf("%s: %d refused sign-ins, shut: %v", sign, n, c.c.gate.shut())
		}
	}
}

// A camera that never says a nonce was too old, a user without rights, a clock that is set: none is a wrong password.
func TestWhatIsNoRefusalOfTheSignIn(t *testing.T) {
	r := newRig(t, standin.Options{SignIn: "token", ViewerOnly: true})
	c := r.dial(t)
	for range 3 {
		_ = write(t, c, "ptz/move", map[string]any{"pan": 1})
		r.Change(func(o *standin.Options) { o.ClockOff += time.Hour })
		if v := read(t, c, "ptz/pan"); v.GetQuality() != drv.QualityGood {
			t.Errorf("pan %v", v)
		}
	}
	if n := r.State().Wrong; n != 0 || c.c.gate.shut() != nil {
		t.Errorf("%d refused sign-ins, shut: %v", n, c.c.gate.shut())
	}
}
