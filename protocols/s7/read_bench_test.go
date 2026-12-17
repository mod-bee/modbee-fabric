// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"fmt"
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// scanItems: 1,000 words of one data block, as one scan class reads them.
func scanItems() []*pb.Item {
	items := make([]*pb.Item, 1000)
	for i := range items {
		items[i] = it(uint32(i+1), fmt.Sprintf("%%DB1.DBW%d", i*2), pb.WireType_INT16)
	}
	return items
}

// A scan whose points are parsed and grouped again at every read.
func BenchmarkScanReadEachTime(b *testing.B) {
	_, c := libraryServer(b, 960)
	items := scanItems()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.Read(context.Background(), items); err != nil {
			b.Fatal(err)
		}
	}
}

// A scan read through its plan: its points parsed and grouped once.
func BenchmarkScanPlanned(b *testing.B) {
	_, c := libraryServer(b, 960)
	plan := c.(*conn).Plan(scanItems())
	b.ReportAllocs()
	for b.Loop() {
		if _, err := plan.Read(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}
