// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"testing"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
)

// Functions 20, 21 and 24 with go-modbus as the client: a file's records are the tags mapped there, a write goes to
// core, a FIFO queue is a tag's list.
func TestFileRecordsAndFIFOQueues(t *testing.T) {
	points := []Point{
		{TagID: "batch", Path: "Line 1/batch", DataType: "int", Table: FileRecord, File: 4, Address: 0, WireType: "uint32", WordOrder: "big", Writable: true},
		{TagID: "temp", Path: "Line 1/temp", DataType: "float", Table: FileRecord, File: 4, Address: 5, WireType: "int16"},
		{TagID: "queue", Path: "Line 1/queue", DataType: "json", Table: FIFO, Address: 100, WireType: "uint16"},
		{TagID: "long", Path: "Line 1/long", DataType: "json", Table: FIFO, Address: 200, WireType: "int16"},
	}
	core := &fakeCore{}
	s := New(core, t.Logf)
	if err := s.SetConfig(Config{Version: 1, UnitIDs: []int{1}, Points: points}); err != nil {
		t.Fatal(err)
	}
	long := make([]any, 32)
	for i := range long {
		long[i] = float64(i)
	}
	s.SetValues(map[string]Value{"batch": {70000.0, 192}, "temp": {-12.0, 192}, "queue": {[]any{3.0, 1.0, 4.0}, 192}, "long": {long, 192}})
	addr, err := s.Start("127.0.0.1:0", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	c, err := gomodbus.New(gomodbus.Config{URL: "tcp://" + addr.String(), Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Open(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx := context.Background()

	recs, err := c.ReadFileRecords(ctx, 1, []gomodbus.FileRecordRequest{{FileNumber: 4, RecordNumber: 0, RecordLength: 6}, {FileNumber: 4, RecordNumber: 5, RecordLength: 1}})
	if err != nil {
		t.Fatalf("read file records: %v", err)
	}
	if got := recs[0]; len(got) != 6 || got[0] != 1 || got[1] != 4464 || got[2] != 0 || int16(got[5]) != -12 || int16(recs[1][0]) != -12 {
		t.Fatalf("records: %v", recs)
	}
	if _, err := c.ReadFileRecords(ctx, 1, []gomodbus.FileRecordRequest{{FileNumber: 9, RecordNumber: 0, RecordLength: 1}}); err == nil {
		t.Fatal("a file with no point answered")
	}
	if err := c.WriteFileRecords(ctx, 1, []gomodbus.FileRecord{{FileNumber: 4, RecordNumber: 0, Data: []uint16{0, 42}}}); err != nil {
		t.Fatalf("write file record: %v", err)
	}
	if w := core.taken(); len(w) != 1 {
		t.Fatalf("the write reached core: %v", w)
	}
	if err := c.WriteFileRecords(ctx, 1, []gomodbus.FileRecord{{FileNumber: 4, RecordNumber: 5, Data: []uint16{1}}}); err == nil {
		t.Fatal("a read-only record was written")
	}
	if err := c.WriteFileRecords(ctx, 1, []gomodbus.FileRecord{{FileNumber: 4, RecordNumber: 1, Data: []uint16{1}}}); err == nil {
		t.Fatal("half a value was written")
	}

	q, err := c.ReadFIFOQueue(ctx, 1, 99)
	if err != nil || len(q) != 3 || q[0] != 3 || q[2] != 4 {
		t.Fatalf("FIFO: %v %v", q, err)
	}
	if _, err := c.ReadFIFOQueue(ctx, 1, 199); err == nil {
		t.Fatal("a list of 32 values was answered")
	}
	if _, err := c.ReadFIFOQueue(ctx, 1, 5); err == nil {
		t.Fatal("an address with no queue answered")
	}
	if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{1}, Points: []Point{{TagID: "q", Path: "q", Table: FIFO, Address: 1, WireType: "float32"}}}); err == nil {
		t.Fatal("a FIFO queue of float32 was taken")
	}
}
