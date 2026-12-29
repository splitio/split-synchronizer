package impressionlistener

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type legacyRoundTripFunc func(*http.Request) (*http.Response, error)

func (f legacyRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestLegacyImpressionListenerGoldenReplay(t *testing.T) {
	impressions := []ImpressionsForListener{{
		TestName: "flag",
		KeyImpressions: []ImpressionForListener{
			{
				KeyName:      "user",
				Treatment:    "on",
				Time:         1,
				ChangeNumber: 7,
				Label:        "label",
				BucketingKey: "bucket",
				Pt:           2,
				Properties:   `{"p":1}`,
			},
			{
				KeyName:      "second",
				Treatment:    "off",
				Time:         3,
				ChangeNumber: 8,
				Label:        "default",
			},
		},
	}}
	metadata := &dtos.Metadata{SDKVersion: "go-1.2.3", MachineIP: "1.2.3.4", MachineName: "legacy-machine"}

	t.Run("payload and version replay without ME attribution", func(t *testing.T) {
		type receivedRequest struct {
			method string
			body   []byte
		}
		received := make(chan receivedRequest, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read legacy listener body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			received <- receivedRequest{method: r.Method, body: body}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		listener, err := NewImpressionBulkListener(server.URL, 1, nil)
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		defer func() { require.NoError(t, listener.Stop(true)) }()
		require.NoError(t, listener.Submit(impressions, metadata))

		select {
		case request := <-received:
			assert.Equal(t, http.MethodPost, request.method)
			expected := []byte(`{"impressions":[{"testName":"flag","keyImpressions":[{"keyName":"user","treatment":"on","time":1,"changeNumber":7,"label":"label","bucketingKey":"bucket","pt":2,"properties":"{\"p\":1}"},{"keyName":"second","treatment":"off","time":3,"changeNumber":8,"label":"default"}]}],"sdkVersion":"go-1.2.3","machineIP":"1.2.3.4","machineName":"legacy-machine"}`)
			assert.Equal(t, expected, request.body, "exact legacy bytes exclude ME attribution and preserve SDK version metadata")
		case <-time.After(2 * time.Second):
			t.Fatal("legacy impression listener did not post the submitted bulk")
		}
	})

	t.Run("client timeout is returned", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
		}))
		defer server.Close()
		listener, err := NewImpressionBulkListener(server.URL, 1, &http.Client{Timeout: 50 * time.Millisecond})
		require.NoError(t, err)

		err = listener.postWithContext(context.Background(), impressionListenerPostBody{Impressions: impressions})
		require.Error(t, err)
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		assert.True(t, netErr.Timeout(), "legacy listener returns the configured HTTP client timeout")
	})

	t.Run("transport errors are returned", func(t *testing.T) {
		transportErr := errors.New("legacy transport failure")
		client := &http.Client{Transport: legacyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})}
		listener, err := NewImpressionBulkListener("http://legacy.invalid", 1, client)
		require.NoError(t, err)

		err = listener.postWithContext(context.Background(), impressionListenerPostBody{Impressions: impressions})
		assert.ErrorIs(t, err, transportErr)
	})

	t.Run("HTTP error status remains non-fatal", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()
		listener, err := NewImpressionBulkListener(server.URL, 1, nil)
		require.NoError(t, err)

		assert.NoError(t, listener.postWithContext(context.Background(), impressionListenerPostBody{Impressions: impressions}), "legacy listener does not turn an HTTP error status into a post error")
	})

	t.Run("full queue returns the legacy error", func(t *testing.T) {
		listener, err := NewImpressionBulkListener("http://legacy.invalid", 1, nil)
		require.NoError(t, err)
		require.NoError(t, listener.Submit(impressions, metadata))
		assert.ErrorIs(t, listener.Submit(impressions, metadata), ErrQueueFull)
	})
}
