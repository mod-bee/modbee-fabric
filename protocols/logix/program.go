// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/otfabric/go-ethernetip/cip"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// programClass is the object by which a Logix controller tells that its project is another than before: a client that
// keeps the tag list reads these attributes and builds the list anew when one of them differs.
const programClass cip.Class = 0xAC

// The attributes that tell a change of the project (counts of edits, times of the last download, when the project was
// made), and the octets each has.
var programAttrs = []struct{ id, size uint16 }{{1, 2}, {2, 2}, {3, 4}, {4, 4}, {10, 4}}

// readProgram is the @program point: a short text that stays as it is while the controller's project does.
func (c *conn) readProgram(ctx context.Context, it *pb.Item, _ point) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	ask := binary.LittleEndian.AppendUint16(nil, uint16(len(programAttrs)))
	for _, a := range programAttrs {
		ask = binary.LittleEndian.AppendUint16(ask, a.id)
	}
	resp, err := c.doer.Do(ctx, cip.Request{Service: cip.ServiceGetAttributeList, Path: cip.ObjectPath(programClass, 1), Data: ask})
	if err != nil {
		if refused(err) {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
		}
		return nil, err
	}
	if !programTold(resp.Data) {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	return drv.ToValue(it.GetItemId(), drv.Fingerprint(resp.Data), now), nil
}

// programTold: the reply holds every attribute asked for, each with its value.
func programTold(b []byte) bool {
	if len(b) < 2 || int(binary.LittleEndian.Uint16(b)) != len(programAttrs) {
		return false
	}
	b = b[2:]
	for _, a := range programAttrs {
		n := 4 + int(a.size)
		if len(b) < n || binary.LittleEndian.Uint16(b) != a.id || binary.LittleEndian.Uint16(b[2:]) != 0 {
			return false
		}
		b = b[n:]
	}
	return len(b) == 0
}
