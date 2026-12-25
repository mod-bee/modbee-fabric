// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// kind is what an address names.
type kind int

const (
	kindOnline   kind = iota
	kindMotion        // motion
	kindEvent         // event/<topic>
	kindInfo          // info/maker|model|firmware|serial
	kindStream        // stream/main|small
	kindProfile       // stream/profile/<token>
	kindSnapshot      // snapshot
	kindPosition      // ptz/pan|tilt|zoom
	kindMoving        // ptz/moving
	kindMove          // ptz/move
	kindStop          // ptz/stop
	kindPreset        // ptz/preset
	kindOutput        // output/<token>
)

// address is a point's address, parsed: its kind and the name behind it (a topic, a token, pan).
type address struct {
	kind kind
	name string
}

// fixed are the addresses that are one word each.
var fixed = map[string]address{
	"online": {kindOnline, ""}, "motion": {kindMotion, ""}, "snapshot": {kindSnapshot, ""},
	"info/maker": {kindInfo, "maker"}, "info/model": {kindInfo, "model"}, "info/firmware": {kindInfo, "firmware"}, "info/serial": {kindInfo, "serial"},
	"stream/main": {kindStream, "main"}, "stream/small": {kindStream, "small"},
	"ptz/pan": {kindPosition, "pan"}, "ptz/tilt": {kindPosition, "tilt"}, "ptz/zoom": {kindPosition, "zoom"},
	"ptz/moving": {kindMoving, ""}, "ptz/move": {kindMove, ""}, "ptz/stop": {kindStop, ""}, "ptz/preset": {kindPreset, ""},
}

const (
	eventPrefix   = "event/"
	profilePrefix = "stream/profile/"
	outputPrefix  = "output/"
	maxToken      = 128 // characters
	maxTopic      = 512
)

// topicForm is a topic: names joined by slashes, each with or without its namespace's prefix.
var topicForm = regexp.MustCompile(`^(?:[A-Za-z_][\w.-]*:)?[A-Za-z_][\w.-]*(?:/(?:[A-Za-z_][\w.-]*:)?[A-Za-z_][\w.-]*)*$`)

// addressOf parses an address, or says what an address is.
func addressOf(s string) (address, error) {
	s = strings.TrimSpace(s)
	if a, ok := fixed[s]; ok {
		return a, nil
	}
	if t, ok := strings.CutPrefix(s, eventPrefix); ok {
		if topicForm.MatchString(t) && len(t) <= maxTopic {
			return address{kindEvent, topicPath(t)}, nil
		}
		return address{}, fmt.Errorf("%q is not an event of a camera (event/RuleEngine/CellMotionDetector/Motion)", s)
	}
	for prefix, k := range map[string]kind{profilePrefix: kindProfile, outputPrefix: kindOutput} {
		if t, ok := strings.CutPrefix(s, prefix); ok {
			if t == "" || !isToken(t) {
				return address{}, fmt.Errorf("%q names no token of the camera's", s)
			}
			return address{k, t}, nil
		}
	}
	return address{}, fmt.Errorf("%q is not a camera's address (online, motion, event/…, info/model, stream/main, snapshot, ptz/pan, ptz/move, output/…)", s)
}

func isToken(t string) bool {
	return utf8.RuneCountInString(t) <= maxToken && !strings.ContainsFunc(t, unicode.IsControl)
}

func (a address) String() string {
	switch a.kind {
	case kindEvent:
		return eventPrefix + a.name
	case kindProfile:
		return profilePrefix + a.name
	case kindOutput:
		return outputPrefix + a.name
	}
	for s, f := range fixed {
		if f == a {
			return s
		}
	}
	return ""
}

// topicPath is an event's topic without its namespaces' prefixes, which each camera chooses:
// tns1:RuleEngine/CellMotionDetector/Motion is RuleEngine/CellMotionDetector/Motion.
func topicPath(t string) string {
	parts := strings.Split(strings.TrimSpace(t), "/")
	for i, p := range parts {
		parts[i] = p[strings.LastIndex(p, ":")+1:]
	}
	return strings.Join(parts, "/")
}

// isMotion: a topic that tells of motion. Cameras name it in several ways (RuleEngine/CellMotionDetector/Motion,
// RuleEngine/MotionRegionDetector/Motion, VideoSource/MotionAlarm), all with the word in a part of the topic.
func isMotion(topic string) bool { return strings.Contains(strings.ToLower(topic), "motion") }

// events: the value comes with the camera's events.
func (a address) events() bool {
	return a.kind == kindMotion || a.kind == kindEvent || a.kind == kindOutput
}

// command: the point is written only.
func (a address) command() bool {
	return a.kind == kindMove || a.kind == kindStop || a.kind == kindPreset
}

func (a address) writable() bool { return a.command() || a.kind == kindOutput }

var anyType = []pb.WireType{pb.WireType_BOOL, pb.WireType_STRING, pb.WireType_JSON, pb.WireType_INT32, pb.WireType_INT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64}

// wireTypes are the types a kind's value has, its own first.
func (a address) wireTypes() []pb.WireType {
	switch a.kind {
	case kindOnline, kindMotion, kindMoving, kindStop, kindOutput:
		return []pb.WireType{pb.WireType_BOOL}
	case kindPosition:
		return []pb.WireType{pb.WireType_FLOAT64, pb.WireType_FLOAT32}
	case kindMove:
		return []pb.WireType{pb.WireType_JSON, pb.WireType_STRING}
	case kindEvent:
		return anyType
	}
	return []pb.WireType{pb.WireType_STRING}
}

var typeNames = map[pb.WireType]string{pb.WireType_BOOL: "true or false", pb.WireType_STRING: "text", pb.WireType_JSON: "a structure",
	pb.WireType_FLOAT64: "a number (float64)", pb.WireType_FLOAT32: "a number (float32)"}

// Validate checks a point's address and type and returns the address as it is kept.
func (*Protocol) Validate(it *pb.Item) (string, error) {
	a, err := addressOf(it.GetAddress())
	if err != nil {
		return "", err
	}
	if types := a.wireTypes(); !slices.Contains(types, it.GetWireType()) {
		if a.kind == kindEvent {
			return "", errors.New("an event is read as true or false, a number, text or a structure")
		}
		return "", fmt.Errorf("%s is %s, not %s", a, typeNames[types[0]], strings.ToLower(it.GetWireType().String()))
	}
	if drv.Count(it) > 1 {
		return "", errors.New("a camera's point is one value")
	}
	return a.String(), nil
}

// Command: ptz/move and ptz/preset act with what is written, ptz/stop when it is told to; an output is a state the
// camera keeps.
func (*Protocol) Command(it *pb.Item) drv.Command {
	a, err := addressOf(it.GetAddress())
	switch {
	case err != nil:
		return drv.NotCommand
	case a.kind == kindStop:
		return drv.Trigger
	case a.command():
		return drv.Control
	}
	return drv.NotCommand
}
