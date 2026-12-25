// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// shown is what a stream holds, by its description (SDP, RFC 4566).
type shown struct {
	video, sound  string // the codecs as people name them; "" for none
	width, height int    // 0: not told
}

// text is a picture without words, for a description in any language: 1920 x 1080 H.264 + AAC.
func (p shown) text() string {
	out := p.video
	if p.width > 0 && p.height > 0 {
		out = strings.TrimSpace(fmt.Sprintf("%d x %d %s", p.width, p.height, p.video))
	}
	if p.sound != "" {
		out += " + " + p.sound
	}
	return out
}

func (p shown) area() int { return p.width * p.height }

// codecNames are the codecs cameras send, by the name in the description. Another is shown by its own name.
var codecNames = map[string]string{"H264": "H.264", "H265": "H.265", "HEVC": "H.265", "MP4V-ES": "MPEG-4", "JPEG": "JPEG", "MPV": "MPEG-2",
	"MPEG4-GENERIC": "AAC", "MP4A-LATM": "AAC", "PCMU": "G.711", "PCMA": "G.711", "G711": "G.711", "OPUS": "Opus"}

// staticTypes are the payload types with a codec of their own (RFC 3551).
var staticTypes = map[string]string{"0": "PCMU", "8": "PCMA", "9": "G722", "14": "MPA", "26": "JPEG", "32": "MPV"}

func codecName(s string) string {
	if n, ok := codecNames[strings.ToUpper(s)]; ok {
		return n
	}
	return tidy(s[:min(len(s), 24)])
}

var (
	frameSize = regexp.MustCompile(`^framesize:\S+ (\d{1,5})[-x](\d{1,5})`)
	xSize     = regexp.MustCompile(`^x-dimensions: ?(\d{1,5}),(\d{1,5})`)
	clipRect  = regexp.MustCompile(`^cliprect:0,0,(\d{1,5}),(\d{1,5})`) // the height first
	spropH264 = regexp.MustCompile(`(?i)sprop-parameter-sets=([^;\s]+)`)
	spropH265 = regexp.MustCompile(`(?i)sprop-sps=([^;\s]+)`)
)

// pictureOf reads a stream's description: the first video in it and the first sound.
func pictureOf(sdp string) shown {
	var p shown
	media, payload := "", ""
	named := func(name string) {
		switch {
		case media == "video" && p.video == "":
			p.video = codecName(name)
		case media == "audio" && p.sound == "":
			p.sound = codecName(name)
		}
	}
	size := func(w, h string) {
		if p.area() == 0 && (media == "video" || media == "") {
			p.width, _ = strconv.Atoi(w)
			p.height, _ = strconv.Atoi(h)
		}
	}
	videos := 0
	for _, line := range strings.Split(sdp, "\n") {
		key, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "m":
			f := strings.Fields(v)
			media, payload = "", ""
			if len(f) >= 4 {
				media, payload = f[0], f[3]
			}
			if media == "video" {
				if videos++; videos > 1 {
					media = "another"
				}
			}
			if n, ok := staticTypes[payload]; ok {
				named(n)
			}
		case "a":
			if of, ok := strings.CutPrefix(v, "rtpmap:"); ok {
				if n, name, _ := strings.Cut(of, " "); n == payload {
					name, _, _ = strings.Cut(strings.TrimSpace(name), "/")
					named(name)
				}
				continue
			}
			if m := frameSize.FindStringSubmatch(v); m != nil {
				size(m[1], m[2])
			} else if m := xSize.FindStringSubmatch(v); m != nil {
				size(m[1], m[2])
			} else if m := clipRect.FindStringSubmatch(v); m != nil {
				size(m[2], m[1])
			} else if strings.HasPrefix(v, "fmtp:") && media == "video" {
				w, h := 0, 0
				if m := spropH265.FindStringSubmatch(v); m != nil {
					w, h = sizeOfSets(m[1], sizeH265)
				} else if m := spropH264.FindStringSubmatch(v); m != nil {
					w, h = sizeOfSets(m[1], sizeH264)
				}
				if w > 0 && h > 0 {
					p.width, p.height = w, h // the picture itself: right where another line is not
				}
			}
		}
	}
	if p.width == 0 || p.height == 0 {
		p.width, p.height = 0, 0
	}
	return p
}

// sizeOfSets is the first size among parameter sets in base64, comma separated.
func sizeOfSets(sets string, of func([]byte) (int, int)) (int, int) {
	for i, s := range strings.Split(sets, ",") {
		if i >= 8 || len(s) > 4096 {
			break
		}
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(s)
		}
		if err != nil {
			continue
		}
		if w, h := of(raw); w > 0 && h > 0 && w <= 16384 && h <= 16384 {
			return w, h
		}
	}
	return 0, 0
}

// bits reads a parameter set bit by bit; past its end it reads zeros and is `over`.
type bits struct {
	b    []byte
	at   int
	over bool
}

// bitsOf is a unit's content without its emulation prevention octets (00 00 03).
func bitsOf(unit []byte) *bits {
	out := make([]byte, 0, len(unit))
	zeros := 0
	for _, c := range unit {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return &bits{b: out}
}

func (r *bits) u(n int) int {
	v := 0
	for range n {
		bit := 0
		if r.at < len(r.b)*8 {
			bit = int(r.b[r.at/8]>>(7-r.at%8)) & 1
		} else {
			r.over = true
		}
		r.at++
		v = v<<1 | bit
	}
	return v
}

// ue is an Exp-Golomb number.
func (r *bits) ue() int {
	n := 0
	for r.u(1) == 0 {
		if n++; n > 31 || r.over {
			r.over = true
			return 0
		}
	}
	return 1<<n - 1 + r.u(n)
}

func (r *bits) se() int {
	v := r.ue()
	if v%2 == 0 {
		return -v / 2
	}
	return (v + 1) / 2
}

// chromaUnits are how many luma samples one step of a crop is, by the chroma format.
func chromaUnits(format int) (w, h int) {
	switch format {
	case 1:
		return 2, 2
	case 2:
		return 2, 1
	}
	return 1, 1
}

// sizeH264 is the picture's size by an H.264 sequence parameter set (ITU-T H.264, 7.3.2.1.1).
func sizeH264(unit []byte) (int, int) {
	if len(unit) < 5 || unit[0]&31 != 7 {
		return 0, 0
	}
	r := bitsOf(unit[1:])
	profile := r.u(8)
	r.u(16)
	r.ue()
	chroma := 1
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		if chroma = r.ue(); chroma == 3 && r.u(1) == 1 {
			chroma = 0 // three planes, each as one without colour
		}
		r.ue()
		r.ue()
		r.u(1)
		if r.u(1) == 1 { // scaling lists
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := range lists {
				if r.u(1) == 0 {
					continue
				}
				n, last, next := 16, 8, 8
				if i >= 6 {
					n = 64
				}
				for range n {
					if next != 0 {
						next = (last + r.se() + 256) % 256
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	r.ue()
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.u(1)
		r.se()
		r.se()
		for range min(r.ue(), 255) {
			r.se()
		}
	}
	r.ue()
	r.u(1)
	w, h := (r.ue()+1)*16, (r.ue()+1)*16
	fields := 1
	if r.u(1) == 0 { // may hold fields: a map unit is two macroblocks high
		fields = 2
		r.u(1)
	}
	h *= fields
	r.u(1)
	if r.u(1) == 1 {
		x, y := chromaUnits(chroma)
		left, right, top, bottom := r.ue(), r.ue(), r.ue(), r.ue()
		w -= (left + right) * x
		h -= (top + bottom) * y * fields
	}
	if r.over {
		return 0, 0
	}
	return w, h
}

// sizeH265 is the picture's size by an H.265 sequence parameter set (ITU-T H.265, 7.3.2.2.1).
func sizeH265(unit []byte) (int, int) {
	if len(unit) < 15 || unit[0]>>1&63 != 33 {
		return 0, 0
	}
	r := bitsOf(unit[2:])
	r.u(4)
	layers := r.u(3)
	r.u(1)
	r.u(96) // the profile and the level
	var profiles, levels [8]bool
	for i := range layers {
		profiles[i], levels[i] = r.u(1) == 1, r.u(1) == 1
	}
	if layers > 0 {
		r.u(2 * (8 - layers))
	}
	for i := range layers {
		if profiles[i] {
			r.u(88)
		}
		if levels[i] {
			r.u(8)
		}
	}
	r.ue()
	chroma := r.ue()
	if chroma == 3 && r.u(1) == 1 {
		chroma = 0
	}
	w, h := r.ue(), r.ue()
	if r.u(1) == 1 {
		x, y := chromaUnits(chroma)
		w -= (r.ue() + r.ue()) * x
		h -= (r.ue() + r.ue()) * y
	}
	if r.over {
		return 0, 0
	}
	return w, h
}
