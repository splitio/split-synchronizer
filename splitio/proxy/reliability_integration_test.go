package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestNextGenerationIsManifestPlusOneForBootRefreshImport(t *testing.T) {
	testCases := []struct {
		name      string
		seed      bool
		manifest  uint64
		want      int64
		wantError bool
	}{
		{name: "fresh durable state", want: 1},
		{name: "manifest one", seed: true, manifest: 1, want: 2},
		{name: "manifest N", seed: true, manifest: 41, want: 42},
		{name: "largest signed generation", seed: true, manifest: math.MaxInt64 - 1, want: math.MaxInt64},
		{name: "signed overflow", seed: true, manifest: math.MaxInt64, wantError: true},
		{name: "above signed range", seed: true, manifest: math.MaxInt64 + 1, wantError: true},
		{name: "unsigned overflow", seed: true, manifest: math.MaxUint64, wantError: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := newBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Discard()) })
			if tc.seed {
				require.NoError(t, db.Update(func(tx *bolt.Tx) error {
					return storage.WriteGenerationManifest(tx, storage.GenerationManifest{
						Schema: 1, CellID: "cell-a", EnvironmentID: "environment-a", SpecVersion: "1.3",
						Generation: tc.manifest, HistoryFloor: -1, Complete: true,
					})
				}))
			}
			got, err := nextCellGeneration(db)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

type malformedCorpusBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *malformedCorpusBody) Close() error {
	b.closes.Add(1)
	return nil
}

type malformedCorpusGateReader struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *malformedCorpusGateReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.started)
		<-r.release
	})
	return r.reader.Read(p)
}

type malformedCorpusCancelReader struct {
	ctx     context.Context
	started chan struct{}
	once    sync.Once
}

func (r *malformedCorpusCancelReader) Read([]byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

type malformedCorpusReadError struct {
	data []byte
}

func (r *malformedCorpusReadError) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	next := len(r.data) / 2
	if next == 0 {
		next = 1
	}
	n := copy(p, r.data[:next])
	r.data = r.data[n:]
	return n, nil
}

type malformedCorpusTransport struct {
	mutex   sync.Mutex
	mode    string
	bodies  []*malformedCorpusBody
	started chan struct{}
	release chan struct{}
}

func (t *malformedCorpusTransport) setMode(mode string) (chan struct{}, chan struct{}) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.mode = mode
	t.bodies = nil
	t.started, t.release = nil, nil
	if strings.HasPrefix(mode, "stalled") {
		t.started, t.release = make(chan struct{}), make(chan struct{})
	}
	return t.started, t.release
}

func (t *malformedCorpusTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	payload := malformedCorpusPayload(request, t.mode)
	header := http.Header{"Content-Type": []string{"application/json"}}
	if strings.HasSuffix(t.mode, "-gzip") {
		header.Set("Content-Encoding", "gzip")
		payload = malformedCorpusGzip(payload)
	}
	var reader io.Reader = bytes.NewReader(payload)
	if t.started != nil {
		reader = &malformedCorpusGateReader{reader: reader, started: t.started, release: t.release}
	}
	if t.mode == "read-error" {
		reader = &malformedCorpusReadError{data: payload}
	}
	body := &malformedCorpusBody{Reader: reader}
	t.bodies = append(t.bodies, body)
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK", Header: header, Body: body,
		ContentLength: -1, Request: request,
	}, nil
}

func (c *malformedCorpusTransport) assertBodiesClosed(t *testing.T) {
	t.Helper()
	c.mutex.Lock()
	bodies := append([]*malformedCorpusBody(nil), c.bodies...)
	c.mutex.Unlock()
	require.NotEmpty(t, bodies)
	require.Eventually(t, func() bool {
		for _, body := range bodies {
			if body.closes.Load() != 1 {
				return false
			}
		}
		return true
	}, 2*time.Second, time.Millisecond)
	for _, body := range bodies {
		require.Equal(t, int32(1), body.closes.Load())
	}
}

func malformedCorpusGzip(payload []byte) []byte {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write(payload)
	_ = writer.Close()
	return compressed.Bytes()
}

func reversedCorpusCursor(raw string) string {
	value, _ := strconv.ParseInt(raw, 10, 64)
	return strconv.FormatInt(value-1, 10)
}

const malformedCorpusChangedFlagJSON = `{"name":"corpusFlag","status":"ACTIVE","changeNumber":6,"trafficTypeName":"user","defaultTreatment":"off","conditions":[]}`

func malformedCorpusPayload(request *http.Request, mode string) []byte {
	query := request.URL.Query()
	since := query.Get("since")
	if strings.HasSuffix(request.URL.Path, "/splitChanges") {
		if mode == "truncated-json" || mode == "truncated-json-gzip" {
			return []byte(`{"ff":`)
		}
		rbSince := query.Get("rbSince")
		flagData, flagTill, ruleData, ruleTill := "", since, "", rbSince
		if since == "-1" {
			flagData, flagTill, ruleData, ruleTill = parityFlagJSON, "3", parityRbsJSON, "4"
		}
		switch {
		case mode == "reversed-flags":
			flagTill = reversedCorpusCursor(since)
		case mode == "reversed-rules":
			ruleTill = reversedCorpusCursor(rbSince)
		case mode == "empty-flag-name":
			flagData = strings.Replace(parityFlagJSON, `"name":"startFlag"`, `"name":""`, 1)
			flagTill = "6"
		case mode == "empty-rule-name":
			ruleData = strings.Replace(parityRbsJSON, `"name":"startRbs"`, `"name":""`, 1)
			ruleTill = "7"
		case (mode == "changed" || strings.HasPrefix(mode, "stalled") || mode == "read-error") && since == "3":
			flagData, flagTill = malformedCorpusChangedFlagJSON, "6"
		}
		return fmt.Appendf(nil, `{"ff":{"s":%s,"t":%s,"d":[%s]},"rbs":{"s":%s,"t":%s,"d":[%s]}}`,
			since, flagTill, flagData, rbSince, ruleTill, ruleData)
	}
	name := strings.TrimPrefix(request.URL.Path, "/segmentChanges/")
	responseName, till, added := name, since, ""
	if since == "-1" {
		till, added = "10", `"alice"`
		if name == "newSeg" {
			till, added = "20", `"zoe"`
		}
	}
	if mode == "wrong-segment" {
		responseName = "other-segment"
	}
	if mode == "reversed-segment" {
		till = reversedCorpusCursor(since)
	}
	return fmt.Appendf(nil, `{"name":%q,"added":[%s],"removed":[],"since":%s,"till":%s}`, responseName, added, since, till)
}

func TestMalformedUpstreamPayloadCorpus(t *testing.T) {
	cfg, advancedByCell, _ := newRefreshConfig(t)
	transport := &malformedCorpusTransport{mode: "success"}
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
	baseline := servingGeneration(t, runtime, "cell-a")
	assertBaseline := func() {
		t.Helper()
		current := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, baseline.Identity, current.Identity)
		require.Equal(t, baseline.Cursors, current.Cursors)
		require.Equal(t, len(baseline.Stores), len(current.Stores))
		for name, store := range baseline.Stores {
			require.Same(t, store, current.Stores[name], "serving store %s changed after a rejected candidate", name)
		}
	}
	assertReleased := func() {
		t.Helper()
		assertFullCapacity(t, runtime.fetchAdmission, cfg.MultiEnvironment.Resources.FetchPermits)
		transport.assertBodiesClosed(t)
	}
	assertReleased()

	for _, tc := range []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "success", mode: "success"},
		{name: "success gzip", mode: "success-gzip"},
		{name: "truncated JSON", mode: "truncated-json", wantErr: true},
		{name: "truncated JSON gzip", mode: "truncated-json-gzip", wantErr: true},
		{name: "read error", mode: "read-error", wantErr: true},
		{name: "reversed flag cursor", mode: "reversed-flags", wantErr: true},
		{name: "reversed rule cursor", mode: "reversed-rules", wantErr: true},
		{name: "empty flag name", mode: "empty-flag-name", wantErr: true},
		{name: "empty rule name", mode: "empty-rule-name", wantErr: true},
		{name: "wrong segment", mode: "wrong-segment", wantErr: true},
		{name: "reversed segment cursor", mode: "reversed-segment", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport.setMode(tc.mode)
			var err error
			require.NotPanics(t, func() { err = runtime.refreshCell(context.Background(), "cell-a") })
			if tc.wantErr {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "refresh-secret")
				require.LessOrEqual(t, len(err.Error()), 160)
			} else {
				require.NoError(t, err)
			}
			assertReleased()
			assertBaseline()
		})
	}

	t.Run("cancellation closes the abandoned response and releases admission", func(t *testing.T) {
		started, release := transport.setMode("stalled-gzip")
		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() { returned <- runtime.refreshCell(ctx, "cell-a") }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("stalled response body was not read")
		}
		cancel()
		select {
		case err := <-returned:
			require.ErrorIs(t, err, context.Canceled)
			require.NotContains(t, err.Error(), "refresh-secret")
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled refresh did not return")
		}
		assertFullCapacity(t, runtime.fetchAdmission, cfg.MultiEnvironment.Resources.FetchPermits)
		assertBaseline()
		close(release)
		transport.assertBodiesClosed(t)
		assertBaseline()

		transport.setMode("changed")
		require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
		assertReleased()
		current := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, baseline.Identity.Number+1, current.Identity.Number)
		flags, ok := current.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
		require.True(t, ok)
		require.NotNil(t, flags.Split("corpusFlag"))
	})

	t.Run("RFD protocol rejects invalid input without HTTP", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*dtos.LargeSegmentRFDResponseDTO)
		}{
			{name: "nil RFD", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD = nil }},
			{name: "invalid RFD format", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD.Data.Format = 0 }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				definition := largeSegmentDefinitionForTest("http://cell.test/large", 1, 1)
				tc.mutate(definition)
				var calls atomic.Int32
				client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return nil, errors.New("unexpected HTTP call")
				})}
				limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 2}
				segment, err := DownloadCellLargeSegment(context.Background(), client, definition, limits)
				require.Error(t, err)
				require.Nil(t, segment)
				require.Zero(t, calls.Load())
			})
		}
	})

	t.Run("oversized download closes its response body", func(t *testing.T) {
		body := &malformedCorpusBody{Reader: strings.NewReader("key-a\n")}
		client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, ContentLength: 101, Request: request}, nil
		})}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest("http://cell.test/large", 1, 1), limits)
		require.ErrorIs(t, err, ErrLargeSegmentEnvelopeExceeded)
		require.Nil(t, segment)
		require.Equal(t, int32(1), body.closes.Load())
	})

	t.Run("chunked plain and gzip downloads close their bodies", func(t *testing.T) {
		for _, compressed := range []bool{false, true} {
			t.Run(strconv.FormatBool(compressed), func(t *testing.T) {
				payload := []byte("key-a\n")
				header := make(http.Header)
				if compressed {
					payload = malformedCorpusGzip(payload)
					header.Set("Content-Encoding", "gzip")
				}
				body := &malformedCorpusBody{Reader: iotest.OneByteReader(bytes.NewReader(payload))}
				client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: body, ContentLength: -1, Request: request}, nil
				})}
				limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
				segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest("http://cell.test/large", int64(len(payload)), 1), limits)
				require.NoError(t, err)
				require.Equal(t, []string{"key-a"}, segment.Keys)
				require.Equal(t, int32(1), body.closes.Load())
			})
		}
	})

	t.Run("stalled download cancellation closes its response body", func(t *testing.T) {
		started := make(chan struct{})
		body := &malformedCorpusBody{}
		client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			body.Reader = &malformedCorpusCancelReader{ctx: request.Context(), started: started}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, ContentLength: -1, Request: request}, nil
		})}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() {
			_, err := DownloadCellLargeSegment(ctx, client, largeSegmentDefinitionForTest("http://cell.test/large", 1, 1), limits)
			returned <- err
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("stalled large-segment body was not read")
		}
		cancel()
		select {
		case err := <-returned:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled large-segment download did not return")
		}
		require.Equal(t, int32(1), body.closes.Load())
	})
}

func TestMixedVersionRollbackPreservesIndependentVolumes(t *testing.T) {
	t.Skip("OD-05/RG3/RG9: compatibility window, retained artifacts, mixed binaries/environment and RPO/RTO are not approved")
}

func TestRestartRolloutAndCredentialOverlap(t *testing.T) {
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	cellBCredential := cfg.MultiEnvironment.Credentials[1]
	cfg.MultiEnvironment.Credentials[0].Credential = "old-secret"
	ctx := context.Background()

	first := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	require.NoError(t, first.refreshCell(ctx, "cell-a"))
	require.Equal(t, int64(1), servingGeneration(t, first, "cell-a").Identity.Number)
	require.NoError(t, first.Close())
	upstreams["cell-a"].take()

	assertRestart := func(runtime *MultiEnvironmentRuntime, accepted []string, rejected []string) {
		t.Helper()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		snapshot := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, "cell-a", snapshot.Identity.CellReference)
		require.Equal(t, int64(1), snapshot.Identity.Number)
		require.Equal(t, int64(3), snapshot.Cursors[cellFlagsStore])
		require.Equal(t, int64(4), snapshot.Cursors[cellRuleBasedStore])
		require.Equal(t, int64(10), snapshot.Cursors[cellSegmentCursorPrefix+"startSeg"])
		flags, ok := snapshot.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
		require.True(t, ok)
		require.NotNil(t, flags.Split("startFlag"), "an ahead-empty response is not positive restart coverage")
		segments, ok := snapshot.Stores[cellSegmentsStore].(*storage.ProxySegmentStorageImpl)
		require.True(t, ok)
		memberships, err := segments.SegmentsFor("alice")
		require.NoError(t, err)
		require.Equal(t, []string{"startSeg"}, memberships)
		for _, credential := range accepted {
			resolution, err := runtime.credentials.Authorize(credential, pconf.ScopeSDK)
			require.NoError(t, err)
			require.Equal(t, "cell-a", resolution.CellReference)
		}
		for _, credential := range rejected {
			_, err := runtime.credentials.Authorize(credential, pconf.ScopeSDK)
			require.Error(t, err)
		}
		require.Equal(t, []string{"/splitChanges?3|4", "/segmentChanges/startSeg?10|"}, upstreams["cell-a"].take(),
			"restart must resume from exact committed cursors")
	}

	cfg.MultiEnvironment.Credentials = []pconf.CredentialBinding{
		{Credential: "old-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		{Credential: "new-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		cellBCredential,
	}
	overlap := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	assertRestart(overlap, []string{"old-secret", "new-secret"}, nil)
	require.NoError(t, overlap.Close())

	cfg.MultiEnvironment.Credentials = []pconf.CredentialBinding{
		{Credential: "new-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		cellBCredential,
	}
	newOnly := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	assertRestart(newOnly, []string{"new-secret"}, []string{"old-secret"})
}
