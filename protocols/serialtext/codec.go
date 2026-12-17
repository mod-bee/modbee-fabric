// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type encoding int

const (
	encASCII encoding = iota
	encLatin1
	encUTF8
)

func encodingOf(name string) (encoding, error) {
	switch strings.ToLower(name) {
	case "", "ascii":
		return encASCII, nil
	case "latin1", "iso-8859-1":
		return encLatin1, nil
	case "utf8", "utf-8":
		return encUTF8, nil
	}
	return 0, fmt.Errorf("encoding %q: ascii, latin1 or utf8", name)
}

// decode turns a message's bytes into text; a byte the encoding cannot hold becomes U+FFFD.
func decode(b []byte, e encoding) string {
	switch e {
	case encLatin1:
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r)
	case encUTF8:
		return strings.ToValidUTF8(string(b), "�")
	}
	r := make([]rune, len(b))
	for i, c := range b {
		if c > 0x7f {
			r[i] = '�'
		} else {
			r[i] = rune(c)
		}
	}
	return string(r)
}

func encodeText(s string, e encoding) ([]byte, error) {
	switch e {
	case encUTF8:
		return []byte(s), nil
	case encLatin1:
		out := make([]byte, 0, len(s))
		for _, r := range s {
			if r > 0xff {
				return nil, fmt.Errorf("%q cannot be sent as latin1", string(r))
			}
			out = append(out, byte(r))
		}
		return out, nil
	}
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return nil, fmt.Errorf("%q cannot be sent as ascii", s)
		}
	}
	return []byte(s), nil
}

// unescape resolves \r \n \t \\ \xHH in a request text into the bytes sent (other characters in the encoding).
func unescape(s string, e encoding) ([]byte, error) {
	var out []byte
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			j := i
			for j < len(s) && s[j] != '\\' {
				j++
			}
			b, err := encodeText(s[i:j], e)
			if err != nil {
				return nil, err
			}
			out = append(out, b...)
			i = j
			continue
		}
		if i+1 >= len(s) {
			return nil, errors.New(`a lone \ ends the text (use \\ for one backslash)`)
		}
		switch s[i+1] {
		case 'r':
			out = append(out, '\r')
		case 'n':
			out = append(out, '\n')
		case 't':
			out = append(out, '\t')
		case '\\':
			out = append(out, '\\')
		case 'x':
			if i+4 > len(s) {
				return nil, errors.New(`\x needs two hex digits`)
			}
			v, err := strconv.ParseUint(s[i+2:i+4], 16, 8)
			if err != nil {
				return nil, fmt.Errorf(`\x%s is not two hex digits`, s[i+2:i+4])
			}
			out = append(out, byte(v))
			i += 2
		default:
			return nil, fmt.Errorf(`\%c is not an escape (\r \n \t \\ \xHH)`, s[i+1])
		}
		i += 2
	}
	return out, nil
}

// hexBytes reads "0D 0A", "0x0D0A", "0d:0a".
func hexBytes(s string) ([]byte, error) {
	s = strings.NewReplacer(" ", "", ":", "", "0x", "", "0X", "", ",", "").Replace(s)
	if s == "" || len(s)%2 != 0 {
		return nil, fmt.Errorf("%q: bytes as hexadecimal digit pairs, like 0D0A", s)
	}
	out := make([]byte, len(s)/2)
	for i := range out {
		v, err := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		if err != nil {
			return nil, fmt.Errorf("%q: bytes as hexadecimal digit pairs, like 0D0A", s)
		}
		out[i] = byte(v)
	}
	return out, nil
}

// ---- framing ---------------------------------------------------------------------------------------------------------

const maxMessage = 4096

// framer cuts a byte stream into messages: after an optional start byte, up to a terminator or a fixed length.
type framer struct {
	term  []byte
	fixed int
	start []byte
	trim  string // "lf": a \r before the \n is part of the terminator; "cr": a \n after the \r belongs to the last message
	buf   []byte
	in    bool
}

// flush ends what the framer holds as a message of its own (a datagram's rest), and starts over.
func (f *framer) flush() [][]byte {
	var out [][]byte
	if len(f.buf) > 0 && (len(f.start) == 0 || f.in) {
		msg := f.buf
		switch f.trim {
		case "lf":
			msg = bytes.TrimSuffix(msg, []byte{'\r'})
		case "cr":
			msg = bytes.TrimPrefix(msg, []byte{'\n'})
		}
		if len(msg) > 0 {
			out = append(out, append([]byte(nil), msg...))
		}
	}
	f.reset()
	return out
}

// reset drops a message begun and not ended (its sender has gone).
func (f *framer) reset() { f.buf, f.in = f.buf[:0], false }

func (f *framer) feed(b []byte) [][]byte {
	f.buf = append(f.buf, b...)
	var out [][]byte
	for {
		if len(f.start) > 0 && !f.in {
			i := bytes.Index(f.buf, f.start)
			if i < 0 {
				f.buf = f.buf[:0]
				return out
			}
			f.buf = f.buf[i+len(f.start):]
			f.in = true
		}
		var msg []byte
		if f.fixed > 0 {
			if len(f.buf) < f.fixed {
				return out
			}
			msg = f.buf[:f.fixed]
			f.buf = f.buf[f.fixed:]
		} else {
			i := bytes.Index(f.buf, f.term)
			if i < 0 {
				if len(f.buf) > maxMessage { // no terminator in sight: start over rather than grow
					f.buf, f.in = f.buf[:0], false
				}
				return out
			}
			msg = f.buf[:i]
			f.buf = f.buf[i+len(f.term):]
		}
		f.in = false
		switch f.trim {
		case "lf":
			msg = bytes.TrimSuffix(msg, []byte{'\r'})
		case "cr":
			msg = bytes.TrimPrefix(msg, []byte{'\n'})
		}
		if len(msg) > 0 {
			out = append(out, append([]byte(nil), msg...))
		}
	}
}

// ---- values ----------------------------------------------------------------------------------------------------------

var numberRe = regexp.MustCompile(`(?:([+-])\s*)?(\d+(?:\.\d*)?|\.\d+)(?:[eE]([+-]?\d+))?`)

// numberIn finds the first number in a text: whitespace after a sign is allowed, anything after the number is a unit.
func numberIn(s string) (sign, mant, exp string, ok bool) {
	m := numberRe.FindStringSubmatch(s)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// convert reads the extracted text as the point's wire type; a text that does not hold one is an error (bad quality).
func convert(text string, w pb.WireType) (any, error) {
	text = strings.TrimSpace(text)
	switch w {
	case pb.WireType_STRING:
		return text, nil
	case pb.WireType_BOOL:
		switch strings.ToLower(text) {
		case "1", "true", "on", "yes":
			return true, nil
		case "0", "false", "off", "no":
			return false, nil
		}
		return nil, fmt.Errorf("%q is not 1/0, true/false, on/off or yes/no", text)
	}
	sign, mant, exp, ok := numberIn(text)
	if !ok {
		return nil, fmt.Errorf("%q holds no number", text)
	}
	lit := mant
	if exp != "" {
		lit += "e" + exp
	}
	isInt := !strings.ContainsAny(lit, ".eE")
	if w == pb.WireType_FLOAT64 || w == pb.WireType_FLOAT32 {
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%q is not a number a float holds", text)
		}
		if sign == "-" {
			f = -f
		}
		if w == pb.WireType_FLOAT32 {
			if math.Abs(f) > math.MaxFloat32 {
				return nil, fmt.Errorf("%q does not fit a float32", text)
			}
			f = float64(float32(f))
		}
		return f, nil
	}
	// an integer type: a whole number only (12.0 and 1.2e3 are whole, 12.5 is not)
	var n int64
	var u uint64
	if isInt {
		var err error
		if sign == "-" {
			n, err = strconv.ParseInt("-"+lit, 10, 64)
		} else if u, err = strconv.ParseUint(lit, 10, 64); err == nil {
			if u > math.MaxInt64 && w != pb.WireType_UINT32 {
				err = errors.New("big")
			} else {
				n = int64(u)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%q does not fit an integer", text)
		}
	} else {
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil || f != math.Trunc(f) || math.Abs(f) >= 1<<62 {
			return nil, fmt.Errorf("%q is not a whole number", text)
		}
		n = int64(f)
		if sign == "-" {
			n = -n
		}
	}
	switch w {
	case pb.WireType_INT32:
		if n < math.MinInt32 || n > math.MaxInt32 {
			return nil, fmt.Errorf("%d does not fit an int32", n)
		}
		return n, nil
	case pb.WireType_UINT32:
		if n < 0 || n > math.MaxUint32 {
			return nil, fmt.Errorf("%d does not fit a uint32", n)
		}
		return uint64(n), nil
	}
	return n, nil
}

// extract takes the point's value text out of a message.
func (p *point) extract(msg, sep string) (string, error) {
	switch p.kind {
	case extLine:
		return msg, nil
	case extField:
		var parts []string
		if sep == " " {
			parts = strings.Fields(msg)
		} else {
			parts = strings.Split(msg, sep)
		}
		if p.n > len(parts) {
			return "", fmt.Errorf("the message has %d fields, not %d", len(parts), p.n)
		}
		return parts[p.n-1], nil
	case extSlice:
		r := []rune(msg)
		if p.n-1+p.m > len(r) {
			return "", fmt.Errorf("the message is %d characters, short of %d..%d", len(r), p.n, p.n+p.m-1)
		}
		return string(r[p.n-1 : p.n-1+p.m]), nil
	}
	m := p.re.FindStringSubmatch(msg)
	switch {
	case m == nil:
		return "", errors.New("the pattern does not match the message")
	case len(m) > 1:
		return m[1], nil
	}
	return m[0], nil
}

// valueText is a written value as the text that replaces {value}.
func valueText(v any) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case bool:
		s = map[bool]string{true: "1", false: "0"}[x]
	case int64:
		s = strconv.FormatInt(x, 10)
	case uint64:
		s = strconv.FormatUint(x, 10)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "", errors.New("not a number to send")
		}
		s = strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return "", fmt.Errorf("%v cannot be sent as text", v)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return "", errors.New("a control character cannot be sent inside a value")
		}
	}
	return s, nil
}
