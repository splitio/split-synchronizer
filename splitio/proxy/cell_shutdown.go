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

// Shutdown stops every cell worker and then closes all cell generations in parallel. The caller's deadline bounds
// only the wait: the cleanup carries on after it, and no store is closed while a worker is still running. That
// cleanup is best effort, because a process that exits after the deadline cuts it short.
func (r *MultiEnvironmentRuntime) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("cell shutdown requires a context")
	}
	r.lifecycleMu.Lock()
	if !r.closed {
		r.closed = true
		r.fenced.Store(true)
		r.shutdownDone = make(chan struct{})
		if r.workerCancel != nil {
			r.workerCancel()
		}
		if r.cancel != nil {
			r.cancel()
		}
		go r.closeCells(r.shutdownDone)
	}
	done := r.shutdownDone
	r.lifecycleMu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		// closeCells closes done under the same lock, so it either sees abandoned or its result is returned here.
		r.lifecycleMu.Lock()
		select {
		case <-done: // a completed result does not depend on the caller's context
			r.lifecycleMu.Unlock()
		default:
			r.abandoned = true
			r.lifecycleMu.Unlock()
			if r.logger != nil {
				r.logger.Warning("cell shutdown deadline reached; cell cleanup is still running and may not finish")
			}
			return ctx.Err()
		}
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	return r.shutdownErr
}

func (r *MultiEnvironmentRuntime) closeCells(done chan struct{}) {
	r.workers.Wait()

	errs := make([]error, len(r.order))
	var closing sync.WaitGroup
	for i, reference := range r.order {
		cell := r.cells[reference]
		if cell == nil || cell.generations == nil {
			continue
		}
		closing.Add(1)
		go func() {
			defer closing.Done()
			if errors.Join(cell.dropPending(), cell.generations.Close()) != nil {
				errs[i] = fmt.Errorf("cell %q close failed", reference)
			}
		}()
	}
	closing.Wait()

	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	r.shutdownErr = errors.Join(errs...)
	if r.abandoned && r.logger != nil {
		if r.shutdownErr != nil {
			r.logger.Error("cell cleanup finished after the shutdown deadline with errors: " + r.shutdownErr.Error())
		} else {
			r.logger.Warning("cell cleanup finished after the shutdown deadline")
		}
	}
	close(done)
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
