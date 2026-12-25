// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package sps reads a picture's size from the sequence parameter set of its video.
package sps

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

// H264 is the picture's size by an H.264 sequence parameter set (ITU-T H.264, 7.3.2.1.1).
func H264(unit []byte) (int, int) {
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

// H265 is the picture's size by an H.265 sequence parameter set (ITU-T H.265, 7.3.2.2.1).
func H265(unit []byte) (int, int) {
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
