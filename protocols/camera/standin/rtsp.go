// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package standin

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// ServeRTSP answers OPTIONS and DESCRIBE on a listener, with the camera's sign-in, for /main and /small; there is no
// video behind them. `basic` asks for Basic in place of Digest. It returns when the listener is closed.
func (c *Camera) ServeRTSP(l net.Listener, basic bool) error {
	for {
		n, err := l.Accept()
		if err != nil {
			return err
		}
		go c.rtsp(n, basic)
	}
}

func (c *Camera) rtsp(n net.Conn, basic bool) {
	defer func() { _ = n.Close() }()
	r := textproto.NewReader(bufio.NewReader(n))
	for {
		line, err := r.ReadLine()
		if err != nil {
			return
		}
		head, err := r.ReadMIMEHeader()
		if err != nil {
			return
		}
		time.Sleep(c.options().Delay)
		method, rest, _ := strings.Cut(line, " ")
		uri, _, _ := strings.Cut(rest, " ")
		say := func(status, header, body string) {
			if body != "" {
				header += fmt.Sprintf("Content-Length: %d\r\n", len(body))
			}
			_, _ = fmt.Fprintf(n, "RTSP/1.0 %s\r\nCSeq: %s\r\n%s\r\n%s", status, head.Get("Cseq"), header, body)
		}
		if method == "OPTIONS" {
			say("200 OK", "Public: OPTIONS, DESCRIBE\r\n", "")
			continue
		}
		stream, there := c.stream(uri)
		if o := c.options(); !there && o.TellsPaths {
			say("404 Not Found", "", "")
			continue
		} else if stream.Open {
			say("200 OK", "Content-Type: application/sdp\r\n", stream.sdp())
			continue
		}
		if ask := c.rtspRefuses(head.Get("Authorization"), method, uri, basic); ask != "" {
			say("401 Unauthorized", "WWW-Authenticate: "+ask+"\r\n", "")
			continue
		}
		switch {
		case method != "DESCRIBE":
			say("405 Method Not Allowed", "", "")
		case there:
			say("200 OK", "Content-Type: application/sdp\r\n", stream.sdp())
		default:
			say("404 Not Found", "", "")
		}
	}
}

// stream is what is at an address of the stream server.
func (c *Camera) stream(uri string) (Stream, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := "/"
	if u, err := url.Parse(uri); err == nil {
		path = u.RequestURI()
	}
	c.asked[path]++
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
