package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAggregateCacheShortensExistingRetention(t *testing.T) {
	a := newAggregator(t.TempDir(), sourceClient{})
	oldKey, recentKey := strings.Repeat("a", 64), strings.Repeat("b", 64)
	comments := []comment{{Text: "example"}}
	for _, key := range []string{oldKey, recentKey} {
		if got := a.writeCache(key, comments, true); got != "stored" {
			t.Fatalf("writeCache = %q", got)
		}
	}
	oldPath := filepath.Join(a.cacheDir, oldKey+".json")
	older := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldPath, older, older); err != nil {
		t.Fatal(err)
	}
	if _, outcome := a.readCache(oldKey); outcome != cacheHit {
		t.Fatalf("two-hour-old result should use the default twelve-hour retention, got %v", outcome)
	}

	a.setCachePolicy(true, time.Hour)
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shorter retention should remove stale file, got %v", err)
	}
	if _, outcome := a.readCache(recentKey); outcome != cacheHit {
		t.Fatalf("shorter retention should keep recent cache, got %v", outcome)
	}
	a.setCachePolicy(true, 24*time.Hour)
	if _, outcome := a.readCache(oldKey); outcome != cacheMiss {
		t.Fatalf("longer retention should not restore an expired result, got %v", outcome)
	}
}

func TestAggregateCacheSkipsEmptyAndIgnoresOldMisses(t *testing.T) {
	a := newAggregator(t.TempDir(), sourceClient{})
	key := strings.Repeat("c", 64)
	path := filepath.Join(a.cacheDir, key+".json")
	for _, empty := range [][]comment{nil, {}} {
		if got := a.writeCache(key, empty, true); got != "empty" {
			t.Fatalf("empty cache outcome = %q", got)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected empty cache file: %v", err)
		}
	}
	if err := os.MkdirAll(a.cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := json.Marshal(aggregateCacheEntry{ExpiresAt: time.Now().Add(15 * time.Minute), Comments: []comment{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, status := a.readCache(key); status != cacheMiss {
		t.Fatalf("old empty result is still served: %v", status)
	}
	if got := a.writeCache(key, []comment{{Text: "recovered"}}, true); got != "stored" {
		t.Fatalf("recovery write = %q", got)
	}
	if cached, status := a.readCache(key); status != cacheHit || len(cached) != 1 || cached[0].Text != "recovered" {
		t.Fatalf("cache after recovery = %+v, %v", cached, status)
	}
}

func TestCacheRecoversAfterNoMatchAndEmptyComments(t *testing.T) {
	var matches, reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/match":
			if matches.Add(1) == 1 {
				fmt.Fprint(w, `{"isMatched":false,"matches":[]}`)
				return
			}
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":1}]}`)
		case "/api/v2/comment/1":
			if reads.Add(1) == 1 {
				fmt.Fprint(w, `{"comments":[]}`)
				return
			}
			fmt.Fprint(w, `{"comments":[{"p":"1,1,1","m":"back"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := newAggregator(t.TempDir(), sourceClient{client: srv.Client()})
	sources := []source{{URL: srv.URL}}
	var log diagnosticLog
	for i, count := range []int{0, 0, 1, 1} {
		comments, err := a.resolve(log.start(t.Context()), sources, "merge", "episode")
		if err != nil || len(comments) != count {
			t.Fatalf("request %d: %v, %v", i, comments, err)
		}
	}
	if matches.Load() != 3 || reads.Load() != 2 {
		t.Fatalf("matches = %d reads = %d, want 3, 2", matches.Load(), reads.Load())
	}
	var skipped, writes, hits int
	for _, row := range log.snapshot() {
		switch row.Event {
		case "aggregate.cache.skipped":
			skipped++
		case "aggregate.cache.write":
			writes++
		case "aggregate.cache.hit":
			hits++
		}
	}
	if skipped != 2 || writes != 1 || hits != 1 {
		t.Fatalf("cache skips = %d writes = %d hits = %d", skipped, writes, hits)
	}
}

func TestAggregateCachePartialTTLAndExpirySweep(t *testing.T) {
	a := newAggregator(t.TempDir(), sourceClient{})
	key := strings.Repeat("c", 64)
	for _, tt := range []struct {
		configured time.Duration
		partialTTL time.Duration
	}{
		{time.Hour, aggregatePartialCacheTTL},
		{3 * time.Minute, 3 * time.Minute},
	} {
		a.setCachePolicy(true, tt.configured)
		started := time.Now()
		if got := a.writeCache(key, []comment{{Text: "partial"}}, false); got != "stored" {
			t.Fatalf("writeCache = %q", got)
		}
		path := filepath.Join(a.cacheDir, key+".json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var entry aggregateCacheEntry
		if err := json.Unmarshal(data, &entry); err != nil {
			t.Fatal(err)
		}
		if expiry := entry.ExpiresAt.Add(-tt.partialTTL); expiry.Before(started) || expiry.After(time.Now()) {
			t.Fatalf("cache partial expiry = %v, want retention of %v", entry.ExpiresAt, tt.partialTTL)
		}

		entry.ExpiresAt = started.Add(-time.Second)
		data, err = json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		a.cacheMu.Lock()
		a.pruneCache(true)
		a.cacheMu.Unlock()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sweep should remove partial result with expired timestamp and recent mtime, got %v", err)
		}
	}
}

func TestAggregateCacheRetainsLongerPolicyAfterRestart(t *testing.T) {
	dir := t.TempDir()
	ttl := 24 * time.Hour
	a := newAggregatorWithCachePolicy(dir, sourceClient{}, true, ttl)
	key := strings.Repeat("d", 64)
	if got := a.writeCache(key, []comment{{Text: "example"}}, true); got != "stored" {
		t.Fatalf("writeCache = %q", got)
	}
	older := time.Now().Add(-13 * time.Hour)
	if err := os.Chtimes(filepath.Join(a.cacheDir, key+".json"), older, older); err != nil {
		t.Fatal(err)
	}

	a = newAggregatorWithCachePolicy(dir, sourceClient{}, true, ttl)
	a.cacheMu.Lock()
	a.pruneCache(true)
	a.cacheMu.Unlock()
	if _, outcome := a.readCache(key); outcome != cacheHit {
		t.Fatalf("custom twenty-four-hour policy should retain the thirteen-hour-old result through restart, got %v", outcome)
	}
}

func TestAggregateCacheDisabledUsesUpstreamAndPreservesExistingFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/match":
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":1}]}`)
		case "/api/v2/comment/1":
			fmt.Fprint(w, `{"comments":[{"p":"1,1,16777215","m":"fresh"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := newAggregator(t.TempDir(), sourceClient{client: server.Client()})
	sources := []source{{URL: server.URL}}
	key := aggregateCacheKey(sources, "merge", singleMatch("episode"), -1, 0)
	if got := a.writeCache(key, []comment{{Text: "stored"}}, true); got != "stored" {
		t.Fatalf("writeCache = %q", got)
	}
	a.setCachePolicy(false, aggregateCacheTTL)
	var diagnostic diagnosticLog
	comments, err := a.resolve(diagnostic.start(t.Context()), sources, "merge", "episode")
	if err != nil || len(comments) != 1 || comments[0].Text != "fresh" {
		t.Fatalf("disabled cache resolve = %+v, %v", comments, err)
	}
	var disabled bool
	for _, row := range diagnostic.snapshot() {
		switch row.Event {
		case "aggregate.cache.disabled":
			disabled = true
		case "aggregate.cache.hit", "aggregate.cache.write":
			t.Errorf("unexpected disk cache activity while disabled: %s", row.Event)
		}
	}
	if !disabled {
		t.Error("missing cache-disabled diagnostic")
	}
	a.setCachePolicy(true, aggregateCacheTTL)
	comments, err = a.resolve(t.Context(), sources, "merge", "episode")
	if err != nil || len(comments) != 1 || comments[0].Text != "stored" {
		t.Fatalf("re-enabled cache should return unexpired original result, got %+v, %v", comments, err)
	}
}

func TestAggregateCacheDisablingDuringRequestStopsWrite(t *testing.T) {
	requested, finish := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/match":
			close(requested)
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":1}]}`)
		case "/api/v2/comment/1":
			fmt.Fprint(w, `{"comments":[{"p":"1,1,16777215","m":"example"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := newAggregator(t.TempDir(), sourceClient{client: server.Client()})
	sources := []source{{URL: server.URL}}
	resolved := make(chan error, 1)
	go func() {
		_, err := a.resolve(t.Context(), sources, "merge", "episode")
		resolved <- err
	}()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request did not start")
	}
	a.setCachePolicy(false, aggregateCacheTTL)
	close(finish)
	if err := <-resolved; err != nil {
		t.Fatal(err)
	}
	a.setCachePolicy(true, aggregateCacheTTL)
	key := aggregateCacheKey(sources, "merge", singleMatch("episode"), -1, 0)
	if _, outcome := a.readCache(key); outcome != cacheMiss {
		t.Fatalf("in-flight query wrote cache after disabled, got %v", outcome)
	}
}
