// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package standin is a network camera that is not there: an ONVIF device with two pictures, a motor, presets, outputs,
// an input and motion events, for the driver's tests and, as a program (cmd/camera-standin), for a rig. It checks
// sign-ins with code of its own, and it can be told to have the faults cameras have. It streams no video.
package standin

import (
	"bytes"
	"crypto/md5"  // #nosec G501 -- HTTP Digest is MD5
	"crypto/sha1" // #nosec G505 -- the WS-Security digest is SHA-1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options are what the camera has, and what is wrong with it.
type Options struct {
	User, Password string
	// SignIn: digest (HTTP Digest), token (WS-Security) or both; blank: both where a user is set
	SignIn    string
	Algorithm string // the Digest's: MD5 (blank) or SHA-256
	// OneUseNonce: each Digest nonce is good for one request
	OneUseNonce bool
	// LockAfter: wrong sign-ins until the account is locked (0: never)
	LockAfter int

	ClockOff    time.Duration // the camera's clock less the true one
	HideClock   bool          // it does not tell its clock
	TrueClock   bool          // it checks sign-ins against the true time, not its own clock
	NeverStale  bool          // it does not say that a nonce was too old
	SlowRefusal time.Duration // it waits before it answers a wrong sign-in
	ID          string        // its endpoint reference; blank: it does not say
	Serial      string        // SN-0001 unless set
	OpenInfo    bool          // it says what it is without a sign-in
	SayTime     bool          // it says so when a sign-in's time is wrong
	OldMedia    bool          // Media only, and no GetServices
	NoONVIF     bool
	// Streams are what its stream server has; none: /main, /small with a sign-in asked before the path is looked at
	Streams     []Stream
	Say         func(string) // told when a viewer comes and goes; nil: nobody
	Speaker     bool         // it has a loudspeaker: who asks for it may send it sound (A-law)
	TellsPaths  bool         // it says that a path is not there before it asks for a sign-in
	AnyPath     bool         // it has the first stream at every path
	NoEvents    bool
	NoMotor     bool
	NoOutputs   bool
	ViewerOnly  bool   // the user may look only: no moves, outputs or events
	IONotDevice bool   // the outputs are on the device I/O service
	WrongHost   string // the host:port it names itself by in every address
	RTSPPort    int
	// PasswordInAddress: the stream's address holds the sign-in, as some cameras write it
	PasswordInAddress bool
	// AddressEnd is what the stream's address ends with, as a camera with a sign-in of its own writes it
	AddressEnd    string
	MotionTopic   string // tns1:RuleEngine/CellMotionDetector/Motion unless set
	PulseOnly     bool   // motion is told when it begins only
	LongestPull   time.Duration
	Parameters    bool          // subscriptions are told apart by a reference parameter
	ShortestMove  time.Duration // the shortest Timeout a move may have
	IgnoreTimeout bool          // a move goes on until it is stopped
	NoStop        bool          // Stop is not served

	// Faults every answer has: Delay before it, Garbage in place of it, Huge after it.
	Delay   time.Duration
	Garbage bool
	Huge    bool
}

// Stream is a stream at a path of the stream server.
type Stream struct {
	Path, Codec, Sound string // H264 and no sound unless set
	Width, Height      int
	Open               bool   // it asks for no sign-in
	Fmtp               string // the codec's parameters
	Film               *Film  // what PLAY sends; nil: there is no video
}

func (s Stream) sdp() string {
	if s.Film != nil {
		s.Codec, s.Fmtp, s.Width, s.Height = s.Film.Codec, s.Film.fmtp(), s.Film.Width, s.Film.Height
	}
	codec := s.Codec
	if codec == "" {
		codec = "H264"
	}
	out := "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=stand-in\r\nt=0 0\r\na=control:*\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 " + codec + "/90000\r\na=control:" + track + "\r\n"
	if s.Fmtp != "" {
		out += "a=fmtp:96 " + s.Fmtp + "\r\n"
	}
	if s.Width > 0 {
		out += fmt.Sprintf("a=framesize:96 %d-%d\r\n", s.Width, s.Height)
	}
	if s.Sound != "" {
		out += "m=audio 0 RTP/AVP 97\r\na=rtpmap:97 " + s.Sound + "/8000\r\n"
	}
	return out
}

// message is one event a subscription waits for.
type message struct {
	topic, operation, source, data string
	at                             time.Time
}

type subscription struct {
	id    string
	queue []message
	until time.Time
	wake  chan struct{}
}

// Camera is the stand-in. It is an http.Handler.
type Camera struct {
	mu  sync.Mutex
	opt Options

	nonce      string
	nonceUsed  map[string]bool
	wrong      int
	signedIn   int
	locked     bool
	motion     bool
	input      bool
	outputs    map[string]bool
	subs       map[string]*subscription
	made       int
	ended      int
	renewed    int
	calls      map[string]int
	pan, tilt  float64
	zoom       float64
	speed      [3]float64
	moved      time.Time
	stopAt     time.Time
	stops      int
	moves      []string
	preset     string
	badHeaders []string
	asked      map[string]int
	playing    map[string]int
	plays      int
	born       time.Time
}

// Presets the camera has, by token.
var Presets = map[string]string{"1": "Gate", "2": "Loading dock"}

func New(o Options) *Camera {
	if o.MotionTopic == "" {
		o.MotionTopic = "tns1:RuleEngine/CellMotionDetector/Motion"
	}
	if o.RTSPPort == 0 {
		o.RTSPPort = 554
	}
	if o.Serial == "" {
		o.Serial = "SN-0001"
	}
	return &Camera{opt: o, nonceUsed: map[string]bool{}, outputs: map[string]bool{"R1": false, "R2": false}, subs: map[string]*subscription{}, calls: map[string]int{}, asked: map[string]int{}, playing: map[string]int{}, born: time.Now()}
}

// Change changes what the camera has or suffers from while it runs.
func (c *Camera) Change(f func(*Options)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.opt)
}

func (c *Camera) options() Options {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opt
}

// State is what happened to the camera.
type State struct {
	Wrong, SignedIn            int // sign-ins refused and taken
	Locked                     bool
	Subscriptions, Made, Ended int
	Renewed                    int
	Moving                     bool
	Pan, Tilt, Zoom            float64
	Stops                      int
	Moves                      []string // each ContinuousMove's Timeout
	Preset                     string
	Outputs                    map[string]bool
	Calls                      map[string]int
	Problems                   []string       // what was wrong with requests
	Playing                    map[string]int // the viewers of each path now
	Plays                      int            // how many there have been
	Asked                      map[string]int // the stream server's paths, by how often a description was asked for
}

func (c *Camera) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.turn()
	s := State{Wrong: c.wrong, SignedIn: c.signedIn, Locked: c.locked, Subscriptions: len(c.subs), Made: c.made, Ended: c.ended, Renewed: c.renewed,
		Moving: c.speed != [3]float64{}, Pan: c.pan, Tilt: c.tilt, Zoom: c.zoom, Stops: c.stops, Moves: append([]string(nil), c.moves...), Preset: c.preset,
		Outputs: map[string]bool{}, Calls: map[string]int{}, Problems: append([]string(nil), c.badHeaders...)}
	for k, v := range c.outputs {
		s.Outputs[k] = v
	}
	for k, v := range c.calls {
		s.Calls[k] = v
	}
	s.Asked, s.Playing, s.Plays = map[string]int{}, map[string]int{}, c.plays
	for k, v := range c.playing {
		s.Playing[k] = v
	}
	for k, v := range c.asked {
		s.Asked[k] = v
	}
	return s
}

// SetMotion begins or ends motion in the picture.
func (c *Camera) SetMotion(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.motion = on
	if c.opt.PulseOnly {
		if on {
			c.publish(c.motionMessage(""))
		}
		return
	}
	c.publish(c.motionMessage("Changed"))
}

// SetInput closes or opens the camera's input.
func (c *Camera) SetInput(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.input = on
	c.publish(c.inputMessage("Changed"))
}

// Tell sends an event of any topic: its source and data as name, value pairs.
func (c *Camera) Tell(topic string, source, data []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publish(message{topic: topic, source: items(source), data: items(data), at: time.Now()})
}

// DropSubscriptions forgets every subscription, as a camera that was restarted does.
func (c *Camera) DropSubscriptions() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.subs {
		close(s.wake)
	}
	c.subs = map[string]*subscription{}
}

func items(pairs []string) string {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		fmt.Fprintf(&b, `<tt:SimpleItem Name="%s" Value="%s"/>`, html.EscapeString(pairs[i]), html.EscapeString(pairs[i+1]))
	}
	return b.String()
}

func (c *Camera) motionMessage(operation string) message {
	name := "IsMotion"
	if strings.Contains(c.opt.MotionTopic, "MotionAlarm") {
		name = "State"
	}
	return message{topic: c.opt.MotionTopic, operation: operation, at: time.Now(),
		source: items([]string{"VideoSourceConfigurationToken", "VS1", "Rule", "Cells"}), data: items([]string{name, strconv.FormatBool(c.motion)})}
}

func (c *Camera) inputMessage(operation string) message {
	return message{topic: "tns1:Device/Trigger/DigitalInput", operation: operation, at: time.Now(), source: items([]string{"InputToken", "I1"}),
		data: items([]string{"LogicalState", strconv.FormatBool(c.input)})}
}

func (c *Camera) outputMessage(operation, token string) message {
	state := "inactive"
	if c.outputs[token] {
		state = "active"
	}
	return message{topic: "tns1:Device/Trigger/Relay", operation: operation, at: time.Now(), source: items([]string{"RelayToken", token}), data: items([]string{"LogicalState", state})}
}

// publish puts a message in every subscription. Under c.mu.
func (c *Camera) publish(m message) {
	for _, s := range c.subs {
		s.queue = append(s.queue, m)
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// turn moves the picture on by the time that passed. Under c.mu.
func (c *Camera) turn() {
	now := time.Now()
	end := now
	if !c.stopAt.IsZero() && c.stopAt.Before(now) {
		end = c.stopAt
	}
	if d := end.Sub(c.moved).Seconds(); d > 0 && c.speed != [3]float64{} {
		c.pan = min(max(c.pan+c.speed[0]*d*0.5, -1), 1)
		c.tilt = min(max(c.tilt+c.speed[1]*d*0.5, -1), 1)
		c.zoom = min(max(c.zoom+c.speed[2]*d*0.5, 0), 1)
	}
	if end != now {
		c.speed = [3]float64{}
	}
	c.moved = now
}

func (c *Camera) clock() time.Time { return time.Now().Add(c.opt.ClockOff).UTC() }

// element finds an element's text in a request by its local name.
func element(body, name string) string {
	m := regexp.MustCompile(`(?s)<(?:[\w.-]+:)?` + name + `(?:\s[^>]*)?>(.*?)</(?:[\w.-]+:)?` + name + `>`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

func attribute(body, element, name string) string {
	m := regexp.MustCompile(`(?s)<(?:[\w.-]+:)?` + element + `\s[^>]*?` + name + `="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

// operation is the local name of a request's operation.
func operation(body []byte) (string, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	inBody := false
	op := ""
	for {
		t, err := d.Token()
		if err == io.EOF && op != "" {
			return op, nil
		}
		if err != nil {
			return "", err
		}
		if s, ok := t.(xml.StartElement); ok {
			if inBody && op == "" {
				op = s.Name.Local
			}
			if s.Name.Local == "Body" && s.Name.Space == "http://www.w3.org/2003/05/soap-envelope" {
				inBody = true
			}
		}
	}
}

func (c *Camera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o := c.options()
	// Read first: the server notices a client that gave up only once its request is read.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return
	}
	if o.Delay > 0 {
		select {
		case <-time.After(o.Delay):
		case <-r.Context().Done():
			return
		}
	}
	switch {
	case o.Garbage:
		_, _ = w.Write([]byte("<html><body><p>Not <b>XML</body>"))
		return
	case o.Huge:
		w.Header().Set("Content-Type", "application/soap+xml")
		_, _ = io.WriteString(w, `<Envelope xmlns="http://www.w3.org/2003/05/soap-envelope"><Body><X>`)
		pad := strings.Repeat("A", 64<<10)
		for range 200 {
			if _, err := io.WriteString(w, pad); err != nil {
				return
			}
		}
		return
	case r.URL.Path == "/snapshot":
		if !c.httpDigest(w, r) {
			return
		}
		c.picture(w)
		return
	case o.NoONVIF || !strings.HasPrefix(r.URL.Path, "/onvif/"):
		http.Error(w, "<html><body>404 Not Found</body></html>", http.StatusNotFound)
		return
	}
	name, err := operation(body)
	c.mu.Lock()
	c.calls[name]++
	if !strings.Contains(r.Header.Get("Content-Type"), "application/soap+xml") {
		c.badHeaders = append(c.badHeaders, name+": Content-Type "+r.Header.Get("Content-Type"))
	}
	c.mu.Unlock()
	if err != nil {
		fault(w, http.StatusBadRequest, "Sender", "WellFormed", "the request is not well formed")
		return
	}
	switch name {
	case "GetSystemDateAndTime":
		if o.HideClock {
			fault(w, http.StatusInternalServerError, "Receiver", "ActionNotSupported", "Not told")
			return
		}
		at := c.clock()
		answer(w, fmt.Sprintf(`<tds:GetSystemDateAndTimeResponse><tds:SystemDateAndTime><tt:DateTimeType>Manual</tt:DateTimeType><tt:DaylightSavings>false</tt:DaylightSavings><tt:UTCDateTime><tt:Time><tt:Hour>%d</tt:Hour><tt:Minute>%d</tt:Minute><tt:Second>%d</tt:Second></tt:Time><tt:Date><tt:Year>%d</tt:Year><tt:Month>%d</tt:Month><tt:Day>%d</tt:Day></tt:Date></tt:UTCDateTime></tds:SystemDateAndTime></tds:GetSystemDateAndTimeResponse>`,
			at.Hour(), at.Minute(), at.Second(), at.Year(), at.Month(), at.Day()))
		return
	case "GetEndpointReference": // told to anyone
		if o.ID != "" {
			answer(w, `<tds:GetEndpointReferenceResponse><tds:GUID>`+o.ID+`</tds:GUID></tds:GetEndpointReferenceResponse>`)
			return
		}
	case "GetDeviceInformation":
		if o.OpenInfo {
			c.serve(w, r, name, string(body))
			return
		}
	case "GetServices", "GetCapabilities": // told to anyone, but a sign-in given is checked
		if !strings.Contains(string(body), "UsernameToken") && r.Header.Get("Authorization") == "" {
			c.serve(w, r, name, string(body))
			return
		}
	}
	refused := c.State().Wrong
	held := &held{ResponseWriter: w}
	if !c.signedInBy(held, r, string(body)) {
		if o.SlowRefusal > 0 && c.State().Wrong > refused {
			time.Sleep(o.SlowRefusal)
		}
		held.send()
		return
	}
	c.serve(w, r, name, string(body))
}

// held is an answer that is not sent yet.
type held struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (h *held) WriteHeader(status int)      { h.status = status }
func (h *held) Write(b []byte) (int, error) { h.body = append(h.body, b...); return len(b), nil }
func (h *held) send() {
	if h.status != 0 {
		h.ResponseWriter.WriteHeader(h.status)
	}
	_, _ = h.ResponseWriter.Write(h.body)
}

// signedInBy checks a request's sign-in, and answers one that is wrong or missing.
func (c *Camera) signedInBy(w http.ResponseWriter, r *http.Request, body string) bool {
	o := c.options()
	if o.User == "" {
		return true
	}
	token := strings.Contains(body, "UsernameToken")
	if o.SignIn == "token" || token && o.SignIn != "digest" {
		return c.token(w, body, token)
	}
	return c.httpDigest(w, r)
}

func (c *Camera) token(w http.ResponseWriter, body string, given bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !given {
		fault(w, http.StatusBadRequest, "Sender", "NotAuthorized", "Sender not Authorized")
		return false
	}
	if c.isLocked(w) {
		return false
	}
	nonce, err := base64.StdEncoding.DecodeString(element(body, "Nonce"))
	created := element(body, "Created")
	d := sha1.Sum([]byte(string(nonce) + created + c.opt.Password)) // #nosec G401
	at, err2 := time.Parse(time.RFC3339Nano, created)
	now := c.clock()
	if c.opt.TrueClock {
		now = time.Now()
	}
	good := err == nil && err2 == nil && element(body, "Username") == c.opt.User && element(body, "Password") == base64.StdEncoding.EncodeToString(d[:])
	switch {
	case good && now.Sub(at).Abs() > 5*time.Second:
		c.wrong++
		if c.opt.SayTime {
			fault(w, http.StatusBadRequest, "Sender", "FailedAuthentication", "Timestamp of the security token is out of range")
		} else {
			fault(w, http.StatusBadRequest, "Sender", "NotAuthorized", "Sender not Authorized")
		}
		return false
	case !good:
		c.wrong++
		fault(w, http.StatusBadRequest, "Sender", "NotAuthorized", "Sender not Authorized")
		return false
	}
	c.signedIn++
	return true
}

// isLocked answers for a locked account. Under c.mu.
func (c *Camera) isLocked(w http.ResponseWriter) bool {
	if c.opt.LockAfter > 0 && c.wrong >= c.opt.LockAfter {
		c.locked = true
	}
	if c.locked {
		fault(w, http.StatusForbidden, "Sender", "NotAuthorized", "The account is locked")
	}
	return c.locked
}

func (c *Camera) httpDigest(w http.ResponseWriter, r *http.Request) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opt.User == "" {
		return true
	}
	ok, stale := c.digestOK(r.Header.Get("Authorization"), r.Method, r.URL.RequestURI())
	if ok {
		c.signedIn++
		return true
	}
	if c.isLocked(w) {
		return false
	}
	w.Header().Set("WWW-Authenticate", c.challenge(stale))
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

// challenge is a fresh Digest challenge. Under c.mu.
func (c *Camera) challenge(stale bool) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(time.Now().UnixNano(), len(c.nonceUsed))))
	c.nonce = hex.EncodeToString(sum[:12])
	c.nonceUsed[c.nonce] = false
	alg := c.opt.Algorithm
	if alg == "" {
		alg = "MD5"
	}
	s := fmt.Sprintf(`Digest realm="a camera, that is not there", qop="auth", nonce="%s", algorithm=%s, opaque="abc"`, c.nonce, alg)
	if stale && !c.opt.NeverStale {
		s += ", stale=true"
	}
	return s
}

// digestOK checks an Authorization header; stale: the sign-in is right and its nonce too old. Under c.mu.
func (c *Camera) digestOK(header, method, uri string) (ok, stale bool) {
	if !strings.HasPrefix(header, "Digest ") {
		return false, false
	}
	p := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)=(?:"((?:[^"\\]|\\.)*)"|([^\s,]+))`).FindAllStringSubmatch(header, -1) {
		p[m[1]] = strings.ReplaceAll(m[2], `\`, "") + m[3]
	}
	sum := func(s string) string {
		var h hash.Hash = md5.New()
		if c.opt.Algorithm == "SHA-256" {
			h = sha256.New()
		}
		h.Write([]byte(s))
		return hex.EncodeToString(h.Sum(nil))
	}
	between := ":" + p["nonce"] + ":"
	if p["qop"] != "" { // left out by many RTSP viewers, as RFC 2617 lets them
		between += p["nc"] + ":" + p["cnonce"] + ":" + p["qop"] + ":"
	}
	want := sum(sum(p["username"]+":"+p["realm"]+":"+c.opt.Password) + between + sum(method+":"+uri))
	if c.locked || p["username"] != c.opt.User || p["response"] != want || p["uri"] != uri {
		c.wrong++
		return false, false
	}
	used, known := c.nonceUsed[p["nonce"]]
	if !known || used && c.opt.OneUseNonce {
		return false, true
	}
	c.nonceUsed[p["nonce"]] = true
	return true, false
}

// names of the services' paths.
const (
	devicePath = "/onvif/device_service"
	mediaPath  = "/onvif/media"
	media2Path = "/onvif/media2"
	ptzPath    = "/onvif/ptz"
	eventsPath = "/onvif/events"
	ioPath     = "/onvif/deviceio"
	pullPath   = "/onvif/subscription"
)

func (c *Camera) serve(w http.ResponseWriter, r *http.Request, name, body string) {
	o := c.options()
	host := r.Host
	if o.WrongHost != "" {
		host = o.WrongHost
	}
	base := "http://" + host
	if r.TLS != nil {
		base = "https://" + host
	}
	if o.ViewerOnly {
		switch name {
		case "ContinuousMove", "Stop", "GotoPreset", "SetRelayOutputState", "CreatePullPointSubscription":
			fault(w, http.StatusBadRequest, "Sender", "NotAuthorized", "The action requires more rights")
			return
		}
	}
	notServed := func() {
		fault(w, http.StatusInternalServerError, "Receiver", "ActionNotSupported", "Optional Action Not Implemented")
	}
	switch name {
	case "GetDeviceInformation":
		answer(w, `<tds:GetDeviceInformationResponse><tds:Manufacturer>Standin</tds:Manufacturer><tds:Model>Two Eyes</tds:Model><tds:FirmwareVersion>1.2.3</tds:FirmwareVersion><tds:SerialNumber>`+o.Serial+`</tds:SerialNumber><tds:HardwareId>1</tds:HardwareId></tds:GetDeviceInformationResponse>`)
	case "GetServices":
		if o.OldMedia {
			notServed()
			return
		}
		var b strings.Builder
		for _, s := range c.services(o) {
			fmt.Fprintf(&b, `<tds:Service><tds:Namespace>%s</tds:Namespace><tds:XAddr>%s%s</tds:XAddr><tds:Version><tt:Major>2</tt:Major><tt:Minor>60</tt:Minor></tds:Version></tds:Service>`, s[0], base, s[1])
		}
		answer(w, "<tds:GetServicesResponse>"+b.String()+"</tds:GetServicesResponse>")
	case "GetCapabilities":
		s := `<tt:Device><tt:XAddr>` + base + devicePath + `</tt:XAddr></tt:Device>`
		if !o.NoEvents {
			s += `<tt:Events><tt:XAddr>` + base + eventsPath + `</tt:XAddr><tt:WSPullPointSupport>true</tt:WSPullPointSupport></tt:Events>`
		}
		s += `<tt:Media><tt:XAddr>` + base + mediaPath + `</tt:XAddr></tt:Media>`
		if !o.NoMotor {
			s += `<tt:PTZ><tt:XAddr>` + base + ptzPath + `</tt:XAddr></tt:PTZ>`
		}
		answer(w, `<tds:GetCapabilitiesResponse><tds:Capabilities>`+s+`</tds:Capabilities></tds:GetCapabilitiesResponse>`)
	case "GetProfiles":
		answer(w, c.profiles(r.URL.Path == media2Path, o))
	case "GetStreamUri":
		c.streamURI(w, r, o, host, body)
	case "GetSnapshotUri":
		uri := base + "/snapshot?profile=" + element(body, "ProfileToken")
		if r.URL.Path == media2Path {
			answer(w, `<tr2:GetSnapshotUriResponse><tr2:Uri>`+uri+`</tr2:Uri></tr2:GetSnapshotUriResponse>`)
			return
		}
		answer(w, `<trt:GetSnapshotUriResponse><trt:MediaUri><tt:Uri>`+uri+`</tt:Uri></trt:MediaUri></trt:GetSnapshotUriResponse>`)
	case "GetRelayOutputs":
		if o.IONotDevice != (r.URL.Path == ioPath) {
			notServed()
			return
		}
		s := ""
		if !o.NoOutputs {
			for _, t := range []string{"R1", "R2"} {
				mode := "Bistable"
				if t == "R2" {
					mode = "Monostable"
				}
				s += `<tds:RelayOutputs token="` + t + `"><tt:Properties><tt:Mode>` + mode + `</tt:Mode><tt:DelayTime>PT1S</tt:DelayTime><tt:IdleState>open</tt:IdleState></tt:Properties></tds:RelayOutputs>`
			}
		}
		answer(w, "<tds:GetRelayOutputsResponse>"+s+"</tds:GetRelayOutputsResponse>")
	case "SetRelayOutputState":
		t := element(body, "RelayOutputToken")
		c.mu.Lock()
		_, has := c.outputs[t]
		if has {
			c.outputs[t] = element(body, "LogicalState") == "active"
			c.publish(c.outputMessage("Changed", t))
		}
		c.mu.Unlock()
		if !has {
			fault(w, http.StatusBadRequest, "Sender", "InvalidArgVal", "Unknown relay token reference")
			return
		}
		answer(w, "<tds:SetRelayOutputStateResponse/>")
	default:
		if strings.HasPrefix(r.URL.Path, ptzPath) && !o.NoMotor {
			c.motor(w, name, body, o, notServed)
			return
		}
		if (r.URL.Path == eventsPath || r.URL.Path == pullPath) && !o.NoEvents {
			c.events(w, r, name, body, o, base, notServed)
			return
		}
		notServed()
	}
}

func (c *Camera) services(o Options) [][2]string {
	s := [][2]string{{"http://www.onvif.org/ver10/device/wsdl", devicePath}, {"http://www.onvif.org/ver10/media/wsdl", mediaPath}, {"http://www.onvif.org/ver20/media/wsdl", media2Path}}
	if !o.NoEvents {
		s = append(s, [2]string{"http://www.onvif.org/ver10/events/wsdl", eventsPath})
	}
	if !o.NoMotor {
		s = append(s, [2]string{"http://www.onvif.org/ver20/ptz/wsdl", ptzPath})
	}
	if o.IONotDevice {
		s = append(s, [2]string{"http://www.onvif.org/ver10/deviceIO/wsdl", ioPath})
	}
	return s
}

// film is what is played at a path; nil: nothing.
func (o Options) film(path string) *Film {
	for _, s := range o.Streams {
		if s.Path == path {
			return s.Film
		}
	}
	return nil
}

func (c *Camera) profiles(second bool, o Options) string {
	var b strings.Builder
	for _, p := range []struct {
		token, name, encoding string
		w, h                  int
	}{{"P_small", "Sub", "H264", 640, 360}, {"P_main", "Main", "H265", 2560, 1440}, {"P_still", "Still", "JPEG", 3840, 2160}} {
		sound := sound
		if f := o.film(map[string]string{"P_main": "/main", "P_small": "/small"}[p.token]); f != nil {
			p.encoding, p.w, p.h = f.Codec, f.Width, f.Height
			sound = func(string, string) string { return "" }
		}
		if second {
			ptz := ""
			if !o.NoMotor {
				ptz = `<tr2:PTZ token="PTZ1"><tt:Name>PTZ</tt:Name><tt:NodeToken>N1</tt:NodeToken></tr2:PTZ>`
			}
			fmt.Fprintf(&b, `<tr2:Profiles token="%s" fixed="true"><tr2:Name>%s</tr2:Name><tr2:Configurations><tr2:VideoSource token="VS1"><tt:SourceToken>S1</tt:SourceToken></tr2:VideoSource><tr2:VideoEncoder token="E"><tt:Encoding>%s</tt:Encoding><tt:Resolution><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:Resolution></tr2:VideoEncoder>%s%s</tr2:Configurations></tr2:Profiles>`,
				p.token, p.name, p.encoding, p.w, p.h, sound("tr2:AudioEncoder", p.token), ptz)
			continue
		}
		encoding, ptz := p.encoding, ""
		if encoding == "H265" || encoding == "VP8" {
			encoding = "H264" // Media knows neither
		}
		if !o.NoMotor {
			ptz = `<tt:PTZConfiguration token="PTZ1"><tt:Name>PTZ</tt:Name><tt:NodeToken>N1</tt:NodeToken></tt:PTZConfiguration>`
		}
		fmt.Fprintf(&b, `<trt:Profiles token="%s" fixed="true"><tt:Name>%s</tt:Name><tt:VideoSourceConfiguration token="VS1"><tt:SourceToken>S1</tt:SourceToken></tt:VideoSourceConfiguration><tt:VideoEncoderConfiguration token="E"><tt:Encoding>%s</tt:Encoding><tt:Resolution><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:Resolution></tt:VideoEncoderConfiguration>%s%s</trt:Profiles>`,
			p.token, p.name, encoding, p.w, p.h, sound("tt:AudioEncoderConfiguration", p.token), ptz)
	}
	if second {
		return "<tr2:GetProfilesResponse>" + b.String() + "</tr2:GetProfilesResponse>"
	}
	return "<trt:GetProfilesResponse>" + b.String() + "</trt:GetProfilesResponse>"
}

func (c *Camera) streamURI(w http.ResponseWriter, r *http.Request, o Options, host, body string) {
	path := map[string]string{"P_main": "/main", "P_small": "/small", "P_still": "/still"}[element(body, "ProfileToken")]
	if path == "" {
		fault(w, http.StatusBadRequest, "Sender", "InvalidArgVal", "No such profile")
		return
	}
	host, _, _ = strings.Cut(host, ":")
	uri := fmt.Sprintf("rtsp://%s:%d%s", host, o.RTSPPort, path)
	if o.PasswordInAddress {
		uri = fmt.Sprintf("rtsp://%s:%s@%s:%d%s?user=%s&password=%s", o.User, o.Password, host, o.RTSPPort, path, o.User, o.Password)
	}
	uri = html.EscapeString(uri + o.AddressEnd)
	if r.URL.Path == media2Path {
		answer(w, `<tr2:GetStreamUriResponse><tr2:Uri>`+uri+`</tr2:Uri></tr2:GetStreamUriResponse>`)
		return
	}
	answer(w, `<trt:GetStreamUriResponse><trt:MediaUri><tt:Uri>`+uri+`</tt:Uri><tt:InvalidAfterConnect>false</tt:InvalidAfterConnect><tt:InvalidAfterReboot>false</tt:InvalidAfterReboot><tt:Timeout>PT0S</tt:Timeout></trt:MediaUri></trt:GetStreamUriResponse>`)
}

func (c *Camera) motor(w http.ResponseWriter, name, body string, o Options, notServed func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.turn()
	switch name {
	case "GetNodes":
		answer(w, `<tptz:GetNodesResponse><tptz:PTZNode token="N1"><tt:Name>Motor</tt:Name><tt:SupportedPTZSpaces><tt:ContinuousPanTiltVelocitySpace><tt:URI>http://www.onvif.org/ver10/tptz/PanTiltSpaces/VelocityGenericSpace</tt:URI></tt:ContinuousPanTiltVelocitySpace><tt:ContinuousZoomVelocitySpace><tt:URI>http://www.onvif.org/ver10/tptz/ZoomSpaces/VelocityGenericSpace</tt:URI></tt:ContinuousZoomVelocitySpace></tt:SupportedPTZSpaces><tt:MaximumNumberOfPresets>16</tt:MaximumNumberOfPresets><tt:HomeSupported>false</tt:HomeSupported></tptz:PTZNode></tptz:GetNodesResponse>`)
	case "GetConfigurations":
		answer(w, `<tptz:GetConfigurationsResponse><tptz:PTZConfiguration token="PTZ1"><tt:Name>PTZ</tt:Name><tt:NodeToken>N1</tt:NodeToken></tptz:PTZConfiguration></tptz:GetConfigurationsResponse>`)
	case "GetConfigurationOptions":
		answer(w, fmt.Sprintf(`<tptz:GetConfigurationOptionsResponse><tptz:PTZConfigurationOptions><tt:PTZTimeout><tt:Min>PT%dS</tt:Min><tt:Max>PT1M</tt:Max></tt:PTZTimeout></tptz:PTZConfigurationOptions></tptz:GetConfigurationOptionsResponse>`, int(o.ShortestMove.Seconds())))
	case "GetStatus":
		moving := func(on bool) string {
			if on {
				return "MOVING"
			}
			return "IDLE"
		}
		answer(w, fmt.Sprintf(`<tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="%.4f" y="%.4f"/><tt:Zoom x="%.4f"/></tt:Position><tt:MoveStatus><tt:PanTilt>%s</tt:PanTilt><tt:Zoom>%s</tt:Zoom></tt:MoveStatus><tt:UtcTime>%s</tt:UtcTime></tptz:PTZStatus></tptz:GetStatusResponse>`,
			c.pan, c.tilt, c.zoom, moving(c.speed[0] != 0 || c.speed[1] != 0), moving(c.speed[2] != 0), c.clock().Format(time.RFC3339)))
	case "GetPresets":
		var tokens []string
		for t := range Presets {
			tokens = append(tokens, t)
		}
		sort.Strings(tokens)
		s := ""
		for _, t := range tokens {
			s += `<tptz:Preset token="` + t + `"><tt:Name>` + Presets[t] + `</tt:Name></tptz:Preset>`
		}
		answer(w, "<tptz:GetPresetsResponse>"+s+"</tptz:GetPresetsResponse>")
	case "GotoPreset":
		t := element(body, "PresetToken")
		if Presets[t] == "" {
			fault(w, http.StatusBadRequest, "Sender", "NoToken", "The requested preset token does not exist")
			return
		}
		c.preset, c.speed = t, [3]float64{}
		c.tell("goes to preset " + element(body, "PresetToken"))
		answer(w, "<tptz:GotoPresetResponse/>")
	case "ContinuousMove":
		var s [3]float64
		for i, a := range [][2]string{{"PanTilt", "x"}, {"PanTilt", "y"}, {"Zoom", "x"}} {
			f, err := strconv.ParseFloat(attribute(body, a[0], a[1]), 64)
			if err == nil && math.Abs(f) <= 1 {
				s[i] = f
			}
		}
		timeout := element(body, "Timeout")
		seconds, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(timeout, "PT"), "S"))
		for_ := time.Duration(seconds) * time.Second
		if timeout != "" && for_ < o.ShortestMove {
			fault(w, http.StatusBadRequest, "Sender", "TimeoutNotSupported", "The specified timeout argument is not within the supported timeout range")
			return
		}
		c.speed, c.moved, c.stopAt = s, time.Now(), time.Time{}
		if s != [3]float64{} {
			c.moves = append(c.moves, timeout)
		}
		if timeout != "" && !o.IgnoreTimeout {
			c.stopAt = time.Now().Add(for_)
		}
		c.tell(fmt.Sprintf("moves pan %g tilt %g zoom %g", c.speed[0], c.speed[1], c.speed[2]))
		answer(w, "<tptz:ContinuousMoveResponse/>")
	case "Stop":
		if o.NoStop {
			notServed()
			return
		}
		c.stops++
		c.speed = [3]float64{}
		c.tell("stands still")
		answer(w, "<tptz:StopResponse/>")
	default:
		notServed()
	}
}

func (c *Camera) events(w http.ResponseWriter, r *http.Request, name, body string, o Options, base string, notServed func()) {
	id := r.URL.Query().Get("id")
	if o.Parameters {
		id = element(body, "SubscriptionId")
	}
	iso := func(t time.Time) string { return t.Format("2006-01-02T15:04:05Z") }
	gone := func() { fault(w, http.StatusBadRequest, "Sender", "ResourceUnknownFault", "No such subscription") }
	switch name {
	case "GetEventProperties":
		answer(w, topicSet(o))
	case "CreatePullPointSubscription":
		c.mu.Lock()
		c.made++
		s := &subscription{id: "sub" + strconv.Itoa(c.made), until: time.Now().Add(time.Minute), wake: make(chan struct{}, 1)}
		if !o.PulseOnly {
			s.queue = append(s.queue, c.motionMessage("Initialized"))
		}
		s.queue = append(s.queue, c.inputMessage("Initialized"))
		if !o.NoOutputs {
			s.queue = append(s.queue, c.outputMessage("Initialized", "R1"))
		}
		c.subs[s.id] = s
		now := c.clock()
		c.mu.Unlock()
		address := base + pullPath + "?id=" + s.id
		parameters := ""
		if o.Parameters {
			address = base + pullPath
			parameters = `<wsa:ReferenceParameters><si:SubscriptionId xmlns:si="urn:standin:subscriptions">` + s.id + `</si:SubscriptionId></wsa:ReferenceParameters>`
		}
		answer(w, `<tev:CreatePullPointSubscriptionResponse><tev:SubscriptionReference><wsa:Address>`+address+`</wsa:Address>`+parameters+`</tev:SubscriptionReference><wsnt:CurrentTime>`+iso(now)+`</wsnt:CurrentTime><wsnt:TerminationTime>`+iso(now.Add(time.Minute))+`</wsnt:TerminationTime></tev:CreatePullPointSubscriptionResponse>`)
	case "Renew":
		c.mu.Lock()
		s := c.subs[id]
		if s != nil {
			s.until = time.Now().Add(time.Minute)
			c.renewed++
		}
		now := c.clock()
		c.mu.Unlock()
		if s == nil {
			gone()
			return
		}
		answer(w, `<wsnt:RenewResponse><wsnt:TerminationTime>`+iso(now.Add(time.Minute))+`</wsnt:TerminationTime><wsnt:CurrentTime>`+iso(now)+`</wsnt:CurrentTime></wsnt:RenewResponse>`)
	case "Unsubscribe":
		c.mu.Lock()
		_, has := c.subs[id]
		delete(c.subs, id)
		if has {
			c.ended++
		}
		c.mu.Unlock()
		if !has {
			gone()
			return
		}
		answer(w, "<wsnt:UnsubscribeResponse/>")
	case "PullMessages":
		seconds, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(element(body, "Timeout"), "PT"), "S"))
		wait := time.Duration(seconds) * time.Second
		if o.LongestPull > 0 && wait > o.LongestPull {
			w.Header().Set("Content-Type", "application/soap+xml")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, envelope(`<s:Fault><s:Code><s:Value>s:Receiver</s:Value></s:Code><s:Reason><s:Text xml:lang="en">Too long</s:Text></s:Reason><s:Detail><tev:PullMessagesFaultResponse><tev:MaxTimeout>PT`+
				strconv.Itoa(int(o.LongestPull.Seconds()))+`S</tev:MaxTimeout><tev:MaxMessageLimit>100</tev:MaxMessageLimit></tev:PullMessagesFaultResponse></s:Detail></s:Fault>`))
			return
		}
		c.mu.Lock()
		s := c.subs[id]
		empty := s != nil && len(s.queue) == 0
		c.mu.Unlock()
		if s == nil {
			gone()
			return
		}
		if empty {
			select {
			case <-s.wake:
			case <-time.After(wait):
			case <-r.Context().Done():
				return
			}
		}
		c.mu.Lock()
		if c.subs[id] == nil {
			c.mu.Unlock()
			gone()
			return
		}
		queue := s.queue
		s.queue = nil
		until, now := time.Now().Add(c.opt.ClockOff+time.Until(s.until)), c.clock()
		off := c.opt.ClockOff
		c.mu.Unlock()
		var b strings.Builder
		for _, m := range queue {
			operation := ""
			if m.operation != "" {
				operation = ` PropertyOperation="` + m.operation + `"`
			}
			fmt.Fprintf(&b, `<wsnt:NotificationMessage><wsnt:Topic Dialect="http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet">%s</wsnt:Topic><wsnt:Message><tt:Message UtcTime="%s"%s><tt:Source>%s</tt:Source><tt:Data>%s</tt:Data></tt:Message></wsnt:Message></wsnt:NotificationMessage>`,
				m.topic, m.at.Add(off).UTC().Format("2006-01-02T15:04:05.000Z"), operation, m.source, m.data)
		}
		answer(w, `<tev:PullMessagesResponse><tev:CurrentTime>`+iso(now)+`</tev:CurrentTime><tev:TerminationTime>`+iso(until.UTC())+`</tev:TerminationTime>`+b.String()+`</tev:PullMessagesResponse>`)
	default:
		notServed()
	}
}

// topicSet is the camera's topics, nested as ONVIF declares them.
func topicSet(o Options) string {
	motion := ""
	property := ` IsProperty="true"`
	if o.PulseOnly {
		property = ""
	}
	parts := strings.Split(strings.TrimPrefix(o.MotionTopic, "tns1:"), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		name, extra := parts[i], ""
		if i == 0 {
			name = "tns1:" + name
		}
		if i == len(parts)-1 {
			extra = ` wstop:topic="true"`
			motion = `<tt:MessageDescription` + property + `><tt:Source><tt:SimpleItemDescription Name="Rule" Type="xs:string"/></tt:Source><tt:Data><tt:SimpleItemDescription Name="IsMotion" Type="xs:boolean"/></tt:Data></tt:MessageDescription>`
		}
		motion = "<" + name + extra + ">" + motion + "</" + name + ">"
	}
	device := `<tns1:Device><Trigger><DigitalInput wstop:topic="true"><tt:MessageDescription IsProperty="true"><tt:Source><tt:SimpleItemDescription Name="InputToken" Type="tt:ReferenceToken"/></tt:Source><tt:Data><tt:SimpleItemDescription Name="LogicalState" Type="xs:boolean"/></tt:Data></tt:MessageDescription></DigitalInput><Relay wstop:topic="true"><tt:MessageDescription IsProperty="true"><tt:Source><tt:SimpleItemDescription Name="RelayToken" Type="tt:ReferenceToken"/></tt:Source><tt:Data><tt:SimpleItemDescription Name="LogicalState" Type="tt:RelayLogicalState"/></tt:Data></tt:MessageDescription></Relay></Trigger></tns1:Device>`
	return `<tev:GetEventPropertiesResponse><tev:TopicNamespaceLocation>http://www.onvif.org/onvif/ver10/topics/topicns.xml</tev:TopicNamespaceLocation><wsnt:FixedTopicSet>true</wsnt:FixedTopicSet><wstop:TopicSet>` + motion + device + `</wstop:TopicSet></tev:GetEventPropertiesResponse>`
}

// sound is the sound of the main profile.
func sound(element, profile string) string {
	if profile != "P_main" {
		return ""
	}
	return `<` + element + ` token="A"><tt:Encoding>AAC</tt:Encoding></` + element + `>`
}

func envelope(body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tr2="http://www.onvif.org/ver20/media/wsdl" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tev="http://www.onvif.org/ver10/events/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema" xmlns:wsnt="http://docs.oasis-open.org/wsn/b-2" xmlns:wstop="http://docs.oasis-open.org/wsn/t-1" xmlns:wsa="http://www.w3.org/2005/08/addressing" xmlns:tns1="http://www.onvif.org/ver10/topics" xmlns:ter="http://www.onvif.org/ver10/error" xmlns:xs="http://www.w3.org/2001/XMLSchema"><s:Body>` + body + `</s:Body></s:Envelope>`
}

func answer(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	_, _ = io.WriteString(w, envelope(body))
}

func fault(w http.ResponseWriter, status int, code, subcode, reason string) {
	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, envelope(`<s:Fault><s:Code><s:Value>s:`+code+`</s:Value><s:Subcode><s:Value>ter:`+subcode+`</s:Value></s:Subcode></s:Code><s:Reason><s:Text xml:lang="en">`+reason+`</s:Text></s:Reason></s:Fault>`))
}

// picture is a still: a grey picture whose bar moves with the seconds.
func (c *Camera) picture(w http.ResponseWriter) {
	img := image.NewGray(image.Rect(0, 0, 320, 180))
	at := time.Now().Second() * 320 / 60
	for y := range 180 {
		for x := range 320 {
			v := uint8(80)
			if x >= at && x < at+12 {
				v = 220
			}
			img.SetGray(x, y, color.Gray{Y: v})
		}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_ = jpeg.Encode(w, img, nil)
}
