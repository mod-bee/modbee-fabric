// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// maxDescription is the longest stream description read (an SDP of some lines).
const maxDescription = 256 << 10

// rtspAnswer is an RTSP response.
type rtspAnswer struct {
	body   string
	status int
	reason string
	header textproto.MIMEHeader
}

// rtspLine is one RTSP connection (RFC 2326).
type rtspLine struct {
	net.Conn
	r   *bufio.Reader
	seq int
}

// openRTSP connects to a stream's address.
func (c Config) openRTSP(ctx context.Context, u *url.URL) (*rtspLine, error) {
	port := u.Port()
	if port == "" {
		port = "554"
		if u.Scheme == "rtsps" {
			port = "322"
		}
	}
	at := net.JoinHostPort(u.Hostname(), port)
	n, err := (&net.Dialer{}).DialContext(ctx, "tcp", at)
	if err != nil {
		if key, _ := drv.Explain(err); key == "refused" {
			return nil, fmt.Errorf("nothing listens at %s: check the stream's address and port, and that RTSP is switched on in the camera: %w", at, err)
		}
		return nil, reach(at, c.timeout(), err)
	}
	if u.Scheme == "rtsps" {
		conf, err := c.tls(u.Hostname())
		if err == nil {
			t := tls.Client(n, conf)
			err = t.HandshakeContext(ctx)
			n = t
		}
		if err != nil {
			_ = n.Close()
			return nil, reach(at, c.timeout(), err)
		}
	}
	if d, ok := ctx.Deadline(); ok {
		_ = n.SetDeadline(d)
	}
	return &rtspLine{Conn: n, r: bufio.NewReaderSize(io.LimitReader(n, maxDescription+64<<10), 4096)}, nil
}

func (l *rtspLine) ask(method string, u *url.URL, header string) (*rtspAnswer, error) {
	l.seq++
	if _, err := fmt.Fprintf(l, "%s %s RTSP/1.0\r\nCSeq: %d\r\nUser-Agent: ModBee\r\n%s\r\n", method, u.String(), l.seq, header); err != nil {
		return nil, err
	}
	t := textproto.NewReader(l.r)
	first, err := t.ReadLine()
	if err != nil {
		return nil, err
	}
	version, rest, _ := strings.Cut(first, " ")
	code, reason, _ := strings.Cut(rest, " ")
	status, err := strconv.Atoi(code)
	if !strings.HasPrefix(version, "RTSP/") || err != nil {
		return nil, errNotRTSP
	}
	a := &rtspAnswer{status: status, reason: tidy(reason)}
	if a.header, err = t.ReadMIMEHeader(); err != nil {
		return nil, err
	}
	size, _ := strconv.Atoi(strings.TrimSpace(a.header.Get("Content-Length")))
	if size < 0 || size > maxDescription {
		return nil, errors.New("the stream's description is longer than one is")
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(l.r, body); err != nil {
		return nil, err
	}
	a.body = string(body)
	return a, nil
}

var errNotRTSP = errors.New("what answers there does not speak RTSP")

// rtspAlive asks a camera's stream server for its options: any answer says the camera is there.
func (c Config) rtspAlive(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	u, err := url.Parse(address)
	if err != nil {
		return errNotRTSP
	}
	l, err := c.openRTSP(ctx, u)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	if _, err = l.ask("OPTIONS", u, ""); err != nil && !errors.Is(err, errNotRTSP) {
		return reach(u.Host, c.timeout(), ended(ctx, err))
	}
	return err
}

// ended is a read's error as the time that ran out, when it did.
func ended(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return context.DeadlineExceeded
	}
	return err
}

// rtspCheck asks for a stream's description, which proves its address and the sign-in.
func (c Config) rtspCheck(ctx context.Context, address string, kept *signIns) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	u, err := url.Parse(address)
	if err != nil {
		return errNotRTSP
	}
	key := kept.key(u.Host, c.User, c.Password)
	if _, left := kept.held(key); left > 0 && c.User != "" {
		return waiting(u.Host, left)
	}
	l, err := c.openRTSP(ctx, u)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	const accept = "Accept: application/sdp\r\n"
	a, err := l.ask("DESCRIBE", u, accept)
	for try := 0; err == nil && a.status == 401 && try < 2; try++ {
		if c.User == "" {
			return problem(problemNeedsUser, u.Host, fmt.Sprintf("the camera at %s asks for a sign-in: set the user and the password", u.Host))
		}
		d, basic := challengeOf(a.header.Values("WWW-Authenticate"))
		if try > 0 && (d == nil || !d.stale) {
			break
		}
		sign := ""
		switch {
		case d != nil:
			sign = d.answer(c.User, c.Password, "DESCRIBE", u.String())
		case basic:
			sign = "Basic " + base64.StdEncoding.EncodeToString([]byte(c.User+":"+c.Password))
		default:
			return fmt.Errorf("the camera at %s asks for a kind of sign-in the gateway does not have (Digest and Basic)", u.Host)
		}
		if strings.EqualFold(a.header.Get("Connection"), "close") {
			_ = l.Close()
			if l, err = c.openRTSP(ctx, u); err != nil {
				return err
			}
		}
		a, err = l.ask("DESCRIBE", u, accept+"Authorization: "+sign+"\r\n")
	}
	switch {
	case errors.Is(err, errNotRTSP):
		return fmt.Errorf("%s: %w", u.Host, err)
	case err != nil:
		return reach(u.Host, c.timeout(), ended(ctx, err))
	case a.status == 401 || a.status == 403:
		why := problem(problemSignIn, u.Host, fmt.Sprintf("the camera at %s refused the user or the password: check both", u.Host))
		kept.refuse(key, why, false)
		return why
	}
	kept.accept(key, way{})
	switch {
	case a.status == 404 || a.status == 454:
		return fmt.Errorf("the camera at %s has no stream at this address: check the path after the port (the camera's manual gives it)", u.Host)
	case a.status >= 300 && a.status < 400:
		return fmt.Errorf("the camera at %s sends this stream to another address: set that address in the connection", u.Host)
	case a.status != 200:
		return fmt.Errorf("the camera at %s refused the stream: %d %s", u.Host, a.status, maskOf(c.User, c.Password, "").hide(a.reason))
	}
	return nil
}

// pace is how often a camera that tells nothing is asked whether it is still there, for points read every `period`.
func pace(period time.Duration) time.Duration { return min(max(period, beatLeast), beatMost) }

// The bounds of pace (variables: a test shortens them).
var beatLeast, beatMost = 5 * time.Second, 30 * time.Second
