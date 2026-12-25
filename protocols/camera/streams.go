// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// commonPaths are where cameras without ONVIF have their streams: the main picture first, its small one marked. RTSP
// has no way to ask for a list, so each is asked for its description. A form is here once, for the first camera input.
var commonPaths = []struct {
	path  string
	small bool
}{
	// The server's only stream, or its first
	{"/", false},
	// Named by what they are
	{"/live", false},
	{"/live/main", false}, {"/live/sub", true},
	{"/main", false}, {"/sub", true},
	{"/live.sdp", false},
	{"/video", false},
	// Streams numbered from 0 or from 1
	{"/stream0", false}, {"/stream1", false}, {"/stream2", true},
	{"/live/0", false}, {"/live/1", true},
	{"/live0.264", false}, {"/live1.264", true},
	{"/video1", false}, {"/video2", true},
	{"/media/video1", false}, {"/media/video2", true},
	{"/profile1", false}, {"/profile2", true},
	{"/profile1/media.smp", false}, {"/profile2/media.smp", true},
	{"/onvif1", false}, {"/onvif2", true},
	// The camera input and the stream in one number: input 1, stream 1 and 2
	{"/11", false}, {"/12", true},
	{"/Streaming/Channels/101", false}, {"/Streaming/Channels/102", true},
	// The input and the stream apart
	{"/cam/realmonitor?channel=1&subtype=0", false}, {"/cam/realmonitor?channel=1&subtype=1", true},
	{"/ch0_0.h264", false}, {"/ch0_1.h264", true},
	{"/live/ch00_0", false}, {"/live/ch00_1", true},
	{"/av0_0", false}, {"/av0_1", true},
	{"/0/av0", false}, {"/0/av1", true},
	{"/unicast/c1/s0/live", false}, {"/unicast/c1/s1/live", true},
	// Named by the codec
	{"/h264", false}, {"/h265", false},
	{"/1/h264major", false}, {"/1/h264minor", true},
	{"/h264Preview_01_main", false}, {"/h264Preview_01_sub", true},
	{"/MediaInput/h264", false},
	{"/img/media.sav", false},
}

const (
	askWait    = 1500 * time.Millisecond // one question to a camera found
	maxStreams = 16                      // told of one camera
)

// outcome is how far a camera told of its streams.
type outcome int

const (
	notAsked   outcome = iota
	told               // its streams are known
	wantsUser          // it asks for a sign-in, and none was given
	refusedUse         // it refused the one given
	heldBack           // it refused that one before, and it is not sent again yet
	readable           // it asks for the password in readable form
	timeUp             // the search ended before
	noneFound          // it has no picture at the common paths
	unread             // it did not say
	untrusted          // its certificate is not one the gateway trusts, and nothing more was sent
	spared             // another camera at its address refused the sign-in, and it was not sent to this one
)

// stream is one stream of a camera a search found.
type stream struct {
	shown
	name  string // its path, or the name of its profile
	url   string
	small bool // by its path a camera's small picture
}

func (s stream) text() string { return strings.TrimSpace(s.name + " " + s.shown.text()) }

// order puts the main picture first, the small one next: the largest and the smallest where sizes are told, else as
// their paths say. A stream of single pictures (JPEG) comes after film. `small` says that the second is the small one.
func order(list []stream) (out []stream, small bool) {
	if len(list) == 0 {
		return nil, false
	}
	still := func(s stream) bool { return s.video == "JPEG" }
	main := 0
	for i, s := range list {
		m := list[main]
		switch {
		case still(s) != still(m):
			if still(m) {
				main = i
			}
		case s.area() != m.area():
			if s.area() > m.area() {
				main = i
			}
		case m.small && !s.small:
			main = i
		}
	}
	second := -1
	for i, s := range list {
		if i == main || still(s) && !still(list[main]) {
			continue
		}
		if s.area() > 0 && list[main].area() > 0 {
			if s.area() < list[main].area() && (second < 0 || list[second].area() == 0 || s.area() < list[second].area()) {
				second = i
			}
		} else if s.small && second < 0 {
			second = i
		}
	}
	out = append(out, list[main])
	if second >= 0 {
		out = append(out, list[second])
	}
	for i, s := range list {
		if i != main && i != second {
			out = append(out, s)
		}
	}
	return out, second >= 0
}

// signer holds the one sign-in of a search towards one camera. After the first refusal it is not sent again.
type signer struct {
	user, password string
	alone          bool // one address is searched: the password may be sent in readable form, as the person means this camera
	kept           *signIns
	stop           outcome // why it is not sent; `told` while it may be
	proven         bool
}

// teller asks one camera's stream server, over one connection while the server keeps it.
type teller struct {
	cfg  Config
	host string // host:port
	line *rtspLine
	end  func() bool
}

func (t *teller) close() {
	if t.line != nil {
		t.end()
		_ = t.line.Close()
		t.line = nil
	}
}

// describe asks for a stream's description. A connection the server closed since is made again, but a request with a
// sign-in is sent once.
func (t *teller) describe(ctx context.Context, path, signed string) (*rtspAnswer, *url.URL, error) {
	u, err := url.Parse("rtsp://" + t.host + path)
	if err != nil {
		return nil, nil, err
	}
	for {
		old := t.line != nil
		if !old {
			octx, cancel := context.WithTimeout(ctx, askWait)
			t.line, err = t.cfg.openRTSP(octx, u)
			cancel()
			if err != nil {
				t.line = nil
				return nil, u, err
			}
			line := t.line
			t.end = context.AfterFunc(ctx, func() { _ = line.Close() })
		}
		_ = t.line.SetDeadline(time.Now().Add(askWait))
		a, err := t.line.ask("DESCRIBE", u, "Accept: application/sdp\r\n"+signed)
		if err != nil {
			t.close()
			if old && signed == "" && ctx.Err() == nil {
				continue
			}
			return nil, u, err
		}
		if strings.EqualFold(a.header.Get("Connection"), "close") {
			t.close()
		}
		return a, u, nil
	}
}

// get is describe with the sign-in where the camera asks for one.
func (t *teller) get(ctx context.Context, path string, by *signer) (*rtspAnswer, error) {
	a, u, err := t.describe(ctx, path, "")
	for again := false; err == nil && a.status == 401 && by.stop == told; again = true {
		d, basic := challengeOf(a.header.Values("WWW-Authenticate"))
		key := by.kept.key(t.host, by.user, by.password)
		if !by.proven {
			if _, left := by.kept.held(key); left > 0 {
				by.stop = heldBack
				return a, nil
			}
		}
		sign := ""
		switch {
		case d != nil:
			sign = d.answer(by.user, by.password, "DESCRIBE", u.String())
		case basic && !by.alone:
			by.stop = readable
			return a, nil
		case basic:
			sign = "Basic " + base64.StdEncoding.EncodeToString([]byte(by.user+":"+by.password))
		default:
			by.stop = wantsUser
			return a, nil
		}
		if a, u, err = t.describe(ctx, path, "Authorization: "+sign+"\r\n"); err != nil {
			return nil, err
		}
		if a.status == 401 || a.status == 403 && !by.proven {
			if d, _ := challengeOf(a.header.Values("WWW-Authenticate")); a.status == 401 && !again && d != nil && d.stale {
				continue // the nonce was too old, the sign-in not judged
			}
			by.stop = refusedUse
			if by.proven {
				return a, nil // this path is not for this user
			}
			by.kept.refuse(key, problem(problemSignIn, t.host, "the camera at "+t.host+" refused the user or the password: check both"), false)
			return a, nil
		}
		if !by.proven {
			by.proven = true
			by.kept.accept(key, way{})
		}
		return a, nil
	}
	return a, err
}

// lookForStreams asks a stream server for the common paths. `asks` are the paths that are there and ask for a sign-in.
func lookForStreams(ctx context.Context, cfg Config, host string, by *signer) (list []stream, asks []string, how outcome) {
	t := &teller{cfg: cfg, host: host}
	defer t.close()
	// A path no camera has tells a server that asks for a sign-in, or has a picture, whatever the path.
	odd, err := t.get(ctx, "/none-"+hex.EncodeToString(random(6)), by)
	ended := func() outcome {
		if ctx.Err() != nil {
			return timeUp
		}
		return unread
	}
	switch {
	case err != nil:
		return nil, nil, ended()
	case odd.status == 401 && by.stop != told:
		return nil, nil, by.stop
	}
	var always shown
	if odd.status == 200 {
		always = pictureOf(odd.body)
	}
	hidden := maskOf(by.user, by.password, "")
	failed := 0
	for _, c := range commonPaths {
		a, err := t.get(ctx, c.path, by)
		if err != nil {
			if failed++; ctx.Err() != nil || failed == 3 {
				if len(list) == 0 && len(asks) == 0 {
					return nil, nil, ended()
				}
				break
			}
			continue
		}
		failed = 0
		switch a.status {
		case 401, 403:
			if by.stop != told && len(asks) < maxStreams {
				asks = append(asks, c.path)
			}
		case 200:
			p := pictureOf(a.body)
			if p.video == "" || always.video != "" && p == always && c.path != "/" {
				continue // no picture, or the one every path has
			}
			p.video, p.sound = hidden.hide(p.video), hidden.hide(p.sound)
			if len(list) < maxStreams {
				list = append(list, stream{shown: p, name: c.path, url: "rtsp://" + host + c.path, small: c.small})
			}
		}
	}
	switch {
	case len(list) > 0:
		return list, asks, told
	case len(asks) > 0:
		return nil, asks, by.stop
	}
	return nil, nil, noneFound
}

// lookByONVIF signs in to a camera found, once, and reads what it is and its streams.
func (f *found) lookByONVIF(ctx context.Context, user, password string, kept *signIns) {
	cfg := Config{Mode: modeONVIF, Host: f.host, Port: f.port, HTTPS: f.https, Path: firstOf(f.path, devicePath), User: user, Password: password, TimeoutMs: 2000}
	c, err := newClient(cfg, "")
	if err != nil {
		f.how = unread
		return
	}
	defer c.close()
	c.single = true
	f.how = func() outcome {
		if err := c.clock(ctx); err != nil && !answered(err) {
			if key, _ := drv.Explain(err); key == "certificate" {
				return untrusted
			}
			return unread
		}
		info, err := c.signIn(ctx, kept)
		switch key, _ := drv.Explain(err); {
		case err == nil:
		case key == problemNeedsUser:
			return wantsUser
		case key == problemSignIn, key == problemClock, key == problemLocked:
			return refusedUse
		case key == problemWaiting:
			return heldBack
		default:
			return unread
		}
		f.maker, f.model, f.serial = firstOf(info.maker, f.maker), firstOf(info.model, f.model), info.serial
		at, err := c.services(ctx)
		if err != nil {
			return unread
		}
		list, _, err := c.profiles(ctx, at)
		if c.gate.shut() != nil {
			return refusedUse
		}
		var no *refusal
		if user == "" && errors.As(err, &no) {
			return wantsUser
		}
		if err != nil || len(list) == 0 {
			return unread
		}
		main, _ := choose(list, "", false, nil)
		small, _ := choose(list, "", true, main)
		rank := func(p *profile) int {
			switch p.token {
			case main.token:
				return 0
			case small.token:
				return 1
			}
			return 2
		}
		slices.SortStableFunc(list, func(a, b profile) int { return rank(&a) - rank(&b) })
		for _, p := range list[:min(len(list), maxStreams)] {
			f.streams = append(f.streams, stream{name: c.clean(firstOf(p.name, p.token)),
				shown: shown{video: c.clean(codecName(p.encoding)), sound: c.clean(codecName(p.sound)), width: p.width, height: p.height}})
		}
		f.user = user
		return told
	}()
	if f.how == unread && ctx.Err() != nil {
		f.how = timeUp
	}
}

// lookByRTSP finds a camera's streams on the ports its stream server answers on, the first that has some.
func (f *found) lookByRTSP(ctx context.Context, ports []int, by *signer) {
	f.how = noneFound
	for i, port := range ports {
		host := net.JoinHostPort(f.host, strconv.Itoa(port))
		list, asks, how := lookForStreams(ctx, Config{TimeoutMs: int(askWait / time.Millisecond)}, host, by)
		if i > 0 && how != told && (f.how != noneFound && f.how != unread) {
			continue
		}
		f.port, f.how, f.asks = port, how, asks
		f.streams, f.pair = order(list)
		if how == told {
			break
		}
	}
	if by.proven {
		f.user = by.user
	}
}
