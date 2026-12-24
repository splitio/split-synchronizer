package storage

import (
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/go-split-commons/v10/storage"
)

// Granularity selection constants to be used upon component instantiation
const (
	HistoricTelemetryGranularityMinute = iota
	HistoricTelemetryGranularityHour
	HistoricTelemetryGranularityDay
)

// TimeslicedProxyEndpointTelemetry is a proxy telemetry facade (yet another) that bundles global data
// and historic data by timeslice (for observability purposes)
type TimeslicedProxyEndpointTelemetry interface {
	ProxyTelemetryFacade
	TimeslicedReport() TimeSliceData
	TotalMetricsReport() map[string]ForResource
}

// TimeslicedProxyEndpointTelemetryImpl is an implementation of `TimeslicedProxyEnxpointTelemetry`
type TimeslicedProxyEndpointTelemetryImpl struct {
	ProxyTelemetryFacade
	telemetryByTimeSlice telemetryByTimeSlice
	timeSliceWidth       int64
	maxTimeSlices        int
	mutex                sync.Mutex
	clock                clock // this is just to be able to mock the time and do proper unit testing
}

// NewTimeslicedProxyEndpointTelemetry constructs a new timesliced proxy-endpoint telemetry
func NewTimeslicedProxyEndpointTelemetry(wrapped ProxyTelemetryFacade, width int64, maxTimeSlices int) *TimeslicedProxyEndpointTelemetryImpl {
	return &TimeslicedProxyEndpointTelemetryImpl{
		ProxyTelemetryFacade: wrapped,
		telemetryByTimeSlice: make(telemetryByTimeSlice),
		timeSliceWidth:       width,
		maxTimeSlices:        maxTimeSlices,
		clock:                &sysClock{},
	}
}

// CellTelemetryStatusOverflow is the single bounded status label used when a
// cell exhausts its configured concrete status-code cardinality or emits an
// invalid HTTP status. It cannot collide with a valid three-digit HTTP status.
const CellTelemetryStatusOverflow = -1

// CellTelemetryRegistryConfig bounds every per-cell telemetry collection.
type CellTelemetryRegistryConfig struct {
	// MaxCells is the maximum number of independently attributed cells.
	MaxCells int
	// MaxStatusCodes includes concrete statuses and the reserved overflow label.
	MaxStatusCodes int
	// CounterCount fixes the number of independent monotonic counters per cell.
	CounterCount int
}

// CellEndpointTelemetry records request metrics only for an explicitly
// resolved cell reference. Implementations must not fall back to another cell.
type CellEndpointTelemetry interface {
	RecordCellEndpointLatency(reference string, endpoint int, latency time.Duration)
	IncrCellEndpointStatus(reference string, endpoint int, status int)
}

// CellTelemetryRegistry owns independent bounded telemetry for exact cell
// references. Its legacy methods delegate only to the one configured global
// self-telemetry destination. It starts no goroutines and holds no I/O locks.
type CellTelemetryRegistry struct {
	global ProxyEndpointTelemetry
	config CellTelemetryRegistryConfig

	// mu guards cells and order.
	mu                 sync.RWMutex
	cells              map[string]*cellTelemetry
	order              []string
	droppedCellUpdates atomic.Uint64
}

type cellTelemetry struct {
	latencies ProxyEndpointLatenciesImpl

	mu           sync.Mutex
	statusCodes  []map[int]int64
	seenStatuses map[int]struct{}
	maxStatuses  int
	counters     []int64
	cursor       int64
}

// NewCellTelemetryRegistry validates fixed bounds and constructs an empty
// registry around the process's one global self-telemetry destination.
func NewCellTelemetryRegistry(global ProxyEndpointTelemetry, config CellTelemetryRegistryConfig) (*CellTelemetryRegistry, error) {
	if global == nil {
		return nil, errors.New("cell telemetry: global destination must not be nil")
	}
	if config.MaxCells <= 0 || config.MaxStatusCodes <= 0 {
		return nil, errors.New("cell telemetry: cell and status bounds must be positive")
	}
	if config.CounterCount < 0 {
		return nil, errors.New("cell telemetry: counter count must not be negative")
	}
	return &CellTelemetryRegistry{
		global: global,
		config: config,
		cells:  make(map[string]*cellTelemetry),
		order:  make([]string, 0, config.MaxCells),
	}, nil
}

func newCellTelemetry(config CellTelemetryRegistryConfig) *cellTelemetry {
	return &cellTelemetry{
		latencies:    newProxyEndpointLatenciesImpl(),
		statusCodes:  make([]map[int]int64, TelemetryKeysServerSideEndpoint+1),
		seenStatuses: make(map[int]struct{}, config.MaxStatusCodes),
		maxStatuses:  config.MaxStatusCodes,
		counters:     make([]int64, config.CounterCount),
	}
}

func validCellTelemetryEndpoint(endpoint int) bool {
	return endpoint >= AuthEndpoint && endpoint <= TelemetryKeysServerSideEndpoint
}

func (r *CellTelemetryRegistry) cell(reference string, create bool) *cellTelemetry {
	if reference == "" {
		return nil
	}
	lock := &r.mu
	if !create {
		lock.RLock()
		defer lock.RUnlock()
		return r.cells[reference]
	}
	lock.RLock()
	if cell, ok := r.cells[reference]; ok {
		lock.RUnlock()
		return cell
	}
	if len(r.cells) >= r.config.MaxCells {
		lock.RUnlock()
		r.droppedCellUpdates.Add(1)
		return nil
	}
	lock.RUnlock()
	lock.Lock()
	defer lock.Unlock()
	if cell, ok := r.cells[reference]; ok {
		return cell
	}
	if len(r.cells) >= r.config.MaxCells {
		r.droppedCellUpdates.Add(1)
		return nil
	}
	cell := newCellTelemetry(r.config)
	r.cells[reference] = cell
	r.order = append(r.order, reference)
	return cell
}

// CellReferences returns only cells with recorded telemetry, in first-use
// order. It never returns credentials or a substitute first cell.
func (r *CellTelemetryRegistry) CellReferences() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.order...)
}

// DroppedCellUpdates returns the number of nonempty cell updates rejected because MaxCells was exhausted.
func (r *CellTelemetryRegistry) DroppedCellUpdates() uint64 {
	return r.droppedCellUpdates.Load()
}

// RemoveCell deletes exactly reference's counters, cursor and request metrics.
// It returns whether a cell existed. A later recording starts with zero state.
func (r *CellTelemetryRegistry) RemoveCell(reference string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.cells[reference]; !exists {
		return false
	}
	delete(r.cells, reference)
	for index, candidate := range r.order {
		if candidate == reference {
			r.order = append(r.order[:index], r.order[index+1:]...)
			break
		}
	}
	return true
}

// RecordEndpointLatency preserves legacy global self-telemetry behavior.
func (r *CellTelemetryRegistry) RecordEndpointLatency(endpoint int, latency time.Duration) {
	r.global.RecordEndpointLatency(endpoint, latency)
}

// IncrEndpointStatus preserves legacy global self-telemetry behavior.
func (r *CellTelemetryRegistry) IncrEndpointStatus(endpoint int, status int) {
	r.global.IncrEndpointStatus(endpoint, status)
}

// PeekEndpointLatency reads only the global self-telemetry destination.
func (r *CellTelemetryRegistry) PeekEndpointLatency(endpoint int) []int64 {
	return r.global.PeekEndpointLatency(endpoint)
}

// PeekEndpointStatus reads only the global self-telemetry destination.
func (r *CellTelemetryRegistry) PeekEndpointStatus(endpoint int) map[int]int64 {
	return r.global.PeekEndpointStatus(endpoint)
}

// RecordCellEndpointLatency records a fixed latency bucket for exactly reference.
func (r *CellTelemetryRegistry) RecordCellEndpointLatency(reference string, endpoint int, latency time.Duration) {
	if !validCellTelemetryEndpoint(endpoint) {
		return
	}
	if cell := r.cell(reference, true); cell != nil {
		cell.latencies.RecordEndpointLatency(endpoint, latency)
	}
}

// IncrCellEndpointStatus increments exactly reference's bounded status labels.
func (r *CellTelemetryRegistry) IncrCellEndpointStatus(reference string, endpoint int, status int) {
	if !validCellTelemetryEndpoint(endpoint) {
		return
	}
	if cell := r.cell(reference, true); cell != nil {
		cell.incrStatus(endpoint, status)
	}
}

// AddCounter adds a positive delta to one fixed per-cell counter. Invalid
// indexes, non-positive deltas, cell-limit exhaustion and int64 overflow are
// rejected without changing any counter.
func (r *CellTelemetryRegistry) AddCounter(reference string, counter int, delta int64) bool {
	if counter < 0 || counter >= r.config.CounterCount || delta <= 0 {
		return false
	}
	cell := r.cell(reference, true)
	if cell == nil {
		return false
	}
	cell.mu.Lock()
	defer cell.mu.Unlock()
	if cell.counters[counter] > math.MaxInt64-delta {
		return false
	}
	cell.counters[counter] += delta
	return true
}

// SetCursor replaces exactly reference's independent non-negative cursor.
func (r *CellTelemetryRegistry) SetCursor(reference string, cursor int64) bool {
	if cursor < 0 {
		return false
	}
	cell := r.cell(reference, true)
	if cell == nil {
		return false
	}
	cell.mu.Lock()
	cell.cursor = cursor
	cell.mu.Unlock()
	return true
}

// Counters returns a detached fixed-length counter snapshot for exactly
// reference. The boolean is false after cleanup or when no cell was recorded.
func (r *CellTelemetryRegistry) Counters(reference string) ([]int64, bool) {
	cell := r.cell(reference, false)
	if cell == nil {
		return nil, false
	}
	cell.mu.Lock()
	defer cell.mu.Unlock()
	return append([]int64(nil), cell.counters...), true
}

// CounterSnapshot returns detached counters and the cursor from one cell-lock acquisition.
func (r *CellTelemetryRegistry) CounterSnapshot(reference string) ([]int64, int64, bool) {
	cell := r.cell(reference, false)
	if cell == nil {
		return nil, 0, false
	}
	cell.mu.Lock()
	defer cell.mu.Unlock()
	return append([]int64(nil), cell.counters...), cell.cursor, true
}

// Cursor returns exactly reference's independent cursor.
func (r *CellTelemetryRegistry) Cursor(reference string) (int64, bool) {
	cell := r.cell(reference, false)
	if cell == nil {
		return 0, false
	}
	cell.mu.Lock()
	defer cell.mu.Unlock()
	return cell.cursor, true
}

func (c *cellTelemetry) incrStatus(endpoint int, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if status < 100 || status > 999 {
		status = CellTelemetryStatusOverflow
	}
	if c.statusCodes[endpoint] == nil {
		c.statusCodes[endpoint] = make(map[int]int64)
	}
	statuses := c.statusCodes[endpoint]
	if status != CellTelemetryStatusOverflow {
		_, seen := c.seenStatuses[status]
		if !seen && len(c.seenStatuses) >= c.maxStatuses-1 {
			status = CellTelemetryStatusOverflow
		}
	}
	if status != CellTelemetryStatusOverflow {
		c.seenStatuses[status] = struct{}{}
	}
	statuses[status]++
}

// PeekCellEndpointLatency returns a detached fixed-bucket snapshot for exactly
// reference, or nil when that cell has no telemetry.
func (r *CellTelemetryRegistry) PeekCellEndpointLatency(reference string, endpoint int) []int64 {
	if !validCellTelemetryEndpoint(endpoint) {
		return nil
	}
	if cell := r.cell(reference, false); cell != nil {
		return cell.latencies.PeekEndpointLatency(endpoint)
	}
	return nil
}

// PeekCellEndpointStatus returns a detached bounded status snapshot for exactly
// reference, or nil when that cell has no telemetry.
func (r *CellTelemetryRegistry) PeekCellEndpointStatus(reference string, endpoint int) map[int]int64 {
	if !validCellTelemetryEndpoint(endpoint) {
		return nil
	}
	cell := r.cell(reference, false)
	if cell == nil {
		return nil
	}
	cell.mu.Lock()
	defer cell.mu.Unlock()
	return cloneCellStatusMap(cell.statusCodes[endpoint])
}

func cloneCellStatusMap(statuses map[int]int64) map[int]int64 {
	if statuses == nil {
		return nil
	}
	cloned := make(map[int]int64, len(statuses))
	for status, count := range statuses {
		cloned[status] = count
	}
	return cloned
}

var _ ProxyEndpointTelemetry = (*CellTelemetryRegistry)(nil)
var _ CellEndpointTelemetry = (*CellTelemetryRegistry)(nil)

func (t *TimeslicedProxyEndpointTelemetryImpl) TotalMetricsReport() map[string]ForResource {
	return map[string]ForResource{
		"auth":                          newForResource(t.PeekEndpointLatency(AuthEndpoint), t.PeekEndpointStatus(AuthEndpoint)),
		"splitChanges":                  newForResource(t.PeekEndpointLatency(SplitChangesEndpoint), t.PeekEndpointStatus(SplitChangesEndpoint)),
		"segmentChanges":                newForResource(t.PeekEndpointLatency(SegmentChangesEndpoint), t.PeekEndpointStatus(SegmentChangesEndpoint)),
		"mySegments":                    newForResource(t.PeekEndpointLatency(MySegmentsEndpoint), t.PeekEndpointStatus(MySegmentsEndpoint)),
		"impressionsBulk":               newForResource(t.PeekEndpointLatency(ImpressionsBulkEndpoint), t.PeekEndpointStatus(ImpressionsBulkEndpoint)),
		"impressionsBulkBeacon":         newForResource(t.PeekEndpointLatency(ImpressionsBulkBeaconEndpoint), t.PeekEndpointStatus(ImpressionsBulkBeaconEndpoint)),
		"impressionsCount":              newForResource(t.PeekEndpointLatency(ImpressionsCountEndpoint), t.PeekEndpointStatus(ImpressionsCountEndpoint)),
		"impressionsCountBeacon":        newForResource(t.PeekEndpointLatency(ImpressionsCountBeaconEndpoint), t.PeekEndpointStatus(ImpressionsCountBeaconEndpoint)),
		"eventsBulk":                    newForResource(t.PeekEndpointLatency(EventsBulkEndpoint), t.PeekEndpointStatus(EventsBulkEndpoint)),
		"eventsBulkBeacon":              newForResource(t.PeekEndpointLatency(EventsBulkBeaconEndpoint), t.PeekEndpointStatus(EventsBulkBeaconEndpoint)),
		"telemetryConfig":               newForResource(t.PeekEndpointLatency(TelemetryConfigEndpoint), t.PeekEndpointStatus(TelemetryConfigEndpoint)),
		"telemetryRuntime":              newForResource(t.PeekEndpointLatency(TelemetryRuntimeEndpoint), t.PeekEndpointStatus(TelemetryRuntimeEndpoint)),
		"telemetryBeaconRuntime":        newForResource(t.PeekEndpointLatency(TelemetryRuntimeBeaconEndpoint), t.PeekEndpointStatus(TelemetryRuntimeBeaconEndpoint)),
		"telemetryKeysClientSide":       newForResource(t.PeekEndpointLatency(TelemetryKeysClientSideEndpoint), t.PeekEndpointStatus(TelemetryKeysClientSideEndpoint)),
		"telemetryKeysClientSideBeacon": newForResource(t.PeekEndpointLatency(TelemetryKeysClientSideBeaconEndpoint), t.PeekEndpointStatus(TelemetryKeysClientSideBeaconEndpoint)),
		"telemetryKeysServerSide":       newForResource(t.PeekEndpointLatency(TelemetryKeysServerSideEndpoint), t.PeekEndpointStatus(TelemetryKeysServerSideEndpoint)),
	}
}

// TimeslicedReport returns a report of the latest metrics split into N time-slices
func (t *TimeslicedProxyEndpointTelemetryImpl) TimeslicedReport() TimeSliceData {
	// gather the data
	t.mutex.Lock()
	data := make([]*timeSliceTelemetry, 0, len(t.telemetryByTimeSlice))
	for _, v := range t.telemetryByTimeSlice {
		if v != nil { // should always be true but still...
			data = append(data, v)
		}
	}
	t.mutex.Unlock()

	return formatTimeSeriesData(data)
}

// RecordEndpointLatency increments the latency bucket for a specific endpoint (global + historic records are updated)
func (t *TimeslicedProxyEndpointTelemetryImpl) RecordEndpointLatency(endpoint int, latency time.Duration) {
	t.ProxyTelemetryFacade.RecordEndpointLatency(endpoint, latency)
	timesliced := t.geHistoricForTS(t.clock.Now())
	timesliced.latencies.RecordEndpointLatency(endpoint, latency)
}

// IncrEndpointStatus increments the status code count for a specific endpont/status code (global + historic records are updated)
func (t *TimeslicedProxyEndpointTelemetryImpl) IncrEndpointStatus(endpoint int, status int) {
	t.ProxyTelemetryFacade.IncrEndpointStatus(endpoint, status)
	timesliced := t.geHistoricForTS(t.clock.Now())
	timesliced.statusCodes.IncrEndpointStatus(endpoint, status)
}

func (t *TimeslicedProxyEndpointTelemetryImpl) geHistoricForTS(ts time.Time) *timeSliceTelemetry {
	timeSlice := keyForTimeSlice(ts, t.timeSliceWidth)

	// The following critical section guards access to the timeslice -> telemetry map AND
	// the rollover mechanism if a new entry is created and the count is greater than the allowed max.
	// `EndpointStatusCodes & `ProxyEndpointLatencies` structs have their own synchronization mechanisms
	// and are safe to use by the the reference is returned
	t.mutex.Lock()
	current, ok := t.telemetryByTimeSlice[timeSlice]
	if !ok {
		current = newTimeSliceTelemetry(timeSlice)
		t.telemetryByTimeSlice[timeSlice] = current
		if len(t.telemetryByTimeSlice) > t.maxTimeSlices {
			t.unsafeRollover()
		}
	}
	t.mutex.Unlock()
	return current
}

// warning: This method is meant to be called from `getHistoricForTS` whenever needed WITH THE LOCK ACQUIRED. Otherwise it may crash the app
func (t *TimeslicedProxyEndpointTelemetryImpl) unsafeRollover() {
	if len(t.telemetryByTimeSlice) <= t.maxTimeSlices {
		return // we're within boundaries, nothing to do here
	}

	keys := make([]int64, 0, len(t.telemetryByTimeSlice))
	for key := range t.telemetryByTimeSlice {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	for _, key := range keys[0:(len(keys) - t.maxTimeSlices)] { // narrow view of the slice only contain older elements to be deleted
		delete(t.telemetryByTimeSlice, key)
	}
}

type telemetryByTimeSlice map[int64]*timeSliceTelemetry

type timeSliceTelemetry struct {
	timeSlice   int64
	statusCodes EndpointStatusCodes
	latencies   ProxyEndpointLatenciesImpl
}

func newTimeSliceTelemetry(timeSlice int64) *timeSliceTelemetry {
	return &timeSliceTelemetry{
		timeSlice:   timeSlice,
		statusCodes: newEndpointStatusCodes(),
		latencies:   newProxyEndpointLatenciesImpl(), // TODO(mredolatti): in the future, check why this is not returning a pointer
	}
}

func keyForTimeSlice(t time.Time, intervalWidthInSeconds int64) int64 {
	curr := t.Unix()
	return curr - (curr % intervalWidthInSeconds)
}

// TimeSliceData splits the latest metrics in N entries of fixed x-seconds width timeslices
type TimeSliceData []ForTimeSlice

// ForTimeSlice stores all the data for a certain time-slice
type ForTimeSlice struct {
	TimeSlice int64                  `json:"timeslice"`
	Resources map[string]ForResource `json:"resources"`
}

// ForResource bundles latencies & status code for a specific timeslice
type ForResource struct {
	Latencies    []int64       `json:"latencies"`
	StatusCodes  map[int]int64 `json:"statusCodes"`
	RequestCount int           `json:"requestCount"`
}

func newForResource(latencies []int64, statusCodes map[int]int64) ForResource {
	var count int64
	for _, partialCount := range statusCodes {
		count += partialCount
	}

	return ForResource{
		Latencies:    latencies,
		StatusCodes:  statusCodes,
		RequestCount: int(count),
	}
}

func formatTimeSeriesData(data []*timeSliceTelemetry) TimeSliceData {
	sort.Slice(data, func(i, j int) bool { return data[i].timeSlice < data[j].timeSlice })
	toRet := make(TimeSliceData, 0, len(data))
	for _, ts := range data {
		toRet = append(toRet, ForTimeSlice{
			TimeSlice: ts.timeSlice,
			Resources: map[string]ForResource{
				"auth":                          newForResource(ts.latencies.auth.ReadAll(), ts.statusCodes.auth.peek()),
				"splitChanges":                  newForResource(ts.latencies.splitChanges.ReadAll(), ts.statusCodes.splitChanges.peek()),
				"segmentChanges":                newForResource(ts.latencies.segmentChanges.ReadAll(), ts.statusCodes.segmentChanges.peek()),
				"mySegments":                    newForResource(ts.latencies.mySegments.ReadAll(), ts.statusCodes.mySegments.peek()),
				"impressionsBulk":               newForResource(ts.latencies.impressionsBulk.ReadAll(), ts.statusCodes.impressionsBulk.peek()),
				"impressionsBulkBeacon":         newForResource(ts.latencies.impressionsBulkBeacon.ReadAll(), ts.statusCodes.impressionsBulkBeacon.peek()),
				"impressionsCount":              newForResource(ts.latencies.impressionsCount.ReadAll(), ts.statusCodes.impressionsCount.peek()),
				"impressionsCountBeacon":        newForResource(ts.latencies.impressionsCountBeacon.ReadAll(), ts.statusCodes.impressionsCountBeacon.peek()),
				"eventsBulk":                    newForResource(ts.latencies.eventsBulk.ReadAll(), ts.statusCodes.eventsBulk.peek()),
				"eventsBulkBeacon":              newForResource(ts.latencies.eventsBulkBeacon.ReadAll(), ts.statusCodes.eventsBulkBeacon.peek()),
				"telemetryConfig":               newForResource(ts.latencies.telemetryConfig.ReadAll(), ts.statusCodes.telemetryConfig.peek()),
				"telemetryRuntime":              newForResource(ts.latencies.telemetryRuntime.ReadAll(), ts.statusCodes.telemetryRuntime.peek()),
				"telemetryBeaconRuntime":        newForResource(ts.latencies.telemetryBeaconRuntime.ReadAll(), ts.statusCodes.telemetryBeaconRuntime.peek()),
				"telemetryKeysClientSide":       newForResource(ts.latencies.telemetryKeysClientSide.ReadAll(), ts.statusCodes.telemetryRuntime.peek()),
				"telemetryKeysClientSideBeacon": newForResource(ts.latencies.telemetryKeysClientSideBeacon.ReadAll(), ts.statusCodes.telemetryRuntime.peek()),
				"telemetryKeysServerSide":       newForResource(ts.latencies.telemetryKeysServerSide.ReadAll(), ts.statusCodes.telemetryRuntime.peek()),
			},
		})
	}
	return toRet
}

// clock interface for mocking
type clock interface {
	Now() time.Time
}

type sysClock struct{}

func (c *sysClock) Now() time.Time { return time.Now() }

var _ TimeslicedProxyEndpointTelemetry = (*TimeslicedProxyEndpointTelemetryImpl)(nil)
var _ ProxyTelemetryPeeker = (*TimeslicedProxyEndpointTelemetryImpl)(nil)
var _ storage.TelemetryPeeker = (*TimeslicedProxyEndpointTelemetryImpl)(nil)
