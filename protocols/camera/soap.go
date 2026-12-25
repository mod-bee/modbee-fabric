// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// The namespaces of the services this driver asks, and of what its requests hold.
const (
	nsDevice   = "http://www.onvif.org/ver10/device/wsdl"
	nsDeviceIO = "http://www.onvif.org/ver10/deviceIO/wsdl"
	nsMedia    = "http://www.onvif.org/ver10/media/wsdl"
	nsMedia2   = "http://www.onvif.org/ver20/media/wsdl"
	nsPTZ      = "http://www.onvif.org/ver20/ptz/wsdl"
	nsEvents   = "http://www.onvif.org/ver10/events/wsdl"
	nsSchema   = "http://www.onvif.org/ver10/schema"
	nsWSNT     = "http://docs.oasis-open.org/wsn/b-2"
	nsWSA      = "http://www.w3.org/2005/08/addressing"
	nsSOAP     = "http://www.w3.org/2003/05/soap-envelope"
)

// signMode is how requests are signed in.
type signMode int

const (
	signNone   signMode = iota // no user is set
	signToken                  // WS-Security UsernameToken, with the camera's clock
	signDigest                 // HTTP Digest
)

// client sends SOAP 1.2 requests to one camera.
type client struct {
	cfg    Config
	conn   string // the connection (drv.ConnectionOf), for Trace
	device *url.URL
	http   *http.Client

	answeredAt atomic.Int64 // when the camera last answered, Unix milliseconds

	mu     sync.Mutex
	mode   signMode
	digest *challenge
	offset time.Duration // the camera's clock less the gateway's
	timed  bool          // the camera told its clock
	ours   bool          // sign-ins are timed by the gateway's clock: the camera checks them by another than it tells
	inner  *url.URL      // the device service's address as the camera itself knows it
	out    bool          // the camera no longer takes the sign-in: it is not sent again
}

func newClient(cfg Config, conn string) (*client, error) {
	t, err := cfg.tls(cfg.Host)
	if err != nil {
		return nil, err
	}
	return &client{cfg: cfg, conn: conn, device: cfg.device(), http: &http.Client{
		// No proxy: a camera is on the gateway's own networks.
		Transport: &http.Transport{TLSClientConfig: t, DialContext: (&net.Dialer{}).DialContext, DisableCompression: true, MaxIdleConnsPerHost: 2,
			MaxConnsPerHost: 8, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10},
		// Never followed: a redirect would take the sign-in elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *client) close() { c.http.CloseIdleConnections() }

// request is one operation of a service.
type request struct {
	op     string   // GetProfiles
	at     *url.URL // the service's address; nil: the device service
	body   string   // the operation's element, whole
	action string   // the SOAP action
	header string   // more header elements
	unsign bool     // sent without a sign-in
	wait   time.Duration
}

// op is a request of an operation with its own namespace: <t:Op xmlns:t="ns">inner</t:Op>. `inner` may use the
// prefixes t (the service) and tt (the ONVIF schema).
func op(at *url.URL, ns, name, inner string) request {
	return request{op: name, at: at, action: ns + "/" + name,
		body: `<t:` + name + ` xmlns:t="` + ns + `" xmlns:tt="` + nsSchema + `">` + inner + `</t:` + name + `>`}
}

// call sends a request and returns the first element of the answer's body. Its error is a *fault or a *refusal when
// the camera answered without serving it.
func (c *client) call(ctx context.Context, r request) (*node, error) {
	if r.at == nil {
		r.at = c.device
	}
	out, used, err := c.once(ctx, r, nil)
	var no *refusal
	if r.unsign || !errors.As(err, &no) {
		return out, err
	}
	if !c.again(ctx, no, used) {
		return nil, err
	}
	// By a nonce no other request uses meanwhile: some cameras take each one once.
	fresh := no.digest
	out, _, err = c.once(ctx, r, fresh)
	if errors.As(err, &no) {
		fresh = no.digest
	}
	c.renew(fresh)
	return out, err
}

// again: a refused request is worth sending once more, as its sign-in was not judged. Every other one counts as wrong
// with a camera that locks an account after a few.
func (c *client) again(ctx context.Context, no *refusal, used uint32) bool {
	c.mu.Lock()
	mode, out := c.mode, c.out
	c.mu.Unlock()
	switch {
	case out:
		return false
	case mode == signDigest && no.digest != nil:
		// A nonce grows old: the camera sends a new one. A nonce refused at its first use is a refused sign-in.
		if no.digest.stale || used > 1 {
			return true
		}
		c.renew(no.digest)
		return false
	case mode == signToken:
		// The camera's clock was set since it was read.
		return c.clockMoved(ctx)
	}
	return false
}

// renew takes the camera's newest challenge for the next request.
func (c *client) renew(d *challenge) {
	if d == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == signDigest {
		c.digest = d
	}
}

// once sends a request one time, by the Digest challenge held or one of its own; `used` is how often its nonce was used.
func (c *client) once(ctx context.Context, r request, own *challenge) (out *node, used uint32, err error) {
	c.mu.Lock()
	if c.out && !r.unsign {
		c.mu.Unlock()
		return nil, 0, &refusal{op: r.op}
	}
	mode, digest, now := c.mode, c.digest, time.Now()
	if own != nil {
		digest = own
	}
	if !c.ours {
		now = now.Add(c.offset)
	}
	c.mu.Unlock()
	if r.unsign {
		mode = signNone
	}
	header := r.header
	if mode == signToken {
		header += userToken(c.cfg.User, c.cfg.Password, random(16), now)
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="` + nsSOAP + `"><s:Header>` + header + `</s:Header><s:Body>` + r.body + `</s:Body></s:Envelope>`
	limit := c.cfg.timeout()
	ctx, cancel := context.WithTimeout(ctx, limit+r.wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.at.String(), strings.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("the camera's address: %w", c.hide(err))
	}
	req.Header.Set("Content-Type", `application/soap+xml; charset=utf-8; action="`+r.action+`"`)
	req.Header.Set("User-Agent", "ModBee")
	if mode == signDigest && digest != nil {
		var h string
		h, used = digest.answer(c.cfg.User, c.cfg.Password, http.MethodPost, r.at.RequestURI())
		req.Header.Set("Authorization", h)
	}
	drv.Trace(c.conn, "tx", nil, r.op)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, used, reach(c.cfg.address(), limit, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return nil, used, reach(c.cfg.address(), limit, err)
	}
	c.answeredAt.Store(time.Now().UnixMilli())
	drv.Trace(c.conn, "rx", nil, fmt.Sprintf("%s: HTTP %d, %d octets", r.op, res.StatusCode, len(raw)))
	if len(raw) > maxAnswer {
		return nil, used, &notONVIF{long: true}
	}
	out, err = c.read(r, res, raw)
	return out, used, err
}

// read is an HTTP response as the operation's answer, or why it is none.
func (c *client) read(r request, res *http.Response, raw []byte) (*node, error) {
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		if to, err := url.Parse(res.Header.Get("Location")); err == nil && to.Scheme == "https" && !c.cfg.HTTPS {
			return nil, problem(problemHTTPS, c.cfg.address(), fmt.Sprintf("the camera at %s answers over HTTPS only: switch HTTPS on in the connection and set the camera's HTTPS port (443 on most)", c.cfg.address()))
		}
		return nil, &notONVIF{status: res.StatusCode}
	}
	root, err := parse(raw)
	var body *node
	if err == nil && root.name == "Envelope" {
		body = root.at("Body")
	}
	f := body.at("Fault")
	if res.StatusCode == http.StatusUnauthorized || f != nil && isRefusal(f) {
		no := &refusal{op: r.op, reason: c.clean(faultReason(f))}
		no.digest, _ = challengeOf(res.Header.Values("WWW-Authenticate"))
		said := strings.ToLower(faultReason(f))
		no.locked = strings.Contains(said, "lock") && !strings.Contains(said, "clock") || strings.Contains(said, "too many")
		no.clock = strings.Contains(said, "clock") || strings.Contains(said, "timestamp") || strings.Contains(said, "expired") || f.find("MessageExpired") != nil
		return nil, no
	}
	switch res.StatusCode {
	case http.StatusLocked, http.StatusTooManyRequests:
		return nil, &refusal{op: r.op, locked: true}
	case http.StatusForbidden:
		if f == nil {
			said := strings.ToLower(string(raw[:min(len(raw), 4096)]))
			return nil, &refusal{op: r.op, locked: strings.Contains(said, "locked")}
		}
	}
	switch {
	case f != nil:
		return nil, &fault{op: r.op, codes: faultCodes(f), reason: c.clean(faultReason(f)), detail: f.at("Detail")}
	case body == nil:
		return nil, &notONVIF{status: res.StatusCode}
	case len(body.kids) == 0:
		if res.StatusCode != http.StatusOK {
			return nil, &fault{op: r.op, reason: fmt.Sprintf("HTTP %d", res.StatusCode)}
		}
		return &node{}, nil
	}
	return body.kids[0], nil
}

// faultCodes are a fault's code and its subcodes, by local name.
func faultCodes(f *node) []string {
	var out []string
	for c := f.at("Code"); c != nil && len(out) < 8; c = c.at("Subcode") {
		if v := c.str("Value"); v != "" {
			out = append(out, v[strings.LastIndex(v, ":")+1:])
		}
	}
	if v := f.str("faultcode"); v != "" { // SOAP 1.1, from a camera that answers in it
		out = append(out, v[strings.LastIndex(v, ":")+1:])
	}
	return out
}

func faultReason(f *node) string {
	if f == nil {
		return ""
	}
	if s := f.str("Reason", "Text"); s != "" {
		return s
	}
	return f.str("faultstring")
}

// isRefusal: a fault that refuses the sign-in or the user.
func isRefusal(f *node) bool {
	for _, c := range faultCodes(f) {
		switch strings.ToLower(c) {
		case "notauthorized", "sendernotauthorized", "failedauthentication", "operationprohibited", "invalidsecurity", "invalidsecuritytoken", "messageexpired":
			return true
		}
	}
	return false
}

// clean is a text of the camera's for people, without the password should the camera repeat it.
func (c *client) clean(s string) string { return tidy(withoutSecret(s, c.cfg.Password)) }

func (c *client) hide(err error) error {
	if err == nil || c.cfg.Password == "" || !strings.Contains(err.Error(), c.cfg.Password) {
		return err
	}
	return errors.New(withoutSecret(err.Error(), c.cfg.Password))
}

// secretMark stands where an address or a text of the camera's held the password.
const secretMark = "{password}"

// withoutSecret is a text with the password, as it is or as an address escapes it, replaced by {password}. One of up to
// three characters is replaced where it stands alone: it is part of ordinary words.
func withoutSecret(s, password string) string {
	if password == "" {
		return s
	}
	for _, p := range []string{password, url.QueryEscape(password), url.PathEscape(password)} {
		if len(password) > 3 {
			s = strings.ReplaceAll(s, p, secretMark)
			continue
		}
		alone := regexp.MustCompile(`(^|[^\pL\pN])` + regexp.QuoteMeta(p) + `($|[^\pL\pN])`)
		s = alone.ReplaceAllString(s, "${1}"+secretMark+"${2}")
	}
	return s
}

// clock reads the camera's date and time, which it tells without a sign-in, and keeps how far it is from the
// gateway's. A camera that does not tell is signed in to with the gateway's own time.
func (c *client) clock(ctx context.Context) error {
	r := op(nil, nsDevice, "GetSystemDateAndTime", "")
	r.unsign = true
	asked := time.Now()
	out, err := c.call(ctx, r)
	if err != nil {
		return err
	}
	middle := asked.Add(time.Since(asked) / 2)
	at, ok := dateOf(out.at("SystemDateAndTime", "UTCDateTime"))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset, c.timed = 0, ok
	if ok {
		// The camera tells whole seconds: half a second is its likeliest fraction.
		c.offset = at.Add(500 * time.Millisecond).Sub(middle)
	}
	return nil
}

// clockMoved reads the camera's clock again: whether it moved since, and a sign-in is worth another try.
func (c *client) clockMoved(ctx context.Context) bool {
	c.mu.Lock()
	before := c.offset
	c.mu.Unlock()
	if err := c.clock(ctx); err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.offset - before).Abs() > 3*time.Second
}

func dateOf(n *node) (time.Time, bool) {
	var v [6]int
	for i, p := range [][]string{{"Date", "Year"}, {"Date", "Month"}, {"Date", "Day"}, {"Time", "Hour"}, {"Time", "Minute"}, {"Time", "Second"}} {
		x, err := strconv.Atoi(n.str(p...))
		if err != nil || x < 0 || x > 9999 {
			return time.Time{}, false
		}
		v[i] = x
	}
	if v[0] < 1970 || v[1] < 1 || v[1] > 12 || v[2] < 1 || v[2] > 31 || v[3] > 24 || v[4] > 59 || v[5] > 60 {
		return time.Time{}, false
	}
	return time.Date(v[0], time.Month(v[1]), v[2], v[3], v[4], v[5], 0, time.UTC), true
}

// place is an address the camera gave as the gateway reaches it: a camera behind a router, or with several networks,
// names itself by an address of its own. The host is always the connection's; so are the port and the scheme where the
// camera means the port its device service is on. nil: not an HTTP address.
func (c *client) place(address string) *url.URL {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil
	}
	c.mu.Lock()
	inner := c.inner
	c.mu.Unlock()
	port := portOf(u)
	home := portOf(c.device)
	if u.Scheme != c.device.Scheme || port == home || inner != nil && port == portOf(inner) {
		u.Scheme, port = c.device.Scheme, home
	}
	u.User, u.Fragment = nil, ""
	u.Host = net.JoinHostPort(c.cfg.Host, port)
	return u
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// shown is an address the camera gave as a value: with the connection's host, without a sign-in in it.
func (c *client) shown(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		u = c.place(address)
	} else {
		u.User = nil
		u.Host = c.cfg.Host
		if strings.Contains(u.Host, ":") {
			u.Host = "[" + u.Host + "]"
		}
		if p := portOfText(address); p != "" {
			u.Host = net.JoinHostPort(c.cfg.Host, p)
		}
	}
	return withoutSecret(u.String(), c.cfg.Password)
}

func portOfText(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil {
		return ""
	}
	return u.Port()
}

// messageID is a fresh WS-Addressing message id.
func messageID() string {
	b := random(16)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return "urn:uuid:" + h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// addressed is the WS-Addressing header of a request to an event service: its action, where it goes, and the
// parameters the camera gave with a subscription's address.
func addressed(action string, to string, parameters []*node) string {
	var b strings.Builder
	b.WriteString(`<a:Action xmlns:a="` + nsWSA + `" s:mustUnderstand="1">` + esc(action) + `</a:Action>`)
	b.WriteString(`<a:MessageID xmlns:a="` + nsWSA + `">` + messageID() + `</a:MessageID>`)
	b.WriteString(`<a:ReplyTo xmlns:a="` + nsWSA + `"><a:Address>` + nsWSA + `/anonymous</a:Address></a:ReplyTo>`)
	b.WriteString(`<a:To xmlns:a="` + nsWSA + `" s:mustUnderstand="1">` + esc(to) + `</a:To>`)
	for _, p := range parameters {
		p.write(&b, ` xmlns:ref="`+nsWSA+`" ref:IsReferenceParameter="true"`)
	}
	return b.String()
}
