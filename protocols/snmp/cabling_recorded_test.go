// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gosnmp/gosnmp"
)

// recorded is an agent that answers from a text of its objects, one a line: `oid|type|value`, the type its ASN.1 tag
// (2 INTEGER, 4 OCTET STRING, 6 OID, 65 Counter32, 66 Gauge32, 67 TimeTicks, 70 Counter64), with an x where the value is
// written as hex.
type recorded struct {
	order []gosnmp.SnmpPDU
	vlans map[int]*recorded
	asked []string
}

func record(t testing.TB, s string) *recorded {
	t.Helper()
	r := &recorded{vlans: map[int]*recorded{}}
	for _, l := range strings.Split(s, "\n") {
		p := strings.SplitN(strings.TrimRight(l, "\r"), "|", 3)
		if len(p) != 3 {
			continue
		}
		kind, isHex := strings.CutSuffix(p[1], "x")
		n, err := strconv.Atoi(kind)
		if err != nil {
			continue
		}
		v := gosnmp.SnmpPDU{Name: "." + p[0], Type: gosnmp.Asn1BER(n)}
		switch v.Type {
		case gosnmp.OctetString:
			v.Value = []byte(p[2])
			if isHex {
				b, err := hex.DecodeString(p[2])
				if err != nil {
					continue
				}
				v.Value = b
			}
		case gosnmp.ObjectIdentifier:
			v.Value = p[2]
		default:
			i, err := strconv.ParseInt(p[2], 10, 64)
			if err != nil {
				continue
			}
			v.Value = int(i)
		}
		r.order = append(r.order, v)
	}
	slices.SortStableFunc(r.order, func(a, b gosnmp.SnmpPDU) int { return slices.Compare(arcs(a.Name[1:]), arcs(b.Name[1:])) })
	return r
}

func (r *recorded) get(_ context.Context, oids ...string) (map[string]gosnmp.SnmpPDU, error) {
	out := map[string]gosnmp.SnmpPDU{}
	for _, v := range r.order {
		if o := v.Name[1:]; slices.Contains(oids, o) {
			out[o] = v
		}
	}
	return out, nil
}

func (r *recorded) walk(_ context.Context, column string, each func(string, gosnmp.SnmpPDU)) error {
	r.asked = append(r.asked, column)
	for _, v := range r.order {
		if index, ok := strings.CutPrefix(v.Name[1:], column+"."); ok {
			each(index, v)
		}
	}
	return nil
}

func (r *recorded) vlan(n int) (asker, func(), error) {
	if v := r.vlans[n]; v != nil {
		return v, func() {}, nil
	}
	return &recorded{}, func() {}, nil
}

// Every recording of a real agent in the folder MODBEE_SNMP_RECORDINGS names is read; what comes of it is printed.
func TestRecordings(t *testing.T) {
	dir := os.Getenv("MODBEE_SNMP_RECORDINGS")
	if dir == "" {
		t.Skip("no recordings")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.snmprec"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s, err := look(t.Context(), record(t, string(b)))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		up, heard, near, tree, blocked := 0, 0, 0, 0, 0
		for _, p := range s.Ports {
			heard += len(p.Heard)
			near += len(p.Near)
			if p.Up {
				up++
			}
			if p.Tree != "" {
				tree++
			}
			if p.Blocked {
				blocked++
			}
		}
		js, _ := json.Marshal(s)
		t.Logf("%-32s ports %2d up %2d near %2d heard %4d tree %d blocked %d says %v %d bytes", strings.TrimSuffix(filepath.Base(f), ".snmprec"), len(s.Ports), up, near, heard, tree, blocked, s.Says, len(js))
		if os.Getenv("MODBEE_SNMP_SHOW") == strings.TrimSuffix(filepath.Base(f), ".snmprec") {
			for _, p := range s.Ports {
				if len(p.Heard) > 3 {
					p.Heard = p.Heard[:3]
				}
				js, _ := json.Marshal(p)
				t.Log(string(js))
			}
		}
	}
}
