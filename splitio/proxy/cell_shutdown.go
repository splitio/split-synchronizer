package proxy

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
)

// Shutdown closes SDK intake and drains active requests within the caller's process deadline.
func (s *API) Shutdown(ctx context.Context) error {
	if s == nil || s.server == nil {
		return nil
	}
	return s.server.Shutdown(ctx)
}

// Shutdown stops every cell worker and closes all cell generations in parallel under one caller deadline.
func (r *MultiEnvironmentRuntime) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("cell shutdown requires a context")
	}
	r.lifecycleMu.Lock()
	if r.closed {
		done := r.shutdownDone
		r.lifecycleMu.Unlock()
		if done != nil {
			select {
			case <-done:
				return r.shutdownResult()
			default:
			}
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return r.shutdownResult()
	}
	r.closed = true
	r.fenced.Store(true)
	r.shutdownDone = make(chan struct{})
	done := r.shutdownDone
	cancel := r.cancel
	if r.workerCancel != nil {
		r.workerCancel()
	}
	r.lifecycleMu.Unlock()

	err := r.stopAll(ctx, cancel)
	r.lifecycleMu.Lock()
	r.shutdownErr = err
	close(done)
	r.lifecycleMu.Unlock()
	return err
}

func (r *MultiEnvironmentRuntime) shutdownResult() error {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	return r.shutdownErr
}

func (r *MultiEnvironmentRuntime) stopAll(ctx context.Context, cancel context.CancelFunc) error {
	if cancel != nil {
		cancel()
	}
	workersDone := make(chan struct{})
	go func() {
		r.workers.Wait()
		close(workersDone)
	}()
	select {
	case <-workersDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type closeResult struct {
		reference string
		err       error
	}
	results := make(chan closeResult, len(r.order))
	closing := 0
	for _, reference := range r.order {
		cell := r.cells[reference]
		if cell == nil || cell.generations == nil {
			continue
		}
		closing++
		go func(reference string, cell *cellRuntime) {
			results <- closeResult{reference: reference, err: errors.Join(cell.dropPending(), cell.generations.Close())}
		}(reference, cell)
	}
	errs := make([]error, 0)
	for range closing {
		select {
		case result := <-results:
			if result.err != nil {
				errs = append(errs, fmt.Errorf("cell %q close failed", result.reference))
			}
		case <-ctx.Done():
			return errors.Join(append(errs, ctx.Err())...)
		}
	}
	return errors.Join(errs...)
}

// shutdownCoordinator owns the process intake fence and terminal delivery drain.
// RuntimeImpl supplies the single absolute context and invokes terminalDrain even after expiry.
type shutdownCoordinator struct {
	intake         []func(context.Context) error
	queue          *tasks.AttributedQueue
	cells          *MultiEnvironmentRuntime
	cellReferences []string
	redisStop      func(context.Context) error
	logger         logging.LoggerInterface
	ledgerOnce     sync.Once
}

func (c *shutdownCoordinator) stopIntake(ctx context.Context) error {
	results := make(chan error, len(c.intake))
	stopping := 0
	for _, stop := range c.intake {
		if stop == nil {
			continue
		}
		stopping++
		go func(stop func(context.Context) error) {
			results <- stop(ctx)
		}(stop)
	}
	errs := make([]error, 0)
	for range stopping {
		select {
		case err := <-results:
			if err != nil {
				errs = append(errs, err)
			}
		case <-ctx.Done():
			return errors.Join(append(errs, ctx.Err())...)
		}
	}
	return errors.Join(errs...)
}

func (c *shutdownCoordinator) drain(ctx context.Context) error {
	errs := make([]error, 0, 3)
	if c.queue != nil {
		if err := c.queue.Drain(ctx); err != nil {
			errs = append(errs, err)
		}
		c.logTerminalAccounting()
	}
	if c.cells != nil {
		if err := c.cells.Shutdown(ctx); err != nil {
			if c.logger != nil {
				c.logger.Warning("cell shutdown failed: ", err) // carries cell names and context errors only
			}
			errs = append(errs, err)
		}
	}
	if c.redisStop != nil {
		if err := c.redisStop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *shutdownCoordinator) logTerminalAccounting() {
	c.ledgerOnce.Do(func() {
		if c.logger == nil {
			return
		}
		references := c.cellReferences
		if len(references) == 0 && c.cells != nil {
			references = c.cells.order
		}
		for _, reference := range references {
			accounting := c.queue.Accounting(reference)
			c.logger.Info(fmt.Sprintf("shutdown cell=%q undelivered=%d dropped_before_acceptance=%d", reference, accounting.Undrained, accounting.DroppedBeforeAcceptance))
		}
	})
}
