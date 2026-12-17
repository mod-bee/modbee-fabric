// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"fmt"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Words is a text for people: an English message with {name} placeholders, which the gateway words in the reader's
// language by the message itself, and its values. Its Text is the English, filled, for a reader that has no words.
type Words struct {
	Message string
	Values  map[string]string
}

// Say makes Words from a message and its values as name, value pairs: Say("Assembly {n}, {size} octets", "n", 100,
// "size", 32).
func Say(message string, nameValues ...any) Words {
	w := Words{Message: message}
	if len(nameValues) > 0 {
		w.Values = make(map[string]string, len(nameValues)/2)
		for i := 0; i+1 < len(nameValues); i += 2 {
			w.Values[fmt.Sprint(nameValues[i])] = fmt.Sprint(nameValues[i+1])
		}
	}
	return w
}

// Text is the message in English with its values filled in.
func (w Words) Text() string {
	out := w.Message
	for k, v := range w.Values {
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	return out
}

// Described gives a browsed point its description in words.
func Described(n *pb.BrowseNode, w Words) *pb.BrowseNode {
	n.Description, n.DescriptionKey, n.DescriptionValues = w.Text(), w.Message, w.Values
	return n
}

// Found gives a found device its description and the way it was found in words (an empty message: none).
func Found(d *pb.DiscoveredDevice, description, via Words) *pb.DiscoveredDevice {
	if description.Message != "" {
		d.Description, d.DescriptionKey, d.DescriptionValues = description.Text(), description.Message, description.Values
	}
	if via.Message != "" {
		d.Via, d.ViaKey, d.ViaValues = via.Text(), via.Message, via.Values
	}
	return d
}

// Named gives a found device a name in words, for a name the driver makes up (the device gives none of its own).
func Named(d *pb.DiscoveredDevice, name Words) *pb.DiscoveredDevice {
	d.Name, d.NameKey, d.NameValues = name.Text(), name.Message, name.Values
	return d
}

// identityKey carries, in the context of a connection's Identity, where the words it answers with are kept.
type identityKey struct{}

type identitySaid struct{ parts []Words }

// Identified is what a connection's Identity answers when its words are the driver's own: the English text of its
// parts, joined by "; ", and — as the host's Test asks — the messages and values the gateway words in the reader's
// language. Identity returns Identified(ctx, Say("Modbus unit {unit} answered", "unit", 1), Say(...)).
func Identified(ctx context.Context, parts ...Words) string {
	if s, ok := ctx.Value(identityKey{}).(*identitySaid); ok {
		s.parts = parts
	}
	return saidText(parts)
}

func saidText(parts []Words) string {
	texts := make([]string, len(parts))
	for i, w := range parts {
		texts[i] = w.Text()
	}
	return strings.Join(texts, "; ")
}
