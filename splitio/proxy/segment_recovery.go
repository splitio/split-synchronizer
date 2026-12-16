package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

// validatedSegmentFetcher adds strict wire validation only to recovery and old-since fallback. Ordinary background
// synchronization keeps the existing commons fetcher and updater behavior.
type validatedSegmentFetcher struct {
	client api.Client
}

func newValidatedSegmentFetcher(apikey string, cfg conf.AdvancedConfig, logger logging.LoggerInterface, metadata dtos.Metadata) service.SegmentFetcher {
	return &validatedSegmentFetcher{client: api.NewHTTPClient(apikey, cfg, cfg.SdkURL, logger, metadata)}
}

func (f *validatedSegmentFetcher) Fetch(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	if params == nil {
		return nil, errors.New("segment request parameters are required")
	}
	raw, err := f.client.Get("/segmentChanges/"+url.PathEscape(name), params)
	if err != nil {
		return nil, err
	}
	return decodeValidatedSegmentChanges(raw, name, params.ChangeNumber())
}

func decodeValidatedSegmentChanges(raw []byte, expectedName string, expectedSince int64) (*dtos.SegmentChangesDTO, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decoding segment response: %w", err)
	}
	for _, name := range []string{"name", "since", "till", "added", "removed"} {
		value, ok := fields[name]
		if !ok || len(value) == 0 || string(value) == "null" {
			return nil, fmt.Errorf("segment response field %s is missing or null", name)
		}
	}
	var payload dtos.SegmentChangesDTO
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decoding segment response fields: %w", err)
	}
	if payload.Name != expectedName || payload.Since != expectedSince {
		return nil, fmt.Errorf("segment response identity or cursor does not match the request")
	}
	if payload.Till < payload.Since {
		return nil, fmt.Errorf("segment response cursor regressed")
	}
	return &payload, nil
}

const maxSegmentRepairPages = 100

// fetchFullSegmentRepair stages one complete active image. No staged page reaches Bolt, membership or Redis.
func fetchFullSegmentRepair(ctx context.Context, name string, fetcher service.SegmentFetcher) (map[string]int64, int64, error) {
	active := map[string]int64{}
	since := int64(-1)
	for page := 0; page < maxSegmentRepairPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		changes, err := fetcher.Fetch(name, service.MakeSegmentRequestParams().WithChangeNumber(since))
		if err != nil {
			return nil, 0, err
		}
		if changes == nil || changes.Name != name || changes.Since != since || changes.Till < 0 || changes.Till < changes.Since {
			return nil, 0, errors.New("invalid segment repair page")
		}
		empty := len(changes.Added) == 0 && len(changes.Removed) == 0
		if changes.Till == changes.Since {
			if !empty || changes.Till < 0 {
				return nil, 0, errors.New("segment repair has no terminal progress")
			}
			return active, changes.Till, nil
		}
		for _, key := range changes.Removed {
			delete(active, key)
		}
		for _, key := range changes.Added {
			active[key] = changes.Till
		}
		since = changes.Till
	}
	return nil, 0, errors.New("segment repair page budget exhausted")
}

var (
	errSegmentRepairInFlight = errors.New("segment repair is already in flight")
	errSegmentRepairPending  = errors.New("segment remains pending after repair")
)

// SegmentRecovery serializes full repairs per name and owns the independent online maintenance lifecycle.
type SegmentRecovery struct {
	storage  *storage.ProxySegmentStorageImpl
	fetcher  service.SegmentFetcher
	logger   logging.LoggerInterface
	interval time.Duration

	mu              sync.Mutex
	inFlight        map[string]bool
	cancel          context.CancelFunc
	lifecycle       context.Context
	lifecycleCancel context.CancelFunc
	done            chan struct{}
	stopOnce        sync.Once
	stopping        bool
	repairs         sync.WaitGroup
}

func newSegmentRecovery(storage *storage.ProxySegmentStorageImpl, fetcher service.SegmentFetcher, logger logging.LoggerInterface, interval time.Duration) *SegmentRecovery {
	if interval <= 0 {
		interval = time.Second
	}
	lifecycle, cancel := context.WithCancel(context.Background())
	return &SegmentRecovery{storage: storage, fetcher: fetcher, logger: logger, interval: interval, inFlight: map[string]bool{}, lifecycle: lifecycle, lifecycleCancel: cancel}
}

func (r *SegmentRecovery) Done() <-chan struct{} { return r.lifecycle.Done() }

// Repair runs one full repair and rejects a competing trigger instead of certifying another owner's in-flight work.
func (r *SegmentRecovery) Repair(ctx context.Context, name string) error {
	r.mu.Lock()
	if r.stopping || r.lifecycle.Err() != nil {
		r.mu.Unlock()
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	if r.inFlight[name] {
		r.mu.Unlock()
		return errSegmentRepairInFlight
	}
	r.inFlight[name] = true
	r.repairs.Add(1)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.inFlight, name)
		r.mu.Unlock()
		r.repairs.Done()
	}()

	generation, pending, _, _ := r.storage.SegmentIntegrity(name)
	if !pending {
		return nil
	}
	repairCtx, cancel := context.WithCancel(ctx)
	stopCancellation := context.AfterFunc(r.lifecycle, cancel)
	defer func() {
		stopCancellation()
		cancel()
	}()
	active, floor, err := fetchFullSegmentRepair(repairCtx, name, r.fetcher)
	if err != nil {
		return err
	}
	if err := repairCtx.Err(); err != nil {
		return err
	}
	return r.storage.ReplaceRecovered(name, active, floor, generation)
}

func (r *SegmentRecovery) run(ctx context.Context, clearCaps func() error) {
	for _, name := range r.storage.PendingSegments() {
		if err := r.Repair(ctx, name); err != nil && ctx.Err() == nil {
			r.logger.Warning(fmt.Sprintf("segment %s recovery has not committed; it remains unavailable: %v", name, err))
		}
	}
	if clearCaps != nil {
		if err := clearCaps(); err != nil && ctx.Err() == nil {
			r.logger.Warning(fmt.Sprintf("restore cap clearing has not committed; snapshot export remains guarded: %v", err))
		}
	}
}

// Start begins one independent maintenance loop. It never runs offline because initialization creates it online only.
func (r *SegmentRecovery) Start(_ context.Context, clearCaps func() error) {
	r.mu.Lock()
	if r.stopping || r.cancel != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(r.lifecycle)
	r.cancel = cancel
	r.done = make(chan struct{})
	r.mu.Unlock()
	go func() {
		defer close(r.done)
		r.run(ctx, clearCaps)
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.run(ctx, clearCaps)
			}
		}
	}()
}

// Stop cancels and joins in-flight repair before the runtime releases Bolt.
func (r *SegmentRecovery) Stop() {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.stopping = true
		r.lifecycleCancel()
		cancel := r.cancel
		done := r.done
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		r.repairs.Wait()
	})
}

// recoverySegmentFetcher routes only pending names through validated full repair. Healthy fetches retain the ordinary
// commons cursor path; a committed repair becomes one terminal no-change page for the internal updater.
type recoverySegmentFetcher struct {
	wrapped  service.SegmentFetcher
	storage  *storage.ProxySegmentStorageImpl
	recovery *SegmentRecovery
}

func (f *recoverySegmentFetcher) Fetch(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	_, pending, _, _ := f.storage.SegmentIntegrity(name)
	if !pending {
		return f.wrapped.Fetch(name, params)
	}
	if err := f.recovery.Repair(f.recovery.lifecycle, name); err != nil {
		return nil, err
	}
	_, pending, _, _ = f.storage.SegmentIntegrity(name)
	if pending {
		return nil, errSegmentRepairPending
	}
	cursor, err := f.storage.ChangeNumber(name)
	if err != nil {
		return nil, err
	}
	return &dtos.SegmentChangesDTO{Name: name, Since: cursor, Till: cursor, Added: []string{}, Removed: []string{}}, nil
}
