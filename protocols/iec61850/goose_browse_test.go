// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"testing"

	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-mms"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A double point of a stream says what its numbers mean, whether the SCL file names the member or it is only heard;
// a bit string of another length, and a member of 2 bits that is no position, do not.
func TestAStreamsDoublePointsAreWorded(t *testing.T) {
	bits := func(b byte, n int) *mms.Value { return mms.NewBitStringWithLength([]byte{b, 0}, n) }
	texts := func(cbs map[string]*goose.ControlBlock, heard map[string]goose.PDU) map[string]string {
		out := map[string]string{}
		if err := browseStreams(&pb.BrowseRequest{From: "cb"}, func(n *pb.BrowseNode) error {
			s := ""
			for _, e := range n.GetValueTexts().GetEntries() {
				s += e.GetValue() + e.GetText() + " "
			}
			out[n.GetAddress()] = s
			return nil
		}, cbs, heard); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const words = "0Intermediate 1Off 2On 3Bad state "
	heard := texts(nil, map[string]goose.PDU{"cb": {AllData: []*mms.Value{bits(0x80, 2), bits(0, 13), mms.NewBoolean(true)}}})
	if heard["cb#0"] != words || heard["cb#1"] != "" || heard["cb#2"] != "" {
		t.Errorf("heard only: %q", heard)
	}
	two := mms.TypeSpec{Type: mms.ValueTypeBitString, Size: -2}
	named := texts(map[string]*goose.ControlBlock{"cb": {Members: []goose.Member{
		{Ref: "LD0/XCBR1.Pos.stVal", FC: "ST", Type: two}, {Ref: "LD0/ATCC1.TapChg.ctlVal", FC: "ST", Type: two},
	}}}, nil)
	if named["cb#0"] != words || named["cb#1"] != "" {
		t.Errorf("named by the SCL file: %q", named)
	}
}
