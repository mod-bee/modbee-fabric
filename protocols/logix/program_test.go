// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// project answers as a controller does for the object that tells its project: a count of edits, and times.
type project struct {
	edits, missing atomic.Uint32
	absent         atomic.Bool // as a device without the object answers
}

func (*project) Class() cip.Class { return programClass }

func (p *project) ServeCIP(_ context.Context, r *server.Request) cip.Response {
	if p.absent.Load() {
		return cip.Response{Status: cip.StatusPathDestinationUnknown}
	}
	if r.Service != cip.ServiceGetAttributeList || r.Instance != 1 {
		return cip.Response{Status: cip.StatusServiceNotSupported}
	}
	out := append([]byte{}, r.Data[:2]...)
	for b := r.Data[2:]; len(b) >= 2; b = b[2:] {
		id := binary.LittleEndian.Uint16(b)
		out = binary.LittleEndian.AppendUint16(out, id)
		if uint32(id) == p.missing.Load() {
			out = binary.LittleEndian.AppendUint16(out, 0x14)
			continue
		}
		out = append(out, 0, 0)
		switch id {
		case 1:
			out = binary.LittleEndian.AppendUint16(out, uint16(p.edits.Load()))
		case 2:
			out = binary.LittleEndian.AppendUint16(out, 1)
		default:
			out = binary.LittleEndian.AppendUint32(out, 0x01020304)
		}
	}
	return cip.Response{Data: out}
}

func TestTheProjectIsAnotherOnceItWasEdited(t *testing.T) {
	tg := startTarget(t)
	c := tg.dial(t, nil)
	ask := item(1, "@Program", pb.WireType_STRING, 1)
	quality := func() uint32 {
		t.Helper()
		vals, err := c.Read(context.Background(), []*pb.Item{ask})
		must(t, err)
		return uint32(vals[0].GetQuality())
	}
	p := &project{}
	p.absent.Store(true)
	tg.srv.RegisterObject(p)
	if quality() == uint32(drv.QualityGood) {
		t.Fatal("a device without the object tells a project")
	}
	p.absent.Store(false)
	was := read(t, c, ask)[0]
	if same := read(t, c, ask)[0]; same != was || len(was.(string)) != 9 {
		t.Fatalf("%v, then %v", was, same)
	}
	p.edits.Add(1)
	if now := read(t, c, ask)[0]; now == was {
		t.Fatalf("still %v after an edit", now)
	}
	p.missing.Store(3)
	if quality() == uint32(drv.QualityGood) {
		t.Fatal("told without one of its attributes")
	}
	if _, err := parse(item(2, "@program", pb.WireType_INT32, 1)); err == nil {
		t.Fatal("the project read as a number")
	}
	if e := write(t, c, ask, "x"); e == "" {
		t.Fatal("the project written")
	}
}
