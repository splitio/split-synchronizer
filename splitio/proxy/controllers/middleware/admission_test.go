package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func TestCellAdmissionIsolatesCellsAndReleasesBytes(t *testing.T) {
	admission, err := NewCellAdmission(CellAdmissionLimits{Requests: 1, Bytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	if admission.ProcessPermitCapacity() != 0 {
		t.Fatal("cell admission introduced an aggregate process permit")
	}
	permitA, err := admission.TryAcquire(context.Background(), "cell-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admission.TryAcquire(context.Background(), "cell-a"); !errors.Is(err, ErrAdmissionOverloaded) {
		t.Fatalf("second cell-a permit error = %v, want ErrAdmissionOverloaded", err)
	}
	permitB, err := admission.TryAcquire(context.Background(), "cell-b")
	if err != nil {
		t.Fatalf("cell-b was starved by cell-a: %v", err)
	}
	defer permitB.Release()
	if err := permitA.Charge(3); err != nil {
		t.Fatal(err)
	}
	if err := permitA.Charge(2); !errors.Is(err, ErrAdmissionOverloaded) {
		t.Fatalf("byte excess error = %v, want ErrAdmissionOverloaded", err)
	}
	if err := permitA.Charge(-1); !errors.Is(err, ErrInvalidAdmissionCharge) {
		t.Fatalf("negative charge error = %v, want ErrInvalidAdmissionCharge", err)
	}
	requests, bytes := admission.Usage("cell-a")
	if requests != 1 || bytes != 3 {
		t.Fatalf("cell-a usage = %d requests, %d bytes", requests, bytes)
	}
	if err := permitA.Rollback(-1); !errors.Is(err, ErrInvalidAdmissionCharge) {
		t.Fatalf("negative rollback error = %v, want ErrInvalidAdmissionCharge", err)
	}
	if err := permitA.Rollback(4); !errors.Is(err, ErrInvalidAdmissionCharge) {
		t.Fatalf("excess rollback error = %v, want ErrInvalidAdmissionCharge", err)
	}
	if err := permitA.Rollback(2); err != nil {
		t.Fatalf("exact rollback failed: %v", err)
	}
	requests, bytes = admission.Usage("cell-a")
	if requests != 1 || bytes != 1 {
		t.Fatalf("rollback left usage = %d requests, %d bytes, want 1 request, 1 byte", requests, bytes)
	}
	if err := permitA.Charge(2); err != nil {
		t.Fatalf("capacity did not recover after rollback: %v", err)
	}
	permitA.Release()
	permitA.Release()
	if err := permitA.Rollback(0); !errors.Is(err, ErrInvalidAdmissionCharge) {
		t.Fatalf("rollback after release error = %v, want ErrInvalidAdmissionCharge", err)
	}
	requests, bytes = admission.Usage("cell-a")
	if requests != 0 || bytes != 0 {
		t.Fatalf("release left usage = %d requests, %d bytes", requests, bytes)
	}
	reacquired, err := admission.TryAcquire(context.Background(), "cell-a")
	if err != nil {
		t.Fatalf("admission did not recover after release: %v", err)
	}
	reacquired.Release()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := admission.TryAcquire(cancelled, "cell-c"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled acquisition error = %v, want context.Canceled", err)
	}
}

func TestCellAdmissionMiddlewareExactOverloadAndRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	admission, err := NewCellAdmission(CellAdmissionLimits{Requests: 1, Bytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewCredentialRegistry([]proxyconf.CredentialBinding{
		{Credential: "sdk-secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolver := NewRequestResolver(registry, func(reference string) (any, bool) { return reference, true })
	router := gin.New()
	router.GET("/api/splitChanges", resolver.ResolveCredentials(proxyconf.ScopeSDK), resolver.BindResolvedCell(), admission.Middleware(), func(ctx *gin.Context) {
		permit, ok := CellPermitFromContext(ctx)
		if !ok {
			t.Fatal("handler has no admitted permit")
		}
		if err := permit.Charge(4); err != nil {
			t.Fatal(err)
		}
		ctx.Status(http.StatusNoContent)
	})

	newRequest := func() *http.Request {
		request := httptest.NewRequest(http.MethodGet, "/api/splitChanges", nil)
		request.Header.Set("Authorization", "Bearer sdk-secret")
		return request
	}
	blocked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		permit, err := admission.TryAcquire(context.Background(), "cell-a")
		if err != nil {
			t.Error(err)
			return
		}
		close(blocked)
		<-release
		permit.Release()
	}()
	<-blocked
	response := httptest.NewRecorder()
	router.ServeHTTP(response, newRequest())
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" || response.Body.Len() != 0 {
		t.Fatalf("overload response = %d, Retry-After %q, body %q", response.Code, response.Header().Get("Retry-After"), response.Body.String())
	}
	close(release)
	<-done
	response = httptest.NewRecorder()
	router.ServeHTTP(response, newRequest())
	if response.Code != http.StatusNoContent {
		t.Fatalf("request did not recover after overload removal: %d", response.Code)
	}
	if requests, bytes := admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("completed middleware request retained %d requests, %d bytes", requests, bytes)
	}
}

func TestCellAdmissionPrunesOnlyIdleCell(t *testing.T) {
	newAdmission := func(t *testing.T) *CellAdmission {
		t.Helper()
		admission, err := NewCellAdmission(CellAdmissionLimits{Requests: 1, Bytes: 4})
		if err != nil {
			t.Fatal(err)
		}
		return admission
	}
	acquire := func(t *testing.T, admission *CellAdmission, reference string) *CellPermit {
		t.Helper()
		permit, err := admission.TryAcquire(context.Background(), reference)
		if err != nil {
			t.Fatal(err)
		}
		return permit
	}
	stateFor := func(t *testing.T, admission *CellAdmission, reference string) *cellAdmissionState {
		t.Helper()
		admission.mu.Lock()
		defer admission.mu.Unlock()
		state := admission.cells[reference]
		if state == nil {
			t.Fatalf("cell %q has no admission state", reference)
		}
		return state
	}

	t.Run("exact idle pruning and non-creating usage", func(t *testing.T) {
		admission := newAdmission(t)
		if requests, bytes := admission.Usage("missing"); requests != 0 || bytes != 0 {
			t.Fatalf("missing cell usage = %d requests, %d bytes", requests, bytes)
		}
		admission.mu.Lock()
		_, created := admission.cells["missing"]
		admission.mu.Unlock()
		if created {
			t.Fatal("Usage created missing cell state")
		}
		if err := admission.Prune("missing"); err != nil {
			t.Fatalf("pruning absent cell failed: %v", err)
		}

		permit := acquire(t, admission, "cell-a")
		permit.Release()
		if err := admission.Prune("cell-a"); err != nil {
			t.Fatalf("pruning idle cell failed: %v", err)
		}
		admission.mu.Lock()
		_, exists := admission.cells["cell-a"]
		admission.mu.Unlock()
		if exists {
			t.Fatal("idle cell state was not deleted")
		}
		if requests, bytes := admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("pruned cell usage = %d requests, %d bytes", requests, bytes)
		}
		admission.mu.Lock()
		_, recreated := admission.cells["cell-a"]
		admission.mu.Unlock()
		if recreated {
			t.Fatal("Usage recreated pruned cell state")
		}
	})

	t.Run("unrelated cell preservation", func(t *testing.T) {
		admission := newAdmission(t)
		permitA := acquire(t, admission, "cell-a")
		permitB := acquire(t, admission, "cell-b")
		defer permitB.Release()
		if err := permitB.Charge(2); err != nil {
			t.Fatal(err)
		}
		stateB := stateFor(t, admission, "cell-b")
		permitA.Release()
		if err := admission.Prune("cell-a"); err != nil {
			t.Fatal(err)
		}
		if got := stateFor(t, admission, "cell-b"); got != stateB {
			t.Fatal("pruning cell-a replaced cell-b state")
		}
		if requests, bytes := admission.Usage("cell-b"); requests != 1 || bytes != 2 {
			t.Fatalf("cell-b usage = %d requests, %d bytes, want 1 request, 2 bytes", requests, bytes)
		}
	})

	t.Run("active refusal without mutation", func(t *testing.T) {
		admission := newAdmission(t)
		permit := acquire(t, admission, "cell-a")
		defer permit.Release()
		state := stateFor(t, admission, "cell-a")
		if err := admission.Prune("cell-a"); !errors.Is(err, ErrAdmissionNotIdle) {
			t.Fatalf("active prune error = %v, want ErrAdmissionNotIdle", err)
		} else if errors.Is(err, ErrAdmissionOverloaded) {
			t.Fatalf("active prune reused capacity error: %v", err)
		}
		if got := stateFor(t, admission, "cell-a"); got != state {
			t.Fatal("active prune mutated cell state")
		}
		if requests, bytes := admission.Usage("cell-a"); requests != 1 || bytes != 0 {
			t.Fatalf("active prune left usage = %d requests, %d bytes", requests, bytes)
		}
	})

	t.Run("charged refusal without mutation", func(t *testing.T) {
		admission := newAdmission(t)
		permit := acquire(t, admission, "cell-a")
		defer permit.Release()
		if err := permit.Charge(3); err != nil {
			t.Fatal(err)
		}
		state := stateFor(t, admission, "cell-a")
		if err := admission.Prune("cell-a"); !errors.Is(err, ErrAdmissionNotIdle) {
			t.Fatalf("charged prune error = %v, want ErrAdmissionNotIdle", err)
		}
		if got := stateFor(t, admission, "cell-a"); got != state {
			t.Fatal("charged prune mutated cell state")
		}
		if requests, bytes := admission.Usage("cell-a"); requests != 1 || bytes != 3 {
			t.Fatalf("charged prune left usage = %d requests, %d bytes", requests, bytes)
		}
	})

	t.Run("token held refusal without mutation", func(t *testing.T) {
		admission := newAdmission(t)
		permit := acquire(t, admission, "cell-a")
		state := stateFor(t, admission, "cell-a")
		state.mu.Lock()
		state.requests = 0
		state.mu.Unlock()
		if err := admission.Prune("cell-a"); !errors.Is(err, ErrAdmissionNotIdle) {
			t.Fatalf("token-held prune error = %v, want ErrAdmissionNotIdle", err)
		}
		if got := stateFor(t, admission, "cell-a"); got != state {
			t.Fatal("token-held prune mutated cell state")
		}
		if got := len(state.tokens); got != 1 {
			t.Fatalf("token-held prune left %d tokens, want 1", got)
		}
		state.mu.Lock()
		state.requests = 1
		state.mu.Unlock()
		permit.Release()
	})

	t.Run("post-release cleanup", func(t *testing.T) {
		admission := newAdmission(t)
		permit := acquire(t, admission, "cell-a")
		if err := permit.Charge(3); err != nil {
			t.Fatal(err)
		}
		permit.Release()
		if err := admission.Prune("cell-a"); err != nil {
			t.Fatalf("post-release prune failed: %v", err)
		}
		admission.mu.Lock()
		_, exists := admission.cells["cell-a"]
		admission.mu.Unlock()
		if exists {
			t.Fatal("post-release cell state was not deleted")
		}
	})

	t.Run("fresh recreation", func(t *testing.T) {
		admission := newAdmission(t)
		permit := acquire(t, admission, "cell-a")
		previous := stateFor(t, admission, "cell-a")
		permit.Release()
		if err := admission.Prune("cell-a"); err != nil {
			t.Fatal(err)
		}
		recreatedPermit := acquire(t, admission, "cell-a")
		defer recreatedPermit.Release()
		if recreated := stateFor(t, admission, "cell-a"); recreated == previous {
			t.Fatal("acquisition after pruning reused retired state")
		}
		if requests, bytes := admission.Usage("cell-a"); requests != 1 || bytes != 0 {
			t.Fatalf("recreated cell usage = %d requests, %d bytes", requests, bytes)
		}
		if err := recreatedPermit.Charge(4); err != nil {
			t.Fatalf("recreated cell did not recover full byte capacity: %v", err)
		}
	})

	t.Run("acquire prune interleaving", func(t *testing.T) {
		admission := newAdmission(t)
		initial := acquire(t, admission, "cell-a")
		initial.Release()
		state := stateFor(t, admission, "cell-a")
		state.mu.Lock()
		type acquireResult struct {
			permit *CellPermit
			err    error
		}
		acquireDone := make(chan acquireResult, 1)
		go func() {
			permit, err := admission.TryAcquire(context.Background(), "cell-a")
			acquireDone <- acquireResult{permit: permit, err: err}
		}()
		<-state.tokens
		acquireHeldMapLock := !admission.mu.TryLock()
		if !acquireHeldMapLock {
			admission.mu.Unlock()
		}
		state.tokens <- struct{}{}
		pruneDone := make(chan error, 1)
		go func() {
			pruneDone <- admission.Prune("cell-a")
		}()
		state.mu.Unlock()
		acquired := <-acquireDone
		if acquired.err != nil {
			t.Fatal(acquired.err)
		}
		defer acquired.permit.Release()
		if err := <-pruneDone; !errors.Is(err, ErrAdmissionNotIdle) {
			t.Fatalf("concurrent prune error = %v, want ErrAdmissionNotIdle", err)
		}
		if !acquireHeldMapLock {
			t.Fatal("acquisition released the map lock before request accounting, allowing pruning to delete the looked-up state")
		}
		if requests, bytes := admission.Usage("cell-a"); requests != 1 || bytes != 0 {
			t.Fatalf("interleaved acquisition usage = %d requests, %d bytes", requests, bytes)
		}
	})
}
