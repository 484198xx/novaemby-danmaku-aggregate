package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSourceLimiterReconfiguresWithoutReplacingActivePermits(t *testing.T) {
	upstream := source{URL: "https://source.example", Concurrency: 2}
	limiter := newSourceLimiter([]source{upstream})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	first, err := limiter.acquire(ctx, upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	second, err := limiter.acquire(ctx, upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	upstream.Concurrency = 1
	limiter.configure([]source{upstream})
	type acquisition struct {
		release func()
		err     error
	}
	wait := func(waitContext context.Context) <-chan acquisition {
		result := make(chan acquisition, 1)
		go func() {
			release, err := limiter.acquire(waitContext, upstream.URL)
			result <- acquisition{release, err}
		}()
		return result
	}
	firstWaiting := wait(ctx)
	waitForSourceWaiters(t, ctx, limiter, upstream.URL, 1)
	canceledContext, stop := context.WithCancel(ctx)
	defer stop()
	canceledWaiting := wait(canceledContext)
	waitForSourceWaiters(t, ctx, limiter, upstream.URL, 2)
	lastWaiting := wait(ctx)
	waitForSourceWaiters(t, ctx, limiter, upstream.URL, 3)

	first()
	select {
	case result := <-firstWaiting:
		t.Fatalf("request admitted while the reduced limit was full: %v", result.err)
	default:
	}
	stop()
	if result := <-canceledWaiting; !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled request took capacity: %v", result.err)
	}

	upstream.Concurrency = 2
	limiter.configure([]source{upstream})
	third := <-firstWaiting
	if third.err != nil {
		t.Fatalf("first waiting request was not admitted after increasing the limit: %v", third.err)
	}
	third.release()
	fourth := <-lastWaiting
	if fourth.err != nil {
		t.Fatalf("later request did not use the released slot: %v", fourth.err)
	}
	fourth.release()
	second()

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.pools) != 0 {
		t.Fatal("source limiter retained its completed queue")
	}
}

func TestSourceLimiterDistinguishesQueueTimeout(t *testing.T) {
	upstream := source{URL: "https://source.example", Concurrency: 1}
	limiter := newSourceLimiter([]source{upstream})
	release, err := limiter.acquire(t.Context(), upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = limiter.acquire(ctx, upstream.URL)
	var timeout upstreamTimeout
	if !errors.As(err, &timeout) || timeout.phase != upstreamQueue {
		t.Fatalf("queue timeout = %v", err)
	}
}

func waitForSourceWaiters(t *testing.T, ctx context.Context, limiter *sourceLimiter, address string, want int) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		limiter.mu.Lock()
		pending := limiter.pools[address].waiters.Len()
		limiter.mu.Unlock()
		if pending == want {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("pending queue length = %d, want %d", pending, want)
		}
	}
}
