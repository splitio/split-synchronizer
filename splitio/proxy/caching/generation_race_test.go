package caching_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	. "github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	psmocks "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func (p *mountedGenerationPin) GenerationCurrent() bool {
	return p.identity == p.runtime.identity
}

func TestInFlightG1CannotReinsertAfterG2Publishes(t *testing.T) {
	t.Run("generation private maps", func(t *testing.T) {
		testLateGenerationCacheIsolation(t, false)
	})
	t.Run("mutation using the live runtime map is detected", func(t *testing.T) {
		testLateGenerationCacheIsolation(t, true)
	})
}

func testLateGenerationCacheIsolation(t *testing.T, liveResponses bool) {
	t.Helper()
	fixture := newMountedCacheFixture(t, 1<<20)
	fixture.runtime.liveResponses = liveResponses
	g1Identity := fixture.runtime.identity
	g1Responses := fixture.runtime.responses
	started := make(chan struct{})
	release := make(chan struct{})
	splits := &psmocks.ProxySplitStorageMock{}
	splits.On("ChangesSince", int64(-1), mock.Anything).
		Return(&dtos.SplitChangesDTO{Since: -1, Till: 1, Splits: []dtos.SplitDTO{}}, nil).
		Run(func(mock.Arguments) {
			close(started)
			<-release
		}).Once()
	splits.On("ChangesSince", int64(-1), mock.Anything).
		Return(&dtos.SplitChangesDTO{Since: -1, Till: 2, Splits: []dtos.SplitDTO{}}, nil).Once()
	fixture.runtime.deps.SplitStorage = splits

	first := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		fixture.router.ServeHTTP(first, mountedRequest("/api/splitChanges?since=-1"))
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("G1 storage read did not start")
	}

	fixture.runtime.identity = GenerationIdentity{Cell: "cell-a", Generation: 2, Revision: 2, Spec: specs.FLAG_V1_3}
	if liveResponses {
		fixture.runtime.responses = g1Responses
	} else {
		fixture.runtime.responses = NewResponseMap(8, 1<<20)
	}
	g2Responses := fixture.runtime.responses
	second := httptest.NewRecorder()
	fixture.router.ServeHTTP(second, mountedRequest("/api/splitChanges?since=-1"))
	require.Equal(t, http.StatusOK, second.Code)
	require.Contains(t, second.Body.String(), `"till":2`)

	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("G1 request did not finish")
	}
	require.Equal(t, http.StatusOK, first.Code)
	require.Contains(t, first.Body.String(), `"till":1`, "the G1 caller still receives G1 bytes")

	key, err := NewGenerationKey(g1Identity, RequestIdentity{
		Route:          "/api/splitChanges",
		Path:           "/api/splitChanges",
		Query:          url.Values{"since": []string{"-1"}},
		Representation: "/api/splitChanges:legacy",
		Encoding:       "identity",
	})
	require.NoError(t, err)
	_, g2ContainsG1 := g2Responses.Get(key)
	if liveResponses {
		require.True(t, g2ContainsG1, "the mutation proves the isolation assertion fails with a live runtime map")
		return
	}
	_, inserted := g1Responses.Get(key)
	require.True(t, inserted, "late G1 completion may insert into its own bounded generation-private map")
	require.False(t, g2ContainsG1, "late G1 completion cannot insert its key into G2")

	third := httptest.NewRecorder()
	fixture.router.ServeHTTP(third, mountedRequest("/api/splitChanges?since=-1"))
	require.Equal(t, http.StatusOK, third.Code)
	require.Equal(t, second.Body.String(), third.Body.String(), "G2 must remain the served generation")
	splits.AssertNumberOfCalls(t, "ChangesSince", 2)
}
