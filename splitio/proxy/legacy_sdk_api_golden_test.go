package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/split-synchronizer/v5/splitio"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/internal"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	pstorageMocks "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/mocks"
	taskMocks "github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type goldenCallOrder struct {
	mutex   sync.Mutex
	entries []string
}

func (o *goldenCallOrder) add(entry string) {
	o.mutex.Lock()
	o.entries = append(o.entries, entry)
	o.mutex.Unlock()
}

func (o *goldenCallOrder) all() []string {
	o.mutex.Lock()
	defer o.mutex.Unlock()
	return append([]string(nil), o.entries...)
}

type goldenSplitFetcher struct {
	order    *goldenCallOrder
	response dtos.FFResponse
}

func (f *goldenSplitFetcher) Fetch(params *service.FlagRequestParams) (dtos.FFResponse, error) {
	f.order.add("upstream:" + strconv.FormatInt(params.ChangeNumber(), 10) + ":" + strconv.FormatInt(params.ChangeNumberRB(), 10))
	return f.response, nil
}

func (f *goldenSplitFetcher) IsProxy() bool { return false }

func goldenRequest(t *testing.T, client *http.Client, method, url string, body []byte, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", "identity")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, responseBody, resp.Header
}

// legacySDKBody reads a checked-in response body. The expectation must not be built from the DTOs that produce the
// response, or a JSON tag change would move both sides of the assertion together.
func legacySDKBody(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return body
}

func TestLegacySingleEnvironmentGoldenReplay(t *testing.T) {
	order := &goldenCallOrder{}
	listenerBodies := make(chan []byte, 1)
	listenerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading listener request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		order.add("listener")
		listenerBodies <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer listenerServer.Close()
	listener, err := impressionlistener.NewImpressionBulkListener(listenerServer.URL, 1, nil)
	require.NoError(t, err)
	require.NoError(t, listener.Start())
	defer func() { _ = listener.Stop(true) }()

	goldenSplit := dtos.SplitDTO{
		ChangeNumber: 7,
		Name:         "flag",
		Status:       "ACTIVE",
		Conditions:   []dtos.ConditionDTO{},
		Sets:         []string{},
	}
	localChanges := &dtos.SplitChangesDTO{Since: -1, Till: 7, Splits: []dtos.SplitDTO{goldenSplit}}
	localRB := &dtos.RuleBasedSegmentsDTO{Since: -1, Till: 7, RuleBasedSegments: []dtos.RuleBasedSegmentDTO{}}
	splitStorage := &pstorageMocks.ProxySplitStorageMock{}
	splitStorage.On("ChangesSince", int64(-1), []string(nil)).Return(localChanges, nil).Once()
	rbStorage := &pstorageMocks.MockProxyRuleBasedSegmentStorage{}
	rbStorage.On("ChangesSince", int64(-1)).Return(localRB, nil).Once()

	upstreamChanges := dtos.RuleChangesDTO{
		FeatureFlags:      dtos.FeatureFlagsDTO{Since: 3, Till: 8, Splits: []dtos.SplitDTO{goldenSplit}},
		RuleBasedSegments: dtos.RuleBasedSegmentsDTO{Since: 4, Till: 9, RuleBasedSegments: []dtos.RuleBasedSegmentDTO{}},
	}
	fetcher := &goldenSplitFetcher{order: order, response: &dtos.FFResponseV13{SplitChanges: upstreamChanges}}
	splitStorage.On("ChangesSince", int64(3), []string(nil)).
		Return(&dtos.SplitChangesDTO{}, storage.ErrSinceParamTooOld).
		Run(func(mock.Arguments) { order.add("local-flags") }).Once()
	rbStorage.On("ChangesSince", int64(4)).
		Return(&dtos.RuleBasedSegmentsDTO{}, storage.ErrSinceParamTooOld).
		Run(func(mock.Arguments) { order.add("local-rule-based") }).Once()

	staged := make(chan interface{}, 2)
	stage := func(data interface{}) error {
		staged <- data
		return nil
	}
	opts := makeOpts()
	opts.APIKeys = []string{"test-key"}
	opts.DebugOn = false
	opts.Cache = caching.MakeProxyCache()
	opts.SpecVersion = "1.3"
	opts.ProxySplitStorage = splitStorage
	opts.ProxyRBSegmentStorage = rbStorage
	opts.SplitFetcher = fetcher
	opts.ImpressionListener = listener
	opts.ImpressionsSink = &taskMocks.MockDeferredRecordingTask{StageCall: stage}
	opts.EventsSink = &taskMocks.MockDeferredRecordingTask{StageCall: stage}
	proxyServer := httptest.NewServer(New(opts).server.Handler)
	defer proxyServer.Close()
	client := proxyServer.Client()
	auth := map[string]string{"Authorization": "Bearer test-key"}

	expectedLocal := legacySDKBody(t, "legacy_sdk_local.golden")
	status, firstBody, headers := goldenRequest(t, client, http.MethodGet, proxyServer.URL+"/api/splitChanges?since=-1&rbSince=-1&s=1.3", nil, auth)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, expectedLocal, firstBody)
	assert.Equal(t, "application/json; charset=utf-8", headers.Get("Content-Type"))
	assert.Equal(t, "1.3", headers.Get("Harness-FME-FlagSpec"))
	assert.Equal(t, splitio.Version, headers.Get("Harness-FME-Proxy-Version"))
	status, cachedBody, _ := goldenRequest(t, client, http.MethodGet, proxyServer.URL+"/api/splitChanges?since=-1&rbSince=-1&s=1.3", nil, auth)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, expectedLocal, cachedBody, "configured legacy response cache must replay the first body")

	status, upstreamBody, headers := goldenRequest(t, client, http.MethodGet, proxyServer.URL+"/api/splitChanges?since=3&rbSince=4&s=1.3", nil, auth)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, legacySDKBody(t, "legacy_sdk_upstream.golden"), upstreamBody)
	assert.Equal(t, "application/json; charset=utf-8", headers.Get("Content-Type"))
	assert.Equal(t, "1.3", headers.Get("Harness-FME-FlagSpec"))
	assert.Equal(t, splitio.Version, headers.Get("Harness-FME-Proxy-Version"))

	impressions := []byte(`[{"f":"flag","i":[{"k":"user","t":"on","m":1,"c":7,"r":"label","b":"bucket","pt":2,"properties":"{\"p\":1}"}]}]`)
	status, impressionBody, _ := goldenRequest(t, client, http.MethodPost, proxyServer.URL+"/api/testImpressions/bulk", impressions, map[string]string{
		"Authorization":           "Bearer test-key",
		"Content-Type":            "application/json",
		"SplitSDKVersion":         "go-test",
		"SplitSDKMachineIP":       "1.2.3.4",
		"SplitSDKMachineName":     "test-machine",
		"SplitSDKImpressionsMode": "OPTIMIZED",
	})
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("null"), impressionBody)
	largeEvents := bytes.Repeat([]byte("a"), 4<<20+1)
	status, largeBody, _ := goldenRequest(t, client, http.MethodPost, proxyServer.URL+"/api/events/bulk", largeEvents, auth)
	assert.Equal(t, http.StatusOK, status, "legacy default request bodies remain unlimited")
	assert.Equal(t, []byte("null"), largeBody)
	nextStaged := func() interface{} {
		t.Helper()
		select {
		case data := <-staged:
			return data
		case <-time.After(2 * time.Second):
			t.Fatal("legacy sink did not receive a staged payload")
			return nil
		}
	}
	stagedImpressionData := nextStaged()
	stagedImpressions, ok := stagedImpressionData.(*internal.RawImpressions)
	require.True(t, ok, "impressions sink received %T", stagedImpressionData)
	assert.Equal(t, impressions, stagedImpressions.Payload)
	stagedEventData := nextStaged()
	stagedEvents, ok := stagedEventData.(*internal.RawEvents)
	require.True(t, ok, "events sink received %T", stagedEventData)
	assert.True(t, bytes.Equal(largeEvents, stagedEvents.Payload), "events sink received the complete large payload")
	select {
	case body := <-listenerBodies:
		expectedListener := []byte(`{"impressions":[{"testName":"flag","keyImpressions":[{"keyName":"user","treatment":"on","time":1,"changeNumber":7,"label":"label","bucketingKey":"bucket","pt":2,"properties":"{\"p\":1}"}]}],"sdkVersion":"go-test","machineIP":"1.2.3.4","machineName":"test-machine"}`)
		assert.Equal(t, expectedListener, body)
	case <-time.After(2 * time.Second):
		t.Fatal("legacy impression listener did not receive the bulk")
	}
	assert.Equal(t, []string{"local-flags", "local-rule-based", "upstream:3:4", "listener"}, order.all())
	splitStorage.AssertExpectations(t)
	rbStorage.AssertExpectations(t)

	t.Run("offline old-since replay stays local", func(t *testing.T) {
		offlineSplits := &pstorageMocks.ProxySplitStorageMock{}
		offlineSplits.On("ChangesSince", int64(3), []string(nil)).Return(&dtos.SplitChangesDTO{}, storage.ErrSinceParamTooOld).Once()
		offlineSplits.On("ChangeNumber").Return(int64(7), nil).Once()
		offlineSplits.On("ChangesSince", int64(-1), []string(nil)).Return(localChanges, nil).Once()
		offlineRB := &pstorageMocks.MockProxyRuleBasedSegmentStorage{}
		offlineRB.On("ChangesSince", int64(4)).Return(&dtos.RuleBasedSegmentsDTO{}, storage.ErrSinceParamTooOld).Once()
		offlineRB.On("ChangesSince", int64(-1)).Return(localRB, nil).Once()
		offlineOpts := makeOpts()
		offlineOpts.APIKeys = []string{"test-key"}
		offlineOpts.DebugOn = false
		offlineOpts.Cache = nil
		offlineOpts.SpecVersion = "1.3"
		offlineOpts.Offline = true
		offlineOpts.ProxySplitStorage = offlineSplits
		offlineOpts.ProxyRBSegmentStorage = offlineRB
		offlineServer := httptest.NewServer(New(offlineOpts).server.Handler)
		defer offlineServer.Close()

		status, body, headers := goldenRequest(t, offlineServer.Client(), http.MethodGet, offlineServer.URL+"/api/splitChanges?since=3&rbSince=4&s=1.3", nil, auth)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, legacySDKBody(t, "legacy_sdk_offline.golden"), body)
		assert.Equal(t, "application/json; charset=utf-8", headers.Get("Content-Type"))
		assert.Equal(t, "1.3", headers.Get("Harness-FME-FlagSpec"))
		assert.Equal(t, splitio.Version, headers.Get("Harness-FME-Proxy-Version"))
		offlineSplits.AssertExpectations(t)
		offlineRB.AssertExpectations(t)
	})
}
