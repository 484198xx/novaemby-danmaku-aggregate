package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	sourceTimingWindow = 6
	sourceTimingMaxAge = 30 * time.Minute
	sourceTimingLimit  = 32
)

type sourceTimings struct {
	mu      sync.Mutex
	sources map[string]*sourceTimingHistory
}

type sourceTimingHistory struct {
	match     sourceTimingSamples
	read      sourceTimingSamples
	updatedAt time.Time
}

type sourceTimingSample struct {
	elapsed time.Duration
	at      time.Time
}

type sourceTimingSamples struct {
	recent [sourceTimingWindow]sourceTimingSample
	next   int
}

func (s *sourceTimings) budget(address string) (match, read time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := s.sources[address]
	if history == nil {
		return 0, 0
	}
	since := time.Now().Add(-sourceTimingMaxAge)
	return history.match.budget(since), history.read.budget(since)
}

func (s *sourceTimings) observe(address string, reading bool, elapsed time.Duration, err error) {
	// A deadline is a lower bound on the time the source needed. Other
	// failures do not measure how long a successful request would take.
	if elapsed <= 0 || (err != nil && !errors.Is(err, context.DeadlineExceeded)) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sources == nil {
		s.sources = make(map[string]*sourceTimingHistory)
	}
	history := s.sources[address]
	if history == nil {
		if len(s.sources) >= sourceTimingLimit {
			var oldestAddress string
			var oldestTime time.Time
			for key, candidate := range s.sources {
				if oldestTime.IsZero() || candidate.updatedAt.Before(oldestTime) {
					oldestAddress, oldestTime = key, candidate.updatedAt
				}
			}
			delete(s.sources, oldestAddress)
		}
		history = new(sourceTimingHistory)
		s.sources[address] = history
	}
	history.updatedAt = time.Now()
	samples := &history.match
	if reading {
		samples = &history.read
	}
	samples.recent[samples.next] = sourceTimingSample{elapsed: min(elapsed, sourceHTTPTimeout), at: history.updatedAt}
	samples.next = (samples.next + 1) % sourceTimingWindow
}

func (s *sourceTimingSamples) budget(since time.Time) time.Duration {
	var slowest time.Duration
	for _, sample := range s.recent {
		if sample.at.After(since) {
			slowest = max(slowest, sample.elapsed)
		}
	}
	if slowest == 0 {
		return 0
	}
	// A short rolling window protects against recent slow responses and
	// forgets them once the source has recovered.
	return min(sourceHTTPTimeout, slowest+max(500*time.Millisecond, slowest/4))
}
