// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102server

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/client"
	"github.com/otfabric/go-iec60870-5/iec102/ree"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

func config() Config {
	return Config{Line: iec60870server.SerialLine{Line: iec60870.Line{Transport: "listen"}}, LinkAddressSize: 2, LinkAddress: 1,
		CommonAddressSize: 2, CommonAddress: 1, Manufacturer: 33, Product: 20261209, Standard: 1, Profile: "ree", AccessKey: 7,
		Records: []Record{{Record: 11, Family: FamilyResetOperational, Octets: 4, PeriodMin: 60, Keep: 3}, {Record: 21, Family: FamilyOperational, Octets: 3, PeriodMin: 1440}},
		Points: []Point{
			{TagID: "import", Path: "Meter/import", DataType: "int", Kind: KindTotal, Record: 11, Address: 1},
			{TagID: "export", Path: "Meter/export", DataType: "float", Kind: KindTotal, Record: 11, Address: 2},
			{TagID: "import", Path: "Meter/import", DataType: "int", Kind: KindTotal, Record: 21, Address: 1},
			{TagID: "door", Path: "Meter/door", DataType: "bool", Kind: KindSingle, Record: 52, Address: 3},
		}}
}

func TestPeriodsFromTheTagsAndTheStandardReads(t *testing.T) {
	file := filepath.Join(t.TempDir(), "periods.json")
	s := New(file, t.Logf)
	if err := s.SetConfig(config()); err != nil {
		t.Fatal(err)
	}
	h0 := time.Date(2026, 3, 1, 10, 0, 30, 0, time.UTC)
	s.SetValues([]northbound.Value{{ID: "import", V: int64(1000), Q: 192}, {ID: "export", V: 5.0, Q: 192}, {ID: "door", V: false, Q: 192}})
	s.Tick(h0) // the first period starts
	for i := 1; i <= 4; i++ {
		s.SetValues([]northbound.Value{{ID: "import", V: int64(1000 + 50*i), Q: 192}, {ID: "export", V: 5.0, Q: 522}})
		s.Tick(h0.Add(time.Duration(i) * time.Hour))
	}
	s.SetValues([]northbound.Value{{ID: "door", V: true, Q: 192}})
	if st := s.Status(); st.Periods[11] != 3 {
		t.Errorf("record 11 holds %d periods, want its bound 3", st.Periods[11])
	}

	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { s.serve(a, "test"); close(done) }()
	params := iec102.Params{Profile: ree.Profile}
	c, err := client.New(b, client.Config{LinkAddr: 1, CommonAddr: 1, Params: params, LinkAddrSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(); _ = a.Close(); <-done }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ree.Login(ctx, c, 7); err != nil {
		t.Fatal(err)
	}
	spec, err := c.ReadProductSpec(ctx)
	if err != nil || spec.Manufacturer != 33 || spec.Product != 20261209 {
		t.Errorf("product %+v %v", spec, err)
	}
	from, to := iec102.TimeAOf(h0, nil), iec102.TimeAOf(h0.Add(5*time.Hour), nil)
	periods, err := c.ReadTotals(ctx, 11, iec102.Read{T: iec102.C_CI_NU_2, First: 1, Last: 2, From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	if len(periods) != 3 || periods[0].T != iec102.M_IT_TK_2 {
		t.Fatalf("periods %+v", periods)
	}
	got := periods[2].Totals
	if got[0].Addr != 1 || got[0].Value != 50 || got[0].Quality != 0 || got[1].Quality&iec102.QualityInvalid == 0 {
		t.Errorf("the last hour: %+v", got)
	}
	points, err := c.ReadSinglePoints(ctx, 52, nil, nil)
	if err != nil || len(points) != 1 || !points[0].On || points[0].Addr != 3 {
		t.Errorf("single points %+v %v", points, err)
	}
	if err := ree.Logout(ctx, c); err != nil {
		t.Error(err)
	}

	// The periods are kept across a restart.
	again := New(file, t.Logf)
	if err := again.SetConfig(config()); err != nil {
		t.Fatal(err)
	}
	if st := again.Status(); st.Periods[11] != 3 {
		t.Errorf("after a restart record 11 holds %d periods", st.Periods[11])
	}
}

func TestRecordsAndRowsAreChecked(t *testing.T) {
	bad := config()
	bad.Records[0].PeriodMin = 7
	if err := bad.check(); err == nil {
		t.Error("a period that does not divide a day was taken")
	}
	bad = config()
	bad.Points[0].Record = 12
	if err := bad.check(); err == nil {
		t.Error("a total of a record that is not listed was taken")
	}
	bad = config()
	bad.Points[3].Record = 11
	if err := bad.check(); err == nil {
		t.Error("a single point in a record of totals was taken")
	}
}
