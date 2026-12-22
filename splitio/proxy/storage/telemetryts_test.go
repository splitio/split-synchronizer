package storage

import (
	"encoding/json"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"
)

type mockClock struct {
	base  time.Time
	count int
}

func (c *mockClock) Now() time.Time {
	c.count++
	return c.base.Add(time.Duration(c.count) * time.Millisecond)
}

func TestHistoricProxyTelemetry(t *testing.T) {
	clk := mockClock{base: time.Now().Truncate(time.Minute)}
	toWrap := NewProxyTelemetryFacade()
	timesliced := NewTimeslicedProxyEndpointTelemetry(toWrap, 60, 5)
	timesliced.clock = &clk

	endpoints := []int{
		AuthEndpoint,
		SplitChangesEndpoint,
		SegmentChangesEndpoint,
		MySegmentsEndpoint,
		ImpressionsBulkEndpoint,
		ImpressionsBulkBeaconEndpoint,
		ImpressionsCountEndpoint,
		ImpressionsCountBeaconEndpoint,
		EventsBulkEndpoint,
		EventsBulkBeaconEndpoint,
		TelemetryConfigEndpoint,
		TelemetryRuntimeEndpoint,
		TelemetryRuntimeBeaconEndpoint,
		TelemetryKeysClientSideEndpoint,
		TelemetryKeysClientSideBeaconEndpoint,
		TelemetryKeysServerSideEndpoint,
	}

	oldestTs := keyForTimeSlice(clk.base, 60) // store the oldest timeslice, so we can see it's no longet present after eviction
	for idx := 0; idx < 5; idx++ {
		// add metrics to endpoints
		for _, endpoint := range endpoints {
			timesliced.RecordEndpointLatency(endpoint, 1*time.Nanosecond) // put a one on the FIRST slot of each latency bucket array
			timesliced.RecordEndpointLatency(endpoint, 5*time.Hour)       // put a one on the LAST slot of each latency bucket array
			timesliced.IncrEndpointStatus(endpoint, 200)                  // add a successful call
			timesliced.IncrEndpointStatus(endpoint, 500)                  // add a failed call
		}
		clk.base = clk.base.Add(60 * time.Second)
	}

	if len(timesliced.telemetryByTimeSlice) != 5 {
		t.Error("there should be records in 5 timeslices")
	}

	if _, ok := timesliced.telemetryByTimeSlice[oldestTs]; !ok {
		t.Error("the oldest TS shuoldn't have been evicted yet")
	}

	// add a 6th timeslice (oldest should be cropped out)
	for _, endpoint := range endpoints {
		timesliced.RecordEndpointLatency(endpoint, 1*time.Nanosecond) // put a one on the FIRST slot of each latency bucket array
		timesliced.RecordEndpointLatency(endpoint, 1*time.Hour)       // put a one on the LAST slot of each latency bucket array
		timesliced.IncrEndpointStatus(endpoint, 200)                  // add a successful call
		timesliced.IncrEndpointStatus(endpoint, 500)                  // add a failed call
	}

	if len(timesliced.telemetryByTimeSlice) != 5 {
		t.Error("there should be records in 5 timeslices")
	}

	if _, ok := timesliced.telemetryByTimeSlice[oldestTs]; ok {
		t.Error("the oldest TS shuoldn have been evicted after adding the 6th timeslice")
	}

	// manually build the expected report and check it against the generated one
	expectedStatusCodes := map[int]int64{200: 1, 500: 1}
	expectedLatencies := []int64{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	expectedData := TimeSliceData{}
	for _, ts := range []int64{oldestTs + 60, oldestTs + 120, oldestTs + 180, oldestTs + 240, oldestTs + 300} {
		expectedData = append(expectedData, ForTimeSlice{
			TimeSlice: ts,
			Resources: map[string]ForResource{
				"auth":                          {expectedLatencies, expectedStatusCodes, 2},
				"splitChanges":                  {expectedLatencies, expectedStatusCodes, 2},
				"segmentChanges":                {expectedLatencies, expectedStatusCodes, 2},
				"mySegments":                    {expectedLatencies, expectedStatusCodes, 2},
				"impressionsBulk":               {expectedLatencies, expectedStatusCodes, 2},
				"impressionsBulkBeacon":         {expectedLatencies, expectedStatusCodes, 2},
				"impressionsCount":              {expectedLatencies, expectedStatusCodes, 2},
				"impressionsCountBeacon":        {expectedLatencies, expectedStatusCodes, 2},
				"eventsBulk":                    {expectedLatencies, expectedStatusCodes, 2},
				"eventsBulkBeacon":              {expectedLatencies, expectedStatusCodes, 2},
				"telemetryConfig":               {expectedLatencies, expectedStatusCodes, 2},
				"telemetryRuntime":              {expectedLatencies, expectedStatusCodes, 2},
				"telemetryBeaconRuntime":        {expectedLatencies, expectedStatusCodes, 2},
				"telemetryKeysClientSide":       {expectedLatencies, expectedStatusCodes, 2},
				"telemetryKeysClientSideBeacon": {expectedLatencies, expectedStatusCodes, 2},
				"telemetryKeysServerSide":       {expectedLatencies, expectedStatusCodes, 2},
			},
		})
	}

	generated := timesliced.TimeslicedReport()
	if lgen, lexp := len(generated), len(expectedData); lgen != lexp {
		t.Error("generated & expected have different lengths: ", lgen, lexp)
		return // to avoid panicking on the test below
	}

	for idx := range generated {
		if !reflect.DeepEqual(generated[idx], expectedData[idx]) {
			t.Errorf("index: %d - generated & expected data don't match", idx)
			t.Errorf("generated: %+v", generated[idx])
			t.Errorf("expected: %+v", expectedData[idx])
		}
	}

	// we update latencies & status codes with global number (everything was called 6 times)
	expectedStatusCodes = map[int]int64{200: 6, 500: 6}
	expectedLatencies = []int64{6, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 6}
	expectedTotalReport := map[string]ForResource{
		"auth":                          {expectedLatencies, expectedStatusCodes, 12},
		"splitChanges":                  {expectedLatencies, expectedStatusCodes, 12},
		"segmentChanges":                {expectedLatencies, expectedStatusCodes, 12},
		"mySegments":                    {expectedLatencies, expectedStatusCodes, 12},
		"impressionsBulk":               {expectedLatencies, expectedStatusCodes, 12},
		"impressionsBulkBeacon":         {expectedLatencies, expectedStatusCodes, 12},
		"impressionsCount":              {expectedLatencies, expectedStatusCodes, 12},
		"impressionsCountBeacon":        {expectedLatencies, expectedStatusCodes, 12},
		"eventsBulk":                    {expectedLatencies, expectedStatusCodes, 12},
		"eventsBulkBeacon":              {expectedLatencies, expectedStatusCodes, 12},
		"telemetryConfig":               {expectedLatencies, expectedStatusCodes, 12},
		"telemetryRuntime":              {expectedLatencies, expectedStatusCodes, 12},
		"telemetryBeaconRuntime":        {expectedLatencies, expectedStatusCodes, 12},
		"telemetryKeysClientSide":       {expectedLatencies, expectedStatusCodes, 12},
		"telemetryKeysClientSideBeacon": {expectedLatencies, expectedStatusCodes, 12},
		"telemetryKeysServerSide":       {expectedLatencies, expectedStatusCodes, 12},
	}

	if gen := timesliced.TotalMetricsReport(); !reflect.DeepEqual(expectedTotalReport, gen) {
		t.Error("generated total report differs frome expected one")
		jsonGen, _ := json.Marshal(gen)
		jsonExp, _ := json.Marshal(expectedTotalReport)
		t.Errorf("generated: %+v", string(jsonGen))
		t.Errorf("expected: %+v", string(jsonExp))
	}
}

func TestCellTelemetryRegistryIsBoundedAndIsolated(t *testing.T) {
	newRegistry := func(t *testing.T) *CellTelemetryRegistry {
		t.Helper()
		registry, err := NewCellTelemetryRegistry(NewProxyTelemetryFacade(), CellTelemetryRegistryConfig{
			MaxCells:       2,
			MaxStatusCodes: 2,
			CounterCount:   2,
		})
		if err != nil {
			t.Fatalf("construct registry: %v", err)
		}
		return registry
	}

	t.Run("constructor validation", func(t *testing.T) {
		for _, config := range []CellTelemetryRegistryConfig{
			{MaxCells: 0, MaxStatusCodes: 1},
			{MaxCells: 1, MaxStatusCodes: 0},
			{MaxCells: 1, MaxStatusCodes: 1, CounterCount: -1},
		} {
			if _, err := NewCellTelemetryRegistry(NewProxyTelemetryFacade(), config); err == nil {
				t.Errorf("accepted invalid config %+v", config)
			}
		}
		if _, err := NewCellTelemetryRegistry(nil, CellTelemetryRegistryConfig{MaxCells: 1, MaxStatusCodes: 1}); err == nil {
			t.Error("accepted nil global destination")
		}
	})

	t.Run("fixed bounds and independent values", func(t *testing.T) {
		registry := newRegistry(t)
		for _, cell := range []string{"cell-a", "cell-b"} {
			if !registry.AddCounter(cell, 0, 2) || !registry.AddCounter(cell, 1, 3) {
				t.Fatalf("add counters for %s", cell)
			}
		}
		if !registry.SetCursor("cell-a", 11) || !registry.SetCursor("cell-b", 22) {
			t.Fatal("set independent cursors")
		}
		if !registry.AddCounter("cell-a", 0, 1) {
			t.Fatal("increment only cell-a")
		}
		if got, _ := registry.Counters("cell-a"); !reflect.DeepEqual(got, []int64{3, 3}) {
			t.Errorf("cell-a counters = %v", got)
		}
		if got, _ := registry.Counters("cell-b"); !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Errorf("cell-b counters aliased cell-a: %v", got)
		}
		if got, _ := registry.Cursor("cell-a"); got != 11 {
			t.Errorf("cell-a cursor = %d", got)
		}
		if got, _ := registry.Cursor("cell-b"); got != 22 {
			t.Errorf("cell-b cursor = %d", got)
		}

		registry.IncrCellEndpointStatus("cell-a", SplitChangesEndpoint, 200)
		registry.IncrCellEndpointStatus("cell-a", SplitChangesEndpoint, 201)
		registry.IncrCellEndpointStatus("cell-a", SplitChangesEndpoint, 503)
		registry.IncrCellEndpointStatus("cell-b", SplitChangesEndpoint, 200)
		registry.IncrCellEndpointStatus("cell-a", SegmentChangesEndpoint, 200)
		if got := registry.PeekCellEndpointStatus("cell-a", SplitChangesEndpoint); !reflect.DeepEqual(got, map[int]int64{200: 1, CellTelemetryStatusOverflow: 2}) {
			t.Errorf("bounded cell-a statuses = %v", got)
		}
		if got := registry.PeekCellEndpointStatus("cell-b", SplitChangesEndpoint); !reflect.DeepEqual(got, map[int]int64{200: 1}) {
			t.Errorf("cell-b statuses aliased cell-a: %v", got)
		}
		if got := registry.PeekCellEndpointStatus("cell-a", SegmentChangesEndpoint); !reflect.DeepEqual(got, map[int]int64{200: 1}) {
			t.Errorf("existing status label overflowed on another endpoint: %v", got)
		}

		if registry.AddCounter("cell-c", 0, 1) || registry.SetCursor("cell-c", 1) {
			t.Error("third cell exceeded MaxCells")
		}
		for _, invalid := range []struct {
			cell    string
			counter int
			delta   int64
		}{{"", 0, 1}, {"cell-a", -1, 1}, {"cell-a", 2, 1}, {"cell-a", 0, 0}, {"cell-a", 0, -1}} {
			if registry.AddCounter(invalid.cell, invalid.counter, invalid.delta) {
				t.Errorf("accepted invalid counter update %+v", invalid)
			}
		}
		if registry.SetCursor("cell-a", -1) {
			t.Error("accepted negative cursor")
		}

		counters, _ := registry.Counters("cell-a")
		counters[0] = 1000
		statuses := registry.PeekCellEndpointStatus("cell-a", SplitChangesEndpoint)
		statuses[200] = 1000
		if got, _ := registry.Counters("cell-a"); got[0] != 3 {
			t.Error("counter snapshot aliases registry")
		}
		if got := registry.PeekCellEndpointStatus("cell-a", SplitChangesEndpoint); got[200] != 1 {
			t.Error("status snapshot aliases registry")
		}
	})

	t.Run("counter overflow is exact", func(t *testing.T) {
		registry := newRegistry(t)
		if !registry.AddCounter("cell-a", 0, math.MaxInt64) || registry.AddCounter("cell-a", 0, 1) {
			t.Fatal("counter overflow was not rejected")
		}
		if got, _ := registry.Counters("cell-a"); got[0] != math.MaxInt64 {
			t.Errorf("counter changed after overflow: %v", got)
		}
	})

	t.Run("exact cleanup and fresh recreation", func(t *testing.T) {
		registry := newRegistry(t)
		registry.AddCounter("cell-a", 0, 4)
		registry.SetCursor("cell-a", 44)
		registry.IncrCellEndpointStatus("cell-a", SplitChangesEndpoint, 200)
		registry.AddCounter("cell-b", 0, 8)
		if !registry.RemoveCell("cell-a") || registry.RemoveCell("cell-a") {
			t.Fatal("remove must report exactly one existing cell")
		}
		if got := registry.CellReferences(); !reflect.DeepEqual(got, []string{"cell-b"}) {
			t.Fatalf("references after cleanup = %v", got)
		}
		if _, ok := registry.Counters("cell-a"); ok {
			t.Error("removed counters remain")
		}
		if _, ok := registry.Cursor("cell-a"); ok {
			t.Error("removed cursor remains")
		}
		if got := registry.PeekCellEndpointStatus("cell-a", SplitChangesEndpoint); got != nil {
			t.Error("removed statuses remain")
		}
		if got, _ := registry.Counters("cell-b"); !reflect.DeepEqual(got, []int64{8, 0}) {
			t.Errorf("cleanup changed peer cell: %v", got)
		}
		if !registry.AddCounter("cell-a", 1, 1) {
			t.Fatal("recreate cleaned cell")
		}
		if got, _ := registry.Counters("cell-a"); !reflect.DeepEqual(got, []int64{0, 1}) {
			t.Errorf("recreated cell retained old counters: %v", got)
		}
		if got, _ := registry.Cursor("cell-a"); got != 0 {
			t.Errorf("recreated cell retained old cursor: %d", got)
		}
	})

	t.Run("concurrent cells do not alias", func(t *testing.T) {
		registry := newRegistry(t)
		var wg sync.WaitGroup
		for worker := 0; worker < 8; worker++ {
			cell := "cell-a"
			if worker%2 == 1 {
				cell = "cell-b"
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for update := 0; update < 100; update++ {
					if !registry.AddCounter(cell, 0, 1) {
						t.Errorf("concurrent increment for %s", cell)
						return
					}
				}
			}()
		}
		wg.Wait()
		for _, cell := range []string{"cell-a", "cell-b"} {
			if got, _ := registry.Counters(cell); !reflect.DeepEqual(got, []int64{400, 0}) {
				t.Errorf("%s counters = %v", cell, got)
			}
		}
	})
}
