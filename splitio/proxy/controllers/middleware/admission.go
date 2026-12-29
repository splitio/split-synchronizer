package middleware

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
)

var (
	// ErrAdmissionOverloaded reports that a cell's request or response-byte capacity is full.
	ErrAdmissionOverloaded = errors.New("cell admission overloaded")
	// ErrInvalidAdmissionCharge reports a negative charge or a charge after permit release.
	ErrInvalidAdmissionCharge = errors.New("invalid cell admission charge")
	// ErrAdmissionNotIdle reports that a cell still owns request, byte, or token capacity.
	ErrAdmissionNotIdle = errors.New("cell admission not idle")
)

const cellPermitContextKey = "fme22954-" + "cell-permit"

// CellAdmissionLimits configures independent per-cell request and retained response-byte bounds.
type CellAdmissionLimits struct {
	// Requests is the maximum number of concurrently admitted requests per cell.
	Requests int64
	// Bytes is the maximum charged response allocation per cell.
	Bytes int64
}

type cellAdmissionState struct {
	tokens   chan struct{}
	mu       sync.Mutex
	requests int64
	bytes    int64
}

// CellAdmission bounds each cell independently. It has no aggregate process permit and starts no goroutines.
type CellAdmission struct {
	limits CellAdmissionLimits
	mu     sync.Mutex
	cells  map[string]*cellAdmissionState
}

// NewCellAdmission validates limits and constructs empty per-cell admission state.
func NewCellAdmission(limits CellAdmissionLimits) (*CellAdmission, error) {
	if limits.Requests <= 0 || limits.Bytes <= 0 {
		return nil, errors.New("cell admission request and byte limits must be positive")
	}
	return &CellAdmission{limits: limits, cells: make(map[string]*cellAdmissionState)}, nil
}

// ProcessPermitCapacity returns zero because admission adds no aggregate process concurrency permit.
func (a *CellAdmission) ProcessPermitCapacity() int64 { return 0 }

// cellLocked returns or creates one cell's state. The caller must hold a.mu.
func (a *CellAdmission) cellLocked(reference string) *cellAdmissionState {
	state, ok := a.cells[reference]
	if !ok {
		state = &cellAdmissionState{tokens: make(chan struct{}, a.limits.Requests)}
		a.cells[reference] = state
	}
	return state
}

// Prune deletes exactly one cell's state when it has no requests, charged bytes, or held tokens.
// Callers must stop new admissions and drain active requests before pruning.
func (a *CellAdmission) Prune(reference string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, ok := a.cells[reference]
	if !ok {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.requests != 0 || state.bytes != 0 || len(state.tokens) != 0 {
		return ErrAdmissionNotIdle
	}
	delete(a.cells, reference)
	return nil
}

// CellPermit owns one request admission and all bytes charged through its completion.
type CellPermit struct {
	state    *cellAdmissionState
	limits   CellAdmissionLimits
	charged  int64
	released bool
	once     sync.Once
}

// TryAcquire reserves one cell request without waiting. Cancellation denies the reservation before charging.
func (a *CellAdmission) TryAcquire(ctx context.Context, reference string) (*CellPermit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.cellLocked(reference)
	select {
	case state.tokens <- struct{}{}:
	default:
		return nil, ErrAdmissionOverloaded
	}
	state.mu.Lock()
	state.requests++
	state.mu.Unlock()
	return &CellPermit{state: state, limits: a.limits}, nil
}

// Charge adds non-negative response or construction bytes through completion without exceeding the cell ceiling.
func (p *CellPermit) Charge(bytes int64) error {
	if bytes < 0 {
		return ErrInvalidAdmissionCharge
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	if p.released {
		return ErrInvalidAdmissionCharge
	}
	if bytes > p.limits.Bytes-p.state.bytes {
		return ErrAdmissionOverloaded
	}
	p.state.bytes += bytes
	p.charged += bytes
	return nil
}

// Rollback removes one exact prior charge without releasing the permit's other charges.
func (p *CellPermit) Rollback(bytes int64) error {
	if bytes < 0 {
		return ErrInvalidAdmissionCharge
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	if p.released || bytes > p.charged {
		return ErrInvalidAdmissionCharge
	}
	p.state.bytes -= bytes
	p.charged -= bytes
	return nil
}

// Release returns all request and byte capacity exactly once.
func (p *CellPermit) Release() {
	p.once.Do(func() {
		p.state.mu.Lock()
		p.released = true
		p.state.bytes -= p.charged
		p.state.requests--
		p.charged = 0
		// Held under the lock so requests and tokens change together. It cannot block: this permit holds a token.
		<-p.state.tokens
		p.state.mu.Unlock()
	})
}

// Usage returns independent in-flight request and charged-byte counts without creating cell state.
func (a *CellAdmission) Usage(reference string) (int64, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, ok := a.cells[reference]
	if !ok {
		return 0, 0
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.requests, state.bytes
}

// Middleware reserves admission after exact cell resolution and before pin or cache lookup.
// The permit remains held until all downstream writes and cancellation handling have returned.
func (a *CellAdmission) Middleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		permit, err := a.TryAcquire(ctx.Request.Context(), ResolvedCellReference(ctx))
		if err != nil {
			ctx.Header("Retry-After", "1")
			ctx.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		ctx.Set(cellPermitContextKey, permit)
		defer permit.Release()
		ctx.Next()
	}
}

// CellPermitFromContext returns the admitted request's owned permit.
func CellPermitFromContext(ctx *gin.Context) (*CellPermit, bool) {
	value, ok := ctx.Get(cellPermitContextKey)
	if !ok {
		return nil, false
	}
	permit, ok := value.(*CellPermit)
	return permit, ok
}
