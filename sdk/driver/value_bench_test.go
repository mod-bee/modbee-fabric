// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func BenchmarkSameValueScalar(b *testing.B) {
	x := &pb.Value{ItemId: 1, V: &pb.Value_D{D: 21.5}, Quality: QualityGood}
	y := &pb.Value{ItemId: 1, V: &pb.Value_D{D: 21.5}, Quality: QualityGood}
	b.ReportAllocs()
	for b.Loop() {
		if !SameValue(x, y) {
			b.Fatal("not the same")
		}
	}
}

func BenchmarkSameValueString(b *testing.B) {
	x := &pb.Value{ItemId: 1, V: &pb.Value_S{S: "running"}, Quality: QualityGood}
	y := &pb.Value{ItemId: 1, V: &pb.Value_S{S: "running"}, Quality: QualityGood}
	b.ReportAllocs()
	for b.Loop() {
		if !SameValue(x, y) {
			b.Fatal("not the same")
		}
	}
}

func BenchmarkSameValueArray(b *testing.B) {
	x := &pb.Value{ItemId: 1, V: &pb.Value_Json{Json: "[1,2,3,4,5,6,7,8,9,10]"}, Quality: QualityGood}
	y := &pb.Value{ItemId: 1, V: &pb.Value_Json{Json: "[1,2,3,4,5,6,7,8,9,10]"}, Quality: QualityGood}
	b.ReportAllocs()
	for b.Loop() {
		if !SameValue(x, y) {
			b.Fatal("not the same")
		}
	}
}
