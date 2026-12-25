// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestMotionByEveryTopic(t *testing.T) {
	for _, topic := range []string{"tns1:RuleEngine/CellMotionDetector/Motion", "tns1:VideoSource/MotionAlarm", "tns1:RuleEngine/MotionRegionDetector/Motion",
		"tns1:RuleEngine/tnsmaker:VideoMotion"} {
		t.Run(topic, func(t *testing.T) {
			r := newRig(t, standin.Options{MotionTopic: topic, WrongHost: "10.1.2.3"})
			w := subscribe(t, r.dial(t), "motion", "online", "event/"+topicPath(topic))
			eventually(t, "no motion at first", w.is("motion", false))
			r.SetMotion(true)
			eventually(t, "motion", w.is("motion", true))
			eventually(t, "the event itself", w.is("event/"+topicPath(topic), true))
			r.SetMotion(false)
			eventually(t, "motion ends", w.is("motion", false))
			if !w.is("online", true)() {
				t.Error("not online")
			}
		})
	}
}

// A motion that began and ended between two pulls is still told.
func TestAShortMotionIsSeen(t *testing.T) {
	r := newRig(t, standin.Options{})
	c := r.dial(t)
	w := subscribe(t, c, "motion")
	eventually(t, "subscribed", w.is("motion", false))
	for range 5 {
		r.SetMotion(true)
		r.SetMotion(false)
	}
	eventually(t, "told", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.seen["motion"]) >= 12
	})
}

func TestAMotionThatNeverSaysItEnded(t *testing.T) {
	r := newRig(t, standin.Options{PulseOnly: true})
	w := subscribe(t, r.dial(t), "motion")
	eventually(t, "no motion", w.is("motion", false))
	r.SetMotion(true)
	eventually(t, "motion", w.is("motion", true))
	eventually(t, "it ends by itself", w.is("motion", false))
}

// A camera's own motion that lasts is not ended by the driver.
func TestAMotionThatLasts(t *testing.T) {
	r := newRig(t, standin.Options{})
	w := subscribe(t, r.dial(t), "motion")
	eventually(t, "no motion", w.is("motion", false))
	r.SetMotion(true)
	eventually(t, "motion", w.is("motion", true))
	time.Sleep(pulseHold + 200*time.Millisecond)
	if !w.is("motion", true)() {
		t.Error("the motion ended by itself")
	}
}

func TestAnEventAsEachType(t *testing.T) {
	r := newRig(t, standin.Options{ClockOff: time.Hour})
	c := r.dial(t)
	const topic = "event/RuleEngine/LineDetector/Crossed"
	if v := read(t, c, topic); v.GetQuality() == drv.QualityGood {
		t.Errorf("an event that did not happen reads %v", v)
	}
	r.Tell("tns1:RuleEngine/LineDetector/Crossed", []string{"Rule", "Fence"}, []string{"ObjectId", "15"})
	get := func(w pb.WireType) *pb.Value {
		vals, err := c.Read(t.Context(), []*pb.Item{item1(1, topic, w)})
		if err != nil {
			t.Fatal(err)
		}
		return vals[0]
	}
	eventually(t, "the event", func() bool { return get(pb.WireType_JSON).GetQuality() == drv.QualityGood })
	var s struct {
		Topic, Time  string
		Source, Data map[string]any
	}
	v := get(pb.WireType_JSON)
	if err := json.Unmarshal([]byte(v.GetJson()), &s); err != nil || s.Topic != "RuleEngine/LineDetector/Crossed" || s.Source["Rule"] != "Fence" || s.Data["ObjectId"] != 15.0 {
		t.Errorf("%v %v", v, err)
	}
	if d := time.Since(time.UnixMilli(v.GetSourceTsMs())).Abs(); d > 3*time.Second {
		t.Errorf("happened %s ago by the gateway's clock", d)
	}
	if v := get(pb.WireType_FLOAT64); v.GetD() != 15 {
		t.Errorf("as a number %v", v)
	}
	if v := get(pb.WireType_STRING); v.GetS() != "15" {
		t.Errorf("as text %v", v)
	}
}

func TestATimeThatIsNotTheEvents(t *testing.T) {
	now := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
	slow := -90 * time.Minute // the camera's clock is 90 minutes behind
	for _, c := range []struct {
		name, at, operation string
		want                time.Time
	}{
		{"by its own clock", "2026-12-25T20:29:58Z", "Changed", now.Add(-2 * time.Second)},
		{"its local time as UTC, ahead", "2026-12-26T08:30:00Z", "Changed", now},
		{"its local time as UTC, ahead, at the start", "2026-12-26T08:30:00Z", "Initialized", now},
		{"its local time as UTC, behind", "2026-12-25T14:30:00Z", "Changed", now},
		{"a state that is so since the morning", "2026-12-25T06:30:00Z", "Initialized", now.Add(-14 * time.Hour)},
		{"no time", "", "Changed", now},
	} {
		if got := (event{at: c.at, operation: c.operation}).happened(now, slow); !got.Equal(c.want) {
			t.Errorf("%s: %v, not %v", c.name, got, c.want)
		}
	}
}

func TestAFolderOfTopicsIsNoTopic(t *testing.T) {
	set, err := parse([]byte(`<w:TopicSet xmlns:w="http://docs.oasis-open.org/wsn/t-1" xmlns:t="http://www.onvif.org/ver10/topics" xmlns:s="http://www.onvif.org/ver10/schema">
<t:RuleEngine w:topic="true"><CellMotionDetector w:topic="true"><Motion w:topic="true"><s:MessageDescription IsProperty="true"/></Motion></CellMotionDetector></t:RuleEngine>
<t:VideoSource w:topic="true"><SignalLoss w:topic="true"/></t:VideoSource></w:TopicSet>`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, k := range topicsIn(set) {
		got = append(got, k.topic)
	}
	if want := []string{"RuleEngine/CellMotionDetector/Motion", "VideoSource/SignalLoss"}; !slices.Equal(got, want) {
		t.Errorf("%v, not %v", got, want)
	}
}

func TestAnInputIsAnEvent(t *testing.T) {
	r := newRig(t, standin.Options{})
	w := subscribe(t, r.dial(t), "event/Device/Trigger/DigitalInput")
	eventually(t, "open", w.is("event/Device/Trigger/DigitalInput", false))
	r.SetInput(true)
	eventually(t, "closed", w.is("event/Device/Trigger/DigitalInput", true))
}

func TestACameraWithoutEvents(t *testing.T) {
	r := newRig(t, standin.Options{NoEvents: true})
	c := r.dial(t)
	w := subscribe(t, c, "online", "motion")
	eventually(t, "online", w.is("online", true))
	eventually(t, "motion is not known", w.bad("motion"))
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-c.Failed():
		t.Fatalf("the connection failed: %v", err)
	default:
	}
	if n := browse(t, c, ""); n["motion"] != nil || n["event"] != nil || n["online"] == nil {
		t.Errorf("browsed %v", n)
	}
}

func TestASubscriptionIsMadeAgain(t *testing.T) {
	r := newRig(t, standin.Options{Parameters: true})
	c := r.dial(t)
	w := subscribe(t, c, "motion")
	eventually(t, "subscribed", w.is("motion", false))
	r.SetMotion(true)
	eventually(t, "motion", w.is("motion", true))
	r.DropSubscriptions()
	eventually(t, "lost", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, v := range w.seen["motion"] {
			if v.GetQuality() == drv.QualityBad && w.seen["motion"][0] != v {
				return true
			}
		}
		return false
	})
	eventually(t, "again, with the state it has now", w.is("motion", true))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if s := r.State(); s.Subscriptions != 0 || s.Made != 2 || s.Ended != 1 {
		t.Errorf("after closing: %d subscriptions left of %d made, %d ended", s.Subscriptions, s.Made, s.Ended)
	}
}

func TestTheCamerasLongestPullIsKeptTo(t *testing.T) {
	r := newRig(t, standin.Options{LongestPull: time.Second})
	w := subscribe(t, r.dial(t), "motion")
	eventually(t, "subscribed", w.is("motion", false))
	eventually(t, "pulled on", func() bool { return r.State().Calls["PullMessages"] >= 4 })
	if s := r.State(); s.Made != 1 {
		t.Errorf("%d subscriptions made", s.Made)
	}
}

func TestASubscriptionIsRenewed(t *testing.T) {
	r := newRig(t, standin.Options{})
	c := r.dial(t)
	s, err := c.ev.subscribe(t.Context())
	if err != nil || time.Until(s.until) < 50*time.Second || time.Until(s.until) > 70*time.Second {
		t.Fatalf("%v %v", s, err)
	}
	s.until = time.Now()
	c.ev.renew(t.Context(), s)
	if r.State().Renewed != 1 || time.Until(s.until) < 50*time.Second {
		t.Errorf("renewed %d times, until %s", r.State().Renewed, s.until)
	}
	c.ev.unsubscribe(s)
}

// A user who may only look has a camera without events, and the sign-in is not tried over and over for them.
func TestAUserWithoutTheRights(t *testing.T) {
	r := newRig(t, standin.Options{ViewerOnly: true})
	c := r.dial(t)
	w := subscribe(t, c, "motion", "online")
	eventually(t, "motion is not known", w.bad("motion"))
	time.Sleep(300 * time.Millisecond)
	if s := r.State(); s.Wrong != 0 || s.Calls["CreatePullPointSubscription"] > 2 {
		t.Errorf("%d wrong sign-ins, %d subscriptions tried", s.Wrong, s.Calls["CreatePullPointSubscription"])
	}
	if e := write(t, c, "ptz/move", map[string]any{"pan": 1}); !strings.Contains(e, "more rights") {
		t.Errorf("move: %q", e)
	}
	if e := write(t, c, "output/R1", true); !strings.Contains(e, "more rights") {
		t.Errorf("output: %q", e)
	}
}

// The password changed on the camera ends the connection after one refused sign-in, not after many.
func TestAPasswordChangedOnTheCamera(t *testing.T) {
	for _, sign := range []string{"digest", "token"} {
		t.Run(sign, func(t *testing.T) {
			r := newRig(t, standin.Options{SignIn: sign})
			c := r.dial(t)
			w := subscribe(t, c, "ptz/pan", "motion")
			eventually(t, "running", w.is("motion", false))
			r.Change(func(o *standin.Options) { o.Password = "another" })
			var err error
			select {
			case err = <-c.Failed():
			case <-time.After(5 * time.Second):
				t.Fatal("the connection goes on")
			}
			if key, _ := drv.Explain(err); key != problemSignIn {
				t.Errorf("%q %v", key, err)
			}
			_ = c.Close()
			wrong := r.State().Wrong
			t.Logf("%d wrong sign-ins", wrong)
			for range 5 {
				if key, _ := drv.Explain(r.refused(t)); key != problemWaiting {
					t.Errorf("dialled again: %q", key)
				}
			}
			if s := r.State(); s.Wrong != wrong || wrong != 1 {
				t.Errorf("%d wrong sign-ins, then %d", wrong, s.Wrong)
			}
		})
	}
}

func TestACameraGoneAndBack(t *testing.T) {
	r := newRig(t, standin.Options{})
	h := drv.NewHostWith("t", "0", drv.Reconnect{BackoffBase: 20 * time.Millisecond, BackoffCap: 50 * time.Millisecond}, r.p)
	ctx, cancel := context.WithCancel(t.Context())
	links := &linkStream{ctx: ctx}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.Open(&pb.ConnectionSpec{ConnectionId: "c1", Type: "camera", ConfigJson: r.settings("timeoutMs", 500)}, links)
	}()
	values := &valueStream{ctx: ctx, last: map[uint32]*pb.Value{}, ctl: &pb.SubscriptionCtl{ConnectionId: "c1", ScanClasses: []*pb.ScanClass{{Name: "a", PeriodMs: 200}},
		Add: []*pb.SubscriptionCtl_Assign{{Item: item1(1, "online", pb.WireType_BOOL), ScanClass: "a"}, {Item: item1(2, "motion", pb.WireType_BOOL), ScanClass: "a"}}}}
	go func() { _ = h.Subscribe(values) }()
	good := func(id uint32, want bool) func() bool {
		return func() bool { v := values.of(id); return v.GetQuality() == drv.QualityGood && v.GetB() == want }
	}
	eventually(t, "online", good(1, true))
	eventually(t, "events", good(2, false))
	r.Change(func(o *standin.Options) { o.Delay = time.Hour })
	eventually(t, "gone", func() bool { return values.of(1).GetQuality() == drv.QualityNotConnected })
	if !values.had(1, false) {
		t.Error("online never read false")
	}
	r.Change(func(o *standin.Options) { o.Delay = 0 })
	eventually(t, "back", good(1, true))
	r.SetMotion(true)
	eventually(t, "events again", good(2, true))
	cancel()
	<-done
	for _, s := range links.reasons() {
		noSecret(t, s)
	}
}

func TestMovesStopByThemselves(t *testing.T) {
	t.Run("by the camera and by the gateway", func(t *testing.T) {
		r := newRig(t, standin.Options{})
		c := r.dial(t)
		if e := write(t, c, "ptz/move", map[string]any{"pan": 0.5, "zoom": -1}); e != "" {
			t.Fatal(e)
		}
		s := r.State()
		if !s.Moving || len(s.Moves) != 1 || s.Moves[0] != "PT1S" {
			t.Errorf("moving %v, Timeouts %v", s.Moving, s.Moves)
		}
		if !read(t, c, "ptz/moving").GetB() {
			t.Error("ptz/moving is false")
		}
		eventually(t, "the gateway's own stop", func() bool { return r.State().Stops == 1 })
		if s := r.State(); s.Moving || s.Pan <= 0 {
			t.Errorf("after the stop: %+v", s)
		}
	})
	t.Run("a camera that forgets its Timeout", func(t *testing.T) {
		r := newRig(t, standin.Options{IgnoreTimeout: true})
		c := r.dial(t)
		write(t, c, "ptz/move", `{"tilt":1}`)
		eventually(t, "stopped", func() bool { return !r.State().Moving })
	})
	t.Run("a camera that serves no Stop", func(t *testing.T) {
		r := newRig(t, standin.Options{IgnoreTimeout: true, NoStop: true})
		c := r.dial(t)
		write(t, c, "ptz/move", map[string]any{"tilt": 1})
		eventually(t, "stopped", func() bool { return !r.State().Moving })
	})
	t.Run("the link is lost", func(t *testing.T) {
		r := newRig(t, standin.Options{})
		c := r.dial(t)
		write(t, c, "ptz/move", map[string]any{"tilt": 1})
		r.srv.CloseClientConnections()
		_ = r.srv.Listener.Close()
		eventually(t, "the camera stops by its own Timeout", func() bool { return !r.State().Moving })
		if s := r.State(); s.Stops != 0 {
			t.Errorf("%d stops came through a lost link", s.Stops)
		}
	})
	t.Run("the connection is closed", func(t *testing.T) {
		r := newRig(t, standin.Options{IgnoreTimeout: true})
		c := r.dial(t)
		write(t, c, "ptz/move", map[string]any{"pan": 1})
		_ = c.Close()
		if s := r.State(); s.Moving || s.Stops != 1 {
			t.Errorf("left moving: %+v", s)
		}
	})
	t.Run("kept turning, then let go", func(t *testing.T) {
		r := newRig(t, standin.Options{IgnoreTimeout: true})
		c := r.dial(t)
		for range 4 {
			write(t, c, "ptz/move", map[string]any{"pan": 0.1})
			time.Sleep(400 * time.Millisecond)
			if !r.State().Moving {
				t.Error("stopped while told to go on")
			}
		}
		write(t, c, "ptz/stop", true)
		if s := r.State(); s.Moving || s.Stops != 1 {
			t.Errorf("after ptz/stop: %+v", s)
		}
		time.Sleep(moveFor + 200*time.Millisecond)
		if s := r.State(); s.Stops != 1 {
			t.Errorf("%d stops: one was due for a move that had ended", s.Stops)
		}
	})
	t.Run("a camera that takes longer Timeouts only", func(t *testing.T) {
		r := newRig(t, standin.Options{ShortestMove: 5 * time.Second})
		c := r.dial(t)
		if e := write(t, c, "ptz/move", map[string]any{"pan": 1}); e != "" {
			t.Fatal(e)
		}
		if s := r.State(); len(s.Moves) != 1 || s.Moves[0] != "PT5S" {
			t.Errorf("Timeouts %v", s.Moves)
		}
		eventually(t, "the gateway stops it in time", func() bool { return r.State().Stops == 1 })
	})
	t.Run("many hands at once", func(t *testing.T) {
		r := newRig(t, standin.Options{IgnoreTimeout: true})
		c := r.dial(t)
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i%3 == 0 {
					write(t, c, "ptz/stop", true)
				} else {
					write(t, c, "ptz/move", map[string]any{"pan": 0.2})
				}
			}()
		}
		wg.Wait()
		eventually(t, "stopped", func() bool { return !r.State().Moving })
	})
}

func TestAMoveIsCheckedBeforeItIsSent(t *testing.T) {
	r := newRig(t, standin.Options{})
	c := r.dial(t)
	for _, v := range []any{map[string]any{"pan": 1.5}, map[string]any{}, map[string]any{"left": 1}, "fast", `{"pan":1} {"pan":1}`, `{"pan":"1"}`, `null`, `[1,0,0]`, true} {
		st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: item1(1, "ptz/move", pb.WireType_JSON), Value: drv.ToValue(1, v, 0)}})
		if err != nil || st[0].GetOk() || st[0].GetError() == "" {
			t.Errorf("%v: %v %v", v, st, err)
		}
	}
	if _, err := speedOf(map[string]any{"pan": math.NaN()}); err == nil {
		t.Error("NaN is a speed")
	}
	if s := r.State(); len(s.Moves) != 0 {
		t.Errorf("moved by %v", s.Moves)
	}
	if e := write(t, c, "ptz/move", map[string]any{"pan": 0, "tilt": 0, "zoom": 0}); e != "" || r.State().Stops != 1 {
		t.Errorf("a move of no speed is a stop: %q, %d stops", e, r.State().Stops)
	}
	if e := write(t, c, "ptz/stop", false); e != "" || r.State().Stops != 1 {
		t.Errorf("ptz/stop false acts: %q", e)
	}
	if e := write(t, c, "online", true); !strings.Contains(e, "read, not written") {
		t.Errorf("online: %q", e)
	}
}

func TestPresets(t *testing.T) {
	r := newRig(t, standin.Options{})
	c := r.dial(t)
	if e := write(t, c, "ptz/preset", "2"); e != "" || r.State().Preset != "2" {
		t.Errorf("%q, at %q", e, r.State().Preset)
	}
	if e := write(t, c, "ptz/preset", "9"); !strings.Contains(e, `no preset "9"`) {
		t.Errorf("%q", e)
	}
	n := browse(t, c, "ptz")
	for _, a := range []string{"ptz/pan", "ptz/tilt", "ptz/zoom", "ptz/moving", "ptz/move", "ptz/stop", "ptz/preset"} {
		if n[a] == nil {
			t.Errorf("%s is not listed", a)
		}
	}
	e := n["ptz/preset"].GetValueTexts().GetEntries()
	if len(e) != 2 || e[1].GetValue() != "2" || e[1].GetText() != "Loading dock" {
		t.Errorf("presets %v", e)
	}
}

func TestACameraWithoutAMotor(t *testing.T) {
	r := newRig(t, standin.Options{NoMotor: true, NoOutputs: true})
	c := r.dial(t)
	if n := browse(t, c, ""); n["ptz"] != nil || n["output"] != nil || n["stream"] == nil {
		t.Errorf("browsed %v", n)
	}
	if n := browse(t, c, "ptz"); len(n) != 0 {
		t.Errorf("a motor's points: %v", n)
	}
	for _, a := range []string{"ptz/move", "ptz/preset", "ptz/stop"} {
		v := any("1")
		if a != "ptz/preset" {
			v = true
		}
		if a == "ptz/move" {
			v = `{"pan":1}`
		}
		if e := write(t, c, a, v); !strings.Contains(e, "no motor") {
			t.Errorf("%s: %q", a, e)
		}
	}
	if v := read(t, c, "ptz/pan"); v.GetQuality() == drv.QualityGood {
		t.Errorf("ptz/pan %v", v)
	}
	if e := write(t, c, "output/R1", true); !strings.Contains(e, "no output") {
		t.Errorf("output: %q", e)
	}
}

func TestAFixedCameraThatTellsOfAMotor(t *testing.T) {
	r := newRig(t, standin.Options{})
	c := r.dial(t, "fixed", true)
	if n := browse(t, c, ""); n["ptz"] != nil || n["output"] == nil {
		t.Errorf("browsed %v", n)
	}
	if e := write(t, c, "ptz/move", `{"pan":1}`); !strings.Contains(e, "no motor") {
		t.Errorf("ptz/move: %q", e)
	}
}

func TestOutputs(t *testing.T) {
	for name, o := range map[string]standin.Options{"told by events": {}, "on the device I/O service": {IONotDevice: true}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, o)
			c := r.dial(t)
			w := subscribe(t, c, "output/R1")
			eventually(t, "off", w.is("output/R1", false))
			if e := write(t, c, "output/R1", true); e != "" || !r.State().Outputs["R1"] {
				t.Errorf("%q", e)
			}
			eventually(t, "on", w.is("output/R1", true))
			if n := browse(t, c, "output"); len(n) != 2 || !n["output/R1"].GetWritable() {
				t.Errorf("browsed %v", n)
			}
		})
	}
	t.Run("not told", func(t *testing.T) {
		r := newRig(t, standin.Options{NoEvents: true})
		c := r.dial(t)
		if v := read(t, c, "output/R1"); v.GetQuality() != drv.QualityBad {
			t.Errorf("before a write %v", v)
		}
		write(t, c, "output/R1", true)
		if v := read(t, c, "output/R1"); !v.GetB() || v.GetQuality() != drv.QualityLastKnown {
			t.Errorf("after a write %v", v)
		}
		// One that goes off by itself is not known a moment later.
		write(t, c, "output/R2", true)
		if v := read(t, c, "output/R2"); v.GetQuality() != drv.QualityBad {
			t.Errorf("a pulsed output %v", v)
		}
	})
}

func TestBrowse(t *testing.T) {
	r := newRig(t, standin.Options{})
	c := r.dial(t)
	top := browse(t, c, "")
	for _, a := range []string{"online", "motion", "info", "stream", "snapshot", "event", "ptz", "output"} {
		if top[a] == nil {
			t.Errorf("%s is not listed", a)
		}
	}
	if n := browse(t, c, "info"); len(n) != 4 || n["info/model"].GetDescription() != "Two Eyes" {
		t.Errorf("info %v", n)
	}
	s := browse(t, c, "stream")
	if d := s["stream/main"].GetDescription(); d != "Profile Main: 2560 x 1440, H265" {
		t.Errorf("main stream: %s", d)
	}
	if d := s["stream/small"].GetDescription(); d != "Profile Sub: 640 x 360, H264" {
		t.Errorf("small stream: %s", d)
	}
	if n := browse(t, c, "stream/profile"); len(n) != 3 || n["stream/profile/P_still"].GetName() != "Still" {
		t.Errorf("profiles %v", n)
	}
	e := browse(t, c, "event")
	if m := e["event/RuleEngine/CellMotionDetector/Motion"]; m.GetName() != "Motion in the picture" || m.GetWireType() != pb.WireType_BOOL || m.GetDescription() != "Tells IsMotion, for each Rule" {
		t.Errorf("events %v", e)
	}
	n := 0
	if err := c.Browse(t.Context(), &pb.BrowseRequest{Limit: 2}, func(*pb.BrowseNode) error { n++; return nil }); err != nil || n != 2 {
		t.Errorf("%d of a limit of 2, %v", n, err)
	}
	for in, want := range map[string]string{"RuleEngine/TamperDetector/Tamper": "Tamper detector: tamper", "VideoSource/ImageTooDark/ImagingService": "Image too dark: imaging service", "Alarm": "Alarm"} {
		if got := topicName(in); got != want {
			t.Errorf("%s is %q, want %q", in, got, want)
		}
	}
}
