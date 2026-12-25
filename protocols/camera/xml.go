// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// What one answer may hold: a camera's largest is its list of event topics, some tens of kilobytes.
const (
	maxAnswer   = 2 << 20
	maxElements = 50_000
	maxDepth    = 64
	maxName     = 200 // characters kept of a name or a text the camera gives
)

// node is one element of an answer. Elements are found by their local name: cameras mix up the prefixes and, some,
// the namespaces.
type node struct {
	space, name string
	attrs       []xml.Attr
	text        string
	kids        []*node
}

// parse reads an XML document, bounded in its elements and depth.
func parse(raw []byte) (*node, error) {
	d := xml.NewDecoder(bytes.NewReader(bytes.ToValidUTF8(raw, []byte("?"))))
	// Names and texts are read as they come whatever encoding the camera declares; what is not UTF-8 is a "?".
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	var root *node
	var open []*node
	count := 0
	for {
		t, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch x := t.(type) {
		case xml.StartElement:
			if count++; count > maxElements || len(open) >= maxDepth {
				return nil, errors.New("the answer has more elements than a camera's answer holds")
			}
			n := &node{space: x.Name.Space, name: x.Name.Local, attrs: x.Attr}
			if len(open) > 0 {
				p := open[len(open)-1]
				p.kids = append(p.kids, n)
			} else if root == nil {
				root = n
			}
			open = append(open, n)
		case xml.EndElement:
			open = open[:len(open)-1]
		case xml.CharData:
			if len(open) > 0 {
				open[len(open)-1].text += string(x)
			}
		}
	}
	if root == nil {
		return nil, errors.New("the answer is empty")
	}
	return root, nil
}

// at follows a path of local names down from n; nil where one is missing (and on a nil node).
func (n *node) at(path ...string) *node {
	for _, name := range path {
		if n == nil {
			return nil
		}
		var next *node
		for _, k := range n.kids {
			if k.name == name {
				next = k
				break
			}
		}
		n = next
	}
	return n
}

// all is n's children of one local name.
func (n *node) all(name string) []*node {
	if n == nil {
		return nil
	}
	var out []*node
	for _, k := range n.kids {
		if k.name == name {
			out = append(out, k)
		}
	}
	return out
}

// find is the first element of a local name anywhere under n.
func (n *node) find(name string) *node {
	if n == nil {
		return nil
	}
	for _, k := range n.kids {
		if k.name == name {
			return k
		}
		if f := k.find(name); f != nil {
			return f
		}
	}
	return nil
}

// str is the text at a path, without the space around it.
func (n *node) str(path ...string) string {
	if f := n.at(path...); f != nil {
		return strings.TrimSpace(f.text)
	}
	return ""
}

func (n *node) num(path ...string) (float64, bool) {
	f, err := strconv.ParseFloat(n.str(path...), 64)
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

func (n *node) attr(name string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.attrs {
		if a.Name.Local == name {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

// write puts n into b as XML with its namespaces declared where they are used, and `extra` attributes on n itself.
func (n *node) write(b *strings.Builder, extra string) {
	b.WriteString("<" + n.name)
	if n.space != "" {
		b.WriteString(` xmlns="` + esc(n.space) + `"`)
	}
	for i, a := range n.attrs {
		switch {
		case a.Name.Space == "xmlns", a.Name.Local == "xmlns":
		case a.Name.Space == "":
			fmt.Fprintf(b, ` %s="%s"`, a.Name.Local, esc(a.Value))
		default:
			fmt.Fprintf(b, ` xmlns:a%d="%s" a%d:%s="%s"`, i, esc(a.Name.Space), i, a.Name.Local, esc(a.Value))
		}
	}
	b.WriteString(extra + ">")
	b.WriteString(esc(strings.TrimSpace(n.text)))
	for _, k := range n.kids {
		k.write(b, "")
	}
	b.WriteString("</" + n.name + ">")
}

// esc is text as XML holds it.
func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// tidy is a text the camera gave as people read it: one line, no control characters, not longer than a name is.
func tidy(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if utf8.RuneCountInString(s) > maxName {
		s = string([]rune(s)[:maxName-1]) + "…"
	}
	return s
}

var durationForm = regexp.MustCompile(`^P(?:(\d{1,6})D)?(?:T(?:(\d{1,6})H)?(?:(\d{1,6})M)?(?:(\d{1,9}(?:\.\d{1,9})?)S)?)?$`)

// durationOf reads an xs:duration of days, hours, minutes and seconds.
func durationOf(s string) (time.Duration, bool) {
	m := durationForm.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	var total float64
	for i, unit := range []float64{86400, 3600, 60, 1} {
		if m[i+1] != "" {
			v, _ := strconv.ParseFloat(m[i+1], 64)
			total += v * unit
		}
	}
	if total > 1e9 {
		return 0, false
	}
	return time.Duration(total * float64(time.Second)), true
}

// durationText is a duration as an xs:duration in whole seconds, at least one (some cameras take no fractions).
func durationText(d time.Duration) string {
	return fmt.Sprintf("PT%dS", max(1, int(math.Round(d.Seconds()))))
}
