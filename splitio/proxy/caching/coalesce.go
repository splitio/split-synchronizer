package caching

import (
	"context"
	"errors"
	"sync"
)

var (
	// ErrTooManyFlights reports that the synchronous active-flight bound is full.
	ErrTooManyFlights = errors.New("generation coalescer: too many active flights")
	// ErrTooManyWaiters reports that the process-wide cancellable waiter bound is full.
	ErrTooManyWaiters = errors.New("generation coalescer: too many waiters")
)

// CoalescerLimits bounds active flights and all request-owned waiters.
type CoalescerLimits struct {
	// MaxFlights is the maximum number of active leaders.
	MaxFlights int
	// MaxWaiters is the maximum number of request-owned waiters across all flights.
	MaxWaiters int
}

// CoalescerStats is a point-in-time view of request-owned flight capacity.
type CoalescerStats struct {
	// Flights is the number of currently active leaders.
	Flights int
	// Waiters is the number of currently blocked request-owned waiters.
	Waiters int
}

type generationFlight struct {
	done               chan struct{}
	waiters            int
	response           GenerationResponse
	err                error
	retry              bool
	promotionAvailable bool
	active             bool
}

// Coalescer collapses equivalent misses into one synchronous leader. It starts no goroutines.
type Coalescer struct {
	mu      sync.Mutex
	limits  CoalescerLimits
	flights map[GenerationKey]*generationFlight
	waiters int
}

// NewCoalescer validates bounds and constructs an empty coalescer.
func NewCoalescer(limits CoalescerLimits) (*Coalescer, error) {
	if limits.MaxFlights <= 0 || limits.MaxWaiters < 0 {
		return nil, errors.New("generation coalescer: flights must be positive and waiters non-negative")
	}
	return &Coalescer{limits: limits, flights: make(map[GenerationKey]*generationFlight)}, nil
}

// Stats returns active flight and waiter counts.
func (c *Coalescer) Stats() CoalescerStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CoalescerStats{Flights: len(c.flights), Waiters: c.waiters}
}

// Do runs fn as leader or waits for an equivalent leader. Leader cancellation and panic release the
// attempt and let exactly one healthy waiter promote while the others retain the same flight.
func (c *Coalescer) Do(ctx context.Context, key GenerationKey, fn func(context.Context) (GenerationResponse, error)) (GenerationResponse, error) {
	return c.DoCharged(ctx, key, fn, nil)
}

// DoCharged reserves the exact retained size before each leader or waiter return clone.
// Charge callbacks run without the coalescer lock, and waiter accounting is released before a refusal returns.
func (c *Coalescer) DoCharged(ctx context.Context, key GenerationKey, fn func(context.Context) (GenerationResponse, error), charge func(int64) error) (GenerationResponse, error) {
	if err := ctx.Err(); err != nil {
		return GenerationResponse{}, err
	}
	c.mu.Lock()
	if flight, ok := c.flights[key]; ok {
		if c.waiters >= c.limits.MaxWaiters {
			c.mu.Unlock()
			return GenerationResponse{}, ErrTooManyWaiters
		}
		flight.waiters++
		c.waiters++
		c.mu.Unlock()
		return c.waitOnFlight(ctx, key, flight, fn, charge)
	}
	if len(c.flights) >= c.limits.MaxFlights {
		c.mu.Unlock()
		return GenerationResponse{}, ErrTooManyFlights
	}
	flight := &generationFlight{done: make(chan struct{}), active: true}
	c.flights[key] = flight
	c.mu.Unlock()
	return c.executeLeader(ctx, key, flight, fn, charge)
}

func cloneGenerationResponseCharged(response GenerationResponse, charge func(int64) error) (GenerationResponse, error) {
	if charge != nil {
		if err := charge(RetainedGenerationResponseSize(response)); err != nil {
			return GenerationResponse{}, err
		}
	}
	return response.Clone(), nil
}

func (c *Coalescer) waitOnFlight(ctx context.Context, key GenerationKey, flight *generationFlight, fn func(context.Context) (GenerationResponse, error), charge func(int64) error) (GenerationResponse, error) {
	for {
		c.mu.Lock()
		done := flight.done
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			flight.waiters--
			c.waiters--
			if flight.retry && !flight.active && flight.waiters == 0 {
				if current, ok := c.flights[key]; ok && current == flight {
					delete(c.flights, key)
				}
			}
			c.mu.Unlock()
			return GenerationResponse{}, ctx.Err()
		case <-done:
		}

		c.mu.Lock()
		if !flight.retry {
			flight.waiters--
			c.waiters--
			response := flight.response
			err := flight.err
			c.mu.Unlock()
			if charge != nil && err != nil {
				return GenerationResponse{}, err
			}
			cloned, chargeErr := cloneGenerationResponseCharged(response, charge)
			if chargeErr != nil {
				return GenerationResponse{}, chargeErr
			}
			return cloned, err
		}
		if flight.promotionAvailable {
			flight.promotionAvailable = false
			flight.active = true
			flight.done = make(chan struct{})
			flight.waiters--
			c.waiters--
			c.mu.Unlock()
			return c.executeLeader(ctx, key, flight, fn, charge)
		}
		c.mu.Unlock()
	}
}

func (c *Coalescer) executeLeader(ctx context.Context, key GenerationKey, flight *generationFlight, fn func(context.Context) (GenerationResponse, error), charge func(int64) error) (GenerationResponse, error) {
	finished := false
	defer func() {
		if recovered := recover(); recovered != nil {
			if !finished {
				c.finish(key, flight, GenerationResponse{}, nil, true)
			}
			panic(recovered)
		}
	}()
	if err := ctx.Err(); err != nil {
		c.finish(key, flight, GenerationResponse{}, nil, true)
		finished = true
		return GenerationResponse{}, err
	}
	response, err := fn(ctx)
	promote := ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if promote {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		c.finish(key, flight, GenerationResponse{}, nil, true)
		finished = true
		return GenerationResponse{}, err
	}
	cloned, chargeErr := cloneGenerationResponseCharged(response, charge)
	c.finish(key, flight, response, err, false)
	finished = true
	if err != nil {
		return cloned, err
	}
	if chargeErr != nil {
		return GenerationResponse{}, chargeErr
	}
	return cloned, nil
}

func (c *Coalescer) finish(key GenerationKey, flight *generationFlight, response GenerationResponse, err error, promote bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	flight.active = false
	if promote && flight.waiters > 0 {
		flight.retry = true
		flight.promotionAvailable = true
		flight.response = GenerationResponse{}
		flight.err = nil
		close(flight.done)
		return
	}
	if current, ok := c.flights[key]; ok && current == flight {
		delete(c.flights, key)
	}
	flight.retry = false
	flight.promotionAvailable = false
	flight.response = response
	flight.err = err
	close(flight.done)
}
