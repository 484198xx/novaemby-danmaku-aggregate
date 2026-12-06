package main

import (
	"container/list"
	"context"
	"sync"
)

type sourceLimiter struct {
	mu     sync.Mutex
	limits map[string]int
	pools  map[string]*sourcePermits
}

type sourcePermits struct {
	limit   int
	active  int
	waiters list.List
}

type sourceWaiter struct {
	ready   chan struct{}
	granted bool
}

func newSourceLimiter(sources []source) *sourceLimiter {
	limiter := &sourceLimiter{pools: make(map[string]*sourcePermits)}
	limiter.configure(sources)
	return limiter
}

func (limiter *sourceLimiter) configure(sources []source) {
	limits := make(map[string]int, len(sources))
	for _, source := range sources {
		limit := source.Concurrency
		if limit == 0 {
			limit = defaultSourceConcurrency
		}
		limits[source.URL] = limit
	}

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.limits = limits
	for address, pool := range limiter.pools {
		// Requests already admitted for a removed source can still finish.
		if limit, exists := limits[address]; exists {
			pool.limit = limit
			limiter.advance(address, pool)
		}
	}
}

func (limiter *sourceLimiter) acquire(ctx context.Context, address string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, sourceQueueError(err)
	}
	if limiter == nil {
		return func() {}, nil
	}

	limiter.mu.Lock()
	pool := limiter.pools[address]
	if pool == nil {
		limit := limiter.limits[address]
		if limit == 0 {
			limit = defaultSourceConcurrency
		}
		pool = &sourcePermits{limit: limit}
		limiter.pools[address] = pool
	}
	release := func() {
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		pool.active--
		limiter.advance(address, pool)
	}
	if pool.active < pool.limit && pool.waiters.Len() == 0 {
		pool.active++
		limiter.mu.Unlock()
		return release, nil
	}

	waiter := &sourceWaiter{ready: make(chan struct{})}
	position := pool.waiters.PushBack(waiter)
	limiter.mu.Unlock()
	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			release()
			return nil, sourceQueueError(err)
		}
		return release, nil
	case <-ctx.Done():
		limiter.mu.Lock()
		if waiter.granted {
			pool.active--
		} else {
			pool.waiters.Remove(position)
		}
		limiter.advance(address, pool)
		limiter.mu.Unlock()
		return nil, sourceQueueError(ctx.Err())
	}
}

// advance runs with the limiter locked and grants waiting requests in order.
func (limiter *sourceLimiter) advance(address string, pool *sourcePermits) {
	for pool.active < pool.limit && pool.waiters.Len() > 0 {
		position := pool.waiters.Front()
		waiter := pool.waiters.Remove(position).(*sourceWaiter)
		waiter.granted = true
		pool.active++
		close(waiter.ready)
	}
	if pool.active == 0 {
		delete(limiter.pools, address)
	}
}

func sourceQueueError(err error) error {
	if err == context.DeadlineExceeded {
		return upstreamTimeout{phase: upstreamQueue}
	}
	return err
}
