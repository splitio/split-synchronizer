package impressionlistener

import (
	"context"
	"encoding/json"
	"errors"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImpressionListener(t *testing.T) {

	reqsDone := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { reqsDone <- struct{}{} }()
		// Verify request method and path
		assert.False(t, r.URL.Path != "/someUrl" && r.Method != "POST", "Invalid request. Should be POST to /someUrl")

		// Read and parse request body
		body, err := ioutil.ReadAll(r.Body)
		r.Body.Close()
		assert.False(t, err != nil, "Error reading body")
		if err != nil {
			return
		}

		var all impressionListenerPostBody
		err = json.Unmarshal(body, &all)
		assert.False(t, err != nil, "Error parsing json: %v", err)
		if err != nil {
			return
		}

		// Verify metadata
		assert.False(t, all.SdkVersion != "go-1.1.1" || all.MachineIP != "1.2.3.4" || all.MachineName != "ip-1-2-3-4", "invalid metadata")

		// Verify impressions
		imps := all.Impressions
		assert.Equal(t, 2, len(imps), "Should have 2 impression groups")

		// Verify first impression group (t1)
		assert.Equal(t, "t1", imps[0].TestName, "First group should be t1")
		assert.Equal(t, 2, len(imps[0].KeyImpressions), "t1 should have 2 impressions")

		// Verify first impression of t1
		assert.Equal(t, "k1", imps[0].KeyImpressions[0].KeyName, "t1 first impression should have correct key name")
		assert.Equal(t, "on", imps[0].KeyImpressions[0].Treatment, "t1 first impression should have correct treatment")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[0].Time, "t1 first impression should have correct time")
		assert.Equal(t, int64(2), imps[0].KeyImpressions[0].ChangeNumber, "t1 first impression should have correct change number")
		assert.Equal(t, "l1", imps[0].KeyImpressions[0].Label, "t1 first impression should have correct label")
		assert.Equal(t, "b1", imps[0].KeyImpressions[0].BucketingKey, "t1 first impression should have correct bucketing key")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[0].Pt, "t1 first impression should have correct pt")

		// Verify second impression of t1
		assert.Equal(t, "k2", imps[0].KeyImpressions[1].KeyName, "t1 second impression should have correct key name")
		assert.Equal(t, "on", imps[0].KeyImpressions[1].Treatment, "t1 second impression should have correct treatment")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[1].Time, "t1 second impression should have correct time")
		assert.Equal(t, int64(2), imps[0].KeyImpressions[1].ChangeNumber, "t1 second impression should have correct change number")
		assert.Equal(t, "l1", imps[0].KeyImpressions[1].Label, "t1 second impression should have correct label")
		assert.Equal(t, "b1", imps[0].KeyImpressions[1].BucketingKey, "t1 second impression should have correct bucketing key")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[1].Pt, "t1 second impression should have correct pt")

		// Verify second impression group (t2)
		assert.Equal(t, "t2", imps[1].TestName, "Second group should be t2")
		assert.Equal(t, 2, len(imps[1].KeyImpressions), "t2 should have 2 impressions")

		// Verify first impression of t2
		assert.Equal(t, "k1", imps[1].KeyImpressions[0].KeyName, "t2 first impression should have correct key name")
		assert.Equal(t, "off", imps[1].KeyImpressions[0].Treatment, "t2 first impression should have correct treatment")
		assert.Equal(t, int64(2), imps[1].KeyImpressions[0].Time, "t2 first impression should have correct time")
		assert.Equal(t, int64(3), imps[1].KeyImpressions[0].ChangeNumber, "t2 first impression should have correct change number")
		assert.Equal(t, "l2", imps[1].KeyImpressions[0].Label, "t2 first impression should have correct label")
		assert.Equal(t, "b2", imps[1].KeyImpressions[0].BucketingKey, "t2 first impression should have correct bucketing key")
		assert.Equal(t, int64(2), imps[1].KeyImpressions[0].Pt, "t2 first impression should have correct pt")

		// Verify second impression of t2
		assert.Equal(t, "k2", imps[1].KeyImpressions[1].KeyName, "t2 second impression should have correct key name")
		assert.Equal(t, "off", imps[1].KeyImpressions[1].Treatment, "t2 second impression should have correct treatment")
		assert.Equal(t, int64(2), imps[1].KeyImpressions[1].Time, "t2 second impression should have correct time")
		assert.Equal(t, int64(3), imps[1].KeyImpressions[1].ChangeNumber, "t2 second impression should have correct change number")
		assert.Equal(t, "l2", imps[1].KeyImpressions[1].Label, "t2 second impression should have correct label")
		assert.Equal(t, "b2", imps[1].KeyImpressions[1].BucketingKey, "t2 second impression should have correct bucketing key")
		assert.Equal(t, int64(3), imps[1].KeyImpressions[1].Pt, "t2 second impression should have correct pt")
	}))
	defer ts.Close()

	listener, err := NewImpressionBulkListener(ts.URL, 10, nil)
	assert.False(t, err != nil, "error cannot be nil: %v", err)

	err = listener.Start()
	assert.False(t, err != nil, "start() should not fail. Got: %v", err)
	defer listener.Stop(true)

	listener.Submit([]ImpressionsForListener{
		ImpressionsForListener{
			TestName: "t1",
			KeyImpressions: []ImpressionForListener{
				ImpressionForListener{
					KeyName:      "k1",
					Treatment:    "on",
					Time:         1,
					ChangeNumber: 2,
					Label:        "l1",
					BucketingKey: "b1",
					Pt:           1,
				},
				ImpressionForListener{
					KeyName:      "k2",
					Treatment:    "on",
					Time:         1,
					ChangeNumber: 2,
					Label:        "l1",
					BucketingKey: "b1",
					Pt:           1,
				},
			},
		},
		ImpressionsForListener{
			TestName: "t2",
			KeyImpressions: []ImpressionForListener{
				ImpressionForListener{
					KeyName:      "k1",
					Treatment:    "off",
					Time:         2,
					ChangeNumber: 3,
					Label:        "l2",
					BucketingKey: "b2",
					Pt:           2,
				},
				ImpressionForListener{
					KeyName:      "k2",
					Treatment:    "off",
					Time:         2,
					ChangeNumber: 3,
					Label:        "l2",
					BucketingKey: "b2",
					Pt:           3,
				},
			},
		},
	}, &dtos.Metadata{SDKVersion: "go-1.1.1", MachineIP: "1.2.3.4", MachineName: "ip-1-2-3-4"})

	<-reqsDone
}

func TestListenerPanicRecoveryStopsWorker(t *testing.T) {
	listener, err := NewImpressionBulkListener("http://legacy.invalid", 1, &http.Client{
		Transport: legacyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			panic("listener transport panic")
		}),
	})
	require.NoError(t, err)
	require.NoError(t, listener.Start())
	require.NoError(t, listener.Submit(nil, &dtos.Metadata{}))

	select {
	case <-listener.doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("panicking listener worker did not exit")
	}
	listener.mu.Lock()
	running := listener.running
	stopped := listener.stopped
	listener.mu.Unlock()
	require.False(t, running)
	require.True(t, stopped)
	require.Equal(t, ListenerLossCounters{Undrained: 1}, listener.LossCounters())
	require.ErrorIs(t, listener.Start(), ErrAlreadyRunning)
	require.ErrorIs(t, listener.Stop(false), ErrNotRunning)
	require.ErrorIs(t, listener.Drain(context.Background()), ErrNotRunning)
}

func TestListenerRejectsInvalidRequestEndpoint(t *testing.T) {
	listener, err := NewImpressionBulkListener("http://legacy.invalid/\n", 1, nil)
	require.NoError(t, err)
	err = listener.postWithContext(context.Background(), impressionListenerPostBody{})
	require.ErrorContains(t, err, "creating impression listener request")
}

func TestListenerDrainStoppedContextBranch(t *testing.T) {
	listener := &ImpressionBulkListenerImpl{
		running:     true,
		outstanding: 1,
		drainErr:    context.DeadlineExceeded,
		doneCh:      make(chan struct{}),
		changedCh:   make(chan struct{}),
	}
	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	var firstDoneOnce, secondDoneOnce sync.Once
	ctx := &listenerDrainContext{Context: baseCtx, onDone: func() {
		calls++
		switch calls {
		case 1:
			firstDoneOnce.Do(func() { close(firstDone) })
		default:
			secondDoneOnce.Do(func() { close(secondDone) })
		}
	}}
	result := make(chan error, 1)
	go func() { result <- listener.Drain(ctx) }()
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not reach its first wait")
	}
	listener.mu.Lock()
	listener.running = false
	close(listener.changedCh)
	listener.mu.Unlock()
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not reach its stopped wait")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not return its context error")
	}
}

func TestListenerDrainDoneBranch(t *testing.T) {
	terminalErr := errors.New("terminal drain failure")
	listener := &ImpressionBulkListenerImpl{
		running:     true,
		outstanding: 1,
		drainErr:    terminalErr,
		doneCh:      make(chan struct{}),
		changedCh:   make(chan struct{}),
	}
	ready := make(chan struct{})
	var readyOnce sync.Once
	ctx := &listenerDrainContext{Context: context.Background(), onDone: func() {
		readyOnce.Do(func() { close(ready) })
	}}
	result := make(chan error, 1)
	go func() { result <- listener.Drain(ctx) }()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not reach its worker wait")
	}
	close(listener.doneCh)
	select {
	case err := <-result:
		require.ErrorIs(t, err, terminalErr)
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not join the worker")
	}
}

func TestListenerSignalWithoutLifecycleChannels(t *testing.T) {
	listener := &ImpressionBulkListenerImpl{}
	listener.signalLocked()
	require.Nil(t, listener.changedCh)
}

type listenerDrainContext struct {
	context.Context
	onDone func()
}

func (c *listenerDrainContext) Done() <-chan struct{} {
	c.onDone()
	return c.Context.Done()
}

func TestImpressionListenerWithProperties(t *testing.T) {

	reqsDone := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { reqsDone <- struct{}{} }()
		// Verify request method and path
		assert.False(t, r.URL.Path != "/someUrl" && r.Method != "POST", "Invalid request. Should be POST to /someUrl")

		// Read and parse request body
		body, err := ioutil.ReadAll(r.Body)
		r.Body.Close()
		assert.False(t, err != nil, "Error reading body")
		if err != nil {
			return
		}

		var all impressionListenerPostBody
		err = json.Unmarshal(body, &all)
		assert.False(t, err != nil, "Error parsing json: %v", err)
		if err != nil {
			return
		}

		// Verify metadata
		assert.False(t, all.SdkVersion != "go-1.1.1" || all.MachineIP != "1.2.3.4" || all.MachineName != "ip-1-2-3-4", "invalid metadata")

		// Verify impressions
		imps := all.Impressions
		assert.Equal(t, 2, len(imps), "Should have 2 impression groups")

		// Verify first impression group (t1)
		assert.Equal(t, "t1", imps[0].TestName, "First group should be t1")
		assert.Equal(t, 2, len(imps[0].KeyImpressions), "t1 should have 2 impressions")

		// Verify first impression of t1
		assert.Equal(t, "k1", imps[0].KeyImpressions[0].KeyName, "t1 first impression should have correct key name")
		assert.Equal(t, "on", imps[0].KeyImpressions[0].Treatment, "t1 first impression should have correct treatment")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[0].Time, "t1 first impression should have correct time")
		assert.Equal(t, int64(2), imps[0].KeyImpressions[0].ChangeNumber, "t1 first impression should have correct change number")
		assert.Equal(t, "l1", imps[0].KeyImpressions[0].Label, "t1 first impression should have correct label")
		assert.Equal(t, "b1", imps[0].KeyImpressions[0].BucketingKey, "t1 first impression should have correct bucketing key")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[0].Pt, "t1 first impression should have correct pt")
		assert.Equal(t, "{'prop':'val'}", imps[0].KeyImpressions[0].Properties, "First impression of t1 should have properties")

		// Verify second impression of t1
		assert.Equal(t, "k2", imps[0].KeyImpressions[1].KeyName, "t1 second impression should have correct key name")
		assert.Equal(t, "on", imps[0].KeyImpressions[1].Treatment, "t1 second impression should have correct treatment")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[1].Time, "t1 second impression should have correct time")
		assert.Equal(t, int64(2), imps[0].KeyImpressions[1].ChangeNumber, "t1 second impression should have correct change number")
		assert.Equal(t, "l1", imps[0].KeyImpressions[1].Label, "t1 second impression should have correct label")
		assert.Equal(t, "b1", imps[0].KeyImpressions[1].BucketingKey, "t1 second impression should have correct bucketing key")
		assert.Equal(t, int64(1), imps[0].KeyImpressions[1].Pt, "t1 second impression should have correct pt")
		// Second impression should not have properties
		assert.Empty(t, imps[0].KeyImpressions[1].Properties, "Second impression of t1 should not have properties")

		// Verify second impression group (t2)
		assert.Equal(t, "t2", imps[1].TestName, "Second group should be t2")
		assert.Equal(t, 2, len(imps[1].KeyImpressions), "t2 should have 2 impressions")

		// Verify first impression of t2
		assert.Equal(t, "k1", imps[1].KeyImpressions[0].KeyName, "t2 first impression should have correct key name")
		assert.Equal(t, "off", imps[1].KeyImpressions[0].Treatment, "t2 first impression should have correct treatment")
		assert.Equal(t, int64(2), imps[1].KeyImpressions[0].Time, "t2 first impression should have correct time")
		assert.Equal(t, int64(3), imps[1].KeyImpressions[0].ChangeNumber, "t2 first impression should have correct change number")
		assert.Equal(t, "l2", imps[1].KeyImpressions[0].Label, "t2 first impression should have correct label")
		assert.Equal(t, "b2", imps[1].KeyImpressions[0].BucketingKey, "t2 first impression should have correct bucketing key")
		assert.Equal(t, int64(2), imps[1].KeyImpressions[0].Pt, "t2 first impression should have correct pt")

		// Verify second impression of t2
		assert.Equal(t, "k2", imps[1].KeyImpressions[1].KeyName, "t2 second impression should have correct key name")
		assert.Equal(t, "off", imps[1].KeyImpressions[1].Treatment, "t2 second impression should have correct treatment")
		assert.Equal(t, int64(2), imps[1].KeyImpressions[1].Time, "t2 second impression should have correct time")
		assert.Equal(t, int64(3), imps[1].KeyImpressions[1].ChangeNumber, "t2 second impression should have correct change number")
		assert.Equal(t, "l2", imps[1].KeyImpressions[1].Label, "t2 second impression should have correct label")
		assert.Equal(t, "b2", imps[1].KeyImpressions[1].BucketingKey, "t2 second impression should have correct bucketing key")
		assert.Equal(t, int64(3), imps[1].KeyImpressions[1].Pt, "t2 second impression should have correct pt")
	}))
	defer ts.Close()

	listener, err := NewImpressionBulkListener(ts.URL, 10, nil)
	assert.False(t, err != nil, "error cannot be nil: %v", err)

	err = listener.Start()
	assert.False(t, err != nil, "start() should not fail. Got: %v", err)
	defer listener.Stop(true)

	listener.Submit([]ImpressionsForListener{
		ImpressionsForListener{
			TestName: "t1",
			KeyImpressions: []ImpressionForListener{
				ImpressionForListener{
					KeyName:      "k1",
					Treatment:    "on",
					Time:         1,
					ChangeNumber: 2,
					Label:        "l1",
					BucketingKey: "b1",
					Pt:           1,
					Properties:   "{'prop':'val'}",
				},
				ImpressionForListener{
					KeyName:      "k2",
					Treatment:    "on",
					Time:         1,
					ChangeNumber: 2,
					Label:        "l1",
					BucketingKey: "b1",
					Pt:           1,
				},
			},
		},
		ImpressionsForListener{
			TestName: "t2",
			KeyImpressions: []ImpressionForListener{
				ImpressionForListener{
					KeyName:      "k1",
					Treatment:    "off",
					Time:         2,
					ChangeNumber: 3,
					Label:        "l2",
					BucketingKey: "b2",
					Pt:           2,
				},
				ImpressionForListener{
					KeyName:      "k2",
					Treatment:    "off",
					Time:         2,
					ChangeNumber: 3,
					Label:        "l2",
					BucketingKey: "b2",
					Pt:           3,
				},
			},
		},
	}, &dtos.Metadata{SDKVersion: "go-1.1.1", MachineIP: "1.2.3.4", MachineName: "ip-1-2-3-4"})

	<-reqsDone
}
