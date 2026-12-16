package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	healthmocks "github.com/splitio/go-split-commons/v10/healthcheck/mocks"
	"github.com/splitio/go-split-commons/v10/service"
	commonsmocks "github.com/splitio/go-split-commons/v10/storage/mocks"
	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestSegmentRepairShutdownJoinsAndSameFileReopenRetries(t *testing.T) {
	var stall atomic.Bool
	stall.Store(true)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if stall.Load() {
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-release:
				w.WriteHeader(http.StatusInternalServerError)
			case <-time.After(5 * time.Second):
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}
		since := r.URL.Query().Get("since")
		switch since {
		case "-1":
			_, _ = w.Write([]byte(`{"name":"s1","since":-1,"till":100,"added":["new"],"removed":[]}`))
		case "100":
			_, _ = w.Write([]byte(`{"name":"s1","since":100,"till":100,"added":[],"removed":[]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	logger := logging.NewLogger(nil)
	advanced := conf.AdvancedConfig{SdkURL: server.URL, HTTPTimeout: 1}
	newRecovery := func(segments *storage.ProxySegmentStorageImpl, interval time.Duration) *SegmentRecovery {
		return newSegmentRecovery(segments, newValidatedSegmentFetcher("synthetic-key", advanced, logger, dtos.Metadata{}), logger, interval)
	}

	path := filepath.Join(t.TempDir(), "retained.db")
	dbw, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	segments := storage.NewProxySegmentStorage(dbw, logger, false)
	require.NoError(t, segments.Update("s1", set.NewSet("old"), set.NewSet(), 50))
	require.NoError(t, segments.MarkPending("s1"))

	recovery := newRecovery(segments, time.Hour)
	recovery.Start(context.Background(), nil)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("repair did not reach the stalled loopback request")
	}
	manager := &recoveryManagerStopStub{}
	runtimeManager := &recoveryAwareManager{Manager: manager, recovery: recovery}
	started := time.Now()
	runtimeManager.Stop()
	assert.True(t, manager.stopped.Load(), "the runtime manager must stop before recovery is joined")
	assert.Less(t, time.Since(started), 3*time.Second, "Stop must join at the configured HTTP bound")
	close(release)
	assert.True(t, segments.HasPending())
	cn, err := segments.ChangeNumber("s1")
	require.NoError(t, err)
	assert.Equal(t, int64(50), cn, "an interrupted repair must not promote a cursor")
	require.NoError(t, dbw.Discard(), "no repair goroutine may write after Stop joins and Bolt closes")

	dbw, err = persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	segments = storage.NewProxySegmentStorage(dbw, logger, true)
	assert.True(t, segments.HasPending(), "same-file reopen must retain the interrupted pending state")
	cn, err = segments.ChangeNumber("s1")
	require.NoError(t, err)
	assert.Equal(t, int64(50), cn)

	stall.Store(false)
	recovery = newRecovery(segments, 10*time.Millisecond)
	recovery.Start(context.Background(), nil)
	require.Eventually(t, func() bool { return !segments.HasPending() }, 3*time.Second, 10*time.Millisecond)
	recovery.Stop()
	full, err := segments.ChangesSince("s1", -1)
	require.NoError(t, err)
	assert.Equal(t, int64(100), full.Till)
	assert.Equal(t, []string{"new"}, full.Added)
	memberships, err := segments.SegmentsFor("new")
	require.NoError(t, err)
	assert.Equal(t, []string{"s1"}, memberships)
	memberships, err = segments.SegmentsFor("old")
	require.NoError(t, err)
	assert.Empty(t, memberships)
	require.NoError(t, dbw.Discard())

	dbw, err = persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments = storage.NewProxySegmentStorage(dbw, logger, true)
	assert.False(t, segments.HasPending())
	_, err = segments.ChangesSince("s1", 50)
	assert.ErrorIs(t, err, storage.ErrSinceParamTooOld, "the committed rebuild floor must survive the second reopen")
	current, err := segments.ChangesSince("s1", 100)
	require.NoError(t, err)
	assert.Equal(t, int64(100), current.Till)
	assert.Empty(t, current.Added)
}

func TestSegmentRepairLateTerminalAfterCancelDoesNotCommit(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)
	require.NoError(t, segments.Update("s1", set.NewSet("old"), set.NewSet(), 50))
	require.NoError(t, segments.MarkPending("s1"))

	terminalEntered := make(chan struct{})
	releaseTerminal := make(chan struct{})
	fetcher := segmentFetchFunc(func(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
		switch params.ChangeNumber() {
		case -1:
			return &dtos.SegmentChangesDTO{Name: name, Since: -1, Till: 100, Added: []string{"new"}, Removed: []string{}}, nil
		case 100:
			close(terminalEntered)
			<-releaseTerminal
			return &dtos.SegmentChangesDTO{Name: name, Since: 100, Till: 100, Added: []string{}, Removed: []string{}}, nil
		default:
			return nil, errors.New("unexpected cursor")
		}
	})
	recovery := newSegmentRecovery(segments, fetcher, logging.NewLogger(nil), 0)
	t.Cleanup(recovery.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- recovery.Repair(ctx, "s1") }()
	<-terminalEntered
	cancel()
	close(releaseTerminal)
	assert.ErrorIs(t, <-result, context.Canceled)
	assert.True(t, segments.HasPending())
	cursor, err := segments.ChangeNumber("s1")
	require.NoError(t, err)
	assert.Equal(t, int64(50), cursor)
	memberships, err := segments.SegmentsFor("old")
	assert.ErrorIs(t, err, storage.ErrSegmentUnavailable)
	assert.Empty(t, memberships)
}

func TestPendingSegmentUsesValidatedRepairAtSharedFetchBoundary(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	logger := logging.NewLogger(nil)
	segments := storage.NewProxySegmentStorage(dbw, logger, false)
	for _, name := range []string{"bulk", "targeted"} {
		require.NoError(t, segments.Update(name, set.NewSet("old"), set.NewSet(), 50))
		require.NoError(t, segments.MarkPending(name))
		require.NoError(t, segments.SetChangeNumber(name, -1))
	}
	require.NoError(t, segments.Update("healthy", set.NewSet("same"), set.NewSet(), 10))

	var requestMu sync.Mutex
	requests := make(map[string][]int64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[len("/segmentChanges/"):]
		since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requestMu.Lock()
		requests[name] = append(requests[name], since)
		requestMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case name == "healthy" && since == 10:
			_, _ = fmt.Fprint(w, `{"name":"healthy","since":10,"till":10,"added":[],"removed":[]}`)
		case since == -1:
			_, _ = fmt.Fprintf(w, `{"name":%q,"since":-1,"till":100,"added":["new"],"removed":[]}`, name)
		case since == 100:
			_, _ = fmt.Fprintf(w, `{"name":%q,"since":100,"till":100,"added":[],"removed":[]}`, name)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	advanced := conf.AdvancedConfig{SdkURL: server.URL, HTTPTimeout: 1}
	validated := newValidatedSegmentFetcher("synthetic-key", advanced, logger, dtos.Metadata{})
	recovery := newSegmentRecovery(segments, validated, logger, 0)
	t.Cleanup(recovery.Stop)
	fetcher := &recoverySegmentFetcher{wrapped: validated, storage: segments, recovery: recovery}
	cache := caching.MakeProxyCache()
	telemetry := commonsmocks.MockTelemetryStorage{
		RecordSyncLatencyCall:    func(int, time.Duration) {},
		RecordSuccessfulSyncCall: func(int, time.Time) {},
	}
	monitor := healthmocks.MockApplicationMonitor{NotifyEventCall: func(int) {}}
	splits := commonsmocks.MockSplitStorage{SegmentNamesCall: func() *set.ThreadUnsafeSet { return set.NewSet("bulk") }}
	rbs := &commonsmocks.MockRuleBasedSegmentStorage{}
	rbs.On("Segments").Return(set.NewSet()).Maybe()

	bulk := caching.NewCacheAwareSegmentSync(splits, segments, rbs, fetcher, logger, telemetry, cache, monitor)
	results, err := bulk.SynchronizeSegments()
	require.NoError(t, err)
	assert.Equal(t, int64(100), results["bulk"].NewChangeNumber)
	targeted := caching.NewCacheAwareSegmentSyncForPolling(splits, segments, rbs, fetcher, logger, telemetry, cache, monitor)
	result, err := targeted.SynchronizeSegment("targeted", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(100), result.NewChangeNumber)
	result, err = targeted.SynchronizeSegment("healthy", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(10), result.NewChangeNumber)

	requestMu.Lock()
	assert.Equal(t, []int64{-1, 100}, requests["bulk"])
	assert.Equal(t, []int64{-1, 100}, requests["targeted"])
	assert.Equal(t, []int64{10}, requests["healthy"], "healthy names keep the ordinary incremental fetch path")
	requestMu.Unlock()
	for _, name := range []string{"bulk", "targeted"} {
		full, err := segments.ChangesSince(name, -1)
		require.NoError(t, err)
		assert.Equal(t, []string{"new"}, full.Added)
		assert.Empty(t, full.Removed)
		memberships, err := segments.SegmentsFor("new")
		require.NoError(t, err)
		assert.Contains(t, memberships, name)
	}
}

func TestRecoveryFetchRejectsCompetingInFlightRepair(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)
	require.NoError(t, segments.Update("s1", set.NewSet("old"), set.NewSet(), 50))
	require.NoError(t, segments.MarkPending("s1"))
	entered := make(chan struct{})
	release := make(chan struct{})
	validated := segmentFetchFunc(func(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
		if params.ChangeNumber() == -1 {
			close(entered)
			<-release
			return &dtos.SegmentChangesDTO{Name: name, Since: -1, Till: 100, Added: []string{"new"}, Removed: []string{}}, nil
		}
		return &dtos.SegmentChangesDTO{Name: name, Since: 100, Till: 100, Added: []string{}, Removed: []string{}}, nil
	})
	recovery := newSegmentRecovery(segments, validated, logging.NewLogger(nil), 0)
	t.Cleanup(recovery.Stop)
	fetcher := &recoverySegmentFetcher{wrapped: validated, storage: segments, recovery: recovery}
	first := make(chan error, 1)
	go func() {
		_, err := fetcher.Fetch("s1", service.MakeSegmentRequestParams().WithChangeNumber(-1))
		first <- err
	}()
	<-entered
	_, err = fetcher.Fetch("s1", service.MakeSegmentRequestParams().WithChangeNumber(-1))
	assert.ErrorIs(t, err, errSegmentRepairInFlight)
	assert.True(t, segments.HasPending())
	close(release)
	require.NoError(t, <-first)
	assert.False(t, segments.HasPending())
}

func TestSegmentRecoveryMaintenanceIndependentOfIdleStream(t *testing.T) {
	for _, test := range []struct {
		name        string
		withPending bool
	}{
		{name: "failed cap clear retries and opens safe export"},
		{name: "unreferenced pending segment repairs", withPending: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var repairCalls atomic.Int32
			streamConnected := make(chan struct{})
			streamRelease := make(chan struct{})
			var streamOnce sync.Once
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/sse":
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					streamOnce.Do(func() { close(streamConnected) })
					select {
					case <-streamRelease:
					case <-r.Context().Done():
					}
				case "/segmentChanges/s1":
					call := repairCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if call == 1 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					since := r.URL.Query().Get("since")
					switch since {
					case "-1":
						_, _ = w.Write([]byte(`{"name":"s1","since":-1,"till":100,"added":["new"],"removed":[]}`))
					case "100":
						_, _ = w.Write([]byte(`{"name":"s1","since":100,"till":100,"added":[],"removed":[]}`))
					default:
						w.WriteHeader(http.StatusBadRequest)
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() {
				select {
				case <-streamRelease:
				default:
					close(streamRelease)
				}
			})

			streamResponse, err := http.Get(server.URL + "/sse")
			require.NoError(t, err)
			t.Cleanup(func() { _ = streamResponse.Body.Close() })
			select {
			case <-streamConnected:
			case <-time.After(2 * time.Second):
				t.Fatal("idle streaming connection did not connect")
			}

			base, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			dbw := &maintenanceDBWrapper{DBWrapper: base}
			t.Cleanup(func() { _ = base.Discard() })
			logger := logging.NewLogger(nil)
			splits := storage.NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
			rbs := storage.NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
			segments := storage.NewProxySegmentStorage(dbw, logger, false)
			require.NoError(t, storage.NewRedisRestoreSink(splits, rbs, segments).Entities(nil, nil))
			require.NoError(t, storage.ApplyCommittedCursors(redisstate.BootState{
				Status: redisstate.BootValid, FlagCursor: 5, RuleBasedSegmentCursor: -1, SegmentCursors: map[string]int64{},
			}, splits, rbs, segments))
			require.True(t, splits.HasServedTillCap())
			if test.withPending {
				require.NoError(t, segments.MarkPending("s1"), "pending name is deliberately not referenced by any flag")
			}

			var clearCalls atomic.Int32
			clearCaps := func() error {
				if segments.HasPending() {
					return nil
				}
				if clearCalls.Add(1) == 1 {
					dbw.failUpdates.Store(true)
					err := liftRestoreTillCaps(splits, rbs, segments)
					dbw.failUpdates.Store(false)
					return err
				}
				return liftRestoreTillCaps(splits, rbs, segments)
			}
			advanced := conf.AdvancedConfig{SdkURL: server.URL, HTTPTimeout: 1}
			recovery := newSegmentRecovery(segments, newValidatedSegmentFetcher("synthetic-key", advanced, logger, dtos.Metadata{}), logger, 10*time.Millisecond)
			recovery.Start(context.Background(), clearCaps)
			t.Cleanup(recovery.Stop)

			require.Eventually(t, func() bool {
				return clearCalls.Load() >= 2 && !splits.HasServedTillCap() && !segments.HasPending()
			}, 4*time.Second, 10*time.Millisecond, fmt.Sprintf("cap clears=%d repairs=%d", clearCalls.Load(), repairCalls.Load()))
			if test.withPending {
				assert.GreaterOrEqual(t, repairCalls.Load(), int32(2), "the failed maintenance repair must retry without an SSE event")
				assert.False(t, segments.HasPending(), "readiness gate must reopen after the validated commit")
				assert.True(t, segments.UnsafeSnapshot(), "a retained rebuild floor must still guard snapshot export")
				memberships, err := segments.SegmentsFor("new")
				require.NoError(t, err)
				assert.Equal(t, []string{"s1"}, memberships)
			} else {
				assert.False(t, proxySnapshotUnsafe(splits, rbs, segments), "export opens only after the durable cap clear succeeds")
			}
		})
	}
}

type recoveryManagerStopStub struct {
	synchronizer.Manager
	stopped atomic.Bool
}

func (m *recoveryManagerStopStub) Stop() { m.stopped.Store(true) }

type maintenanceDBWrapper struct {
	persistent.DBWrapper
	failUpdates atomic.Bool
}

func (w *maintenanceDBWrapper) Update(f func(*bolt.Tx) error) error {
	if w.failUpdates.Load() {
		return errors.New("injected maintenance write failure")
	}
	return w.DBWrapper.Update(f)
}
