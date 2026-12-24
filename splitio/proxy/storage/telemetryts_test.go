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

func TestCellTelemetryRegistryRecordsConfigAndRuntimeLatencies(t *testing.T) {
	registry, err := NewCellTelemetryRegistry(NewProxyTelemetryFacade(), CellTelemetryRegistryConfig{
		MaxCells:       1,
		MaxStatusCodes: 1,
	})
	if err != nil {
		t.Fatalf("construct registry: %v", err)
	}
	registry.RecordCellEndpointLatency("cell-a", TelemetryConfigEndpoint, time.Nanosecond)
	registry.RecordCellEndpointLatency("cell-a", TelemetryRuntimeEndpoint, 5*time.Hour)

	config := registry.PeekCellEndpointLatency("cell-a", TelemetryConfigEndpoint)
	runtime := registry.PeekCellEndpointLatency("cell-a", TelemetryRuntimeEndpoint)
	if config[0] != 1 || config[len(config)-1] != 0 {
		t.Errorf("config latency buckets = %v, want only the first bucket", config)
	}
	if runtime[0] != 0 || runtime[len(runtime)-1] != 1 {
		t.Errorf("runtime latency buckets = %v, want only the last bucket", runtime)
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

		dropCounter, ok := any(registry).(interface{ DroppedCellUpdates() uint64 })
		if !ok {
			t.Fatal("registry does not account for dropped cell updates")
		}
		beforeDrops := dropCounter.DroppedCellUpdates()
		if registry.AddCounter("cell-c", 0, 1) {
			t.Error("third cell counter exceeded MaxCells")
		}
		if got := dropCounter.DroppedCellUpdates(); got != beforeDrops+1 {
			t.Errorf("drops after rejected counter = %d, want %d", got, beforeDrops+1)
		}
		if registry.SetCursor("cell-c", 1) {
			t.Error("third cell cursor exceeded MaxCells")
		}
		if got := dropCounter.DroppedCellUpdates(); got != beforeDrops+2 {
			t.Errorf("drops after rejected cursor = %d, want %d", got, beforeDrops+2)
		}
		registry.RecordCellEndpointLatency("cell-c", SplitChangesEndpoint, time.Nanosecond)
		if got := dropCounter.DroppedCellUpdates(); got != beforeDrops+3 {
			t.Errorf("drops after rejected latency = %d, want %d", got, beforeDrops+3)
		}
		registry.IncrCellEndpointStatus("cell-c", SplitChangesEndpoint, 200)
		if got := dropCounter.DroppedCellUpdates(); got != beforeDrops+4 {
			t.Errorf("drops after rejected status = %d, want %d", got, beforeDrops+4)
		}
		if got := registry.CellReferences(); !reflect.DeepEqual(got, []string{"cell-a", "cell-b"}) {
			t.Errorf("excess-cell update created a label: %v", got)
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
		if got := dropCounter.DroppedCellUpdates(); got != beforeDrops+4 {
			t.Errorf("invalid or empty updates changed drops = %d, want %d", got, beforeDrops+4)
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

func TestCellTelemetryRegistryExistingCellUsesReadLock(t *testing.T) {
	registry, err := NewCellTelemetryRegistry(NewProxyTelemetryFacade(), CellTelemetryRegistryConfig{
		MaxCells:       1,
		MaxStatusCodes: 1,
		CounterCount:   1,
	})
	if err != nil {
		t.Fatalf("construct registry: %v", err)
	}
	if !registry.AddCounter("cell-a", 0, 1) {
		t.Fatal("create existing cell")
	}

	registry.mu.RLock()
	started := make(chan struct{})
	result := make(chan *cellTelemetry, 1)
	go func() {
		close(started)
		result <- registry.cell("cell-a", true)
	}()
	<-started
	select {
	case cell := <-result:
		registry.mu.RUnlock()
		if cell == nil {
			t.Fatal("existing cell lookup returned nil")
		}
	case <-time.After(2 * time.Second):
		registry.mu.RUnlock()
		select {
		case <-result:
		case <-time.After(2 * time.Second):
			t.Error("existing cell lookup did not finish after releasing the read lock")
		}
		t.Fatal("existing cell lookup did not finish while the registry read lock was held")
	}
}

func TestCellTelemetryRegistryFullRegistryUsesReadLock(t *testing.T) {
	registry, err := NewCellTelemetryRegistry(NewProxyTelemetryFacade(), CellTelemetryRegistryConfig{
		MaxCells:       1,
		MaxStatusCodes: 1,
	})
	if err != nil {
		t.Fatalf("construct registry: %v", err)
	}
	if registry.cell("cell-a", true) == nil {
		t.Fatal("create cell-a")
	}

	registry.mu.RLock()
	locked := true
	unlock := func() {
		if locked {
			registry.mu.RUnlock()
			locked = false
		}
	}
	defer unlock()

	started := make(chan struct{})
	result := make(chan *cellTelemetry, 1)
	go func() {
		close(started)
		result <- registry.cell("cell-b", true)
	}()
	<-started
	select {
	case cell := <-result:
		if cell != nil {
			unlock()
			t.Fatal("full registry created an excess cell")
		}
		unlock()
	case <-time.After(2 * time.Second):
		unlock()
		select {
		case <-result:
		case <-time.After(2 * time.Second):
			t.Error("full registry lookup did not finish after releasing the read lock")
		}
		t.Fatal("full registry lookup did not finish while the registry read lock was held")
	}
	if got := registry.DroppedCellUpdates(); got != 1 {
		t.Errorf("dropped cell updates = %d, want 1", got)
	}
}

func TestCellTelemetryRegistryCounterSnapshotIsAtomic(t *testing.T) {
	registry, err := NewCellTelemetryRegistry(NewProxyTelemetryFacade(), CellTelemetryRegistryConfig{
		MaxCells:       1,
		MaxStatusCodes: 1,
		CounterCount:   1,
	})
	if err != nil {
		t.Fatalf("construct registry: %v", err)
	}
	if !registry.AddCounter("cell-a", 0, 1) || !registry.SetCursor("cell-a", 1) {
		t.Fatal("initialize counter and cursor")
	}
	snapshotter, ok := any(registry).(interface {
		CounterSnapshot(string) ([]int64, int64, bool)
	})
	if !ok {
		t.Fatal("registry does not offer an atomic counter and cursor snapshot")
	}

	cell := registry.cell("cell-a", false)
	done := make(chan struct{})
	joinWriter := func() bool {
		select {
		case <-done:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
	go func() {
		defer close(done)
		for version := int64(2); version <= 1000; version++ {
			cell.mu.Lock()
			cell.counters[0] = version
			cell.cursor = version
			cell.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		if !joinWriter() {
			t.Error("counter snapshot writer did not finish during cleanup")
		}
	})
	for read := 0; read < 1000; read++ {
		counters, cursor, ok := snapshotter.CounterSnapshot("cell-a")
		if !ok || len(counters) != 1 {
			t.Fatalf("counter snapshot = %v, %d, %v", counters, cursor, ok)
		}
		if counters[0] != cursor {
			t.Fatalf("torn counter snapshot: counter = %d, cursor = %d", counters[0], cursor)
		}
	}
	if !joinWriter() {
		t.Fatal("counter snapshot writer did not finish")
	}

	counters, _, ok := snapshotter.CounterSnapshot("cell-a")
	if !ok || len(counters) != 1 || counters[0] != 1000 {
		t.Fatalf("final counter snapshot = %v, %v", counters, ok)
	}
	counters[0] = -1
	reread, _, ok := snapshotter.CounterSnapshot("cell-a")
	if !ok || len(reread) != 1 {
		t.Fatalf("reread counter snapshot = %v, %v", reread, ok)
	}
	if reread[0] != 1000 {
		t.Errorf("counter snapshot aliases registry: got %d, want 1000", reread[0])
	}
}
