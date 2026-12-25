// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
)

// watcher plays a stream and puts its pictures together again.
type watcher struct {
	*rtspLine
	u    *url.URL
	sign func(method string, u *url.URL) string
	vp8  bool

	seq   uint16
	began bool
}

func (w *watcher) says(t *testing.T, method string, u *url.URL, header string, want int) *rtspAnswer {
	t.Helper()
	a, err := w.ask(method, u, header+w.sign(method, u))
	if err != nil || a.status != want {
		t.Fatalf("%s: %+v %v, want %d", method, a, err, want)
	}
	return a
}

func plays(t *testing.T, address string) *watcher {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	l, err := Config{TimeoutMs: 2000}.openRTSP(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	l.r.Reset(l.Conn) // a film is longer than a description
	t.Cleanup(func() { _ = l.Close() })
	w := &watcher{rtspLine: l, u: u, sign: func(string, *url.URL) string { return "" }}
	a := w.says(t, "DESCRIBE", u, "", 401)
	d, _ := challengeOf(a.header.Values("WWW-Authenticate"))
	w.sign = func(method string, u *url.URL) string {
		return "Authorization: " + d.answer(testUser, testPassword, method, u.String()) + "\r\n"
	}
	a = w.says(t, "DESCRIBE", u, "", 200)
	w.vp8 = strings.Contains(a.body, "VP8")
	track := *u
	track.Path += "/trackID=0"
	w.says(t, "SETUP", &track, "Transport: RTP/AVP;unicast;client_port=5000-5001\r\n", 461)
	w.says(t, "SETUP", &track, "Transport: RTP/AVP/TCP;unicast;interleaved=2-3\r\n", 200)
	w.says(t, "PLAY", u, "", 200)
	return w
}

// picture is the next one: its units, whether it is a key one, and its time.
func (w *watcher) picture(t *testing.T) (units [][]byte, key bool, stamp uint32) {
	t.Helper()
	for {
		var h [16]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			t.Fatal(err)
		}
		body := make([]byte, binary.BigEndian.Uint16(h[2:])-12)
		if _, err := io.ReadFull(w.r, body); err != nil {
			t.Fatal(err)
		}
		seq := binary.BigEndian.Uint16(h[6:])
		if h[0] != '$' || h[1] != 2 || h[4] != 0x80 || h[5]&127 != 96 || w.began && seq != w.seq+1 {
			t.Fatalf("packet %x after number %d", h, w.seq)
		}
		w.seq, w.began = seq, true
		if s := binary.BigEndian.Uint32(h[8:]); units == nil {
			stamp = s
		} else if s != stamp {
			t.Fatal("two times in one picture")
		}
		switch {
		case w.vp8:
			if (body[0] == 0x10) != (units == nil) {
				t.Fatalf("descriptor %x", body[0])
			}
			if units == nil {
				units = [][]byte{nil}
				key = body[1]&1 == 0
			}
			units[0] = append(units[0], body[1:]...)
		case body[0]&31 == 28: // a part of a unit
			if body[1]&0x80 != 0 {
				units = append(units, []byte{body[0]&0x60 | body[1]&31})
			}
			units[len(units)-1] = append(units[len(units)-1], body[2:]...)
		default:
			units = append(units, body)
		}
		if h[5]&0x80 != 0 {
			for _, u := range units {
				key = key || !w.vp8 && u[0]&31 == 5
			}
			return units, key, stamp
		}
	}
}

func filmed(t *testing.T, name string, fps float64) (*standin.Film, []byte) {
	t.Helper()
	raw, err := os.ReadFile("standin/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	f, err := standin.ParseFilm(raw, fps)
	if err != nil {
		t.Fatal(err)
	}
	return f, raw
}

func TestTheStandinPlaysItsFilms(t *testing.T) {
	for name, x := range map[string]struct {
		main, small string
		fps         float64 // of the H.264 one: fast, so that the loop comes round
	}{"h264, vp8": {"main.h264", "small.ivf", 60}, "vp8, h264": {"main.ivf", "small.h264", 15}} {
		t.Run(name, func(t *testing.T) {
			said := make(chan string, 100)
			big, bigRaw := filmed(t, x.main, x.fps)
			little, _ := filmed(t, x.small, x.fps)
			if big.Width != 1280 || big.Height != 720 || little.Width != 320 || little.Height != 180 {
				t.Fatalf("%dx%d and %dx%d", big.Width, big.Height, little.Width, little.Height)
			}
			r := newRig(t, standin.Options{Say: func(s string) { said <- s }, Streams: []standin.Stream{{Path: "/main", Film: big}, {Path: "/small", Film: little}}})
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			go func() { _ = r.ServeRTSP(l, false) }()
			playing := func(main, small int) func() bool {
				return func() bool { p := r.State().Playing; return p["/main"] == main && p["/small"] == small }
			}

			one := plays(t, "rtsp://"+l.Addr().String()+"/main")
			time.Sleep(300 * time.Millisecond) // another comes in the middle
			two := plays(t, "rtsp://"+l.Addr().String()+"/main")
			three := plays(t, "rtsp://"+l.Addr().String()+"/small")
			eventually(t, "three play", playing(2, 1))
			for _, w := range []*watcher{two, three, one} {
				var last uint32
				film := bigRaw
				if w == three {
					film = nil
				}
				began, n := time.Now(), 0
				for n < 70 { // the films have 60 pictures
					units, key, stamp := w.picture(t)
					if n == 0 && !key {
						t.Error("a viewer begins at a picture that is no key one")
					}
					if step := stamp - last; n > 0 && (step < 1000 || step > 9000) {
						t.Fatalf("picture %d comes %d later", n, step)
					}
					last = stamp
					for _, u := range units {
						if film != nil && !bytes.Contains(film, u) {
							t.Fatalf("picture %d is not as it is in the film", n)
						}
					}
					if n++; w == three && n == 5 && x.fps == 60 {
						break // the slow one was seen from its key picture on
					}
				}
				t.Logf("%s: %d pictures in %s", w.u.Path, n, time.Since(began).Round(time.Millisecond))
			}
			// One says that it ends, one hangs up.
			if _, err := fmt.Fprintf(two, "TEARDOWN %s RTSP/1.0\r\nCSeq: 99\r\n%s\r\n", two.u, two.sign("TEARDOWN", two.u)); err != nil {
				t.Fatal(err)
			}
			eventually(t, "one went", playing(1, 1))
			_ = one.Close()
			_ = three.Close()
			eventually(t, "all went", playing(0, 0))
			if s := r.State(); s.Plays != 3 || s.Wrong != 0 {
				t.Errorf("%d plays, %d wrong sign-ins", s.Plays, s.Wrong)
			}
			if first := <-said; !strings.Contains(first, " plays /main (1 now)") || len(said) != 5 {
				t.Errorf("%q, then %d lines", first, len(said))
			}

			// The driver sees the same streams, and plays none.
			c := r.dial(t)
			if p := browse(t, c, "stream")["stream/main"]; !strings.Contains(p.GetDescription(), "1280 x 720") {
				t.Errorf("main %v", p)
			}
			by := &signer{user: testUser, password: testPassword, kept: newSignIns(), stop: told}
			list, _, how := lookForStreams(t.Context(), Config{TimeoutMs: 1500}, l.Addr().String(), by)
			if want := map[bool]string{true: "/main 1280 x 720 H.264", false: "/main 1280 x 720 VP8"}[strings.HasSuffix(x.main, "h264")]; how != told || len(list) != 1 || list[0].text() != want {
				t.Errorf("%v %v", list, how)
			}
			if r.State().Plays != 3 {
				t.Error("the driver played a stream")
			}
		})
	}
}

func TestAFilmThatIsNone(t *testing.T) {
	_, ivf := filmed(t, "small.ivf", 0)
	_, h264 := filmed(t, "small.h264", 15)
	for name, raw := range map[string][]byte{"nothing": nil, "text": []byte("hello"), "a cut head": ivf[:20], "a cut film": ivf[:len(ivf)-3], "no pictures": ivf[:32],
		"another codec": append([]byte("DKIF\x00\x00\x20\x00VP90"), ivf[12:]...), "no parameter sets": h264[bytes.LastIndex(h264, []byte{0, 0, 1, 0x65}):]} {
		if _, err := standin.ParseFilm(raw, 15); err == nil {
			t.Errorf("%s is a film", name)
		}
	}
	if _, err := standin.ParseFilm(h264, 0); err == nil {
		t.Error("no rate")
	}
}
