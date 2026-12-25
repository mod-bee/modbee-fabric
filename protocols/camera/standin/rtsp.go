// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package standin

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// track is the one track of a stream.
const track = "trackID=0"

// ServeRTSP is the camera's stream server on a listener, with the camera's sign-in, for its streams (/main and /small
// unless set). One with a film is played over the same connection; the others have no video. `basic` asks for Basic in
// place of Digest. It returns when the listener is closed.
func (c *Camera) ServeRTSP(l net.Listener, basic bool) error {
	for {
		n, err := l.Accept()
		if err != nil {
			return err
		}
		go c.rtsp(n, basic)
	}
}

// viewer is one RTSP connection. Answers and video share it.
type viewer struct {
	net.Conn
	mu       sync.Mutex
	channel  byte
	session  string
	watching *Stream // set up; nil: none
	voice    int     // the channel its sound to the loudspeaker comes on; -1: none
	heard    int     // the bytes of it, and the loudest of them
	loudest  int
	stop     chan struct{} // ends the play; nil: none
	ended    chan struct{}
}

func (v *viewer) send(b []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	_ = v.SetWriteDeadline(time.Now().Add(5 * time.Second)) // one that takes nothing is gone
	_, err := v.Write(b)
	return err
}

func (v *viewer) end() {
	if v.stop != nil {
		close(v.stop)
		<-v.ended
		v.stop = nil
	}
}

func (c *Camera) rtsp(n net.Conn, basic bool) {
	v := &viewer{Conn: n, voice: -1}
	defer v.end()
	defer c.heard(v)
	defer func() { _ = n.Close() }()
	in := bufio.NewReader(n)
	r := textproto.NewReader(in)
	for {
		first, err := in.Peek(1)
		if err != nil {
			return
		}
		if first[0] == '$' { // the viewer's own reports
			var h [4]byte
			if _, err := io.ReadFull(in, h[:]); err != nil {
				return
			}
			packet := make([]byte, int(h[2])<<8|int(h[3]))
			if _, err := io.ReadFull(in, packet); err != nil {
				return
			}
			if int(h[1]) == v.voice && len(packet) > 12 {
				v.hear(packet[12:])
			}
			continue
		}
		line, err := r.ReadLine()
		if err != nil {
			return
		}
		if line == "" {
			continue
		}
		head, err := r.ReadMIMEHeader()
		if err != nil {
			return
		}
		if size, _ := strconv.Atoi(head.Get("Content-Length")); size > 0 {
			if _, err := in.Discard(size); err != nil {
				return
			}
		}
		time.Sleep(c.options().Delay)
		method, rest, _ := strings.Cut(line, " ")
		uri, _, _ := strings.Cut(rest, " ")
		say := func(status, header, body string) {
			if body != "" {
				header += fmt.Sprintf("Content-Length: %d\r\n", len(body))
			}
			if v.session != "" {
				header += "Session: " + v.session + ";timeout=60\r\n"
			}
			_ = v.send(fmt.Appendf(nil, "RTSP/1.0 %s\r\nCSeq: %s\r\n%s\r\n%s", status, head.Get("Cseq"), header, body))
		}
		if method == "OPTIONS" {
			say("200 OK", "Public: OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN, GET_PARAMETER\r\n", "")
			continue
		}
		stream, there := c.stream(uri, method == "DESCRIBE")
		if o := c.options(); !there && o.TellsPaths {
			say("404 Not Found", "", "")
			continue
		} else if !stream.Open {
			if ask := c.rtspRefuses(head.Get("Authorization"), method, uri, basic); ask != "" {
				say("401 Unauthorized", "WWW-Authenticate: "+ask+"\r\n", "")
				continue
			}
		}
		switch {
		case !there:
			say("404 Not Found", "", "")
		case method == "DESCRIBE":
			say("200 OK", "Content-Type: application/sdp\r\nContent-Base: "+strings.TrimSuffix(uri, "/")+"/\r\n", stream.sdp()+c.speaker(head.Get("Require")))
		case stream.Film == nil:
			say("405 Method Not Allowed", "", "")
		case method == "SETUP":
			channel, ok := interleaved(head.Get("Transport"))
			switch {
			case !ok:
				say("461 Unsupported Transport", "", "") // UDP: the viewer asks again for the connection itself
			case v.stop != nil:
				say("455 Method Not Valid in This State", "", "")
			default:
				if v.session == "" {
					v.session = rand.Text()[:16]
				}
				if strings.HasSuffix(uri, "/"+speakerTrack) {
					v.voice = int(channel)
				} else {
					v.watching, v.channel = &stream, channel
				}
				say("200 OK", fmt.Sprintf("Transport: RTP/AVP/TCP;unicast;interleaved=%d-%d\r\n", channel, channel+1), "")
			}
		case method == "PLAY":
			if v.watching == nil {
				say("455 Method Not Valid in This State", "", "")
				continue
			}
			say("200 OK", "Range: npt=now-\r\n", "")
			if v.stop == nil {
				v.stop, v.ended = make(chan struct{}), make(chan struct{})
				go c.play(v, *v.watching)
			}
		case method == "GET_PARAMETER", method == "SET_PARAMETER":
			say("200 OK", "", "")
		case method == "TEARDOWN":
			v.end()
			say("200 OK", "", "")
			v.watching, v.session = nil, ""
		default:
			say("405 Method Not Allowed", "", "")
		}
	}
}

// interleaved is the channel of the RTSP connection a viewer wants its video on, among the ways it offers.
func interleaved(transport string) (byte, bool) {
	for _, way := range strings.Split(transport, ",") {
		if !strings.Contains(strings.ToUpper(way), "RTP/AVP/TCP") {
			continue
		}
		_, v, _ := strings.Cut(way, "interleaved=")
		first, _, _ := strings.Cut(v, "-")
		first, _, _ = strings.Cut(first, ";")
		n, err := strconv.ParseUint(strings.TrimSpace(first), 10, 7)
		return byte(n), err == nil || v == ""
	}
	return 0, false
}

// play sends a stream's film until the viewer stops or goes. The camera shows it from its start on, in a loop: a viewer
// begins at the key picture shown last.
func (c *Camera) play(v *viewer, s Stream) {
	defer close(v.ended)
	began := time.Now()
	c.watched(s.Path, 1, fmt.Sprintf("%s plays %s", v.RemoteAddr(), s.Path))
	defer func() {
		c.watched(s.Path, -1, fmt.Sprintf("%s ends %s after %s", v.RemoteAddr(), s.Path, time.Since(began).Round(100*time.Millisecond)))
	}()
	f := s.Film
	var seed [10]byte
	_, _ = rand.Read(seed[:])
	seq, base, source := binary.BigEndian.Uint16(seed[:]), binary.BigEndian.Uint32(seed[2:]), seed[6:10]
	loop, i := f.keyAt(began.Sub(c.born))
	from := time.Duration(loop)*f.length + f.pictures[i].at
	late := began.Sub(c.born) - from // it is behind by this much from the first picture on
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		at := time.Duration(loop)*f.length + f.pictures[i].at
		timer.Reset(time.Until(c.born.Add(at + late)))
		select {
		case <-v.stop:
			return
		case <-timer.C:
		}
		stamp := base + uint32((at-from).Microseconds()*videoClock/1e6) // #nosec G115 -- it wraps, as RTP has it
		parts := f.payloads(f.pictures[i])
		var out []byte
		for k, p := range parts {
			kind := byte(96)
			if k == len(parts)-1 {
				kind |= 0x80 // the picture is whole
			}
			out = append(out, '$', v.channel)
			out = binary.BigEndian.AppendUint16(out, uint16(12+len(p))) // #nosec G115 -- payloadSize at most
			out = append(out, 0x80, kind)
			out = binary.BigEndian.AppendUint16(out, seq)
			out = binary.BigEndian.AppendUint32(out, stamp)
			out = append(out, source...)
			out = append(out, p...)
			seq++
		}
		if v.send(out) != nil {
			_ = v.Close()
			return
		}
		if i++; i == len(f.pictures) {
			loop, i = loop+1, 0
		}
	}
}

// watched counts a viewer that came or went and says so.
// speakerTrack names the loudspeaker in a stream's description.
const speakerTrack = "speaker"

// speaker is the loudspeaker's part of a stream's description, told to who asks for the way back.
func (c *Camera) speaker(require string) string {
	if !c.options().Speaker || !strings.Contains(require, "backchannel") {
		return ""
	}
	return "m=audio 0 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\na=sendonly\r\na=control:" + speakerTrack + "\r\n"
}

// hear counts the sound (A-law) and keeps how loud it was: 0 to 127, by the steps of the code.
func (v *viewer) hear(sound []byte) {
	v.heard += len(sound)
	for _, b := range sound {
		v.loudest = max(v.loudest, int((b^0x55)&0x7f))
	}
}

func (c *Camera) heard(v *viewer) {
	if v.heard > 0 {
		c.tell(fmt.Sprintf("heard %.1f s, loudest %d", float64(v.heard)/8000, v.loudest))
	}
}

// tell says what the camera did; the caller may hold its lock.
func (c *Camera) tell(what string) {
	if c.opt.Say != nil {
		c.opt.Say(what)
	}
}

func (c *Camera) watched(path string, by int, what string) {
	c.mu.Lock()
	c.playing[path] += by
	if by > 0 {
		c.plays++
	}
	now, say := c.playing[path], c.opt.Say
	c.mu.Unlock()
	if say != nil {
		say(fmt.Sprintf("%s (%d now)", what, now))
	}
}

// stream is what is at an address of the stream server, or at its track's; `described` counts the question.
func (c *Camera) stream(uri string, described bool) (Stream, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := "/"
	uri = strings.TrimSuffix(strings.TrimSuffix(uri, "/"+track), "/"+speakerTrack)
	if u, err := url.Parse(uri); err == nil {
		path = u.RequestURI()
	}
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	if described {
		c.asked[path]++
	}
	list := c.opt.Streams
	if len(list) == 0 {
		list = []Stream{{Path: "/main"}, {Path: "/small"}}
	}
	for _, s := range list {
		if s.Path == path {
			return s, true
		}
	}
	if c.opt.AnyPath {
		return list[0], true
	}
	return Stream{}, false
}

// rtspRefuses is the challenge that answers a missing or wrong sign-in; "" for a right one.
func (c *Camera) rtspRefuses(given, method, uri string, basic bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opt.User == "" {
		return ""
	}
	if c.opt.LockAfter > 0 && c.wrong >= c.opt.LockAfter {
		c.locked = true
	}
	if basic {
		if !c.locked && given == "Basic "+base64.StdEncoding.EncodeToString([]byte(c.opt.User+":"+c.opt.Password)) {
			c.signedIn++
			return ""
		}
		if given != "" {
			c.wrong++
		}
		return `Basic realm="stand-in"`
	}
	ok, stale := c.digestOK(given, method, uri)
	if ok {
		c.signedIn++
		return ""
	}
	return c.challenge(stale)
}
