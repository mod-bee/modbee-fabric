// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mod-bee/modbee-fabric/netprobe"
	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// street is a network of cameras on this machine's own addresses (127.9.x.0/24), all on the same two ports.
type street struct {
	p          *Protocol
	net        string // 127.9.1.
	rtsp, http int
}

var streets atomic.Int32

func newStreet(t *testing.T) *street {
	t.Helper()
	s := &street{p: New(), net: fmt.Sprintf("127.9.%d.", streets.Add(1))}
	for _, port := range []*int{&s.rtsp, &s.http} {
		l, err := net.Listen("tcp", s.net+"1:0")
		if err != nil {
			t.Skipf("this machine has one loopback address only: %v", err)
		}
		*port = l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
	}
	s.p.usual = []doorway{{s.rtsp, overRTSP}, {s.http, overHTTP}}
	s.p.own = func() ([]netip.Prefix, error) { return nil, errors.New("a test asks no network of the machine's") }
	s.p.probe = func(context.Context, [][]byte, func(reply)) error {
		return errors.New("a test asks no network of the machine's")
	}
	return s
}

func (s *street) listen(t *testing.T, last, port int) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", fmt.Sprintf("%s%d:%d", s.net, last, port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// stands puts a camera at an address: its stream server, and ONVIF unless it has none.
func (s *street) stands(t *testing.T, last int, o standin.Options, basic bool) *standin.Camera {
	t.Helper()
	o.RTSPPort = s.rtsp
	c := standin.New(o)
	l := s.listen(t, last, s.rtsp)
	go func() { _ = c.ServeRTSP(l, basic) }()
	if !o.NoONVIF {
		s.serves(t, last, s.http, c)
	}
	return c
}

func (s *street) serves(t *testing.T, last, port int, h http.Handler) {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	l := s.listen(t, last, port)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// search runs one and gives what was found by its host; no password may be in it.
func (s *street) search(ctx context.Context, t *testing.T, limit time.Duration, settings map[string]any) (map[string]*pb.DiscoveredDevice, error) {
	t.Helper()
	js, _ := json.Marshal(settings)
	out := map[string]*pb.DiscoveredDevice{}
	err := s.p.Discover(ctx, &pb.DiscoverRequest{ConfigJson: string(js), TimeoutMs: uint32(limit / time.Millisecond)}, func(d *pb.DiscoveredDevice) error {
		all, _ := protojson.Marshal(d)
		noSecret(t, string(all))
		cfg, err := parseConfig(d.GetConfigJson())
		if err != nil {
			t.Errorf("settings that make no connection: %s: %v", d.GetConfigJson(), err)
		}
		at, _, _ := net.SplitHostPort(cfg.address())
		if out[at] != nil {
			t.Errorf("%s found twice", at)
		}
		out[at] = d
		return nil
	})
	if err != nil {
		noSecret(t, err.Error())
	}
	return out, err
}

func (s *street) at(last int) string { return fmt.Sprint(s.net, last) }

func (s *street) url(last int, path string) string {
	return fmt.Sprintf("rtsp://%s%d:%d%s", s.net, last, s.rtsp, path)
}

func settingsOf(d *pb.DiscoveredDevice) map[string]any {
	out := map[string]any{}
	_ = json.Unmarshal([]byte(d.GetConfigJson()), &out)
	return out
}

func same(got map[string]any, want ...any) bool {
	w := map[string]any{}
	for i := 0; i < len(want); i += 2 {
		w[want[i].(string)] = want[i+1]
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(w)
	return string(a) == string(b)
}

var (
	twoStreams = []standin.Stream{{Path: "/live/sub", Width: 640, Height: 360}, {Path: "/live/main", Codec: "H265", Width: 2560, Height: 1440, Sound: "mpeg4-generic"}, {Path: "/live.sdp", Codec: "JPEG", Width: 3840, Height: 2160}}
	noSizes    = []standin.Stream{{Path: "/12"}, {Path: "/11"}}
)

func TestARangeSearch(t *testing.T) {
	s := newStreet(t)
	user, pass := testUser, testPassword
	s.stands(t, 10, standin.Options{User: user, Password: pass}, false)
	s.stands(t, 11, standin.Options{}, false) // open
	s.stands(t, 20, standin.Options{NoONVIF: true, Streams: twoStreams}, false)
	s.stands(t, 21, standin.Options{NoONVIF: true, Streams: noSizes, User: user, Password: pass}, false)                   // asks before it looks
	s.stands(t, 22, standin.Options{NoONVIF: true, Streams: noSizes, User: user, Password: pass, TellsPaths: true}, false) // looks before it asks
	s.stands(t, 23, standin.Options{NoONVIF: true, Streams: twoStreams[1:2], AnyPath: true}, false)
	s.stands(t, 24, standin.Options{NoONVIF: true, Streams: []standin.Stream{{Path: "/of/its/own"}}}, false)
	s.stands(t, 25, standin.Options{NoONVIF: true, Streams: noSizes, User: user, Password: pass}, true) // Basic
	wrong := s.stands(t, 26, standin.Options{User: user, Password: "another", LockAfter: 3}, false)     // ONVIF
	wrongToo := s.stands(t, 27, standin.Options{NoONVIF: true, Streams: noSizes, User: user, Password: "another", LockAfter: 3, TellsPaths: true}, false)
	// What is no camera
	s.serves(t, 40, s.http, http.NotFoundHandler())
	s.serves(t, 41, s.http, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	s.serves(t, 42, s.http, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })) // an echo
	s.serves(t, 43, s.rtsp, http.NotFoundHandler())
	mute := s.listen(t, 44, s.rtsp) // accepts, says nothing
	go func() {
		for {
			if _, err := mute.Accept(); err != nil {
				return
			}
		}
	}()

	check := func(found map[string]*pb.DiscoveredDevice, last int, says string, want ...any) {
		t.Helper()
		d := found[s.at(last)]
		says = strings.ReplaceAll(says, "@", fmt.Sprintf("%s%d:%d", s.net, last, s.rtsp))
		says = strings.ReplaceAll(says, "#", fmt.Sprintf("%s%d:%d", s.net, last, s.http))
		if !strings.HasPrefix(d.GetDescription(), says) || !same(settingsOf(d), want...) || d.GetVia() != "range search" {
			t.Errorf(".%d: %q %s (%s), want %q", last, d.GetDescription(), d.GetConfigJson(), d.GetVia(), says)
		}
	}
	const onvifSays = "ONVIF camera at #: Main 2560 x 1440 H.265 + AAC; Sub 640 x 360 H.264; Still 3840 x 2160 JPEG"
	const says = "Camera without ONVIF at @: "

	found, err := s.search(t.Context(), t, 20*time.Second, map[string]any{"search": "range", "range": s.net + "0/24"})
	if err != nil || len(found) != 10 {
		t.Fatalf("%d cameras: %v", len(found), err)
	}
	h := func(last int) []any { return []any{"host", s.at(last), "port", s.http} }
	check(found, 10, "ONVIF camera at #: it asks for a sign-in", h(10)...)
	check(found, 11, onvifSays, h(11)...)
	if found[s.at(11)].GetName() != "Standin Two Eyes" || found[s.at(10)].GetNameKey() != "Camera at {address}" {
		t.Errorf("names %q %q", found[s.at(11)].GetName(), found[s.at(10)].GetName())
	}
	check(found, 20, says+"/live/main 2560 x 1440 H.265 + AAC; /live/sub 640 x 360 H.264; /live.sdp 3840 x 2160 JPEG", "mode", "rtsp", "mainUrl", s.url(20, "/live/main"), "smallUrl", s.url(20, "/live/sub"))
	check(found, 21, says+"it asks for a sign-in before", "mode", "rtsp", "mainUrl", s.url(21, "/"))
	check(found, 22, says+"it has /11, /12 and asks", "mode", "rtsp", "mainUrl", s.url(22, "/11"))
	check(found, 23, says+"/ 2560 x 1440 H.265 + AAC", "mode", "rtsp", "mainUrl", s.url(23, "/"))
	check(found, 24, says+"no stream at the addresses", "mode", "rtsp", "mainUrl", s.url(24, "/"))
	if wrong.State().Wrong+wrongToo.State().Wrong != 0 {
		t.Error("a sign-in was sent though none was given")
	}

	signed := map[string]any{"search": "range", "range": s.net + "0/24", "user": user, "password": pass}
	for again := range 3 {
		found, err = s.search(t.Context(), t, 20*time.Second, signed)
		if err != nil || len(found) != 10 {
			t.Fatalf("%d cameras: %v", len(found), err)
		}
		check(found, 10, onvifSays, append(h(10), "user", user)...)
		check(found, 11, onvifSays, append(h(11), "user", user)...)
		check(found, 21, says+"/11 H.264; /12 H.264", "mode", "rtsp", "mainUrl", s.url(21, "/11"), "smallUrl", s.url(21, "/12"), "user", user)
		check(found, 22, says+"/11 H.264; /12 H.264", "mode", "rtsp", "mainUrl", s.url(22, "/11"), "smallUrl", s.url(22, "/12"), "user", user)
		check(found, 25, says+"it wants the password in readable form", "mode", "rtsp", "mainUrl", s.url(25, "/"))
		why := "it refused this user and password. They were sent once only"
		if again > 0 {
			why = "it refused this user and password a short while ago"
		}
		check(found, 26, "ONVIF camera at #: "+why, h(26)...)
		check(found, 27, says+why, "mode", "rtsp", "mainUrl", s.url(27, "/11"))
		for name, c := range map[string]*standin.Camera{"onvif": wrong, "rtsp": wrongToo} {
			if st := c.State(); st.Wrong != 1 || st.Locked {
				t.Errorf("%s, search %d: %d wrong sign-ins, locked %v", name, again+1, st.Wrong, st.Locked)
			}
		}
	}

	// What was found, with the password, is a connection.
	for last, address := range map[int]string{10: "stream/main", 21: "stream/small", 22: "online"} {
		cfg := settingsOf(found[s.at(last)])
		cfg["password"] = pass
		js, _ := json.Marshal(cfg)
		c, err := s.p.Dial(t.Context(), string(js))
		if err != nil {
			t.Errorf(".%d: %v", last, err)
			continue
		}
		if v := read(t, c.(*conn), address); v.GetQuality() != drv.QualityGood {
			t.Errorf(".%d: %s = %v", last, address, v)
		}
		_ = c.Close()
	}
}

// The streams of one camera: a range of its address alone. Then the password may go in readable form.
func TestTheStreamsOfOneCamera(t *testing.T) {
	s := newStreet(t)
	s.stands(t, 5, standin.Options{NoONVIF: true, Streams: twoStreams, User: testUser, Password: testPassword}, false)
	s.stands(t, 6, standin.Options{NoONVIF: true, Streams: twoStreams, User: testUser, Password: testPassword}, true)
	s.stands(t, 7, standin.Options{User: testUser, Password: testPassword}, false)
	for last, want := range map[int]string{5: "/live/main 2560 x 1440 H.265 + AAC; /live/sub 640 x 360 H.264", 6: "/live/main 2560 x 1440 H.265 + AAC; /live/sub", 7: "Main 2560 x 1440 H.265 + AAC; Sub 640 x 360 H.264"} {
		began := time.Now()
		found, err := s.search(t.Context(), t, 10*time.Second, map[string]any{"range": s.at(last), "user": testUser, "password": testPassword})
		if err != nil || len(found) != 1 || !strings.Contains(found[s.at(last)].GetDescription(), want) {
			t.Errorf(".%d: %v %v", last, found, err)
		}
		t.Logf(".%d took %s", last, time.Since(began).Round(time.Millisecond))
	}
}

// A camera on extra ports, and one that answers the search as well, are one result each.
func TestACameraFoundTwiceIsOne(t *testing.T) {
	s := newStreet(t)
	c := s.stands(t, 9, standin.Options{User: testUser, Password: testPassword}, false)
	extra := s.listen(t, 9, 0)
	port := extra.Addr().(*net.TCPAddr).Port
	_ = extra.Close()
	s.serves(t, 9, port, c)
	f := standin.DefaultFound(s.http)
	f.XAddrs = fmt.Sprintf("http://%s:%d/onvif/device_service", s.at(9), s.http)
	s.p.probe = func(_ context.Context, _ [][]byte, got func(reply)) error {
		got(reply{from: netip.MustParseAddr(s.at(9)), raw: []byte(f.Match("x", s.at(9)))})
		return nil
	}
	for search, via := range map[string]string{"": "multicast search", "range": "range search", "both": "multicast and range search"} {
		found, err := s.search(t.Context(), t, 10*time.Second, map[string]any{"search": search, "ports": fmt.Sprint(port), "user": testUser, "password": testPassword, "range": map[bool]string{false: s.net + "8-10"}[search == ""]})
		d := found[s.at(9)]
		if err != nil || len(found) != 1 || d.GetVia() != via || !strings.Contains(d.GetDescription(), "Main 2560 x 1440") || settingsOf(d)["port"] != float64(s.http) {
			t.Errorf("%q: %v %v", search, found, err)
		}
	}
	if w := c.State().Wrong; w != 0 {
		t.Errorf("%d wrong sign-ins", w)
	}
}

// free is a free port of an address.
func (s *street) free(t *testing.T, last int) int {
	l := s.listen(t, last, 0)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// A camera with ONVIF over HTTPS alone, and a certificate it signed itself: it is found, and gets no sign-in.
func TestACameraByHTTPSAlone(t *testing.T) {
	s := newStreet(t)
	secure := s.free(t, 4)
	s.p.usual = append(s.p.usual, doorway{secure, overHTTPS})
	for last, o := range map[int]standin.Options{4: {}, 5: {SignIn: "token"}} {
		o.User, o.Password = testUser, testPassword
		c := standin.New(o)
		srv := httptest.NewUnstartedServer(c)
		_ = srv.Listener.Close()
		srv.Listener = s.listen(t, last, secure)
		srv.StartTLS()
		defer srv.Close()
		s.serves(t, last, s.http, http.RedirectHandler("https://"+s.at(last)+"/", http.StatusMovedPermanently))
		settings := map[string]any{"range": s.at(last)}
		for range 2 {
			found, err := s.search(t.Context(), t, 10*time.Second, settings)
			d := found[s.at(last)]
			if err != nil || !same(settingsOf(d), "host", s.at(last), "port", secure, "https", true) || !strings.Contains(d.GetDescription(), "does not trust its certificate") {
				t.Errorf("%v %v", found, err)
			}
			settings["user"], settings["password"] = testUser, testPassword
		}
		if st := c.State(); st.SignedIn+st.Wrong != 0 {
			t.Errorf("a sign-in was sent: %d taken, %d refused", st.SignedIn, st.Wrong)
		}
		// With its certificate it is a connection.
		cfg := map[string]any{"host": s.at(last), "port": secure, "https": true, "user": testUser, "password": testPassword,
			"caPem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))}
		js, _ := json.Marshal(cfg)
		k, err := s.p.Dial(t.Context(), string(js))
		if err != nil {
			t.Error(err)
			continue
		}
		_ = k.Close()
	}
}

// Several ports of one address: one camera or two, by what the devices say of themselves.
func TestOneAddressWithSeveralPorts(t *testing.T) {
	const one, two = "urn:uuid:AAAAAAAA-0000-4000-8000-000000000001", "uuid:bbbbbbbb-0000-4000-8000-000000000002"
	type cam struct{ id, heardAs, serial, password string }
	for name, x := range map[string]struct {
		a, b    cam
		results int // without a sign-in, and with one
		signed  int
		wrong   int // refused by both together
	}{
		"one id":                        {cam{id: one}, cam{id: strings.ToLower(one)}, 1, 1, 0},
		"one id, wrong password":        {cam{id: one, password: "x"}, cam{id: one, password: "x"}, 1, 1, 1},
		"no ids, one serial":            {cam{}, cam{}, 1, 1, 0},
		"no ids, wrong password":        {cam{password: "x"}, cam{password: "x"}, 1, 1, 1},
		"no ids, two serials":           {cam{}, cam{serial: "SN-2"}, 1, 2, 0},
		"two ids, one serial":           {cam{id: one}, cam{id: two}, 2, 1, 0},
		"two ids, two serials":          {cam{id: one}, cam{id: two, serial: "SN-2"}, 2, 2, 0},
		"two ids, first refuses":        {cam{id: one, password: "x"}, cam{id: two, serial: "SN-2"}, 2, 2, 1},
		"two ids, second refuses":       {cam{id: one}, cam{id: two, serial: "SN-2", password: "x"}, 2, 2, 1},
		"heard twice by one id":         {cam{heardAs: one}, cam{heardAs: one}, 1, 1, 0},
		"heard twice by two ids":        {cam{heardAs: one}, cam{heardAs: two}, 2, 1, 0},
		"heard twice, wrong password":   {cam{heardAs: one, password: "x"}, cam{heardAs: two, password: "x"}, 2, 2, 1},
		"heard once, the other by port": {cam{heardAs: one, id: one}, cam{id: one}, 1, 1, 0},
		"heard once, another by port":   {cam{heardAs: one, id: one}, cam{id: two, serial: "SN-2"}, 2, 2, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStreet(t)
			second := s.free(t, 8)
			s.p.usual = append(s.p.usual, doorway{second, overHTTP})
			var cams []*standin.Camera
			var heard [][]byte
			for i, c := range []cam{x.a, x.b} {
				port := []int{s.http, second}[i]
				o := standin.Options{User: testUser, Password: firstOf(c.password, testPassword), ID: c.id, Serial: c.serial}
				cams = append(cams, standin.New(o))
				s.serves(t, 8, port, cams[i])
				if c.heardAs != "" {
					f := standin.DefaultFound(port)
					f.ID = c.heardAs
					heard = append(heard, []byte(f.Match("x", s.at(8))))
				}
			}
			s.p.probe = func(_ context.Context, _ [][]byte, got func(reply)) error {
				for _, raw := range heard {
					got(reply{from: netip.MustParseAddr(s.at(8)), raw: raw})
				}
				return nil
			}
			ways := []string{"both"}
			if len(heard) == 2 {
				ways = append(ways, "answer")
			}
			for _, way := range ways {
				s.p.kept = newSignIns()
				before := cams[0].State().Wrong + cams[1].State().Wrong
				for user, want := range map[string]int{"": x.results, testUser: x.signed} {
					js, _ := json.Marshal(map[string]any{"search": way, "range": s.at(8), "user": user, "password": map[bool]string{true: testPassword}[user != ""]})
					var says []string
					err := s.p.Discover(t.Context(), &pb.DiscoverRequest{ConfigJson: string(js), TimeoutMs: 10000}, func(d *pb.DiscoveredDevice) error {
						says = append(says, d.GetDescription()+" "+d.GetConfigJson()+" "+d.GetVia())
						noSecret(t, says[len(says)-1])
						return nil
					})
					if err != nil || len(says) != want {
						t.Errorf("%s, user %q: %d results, want %d: %v %v", way, user, len(says), want, err, strings.Join(says, "\n"))
					}
				}
				if n := cams[0].State().Wrong + cams[1].State().Wrong - before; n != x.wrong {
					t.Errorf("%s: %d refused sign-ins, want %d", way, n, x.wrong)
				}
			}
		})
	}
}

// Both ways with a wrong password cost one refused sign-in, and the way left untried is the next dial's.
func TestASearchTriesASignInOneWay(t *testing.T) {
	s := newStreet(t)
	c := s.stands(t, 3, standin.Options{SignIn: "token", ClockOff: 2 * time.Hour, TrueClock: true, User: testUser, Password: testPassword}, false)
	settings := map[string]any{"range": s.at(3), "user": testUser, "password": testPassword}
	if found, err := s.search(t.Context(), t, 5*time.Second, settings); err != nil || !strings.Contains(found[s.at(3)].GetDescription(), "refused") || c.State().Wrong != 1 {
		t.Fatalf("%v %v, %d wrong sign-ins", found, err, c.State().Wrong)
	}
	now := time.Now().Add(6 * time.Minute)
	s.p.kept.now = func() time.Time { return now }
	js, _ := json.Marshal(map[string]any{"host": s.at(3), "port": s.http, "user": testUser, "password": testPassword})
	k, err := s.p.Dial(t.Context(), string(js))
	if err != nil {
		t.Fatal(err)
	}
	_ = k.Close()
	if n := c.State().Wrong; n != 1 {
		t.Errorf("%d wrong sign-ins", n)
	}
}

// quiet is a network nobody answers on, or each address refuses.
func quiet(open func(string) bool, most *atomic.Int32) dialer {
	var now atomic.Int32
	return func(ctx context.Context, address string) (net.Conn, error) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		if open(address) {
			return dialTCP(ctx, address)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
}

func TestASearchThatIsNotFinishedSaysSo(t *testing.T) {
	s := newStreet(t)
	s.stands(t, 2, standin.Options{NoONVIF: true, Streams: twoStreams}, false)
	var most atomic.Int32
	s.p.dial = quiet(func(a string) bool { return strings.HasPrefix(a, s.at(2)+":") }, &most)
	limit := 1500 * time.Millisecond
	settings := map[string]any{"range": s.net + "0/24, 127.10.0.0/21"}

	began := time.Now()
	found, err := s.search(t.Context(), t, limit, settings)
	if took := time.Since(began); took > limit {
		t.Errorf("took %s of %s", took, limit)
	}
	d := found[s.at(2)]
	if err != nil || len(found) != 1 || !strings.HasPrefix(d.GetVia(), "range search, not finished: ") || d.GetViaValues()["all"] != "2300" || !strings.Contains(d.GetDescription(), "/live/main 2560") {
		t.Errorf("%v %v", found, err)
	}
	if most.Load() > dialsAtOnce || most.Load() < dialsAtOnce/2 {
		t.Errorf("%d connections at once", most.Load())
	}

	settings["range"] = "127.10.0.0/21"
	found, err = s.search(t.Context(), t, limit, settings)
	if key, v := drv.Explain(err); len(found) != 0 || key != problemCut || v["all"] != "2046" || v["done"] == "" {
		t.Errorf("%v %v (%s %v)", found, err, key, v)
	}
}

func TestASearchIsCancelled(t *testing.T) {
	s := newStreet(t)
	var most atomic.Int32
	s.p.dial = quiet(func(string) bool { return false }, &most)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)
	began := time.Now()
	found, err := s.search(ctx, t, time.Minute, map[string]any{"range": "127.10.0.0/21"})
	if !errors.Is(err, context.Canceled) || len(found) != 0 || time.Since(began) > 800*time.Millisecond {
		t.Errorf("%v %v after %s", found, err, time.Since(began))
	}
	// Also while a camera is looked at.
	c := s.stands(t, 2, standin.Options{NoONVIF: true, Streams: twoStreams, Delay: 50 * time.Millisecond}, false)
	s.p.dial = dialTCP
	ctx, cancel = context.WithCancel(t.Context())
	var once sync.Once
	go func() {
		for ctx.Err() == nil {
			if len(c.State().Asked) > 3 {
				once.Do(cancel)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if found, err = s.search(ctx, t, time.Minute, map[string]any{"range": s.at(2)}); !errors.Is(err, context.Canceled) || len(found) != 0 {
		t.Errorf("%v %v", found, err)
	}
}

func TestTheSettingsOfASearch(t *testing.T) {
	p := New()
	p.own = func() ([]netip.Prefix, error) { return nil, nil }
	p.probe = func(context.Context, [][]byte, func(reply)) error { return nil }
	p.dial = func(context.Context, string) (net.Conn, error) { t.Error("asked"); return nil, errors.New("no") }
	for js, want := range map[string]string{
		``: "", `{}`: "", `{"search":"","range":"","ports":null,"user":"","password":""}`: "", `{"search":"answer","range":"nonsense"}`: "",
		`{"search":"some"}`:                               "not a way to search",
		`{"search":"range"}`:                              "on no network of its own",
		`{"range":"10.0.0.0/16"}`:                         "65534 addresses, and one search asks at most 4096",
		`{"range":"0.0.0.0/0"}`:                           "at most 4096",
		`{"range":"10.0.0.0/21,10.1.0.0/21,10.2.0.0/28"}`: "4106 addresses",
		`{"range":"cameras"}`:                             "not a range of IPv4",
		`{"range":"10.0.0.0/33"}`:                         "not a range of IPv4",
		`{"range":"fe80::1"}`:                             "not a range of IPv4",
		`{"range":"10.0.0.9-10.0.0.1"}`:                   "ends before it begins",
		`{"range":"10.0.0.9-300"}`:                        "not a range of IPv4",
		`{"range":"10.0.0.1","ports":"80, x"}`:            `"x" is not a port`,
		`{"range":"10.0.0.1","ports":70000}`:              "is not a port",
		`{"range":"10.0.0.1","ports":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17]}`: "17 extra ports",
		`{"password":` + quotedJSON(testPassword) + `}`:                            "needs its user",
		`{"user":7,"password":` + quotedJSON(testPassword) + `}`:                   "are texts",
	} {
		err := p.Discover(t.Context(), &pb.DiscoverRequest{ConfigJson: js, TimeoutMs: 400}, func(*pb.DiscoveredDevice) error { return nil })
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", js, err, want)
		}
		if err != nil {
			noSecret(t, err.Error())
		}
	}
	if key, v := drv.Explain(func() error { _, err := p.hosts(searching{Range: "10.0.0.0/8"}); return err }()); key != problemRange || v["count"] != "16777214" || v["most"] != "4096" {
		t.Errorf("%s %v", key, v)
	}
	for text, want := range map[string]string{
		"192.168.1.0/24":                       "254 192.168.1.1 192.168.1.254",
		"192.168.1.77/30":                      "2 192.168.1.77 192.168.1.78",
		"192.168.1.8/31":                       "2 192.168.1.8 192.168.1.9",
		"192.168.1.64":                         "1 192.168.1.64 192.168.1.64",
		"192.168.1.10-12; 192.168.1.11–20":     "11 192.168.1.10 192.168.1.20",
		"192.168.1.250 - 192.168.2.5,10.0.0.1": "13 10.0.0.1 192.168.2.5",
		"10.0.0.0/20,10.0.0.0/24, 10.0.0.255":  "4094 10.0.0.1 10.0.15.254",
	} {
		spans, err := netprobe.ParseRanges(text)
		if err != nil {
			t.Error(err)
			continue
		}
		list, err := addresses(spans)
		if err != nil || fmt.Sprint(len(list), " ", list[0], " ", list[len(list)-1]) != want {
			t.Errorf("%q: %d %v, want %s", text, len(list), err, want)
		}
	}
}

func TestTheGatewaysOwnNetworks(t *testing.T) {
	for _, p := range must(ownNetworks())(t) {
		if p.Addr().IsLoopback() || !p.Addr().Is4() {
			t.Errorf("%s", p)
		}
	}
	list := must(around([]netip.Prefix{netip.MustParsePrefix("10.4.7.9/8"), netip.MustParsePrefix("192.168.4.1/22"), netip.MustParsePrefix("192.168.5.9/24")}))(t)
	if len(list) != 253+1022-2 || list[0].String() != "10.4.7.1" || list[len(list)-1].String() != "192.168.7.254" {
		t.Errorf("%d addresses, %s to %s", len(list), list[0], list[len(list)-1])
	}
}

func quotedJSON(s string) string { b, _ := json.Marshal(s); return string(b) }

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
