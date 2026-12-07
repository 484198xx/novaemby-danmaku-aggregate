package main

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestSourceTimingsMeasureEachPhaseAndSource(t *testing.T) {
	var timings sourceTimings
	if match, read := timings.budget("primary"); match != 0 || read != 0 {
		t.Fatalf("unobserved source has timing data: %v, %v", match, read)
	}
	timings.observe("primary", false, 200*time.Millisecond, nil)
	timings.observe("primary", true, 8*time.Second, nil)
	timings.observe("backup", false, 2*time.Second, nil)
	timings.observe("primary", false, 11*time.Second, context.Canceled)
	timings.observe("primary", true, 11*time.Second, errors.New("unavailable"))
	if match, read := timings.budget("primary"); match != 700*time.Millisecond || read != 10*time.Second {
		t.Fatalf("unexpected primary phase estimates: %v, %v", match, read)
	}
	if match, read := timings.budget("backup"); match != 2500*time.Millisecond || read != 0 {
		t.Fatalf("unexpected backup phase estimates: %v, %v", match, read)
	}
}

func TestSourceTimingsUseTimeoutLowerBoundAndForgetOldLatency(t *testing.T) {
	var timings sourceTimings
	timings.observe("primary", true, 11*time.Second, upstreamTimeout{phase: upstreamHeaders})
	if _, read := timings.budget("primary"); read != sourceHTTPTimeout {
		t.Fatalf("timeout estimate = %v, want HTTP timeout cap", read)
	}
	for range sourceTimingWindow {
		timings.observe("primary", true, time.Second, nil)
	}
	if _, read := timings.budget("primary"); read != 1500*time.Millisecond {
		t.Fatalf("estimate after recovery = %v", read)
	}
	expired := time.Now().Add(-sourceTimingMaxAge - time.Second)
	history := timings.sources["primary"]
	for i := range history.read.recent {
		history.read.recent[i].at = expired
	}
	if _, read := timings.budget("primary"); read != 0 {
		t.Fatalf("expired reading estimates should be discarded: %v", read)
	}
}

func TestSourceTimingsEvictsOldSources(t *testing.T) {
	var timings sourceTimings
	timings.observe("old", true, time.Second, nil)
	timings.sources["old"].updatedAt = time.Now().Add(-time.Hour)
	for i := range sourceTimingLimit {
		timings.observe(strconv.Itoa(i), true, time.Second, nil)
	}
	if _, read := timings.budget("old"); read != 0 || len(timings.sources) != sourceTimingLimit {
		t.Fatalf("old source estimate = %v, history contains %d sources", read, len(timings.sources))
	}
}
