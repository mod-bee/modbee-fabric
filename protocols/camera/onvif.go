// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// information is what the camera says it is.
type information struct{ maker, model, firmware, serial string }

func (c *client) information(ctx context.Context, unsigned bool) (information, error) {
	r := op(nil, nsDevice, "GetDeviceInformation", "")
	r.unsign = unsigned
	out, err := c.call(ctx, r)
	if err != nil {
		return information{}, err
	}
	return information{maker: c.clean(out.str("Manufacturer")), model: c.clean(out.str("Model")), firmware: c.clean(out.str("FirmwareVersion")),
		serial: c.clean(out.str("SerialNumber"))}, nil
}

// signIn finds how the camera signs requests in and proves the user and password, with as few wrong tries as can be:
// a request without a sign-in first, which the camera answers with a Digest challenge (HTTP Digest) or a refusal
// (WS-Security); then the one it asked for. A sign-in never taken before is tried a second way the first time it is
// refused: many cameras keep the two apart, and some check the time against a clock other than the one they tell. One
// taken before is sent the way it was taken, once; so is one of a search (`single`), which leaves the second way to the
// next try.
func (c *client) signIn(ctx context.Context, kept *signIns) (information, error) {
	address, user := c.cfg.address(), c.cfg.User
	c.mu.Lock()
	c.mode, c.ours = signNone, false
	c.mu.Unlock()
	info, err := c.information(ctx, true)
	var no *refusal
	refusedOpen := errors.As(err, &no)
	switch {
	case err != nil && !answered(err):
		return info, err
	case user == "" && refusedOpen:
		return info, problem(problemNeedsUser, address, fmt.Sprintf("the camera at %s asks for a sign-in: set the user and the password of an account that may use ONVIF", address))
	case user == "":
		return info, nil
	}
	key := kept.key(address, user, c.cfg.Password)
	if _, left := kept.held(key); left > 0 {
		return info, waiting(address, left)
	}
	set := func(w way) {
		c.mu.Lock()
		c.mode, c.ours = w.mode, w.ours
		c.mu.Unlock()
	}
	by := way{mode: signToken}
	if refusedOpen && no.digest != nil {
		by.mode = signDigest
	}
	before, known := kept.taken(key)
	if known && (before.mode == signToken || by.mode == signDigest) {
		by = before
	}
	if left, ok := kept.untried(key); ok {
		by = left
	}
	set(by)
	info, err = c.information(ctx, false)
	no = nil
	if errors.As(err, &no) && !no.locked && !known && kept.tries(key) == 0 {
		c.mu.Lock()
		far := c.offset.Abs() > 5*time.Second
		c.mu.Unlock()
		if other := (way{mode: signToken, ours: by.mode == signToken}); by.mode == signDigest || far {
			if c.single {
				defer kept.leave(key, other)
			} else {
				by = other
				set(by)
				second, err2 := c.information(ctx, false)
				var no2 *refusal
				switch {
				case err2 == nil:
					info, err, no = second, nil, nil
				case errors.As(err2, &no2):
					no2.clock = no2.clock || no.clock
					no = no2
				}
			}
		}
	}
	if no != nil {
		why := c.refusedBecause(no)
		kept.refuse(key, why, no.locked)
		return info, why
	}
	var none *notONVIF
	if errors.As(err, &none) {
		return info, fmt.Errorf("the camera at %s: %w", address, err)
	}
	if err != nil && !answered(err) {
		return info, err
	}
	// A fault here is a camera that signs the request in and then does not serve it: it says less of itself.
	kept.accept(key, by)
	var proof *request
	if refusedOpen {
		r := op(c.device, nsDevice, "GetDeviceInformation", "")
		proof = &r
	}
	c.gate.opens(kept, key, proof)
	return info, nil
}

// waiting is the answer to a sign-in that is not tried yet.
func waiting(address string, left time.Duration) error {
	return problem(problemWaiting, address, fmt.Sprintf("the camera at %s refused this user and password: the gateway waits %s before it tries them again, so that the camera does not lock the account (another user or password is tried at once)", address, wait(left)),
		"minutes", fmt.Sprint(int((left+time.Minute-1)/time.Minute)))
}

// refusedBecause words a refused sign-in.
func (c *client) refusedBecause(no *refusal) error {
	address := c.cfg.address()
	c.mu.Lock()
	offset, timed := c.offset, c.timed
	c.mu.Unlock()
	far := timed && offset.Abs() > 5*time.Minute
	switch {
	case no.locked:
		return problem(problemLocked, address, fmt.Sprintf("the camera at %s has locked this account after too many wrong sign-ins: wait until it opens again (often 5 to 30 minutes) or restart the camera, and check the user and the password before then", address))
	case no.clock && far:
		return problem(problemClock, address, fmt.Sprintf("the camera at %s refuses the sign-in for its time, and its clock is off by %s: set the camera's date, time and time zone on its own page, or have it take them from a time server (NTP)", address, off(offset)), "off", off(offset))
	case no.clock:
		return problem(problemClock, address, fmt.Sprintf("the camera at %s refuses the sign-in for its time: set the camera's date, time and time zone on its own page, or have it take them from a time server (NTP)", address))
	}
	text := fmt.Sprintf("the camera at %s refused the user or the password: check both (many cameras keep the accounts for ONVIF apart from those of their own page, and have none until one is added there)", address)
	if far {
		text += fmt.Sprintf("; its clock is also off by %s, for which some cameras refuse every sign-in: set its date and time", off(offset))
	}
	return problem(problemSignIn, address, text)
}

// services are the addresses of the camera's services by namespace, as the gateway reaches them.
func (c *client) services(ctx context.Context) (map[string]*url.URL, error) {
	given := map[string]string{}
	out, err := c.call(ctx, op(nil, nsDevice, "GetServices", "<t:IncludeCapability>false</t:IncludeCapability>"))
	if err != nil && !answered(err) {
		return nil, err
	}
	if err == nil {
		for _, s := range out.all("Service") {
			given[s.str("Namespace")] = s.str("XAddr")
		}
	}
	if len(given) == 0 {
		// A camera from before GetServices.
		if out, err = c.call(ctx, op(nil, nsDevice, "GetCapabilities", "<t:Category>All</t:Category>")); err != nil {
			if !answered(err) {
				return nil, err
			}
			return map[string]*url.URL{}, nil
		}
		k := out.at("Capabilities")
		for ns, path := range map[string][]string{nsDevice: {"Device"}, nsMedia: {"Media"}, nsPTZ: {"PTZ"}, nsEvents: {"Events"}, nsDeviceIO: {"Extension", "DeviceIO"}} {
			if a := k.at(path...).str("XAddr"); a != "" {
				given[ns] = a
			}
		}
	}
	if u, err := url.Parse(given[nsDevice]); err == nil && u.Host != "" {
		c.mu.Lock()
		c.inner = u
		c.mu.Unlock()
	}
	at := map[string]*url.URL{}
	for ns, a := range given {
		if u := c.place(a); u != nil {
			at[ns] = u
		}
	}
	return at, nil
}

// profile is one of the camera's media profiles: a picture it streams.
type profile struct {
	token, name, encoding string
	width, height         int
	source                string // the video source it shows
	ptz                   string // the token of the motor (PTZ node) it turns; "" for none
	hasPTZ                bool
	sound                 string // the codec of its sound; "" for none
}

func (p profile) area() int { return p.width * p.height }

// size is the picture as people name it: 1920 x 1080.
func (p profile) size() string {
	if p.area() == 0 {
		return ""
	}
	return fmt.Sprintf("%d x %d", p.width, p.height)
}

const maxProfiles = 256

func profileOf(p, conf, source, encoder, sound, ptz *node) profile {
	w, _ := encoder.num("Resolution", "Width")
	h, _ := encoder.num("Resolution", "Height")
	return profile{token: p.attr("token"), name: tidy(p.str("Name")), encoding: tidy(encoder.str("Encoding")),
		width: int(min(max(w, 0), 1e5)), height: int(min(max(h, 0), 1e5)), source: source.str("SourceToken"),
		ptz: ptz.str("NodeToken"), hasPTZ: ptz != nil && conf != nil,
		sound: tidy(sound.str("Encoding"))}
}

// profiles are the camera's media profiles, by Media2 where it has it and by Media where it has not. `second` says
// which one answered.
func (c *client) profiles(ctx context.Context, at map[string]*url.URL) (list []profile, second bool, err error) {
	if u := at[nsMedia2]; u != nil {
		out, err := c.call(ctx, op(u, nsMedia2, "GetProfiles", "<t:Type>All</t:Type>"))
		if err != nil && (!answered(err) || at[nsMedia] == nil) {
			return nil, true, err
		}
		for _, p := range out.all("Profiles") {
			if k := p.at("Configurations"); p.attr("token") != "" && len(list) < maxProfiles {
				list = append(list, profileOf(p, k, k.at("VideoSource"), k.at("VideoEncoder"), k.at("AudioEncoder"), k.at("PTZ")))
			}
		}
		if len(list) > 0 || at[nsMedia] == nil {
			return list, true, nil
		}
	}
	u := at[nsMedia]
	if u == nil {
		return nil, false, nil
	}
	out, err := c.call(ctx, op(u, nsMedia, "GetProfiles", ""))
	if err != nil {
		return nil, false, err
	}
	for _, p := range out.all("Profiles") {
		if p.attr("token") != "" && len(list) < maxProfiles {
			list = append(list, profileOf(p, p, p.at("VideoSourceConfiguration"), p.at("VideoEncoderConfiguration"), p.at("AudioEncoderConfiguration"), p.at("PTZConfiguration")))
		}
	}
	return list, false, nil
}

// choose is the profile named by `want`, or without one the main or the small picture: the largest, the smallest of
// the same video source. A profile that streams video as such comes before one of single pictures (JPEG).
func choose(list []profile, want string, small bool, main *profile) (*profile, error) {
	if want != "" {
		for i := range list {
			if list[i].token == want {
				return &list[i], nil
			}
		}
		var have []string
		for _, p := range list {
			have = append(have, strings.TrimSpace(p.token+" "+p.size()))
		}
		return nil, fmt.Errorf("the camera has no media profile %q: it has %s", want, strings.Join(have, ", "))
	}
	var fit []*profile
	for i := range list {
		p := &list[i]
		if p.area() > 0 && (main == nil || p.source == main.source) {
			fit = append(fit, p)
		}
	}
	if film := slices.DeleteFunc(slices.Clone(fit), func(p *profile) bool { return strings.EqualFold(p.encoding, "JPEG") }); len(film) > 0 {
		fit = film
	}
	if len(fit) == 0 {
		// No sizes told: cameras list the main picture first, the small one next.
		if small && len(list) > 1 && (main == nil || main.token == list[0].token) {
			return &list[1], nil
		}
		if main != nil {
			return main, nil
		}
		if len(list) > 0 {
			return &list[0], nil
		}
		return nil, nil
	}
	best := fit[0]
	for _, p := range fit[1:] {
		if small && p.area() < best.area() || !small && p.area() > best.area() {
			best = p
		}
	}
	return best, nil
}

// streamURI is the RTSP address of a profile, as the camera gives it.
func (c *client) streamURI(ctx context.Context, at map[string]*url.URL, second bool, token string) (string, error) {
	if second {
		out, err := c.call(ctx, op(at[nsMedia2], nsMedia2, "GetStreamUri", "<t:Protocol>RTSP</t:Protocol><t:ProfileToken>"+esc(token)+"</t:ProfileToken>"))
		if err == nil || !answered(err) || at[nsMedia] == nil {
			return out.str("Uri"), err
		}
	}
	out, err := c.call(ctx, op(at[nsMedia], nsMedia, "GetStreamUri", "<t:StreamSetup><tt:Stream>RTP-Unicast</tt:Stream><tt:Transport><tt:Protocol>RTSP</tt:Protocol></tt:Transport></t:StreamSetup><t:ProfileToken>"+
		esc(token)+"</t:ProfileToken>"))
	return out.str("MediaUri", "Uri"), err
}

// snapshotURI is the address a profile's still picture is fetched from.
func (c *client) snapshotURI(ctx context.Context, at map[string]*url.URL, second bool, token string) (string, error) {
	inner := "<t:ProfileToken>" + esc(token) + "</t:ProfileToken>"
	if second {
		out, err := c.call(ctx, op(at[nsMedia2], nsMedia2, "GetSnapshotUri", inner))
		if err == nil || !answered(err) || at[nsMedia] == nil {
			return out.str("Uri"), err
		}
	}
	out, err := c.call(ctx, op(at[nsMedia], nsMedia, "GetSnapshotUri", inner))
	return out.str("MediaUri", "Uri"), err
}

// output is one of the camera's relay outputs.
type output struct {
	token string
	// reverts: the output goes back by itself after a time (monostable)
	reverts bool
}

const maxOutputs = 256

// outputs are the camera's relay outputs, and the service that switches them: the device service, or the device I/O
// service of a camera that has them there (its requests are the device service's own).
func (c *client) outputs(ctx context.Context, at map[string]*url.URL) (list []output, service *url.URL, err error) {
	for _, s := range []*url.URL{c.device, at[nsDeviceIO]} {
		if s == nil {
			continue
		}
		out, e := c.call(ctx, op(s, nsDevice, "GetRelayOutputs", ""))
		if e != nil {
			if !answered(e) {
				return nil, nil, e
			}
			err = e
			continue
		}
		for _, r := range out.all("RelayOutputs") {
			if t := r.attr("token"); t != "" && len(list) < maxOutputs {
				list = append(list, output{token: t, reverts: strings.EqualFold(r.str("Properties", "Mode"), "Monostable")})
			}
		}
		if len(list) > 0 {
			return list, s, nil
		}
		err = nil
	}
	return nil, nil, err
}

// setOutput switches a relay output on (active) or off.
func (c *client) setOutput(ctx context.Context, service *url.URL, token string, on bool) error {
	state := "inactive"
	if on {
		state = "active"
	}
	_, err := c.call(ctx, op(service, nsDevice, "SetRelayOutputState", "<t:RelayOutputToken>"+esc(token)+"</t:RelayOutputToken><t:LogicalState>"+state+"</t:LogicalState>"))
	return err
}
