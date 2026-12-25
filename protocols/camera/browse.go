// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"sort"
	"strings"
	"unicode"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Browse lists what this camera has, one level at a time: its presence, its events, its streams, and its motor and
// outputs where there are any.
func (k *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := strings.Trim(strings.TrimSpace(req.GetFrom()), "/")
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 2000
	}
	list, err := k.level(ctx, from)
	if err != nil {
		return err
	}
	for _, n := range list[:min(limit, len(list))] {
		n.Parent = from
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

// point is a browsed point, of its address's own type.
func point(address, name string, w drv.Words) *pb.BrowseNode {
	a, _ := addressOf(address)
	return drv.Described(&pb.BrowseNode{Address: address, Name: name, Readable: !a.command(), Writable: a.writable(), WireType: a.wireTypes()[0]}, w)
}

func folder(address, name string, w drv.Words) *pb.BrowseNode {
	return drv.Described(&pb.BrowseNode{Address: address, Name: name, HasChildren: true}, w)
}

func (k *conn) level(ctx context.Context, from string) ([]*pb.BrowseNode, error) {
	if k.c == nil {
		return k.streamsOnly(from), nil
	}
	switch from {
	case "":
		return k.top(ctx)
	case "info":
		var out []*pb.BrowseNode
		for _, i := range []struct{ key, name, value string }{{"maker", "Maker", k.info.maker}, {"model", "Model", k.info.model},
			{"firmware", "Firmware", k.info.firmware}, {"serial", "Serial number", k.info.serial}} {
			if i.value != "" {
				out = append(out, point("info/"+i.key, i.name, drv.Say("{value}", "value", i.value)))
			}
		}
		return out, nil
	case "stream":
		return k.streams(), nil
	case "stream/profile":
		var out []*pb.BrowseNode
		for _, p := range k.list {
			if isToken(p.token) {
				out = append(out, point(profilePrefix+p.token, firstOf(p.name, p.token), picture(p)))
			}
		}
		return out, nil
	case "event":
		return k.eventPoints(ctx)
	case "ptz":
		return k.motorPoints(ctx)
	case "output":
		list, _, err := k.outputs(ctx)
		if err = k.lost(ctx, err); err != nil {
			return nil, err
		}
		var out []*pb.BrowseNode
		for _, o := range list {
			w := drv.Say("Switches the output on or off")
			if o.reverts {
				w = drv.Say("Switches the output on; it goes off by itself after the time set in the camera")
			}
			if isToken(o.token) {
				out = append(out, point(outputPrefix+o.token, "Output "+o.token, w))
			}
		}
		return out, nil
	}
	return nil, nil
}

func (k *conn) top(ctx context.Context) ([]*pb.BrowseNode, error) {
	out := []*pb.BrowseNode{point("online", "Online", drv.Say("The camera answers"))}
	topics, known := k.ev.knows()
	if !known {
		var err error
		if topics, err = k.declared(ctx); err != nil {
			return nil, err
		}
	}
	for _, t := range topics {
		if isMotion(t.topic) {
			out = append(out, point("motion", "Motion", drv.Say("The camera sees something move, by any of its motion events")))
			break
		}
	}
	out = append(out, folder("info", "Camera", drv.Say("Maker, model, firmware and serial number")))
	if len(k.list) > 0 {
		out = append(out, folder("stream", "Streams", drv.Say("The addresses of the camera's pictures")),
			point("snapshot", "Snapshot address", drv.Say("Where a still picture is fetched from, with the camera's sign-in")))
	}
	if len(topics) > 0 {
		out = append(out, folder("event", "Events", drv.Say("What the camera tells as it happens")))
	}
	panTilt, zoom, err := k.motor.abilities(ctx)
	if err = k.lost(ctx, err); err != nil {
		return nil, err
	}
	if panTilt || zoom {
		out = append(out, folder("ptz", "Pan, tilt and zoom", drv.Say("Where the camera looks, and its moves")))
	}
	outs, _, err := k.outputs(ctx)
	if err = k.lost(ctx, err); err != nil {
		return nil, err
	}
	if len(outs) > 0 {
		out = append(out, folder("output", "Outputs", drv.Say("The camera's relay outputs")))
	}
	return out, nil
}

// streams are the main and the small picture, and the profiles they are chosen from.
func (k *conn) streams() []*pb.BrowseNode {
	var out []*pb.BrowseNode
	if k.main != nil {
		out = append(out, point("stream/main", "Main stream", picture(*k.main)))
	}
	if k.small != nil {
		out = append(out, point("stream/small", "Small stream", picture(*k.small)))
	}
	if len(k.list) > 0 {
		out = append(out, folder("stream/profile", "All profiles", drv.Say("Every picture the camera is set up to stream")))
	}
	return out
}

// streamsOnly is what a camera reached by its RTSP addresses has.
func (k *conn) streamsOnly(from string) []*pb.BrowseNode {
	switch from {
	case "":
		return []*pb.BrowseNode{point("online", "Online", drv.Say("The camera answers")), folder("stream", "Streams", drv.Say("The addresses of the camera's pictures"))}
	case "stream":
		return []*pb.BrowseNode{point("stream/main", "Main stream", drv.Words{}), point("stream/small", "Small stream", drv.Words{})}
	}
	return nil
}

// picture words a profile's picture: 1920 x 1080, H264.
func picture(p profile) drv.Words {
	switch {
	case p.size() == "":
		return drv.Say("Profile {profile}", "profile", firstOf(p.name, p.token))
	case p.encoding == "":
		return drv.Say("Profile {profile}: {size}", "profile", firstOf(p.name, p.token), "size", p.size())
	}
	return drv.Say("Profile {profile}: {size}, {encoding}", "profile", firstOf(p.name, p.token), "size", p.size(), "encoding", p.encoding)
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return tidy(b)
}

// declared are the topics the camera says it has; none for a camera that refuses to say.
func (k *conn) declared(ctx context.Context) ([]topicKind, error) {
	if k.ev.at == nil {
		return nil, nil
	}
	list, err := k.c.topics(ctx, k.ev.at)
	return list, k.lost(ctx, err)
}

func (k *conn) eventPoints(ctx context.Context) ([]*pb.BrowseNode, error) {
	list, err := k.declared(ctx)
	if err != nil {
		return nil, err
	}
	var out []*pb.BrowseNode
	for _, t := range list {
		w := drv.Say("Happens, and does not say what of")
		switch {
		case len(t.data) > 0 && len(t.source) > 0:
			w = drv.Say("Tells {data}, for each {source}", "data", strings.Join(t.data, ", "), "source", strings.Join(t.source, ", "))
		case len(t.data) > 0:
			w = drv.Say("Tells {data}", "data", strings.Join(t.data, ", "))
		}
		n := point(eventPrefix+t.topic, topicName(t.topic), w)
		if !t.yesNo && len(t.data) > 0 {
			n.WireType = pb.WireType_JSON
		}
		out = append(out, n)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// topicNames are the standard topics under the names people know them by.
var topicNames = map[string]string{
	"RuleEngine/CellMotionDetector/Motion":   "Motion in the picture",
	"RuleEngine/MotionRegionDetector/Motion": "Motion in a region",
	"VideoSource/MotionAlarm":                "Motion alarm",
	"Device/Trigger/DigitalInput":            "Digital input",
	"Device/Trigger/Relay":                   "Output switched",
	"RuleEngine/LineDetector/Crossed":        "Line crossed",
	"RuleEngine/FieldDetector/ObjectsInside": "Something in a field",
}

// topicName is a topic in words: its last two parts, their joined words apart
// (RuleEngine/TamperDetector/Tamper is Tamper detector: tamper).
func topicName(topic string) string {
	if n := topicNames[topic]; n != "" {
		return n
	}
	parts := strings.Split(topic, "/")
	last := words(parts[len(parts)-1])
	if len(parts) == 1 {
		return last
	}
	return words(parts[len(parts)-2]) + ": " + strings.ToLower(last)
}

// words takes joined words apart: CellMotionDetector is Cell motion detector.
func words(s string) string {
	var b strings.Builder
	r := []rune(s)
	for i, c := range r {
		if c == '_' || c == '-' {
			c = ' '
		}
		if i > 0 && unicode.IsUpper(c) && (unicode.IsLower(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
			if r[i-1] != '_' && r[i-1] != '-' {
				b.WriteRune(' ')
			}
			if i+1 < len(r) && unicode.IsLower(r[i+1]) {
				c = unicode.ToLower(c)
			}
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (k *conn) motorPoints(ctx context.Context) ([]*pb.BrowseNode, error) {
	panTilt, zoom, err := k.motor.abilities(ctx)
	if err = k.lost(ctx, err); err != nil {
		return nil, err
	}
	if !panTilt && !zoom {
		return nil, nil
	}
	where, err := k.position(ctx)
	if err != nil {
		return nil, err
	}
	var out []*pb.BrowseNode
	if where.pan != nil {
		out = append(out, point("ptz/pan", "Pan", drv.Say("Where the camera looks, left to right (-1 to 1 on most)")))
	}
	if where.tilt != nil {
		out = append(out, point("ptz/tilt", "Tilt", drv.Say("Where the camera looks, down to up (-1 to 1 on most)")))
	}
	if where.zoom != nil {
		out = append(out, point("ptz/zoom", "Zoom", drv.Say("How near the camera looks, wide to close (0 to 1 on most)")))
	}
	if where.moving != nil {
		out = append(out, point("ptz/moving", "Moving", drv.Say("The camera turns or zooms now")))
	}
	out = append(out,
		point("ptz/move", "Move", drv.Say("Turns the camera at the speeds written, pan, tilt and zoom from -1 to 1, for {seconds} seconds: write again to keep it turning", "seconds", number(moveFor.Seconds()))),
		point("ptz/stop", "Stop", drv.Say("Stops the camera")))
	presets, err := k.motor.list(ctx)
	if err = k.lost(ctx, err); err != nil {
		return nil, err
	}
	if len(presets) > 0 {
		n := point("ptz/preset", "Go to preset", drv.Say("Turns the camera to one of its {count} presets", "count", len(presets)))
		n.ValueTexts = &pb.ValueTexts{Mode: "value"}
		for _, p := range presets {
			n.ValueTexts.Entries = append(n.ValueTexts.Entries, &pb.ValueText{Value: p.token, Text: firstOf(p.name, p.token)})
		}
		out = append(out, n)
	}
	return out, nil
}
