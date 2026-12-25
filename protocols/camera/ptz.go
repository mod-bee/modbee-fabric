// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// moveFor is how long one ptz/move turns the camera. Whoever keeps it turning writes again within that time; when the
// writes stop coming, for whatever reason, the camera stops by the Timeout it was given and by the gateway's own stop.
var moveFor = 2 * time.Second

// stopTries is how often a stop is sent until the camera takes it.
const stopTries = 3

const maxPresets = 1024

// speed is a ptz/move's value: how fast each axis turns, -1 to 1.
type speed struct{ pan, tilt, zoom float64 }

// speedOf reads a ptz/move's value: {"pan": 0.5, "tilt": 0, "zoom": 0}, an axis left out standing still.
func speedOf(v any) (speed, error) {
	var raw []byte
	switch x := v.(type) {
	case string:
		raw = []byte(x)
	default:
		raw, _ = json.Marshal(x)
	}
	const form = `{"pan": 0.5, "tilt": 0, "zoom": 0}, each from -1 to 1`
	var s struct{ Pan, Tilt, Zoom *float64 }
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	err := d.Decode(&s)
	if err == nil {
		if _, more := d.Token(); !errors.Is(more, io.EOF) {
			err = errors.New("more follows")
		}
	}
	if err != nil || s.Pan == nil && s.Tilt == nil && s.Zoom == nil {
		return speed{}, errors.New("a move is a structure of speeds: " + form)
	}
	out := [3]float64{}
	for i, p := range []*float64{s.Pan, s.Tilt, s.Zoom} {
		if p == nil {
			continue
		}
		if math.IsNaN(*p) || *p < -1 || *p > 1 {
			return speed{}, fmt.Errorf("a speed of %g is out of range: a move is %s", *p, form)
		}
		out[i] = *p
	}
	return speed{out[0], out[1], out[2]}, nil
}

// motor is the camera's pan, tilt and zoom. Moves and stops go one at a time, so that a stop never overtakes the move
// it ends nor ends a later one.
type motor struct {
	c       *client
	at      *url.URL // the PTZ service
	profile string   // the media profile it is turned by
	node    string   // the motor's token

	mu     sync.Mutex
	turn   int // counts moves and stops: a stop that was due for an earlier one is dropped
	moving bool
	due    *time.Timer
	// span is the Timeout given to the camera: moveFor, or the nearest the camera takes
	span time.Duration

	known   sync.Mutex
	asked   bool
	panTilt bool
	zoom    bool
	presets int
}

// abilities asks once what the motor can turn: a camera may offer the service and have no motor.
func (m *motor) abilities(ctx context.Context) (panTilt, zoom bool, err error) {
	if m == nil {
		return false, false, nil
	}
	m.known.Lock()
	defer m.known.Unlock()
	if m.asked {
		return m.panTilt, m.zoom, nil
	}
	out, err := m.c.call(ctx, op(m.at, nsPTZ, "GetNodes", ""))
	if err != nil {
		return false, false, err
	}
	nodes := out.all("PTZNode")
	for _, n := range nodes {
		if m.node != "" && n.attr("token") != m.node && len(nodes) > 1 {
			continue
		}
		s := n.at("SupportedPTZSpaces")
		m.panTilt = m.panTilt || s.at("ContinuousPanTiltVelocitySpace") != nil
		m.zoom = m.zoom || s.at("ContinuousZoomVelocitySpace") != nil
		if p, ok := n.num("MaximumNumberOfPresets"); ok {
			m.presets = max(m.presets, int(min(max(p, 0), 1e5)))
		}
	}
	m.asked = true
	return m.panTilt, m.zoom, nil
}

var errNoMotor = errors.New("this camera has no motor to turn it")

// move turns the camera for moveFor.
func (m *motor) move(ctx context.Context, s speed) error {
	panTilt, zoom, err := m.abilities(ctx)
	switch {
	case err != nil:
		return err
	case !panTilt && !zoom:
		return errNoMotor
	case !panTilt && (s.pan != 0 || s.tilt != 0):
		return errors.New("this camera zooms only: it does not pan or tilt")
	case !zoom && s.zoom != 0:
		return errors.New("this camera pans and tilts only: it does not zoom")
	case s == speed{}:
		return m.stop(ctx)
	}
	var v string
	if panTilt {
		v += `<tt:PanTilt x="` + number(s.pan) + `" y="` + number(s.tilt) + `"/>`
	}
	if zoom {
		v += `<tt:Zoom x="` + number(s.zoom) + `"/>`
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	send := func() error {
		_, err := m.c.call(ctx, op(m.at, nsPTZ, "ContinuousMove", "<t:ProfileToken>"+esc(m.profile)+"</t:ProfileToken><t:Velocity>"+v+"</t:Velocity><t:Timeout>"+
			durationText(m.span)+"</t:Timeout>"))
		return err
	}
	if m.span == 0 {
		m.span = moveFor
	}
	err = send()
	var f *fault
	if errors.As(err, &f) && f.has("TimeoutNotSupported") {
		if d, ok := m.nearest(ctx); ok && d != m.span {
			m.span = d
			err = send()
		}
	}
	var gone *silence
	if err != nil && !errors.As(err, &gone) && !errors.Is(err, context.Canceled) {
		return err // not turned by this: a move still running keeps its stop
	}
	m.turn++
	m.moving = true
	after := moveFor
	if err != nil {
		after = 0 // the camera may have taken it: it is not left turning on a doubt
	}
	turn := m.turn
	if m.due != nil {
		m.due.Stop()
	}
	m.due = time.AfterFunc(after, func() { m.halt(turn) })
	return err
}

// nearest is the time nearest to moveFor that the camera takes as a move's Timeout.
func (m *motor) nearest(ctx context.Context) (time.Duration, bool) {
	out, err := m.c.call(ctx, op(m.at, nsPTZ, "GetConfigurations", ""))
	if err != nil {
		return 0, false
	}
	for _, k := range out.all("PTZConfiguration") {
		if m.node != "" && k.str("NodeToken") != m.node {
			continue
		}
		o, err := m.c.call(ctx, op(m.at, nsPTZ, "GetConfigurationOptions", "<t:ConfigurationToken>"+esc(k.attr("token"))+"</t:ConfigurationToken>"))
		if err != nil {
			return 0, false
		}
		low, ok1 := durationOf(o.str("PTZConfigurationOptions", "PTZTimeout", "Min"))
		high, ok2 := durationOf(o.str("PTZConfigurationOptions", "PTZTimeout", "Max"))
		if ok1 && ok2 && low <= high {
			return min(max(moveFor, low), high), true
		}
		return 0, false
	}
	return 0, false
}

// halt ends the move `turn` counted, unless another move or a stop came since.
func (m *motor) halt(turn int) {
	for try := range stopTries {
		if try > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		m.mu.Lock()
		if m.turn != turn || !m.moving {
			m.mu.Unlock()
			return
		}
		err := m.sendStop(context.Background())
		if err == nil {
			m.moving = false
		}
		m.mu.Unlock()
		if err == nil {
			return
		}
	}
}

// stop stops the camera now.
func (m *motor) stop(ctx context.Context) error {
	if m == nil {
		return errNoMotor
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.sendStop(ctx)
	if err == nil {
		m.turn++
		m.moving = false
		if m.due != nil {
			m.due.Stop()
		}
	}
	return err
}

// sendStop stops every axis: a move of no speed does the same on a camera that refuses the stop. Under m.mu.
func (m *motor) sendStop(ctx context.Context) error {
	who := "<t:ProfileToken>" + esc(m.profile) + "</t:ProfileToken>"
	_, err := m.c.call(ctx, op(m.at, nsPTZ, "Stop", who+"<t:PanTilt>true</t:PanTilt><t:Zoom>true</t:Zoom>"))
	var f *fault
	if !errors.As(err, &f) {
		return err
	}
	m.known.Lock()
	panTilt, zoom := m.panTilt, m.zoom
	m.known.Unlock()
	v := ""
	if panTilt {
		v += `<tt:PanTilt x="0" y="0"/>`
	}
	if zoom {
		v += `<tt:Zoom x="0"/>`
	}
	if v == "" {
		return err
	}
	if _, err2 := m.c.call(ctx, op(m.at, nsPTZ, "ContinuousMove", who+"<t:Velocity>"+v+"</t:Velocity>")); err2 == nil {
		return nil
	}
	return err
}

// close stops a camera that this connection left turning.
func (m *motor) close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.due != nil {
		m.due.Stop()
	}
	if m.moving {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = m.sendStop(ctx)
		m.moving = false
	}
}

// preset is a position the camera keeps.
type preset struct{ token, name string }

func (m *motor) list(ctx context.Context) ([]preset, error) {
	out, err := m.c.call(ctx, op(m.at, nsPTZ, "GetPresets", "<t:ProfileToken>"+esc(m.profile)+"</t:ProfileToken>"))
	if err != nil {
		return nil, err
	}
	var list []preset
	for _, p := range out.all("Preset") {
		if t := p.attr("token"); t != "" && len(list) < maxPresets {
			list = append(list, preset{token: t, name: tidy(p.str("Name"))})
		}
	}
	return list, nil
}

// recall turns the camera to a preset.
func (m *motor) recall(ctx context.Context, token string) error {
	if m == nil {
		return errNoMotor
	}
	if token == "" || !isToken(token) {
		return errors.New("a preset is named by its token: browse the camera for the ones it has")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.c.call(ctx, op(m.at, nsPTZ, "GotoPreset", "<t:ProfileToken>"+esc(m.profile)+"</t:ProfileToken><t:PresetToken>"+esc(token)+"</t:PresetToken>"))
	var f *fault
	switch {
	case errors.As(err, &f) && f.has("NoToken", "NoEntity", "InvalidArgVal"):
		return fmt.Errorf("the camera has no preset %q: browse it for the ones it has", token)
	case err == nil && m.moving:
		// The camera now goes to its preset: the stop that was due for the move before would hold it on its way.
		m.turn++
		m.moving = false
		if m.due != nil {
			m.due.Stop()
		}
	}
	return err
}

// place is where the camera looks: each value nil where the camera does not tell it.
type place struct {
	pan, tilt, zoom *float64
	moving          *bool
}

func (m *motor) where(ctx context.Context) (place, error) {
	var p place
	out, err := m.c.call(ctx, op(m.at, nsPTZ, "GetStatus", "<t:ProfileToken>"+esc(m.profile)+"</t:ProfileToken>"))
	if err != nil {
		return p, err
	}
	s := out.at("PTZStatus")
	axis := func(name, attr string) *float64 {
		f, err := strconv.ParseFloat(s.at("Position", name).attr(attr), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return &f
	}
	p.pan, p.tilt, p.zoom = axis("PanTilt", "x"), axis("PanTilt", "y"), axis("Zoom", "x")
	for _, a := range []string{"PanTilt", "Zoom"} {
		if v := s.str("MoveStatus", a); v == "MOVING" || v == "IDLE" {
			on := v == "MOVING" || p.moving != nil && *p.moving
			p.moving = &on
		}
	}
	return p, nil
}

// number is a speed as a request holds it.
func number(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
