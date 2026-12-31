// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/client"
)

// The price of an active tariff the server did not tell at first is asked for again, not on every read, and once it
// is told it is not asked for again.
func TestAPriceThatWasNotToldIsAskedForAgain(t *testing.T) {
	var asked atomic.Int32
	var tells atomic.Bool
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		if !tells.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/sep+xml")
		_, _ = w.Write([]byte(`<ConsumptionTariffIntervalList xmlns="urn:ieee:std:2030.5:ns" all="1" results="1"><ConsumptionTariffInterval><consumptionBlock>0</consumptionBlock><price>2500</price><startValue>0</startValue></ConsumptionTariffInterval></ConsumptionTariffIntervalList>`))
	}))
	defer hs.Close()
	c, err := client.New(client.Config{Server: hs.URL, HTTPClient: hs.Client()})
	if err != nil {
		t.Fatal(err)
	}
	x := &conn{c: c, prices: map[string]price{}}
	href := "/tti/1"
	tti := &sep.TimeTariffInterval{}
	tti.Href = &href
	tti.ConsumptionTariffIntervalListLink = &sep.ConsumptionTariffIntervalListLink{}
	tti.ConsumptionTariffIntervalListLink.Href = "/tti/1/cti"

	var all sync.WaitGroup
	for range 5 {
		all.Go(func() {
			if v, ok := x.price(t.Context(), tti); ok {
				t.Errorf("%v, though the server did not tell it", v)
			}
		})
	}
	all.Wait()
	first := asked.Load()
	if first == 0 {
		t.Fatal("not asked")
	}
	tells.Store(true)
	if _, ok := x.price(t.Context(), tti); ok || asked.Load() != first {
		t.Fatalf("asked again at once: %d, then %d times", first, asked.Load())
	}
	x.prices[href] = price{asked: time.Now().Add(-priceAgain)}
	for range 3 {
		if v, ok := x.price(t.Context(), tti); !ok || v != 2500 {
			t.Fatalf("%v %v, not 2500", v, ok)
		}
	}
	if n := asked.Load(); n != first+1 {
		t.Errorf("asked %d times after it was told", n-first)
	}
}
