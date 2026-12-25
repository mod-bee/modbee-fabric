// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package standin

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/sps"
)

// Film is a short video that a stream sends in a loop. Its pictures are sent in the order they are in the file, so an
// H.264 one has none that lean on a later one (B pictures).
type Film struct {
	Codec         string // H264 or VP8
	Width, Height int

	pictures []picture
	length   time.Duration
	sps, pps []byte // H.264's parameter sets
}

// picture is one of a film: its units (H.264) or itself whole (VP8), and when it is shown.
type picture struct {
	units [][]byte
	at    time.Duration
	key   bool
}

// LoadFilm reads an H.264 file (Annex B), shown at `fps`, or a VP8 one (IVF), shown at its own times.
func LoadFilm(path string, fps float64) (*Film, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the film the person names
	if err != nil {
		return nil, err
	}
	f, err := ParseFilm(raw, fps)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// ParseFilm is LoadFilm for a film in memory.
func ParseFilm(raw []byte, fps float64) (*Film, error) {
	var f *Film
	var err error
	if bytes.HasPrefix(raw, []byte("DKIF")) {
		f, err = parseIVF(raw)
	} else {
		f, err = parseH264(raw, fps)
	}
	if err != nil {
		return nil, err
	}
	// A viewer begins at a key picture, so the film does.
	for len(f.pictures) > 0 && !f.pictures[0].key {
		f.pictures = f.pictures[1:]
	}
	if len(f.pictures) == 0 {
		return nil, errors.New("the film has no key picture")
	}
	first := f.pictures[0].at
	for i := range f.pictures {
		f.pictures[i].at -= first
		if i > 0 && f.pictures[i].at <= f.pictures[i-1].at {
			return nil, errors.New("the film's pictures are not in the order of their times")
		}
	}
	// The last picture is shown as long as the others.
	n := len(f.pictures)
	f.length = 40 * time.Millisecond
	if fps > 0 && f.Codec == "H264" {
		f.length = time.Duration(float64(n) / fps * float64(time.Second))
	} else if n > 1 {
		f.length = f.pictures[n-1].at * time.Duration(n) / time.Duration(n-1)
	}
	return f, nil
}

func parseH264(raw []byte, fps float64) (*Film, error) {
	if fps <= 0 || fps > 240 {
		return nil, errors.New("a rate is needed for an H.264 film, up to 240 pictures a second")
	}
	f := &Film{Codec: "H264"}
	var now picture
	shown := false // `now` has a part of a picture
	next := func() {
		if shown {
			now.at = time.Duration(float64(len(f.pictures)) / fps * float64(time.Second))
			f.pictures = append(f.pictures, now)
			now, shown = picture{}, false
		}
	}
	for _, u := range units(raw) {
		switch kind := u[0] & 31; kind {
		case 1, 5:
			if len(u) > 1 && u[1]&0x80 != 0 { // the first part of a picture
				next()
			}
			shown, now.key = true, now.key || kind == 5
		case 7:
			next()
			if f.sps == nil {
				f.sps = u
			}
		case 8:
			next()
			if f.pps == nil {
				f.pps = u
			}
		case 6:
			next()
		case 9: // tells that a picture begins, which RTP does its own way
			next()
			continue
		default:
			continue
		}
		now.units = append(now.units, u)
	}
	next()
	if len(f.sps) < 4 || f.pps == nil {
		return nil, errors.New("no H.264 film in Annex B form: it has no parameter sets")
	}
	f.Width, f.Height = sps.H264(f.sps)
	return f, nil
}

// units are the parts of an Annex B file, between its start codes (00 00 01).
func units(raw []byte) [][]byte {
	var out [][]byte
	code := []byte{0, 0, 1}
	at := bytes.Index(raw, code)
	for at >= 0 {
		raw = raw[at+3:]
		at = bytes.Index(raw, code)
		u := raw
		if at >= 0 {
			u = raw[:at]
		}
		if u = bytes.TrimRight(u, "\x00"); len(u) > 0 {
			out = append(out, u)
		}
	}
	return out
}

func parseIVF(raw []byte) (*Film, error) {
	if len(raw) < 32 || string(raw[8:12]) != "VP80" {
		return nil, errors.New("an IVF film must hold VP8")
	}
	le := binary.LittleEndian
	head, rate, scale := int(le.Uint16(raw[6:])), uint64(le.Uint32(raw[16:])), uint64(le.Uint32(raw[20:]))
	if head < 32 || head > len(raw) || rate == 0 || scale == 0 {
		return nil, errors.New("the IVF film's header is damaged")
	}
	f := &Film{Codec: "VP8", Width: int(le.Uint16(raw[12:])), Height: int(le.Uint16(raw[14:]))}
	for raw = raw[head:]; len(raw) >= 12; {
		size, at := int(le.Uint32(raw)), le.Uint64(raw[4:])
		raw = raw[12:]
		if size == 0 || size > len(raw) || at > 1<<32 {
			return nil, errors.New("the IVF film is cut off")
		}
		f.pictures = append(f.pictures, picture{units: [][]byte{raw[:size]}, key: raw[0]&1 == 0,
			at: time.Duration(float64(at*scale) / float64(rate) * float64(time.Second))})
		raw = raw[size:]
	}
	return f, nil
}

func (f *Film) fmtp() string {
	if f.Codec != "H264" {
		return ""
	}
	b := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("packetization-mode=1;profile-level-id=%X;sprop-parameter-sets=%s,%s", f.sps[1:4], b(f.sps), b(f.pps))
}

// keyAt is the key picture shown last at a time of the loop, and the times the loop was through before.
func (f *Film) keyAt(t time.Duration) (loop, n int) {
	loop = int(t / f.length)
	t %= f.length
	n = sort.Search(len(f.pictures), func(i int) bool { return f.pictures[i].at > t }) - 1
	for !f.pictures[n].key {
		n--
	}
	return loop, n
}

const (
	payloadSize = 1400
	videoClock  = 90000
)

// payloads are a picture's RTP payloads: RFC 6184 for H.264 (a unit too long for a packet in parts), RFC 7741 for VP8.
func (f *Film) payloads(p picture) [][]byte {
	var out [][]byte
	for _, u := range p.units {
		if f.Codec == "VP8" {
			for i, first := 0, byte(0x10); i < len(u); i, first = i+payloadSize, 0 {
				out = append(out, append([]byte{first}, u[i:min(i+payloadSize, len(u))]...))
			}
			continue
		}
		if len(u) <= payloadSize {
			out = append(out, u)
			continue
		}
		rest, flag := u[1:], byte(0x80)
		for len(rest) > 0 {
			n := min(payloadSize, len(rest))
			if n == len(rest) {
				flag |= 0x40
			}
			out = append(out, append([]byte{u[0]&0x60 | 28, flag | u[0]&31}, rest[:n]...))
			rest, flag = rest[n:], 0
		}
	}
	return out
}
