// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package standin

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net"
	"net/textproto"
	"strings"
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
		if ask := c.rtspRefuses(head.Get("Authorization"), method, uri, basic); ask != "" {
			say("401 Unauthorized", "WWW-Authenticate: "+ask+"\r\n", "")
			continue
		}
		switch {
		case method != "DESCRIBE":
			say("405 Method Not Allowed", "", "")
		case strings.HasSuffix(uri, "/main"), strings.HasSuffix(uri, "/small"):
			say("200 OK", "Content-Type: application/sdp\r\n", "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=stand-in\r\nt=0 0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\n")
		default:
			say("404 Not Found", "", "")
		}
	}
}

// rtspRefuses is the challenge that answers a missing or wrong sign-in; "" for a right one.
func (c *Camera) rtspRefuses(given, method, uri string, basic bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opt.User == "" {
		return ""
	}
	if basic {
		if given == "Basic "+base64.StdEncoding.EncodeToString([]byte(c.opt.User+":"+c.opt.Password)) {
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
