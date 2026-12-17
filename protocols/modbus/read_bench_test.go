// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"fmt"
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// scanItems: 2,000 points spread over the holding registers (a gap of two between them), as one scan class reads them.
func scanItems() []*pb.Item {
	items := make([]*pb.Item, 2000)
	for i := range items {
		items[i] = item(uint32(i+1), fmt.Sprintf("holding-register:%d", 1+i*3), pb.WireType_INT16)
	}
	return items
}

// A scan whose points are parsed and packed again at every read.
func BenchmarkScanReadEachTime(b *testing.B) {
	_, addr := serve(b, "tcp", nil, nil)
	c := dialTo(b, TCP(), hostPort(addr))
	items := scanItems()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.Read(context.Background(), items); err != nil {
			b.Fatal(err)
		}
	}
}

// A scan read through its plan: its points parsed and packed once.
func BenchmarkScanPlanned(b *testing.B) {
	_, addr := serve(b, "tcp", nil, nil)
	c := dialTo(b, TCP(), hostPort(addr))
	plan := c.(*conn).Plan(scanItems())
	b.ReportAllocs()
	for b.Loop() {
		if _, err := plan.Read(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}
