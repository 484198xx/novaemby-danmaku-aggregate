package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	aggregateCacheTTL        = 12 * time.Hour
	aggregatePartialCacheTTL = 15 * time.Minute
	aggregateCacheSweep      = time.Minute
	aggregateCacheEntries    = 256
	aggregateCacheBytes      = 64 << 20
	aggregateCacheFileSize   = 4 << 20
)

type cacheLookup uint8

const (
	cacheMiss cacheLookup = iota
	cacheHit
	cacheDisabled
)

// ExpiresAt stays first so cleanup can read the timestamp without reading the comments.
type aggregateCacheEntry struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Comments  []comment `json:"comments"`
}

func (a *aggregator) cacheActive() bool {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	return a.cacheEnabled && a.cacheDir != ""
}

func (a *aggregator) setCachePolicy(enabled bool, ttl time.Duration) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if a.cacheTTL == ttl && a.cacheEnabled == enabled {
		return
	}
	if ttl > a.cacheTTL {
		// Drop results already expired under the shorter policy before extending it.
		a.pruneCache(true)
	}
	shortened := ttl < a.cacheTTL
	a.cacheEnabled, a.cacheTTL = enabled, ttl
	if shortened {
		a.pruneCache(true)
	}
}

func (a *aggregator) runCacheCleanup(ctx context.Context) {
	if a.cacheDir == "" {
		return
	}
	ticker := time.NewTicker(aggregateCacheSweep)
	defer ticker.Stop()
	for ctx.Err() == nil {
		a.cacheMu.Lock()
		a.pruneCache(true)
		a.cacheMu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *aggregator) readCache(key string) ([]comment, cacheLookup) {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	if !a.cacheEnabled || a.cacheDir == "" {
		return nil, cacheDisabled
	}
	file, err := os.Open(filepath.Join(a.cacheDir, key+".json"))
	if err != nil {
		return nil, cacheMiss
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() > aggregateCacheFileSize || !time.Now().Before(info.ModTime().Add(a.cacheTTL)) {
		return nil, cacheMiss
	}
	data, err := io.ReadAll(io.LimitReader(file, aggregateCacheFileSize+1))
	if err != nil || len(data) > aggregateCacheFileSize {
		return nil, cacheMiss
	}
	var entry aggregateCacheEntry
	// Ignore older versions' cached misses so a recovered source can be read immediately.
	if json.Unmarshal(data, &entry) != nil || !time.Now().Before(entry.ExpiresAt) || len(entry.Comments) == 0 || len(entry.Comments) > aggregateCommentLimit {
		return nil, cacheMiss
	}
	return entry.Comments, cacheHit
}

func (a *aggregator) writeCache(key string, comments []comment, complete bool) string {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if !a.cacheEnabled || a.cacheDir == "" {
		return "disabled"
	}
	ttl := a.cacheTTL
	if len(comments) == 0 {
		return "empty"
	}
	if !complete {
		ttl = min(ttl, aggregatePartialCacheTTL)
	}
	data, err := json.Marshal(aggregateCacheEntry{
		ExpiresAt: time.Now().Add(ttl),
		Comments:  comments,
	})
	if err != nil {
		return "encode_error"
	}
	if len(data) > aggregateCacheFileSize {
		return "entry_too_large"
	}

	if os.MkdirAll(a.cacheDir, 0o700) != nil {
		return "directory_error"
	}
	file, err := os.CreateTemp(a.cacheDir, ".aggregate-*.tmp")
	if err != nil {
		return "create_error"
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return "write_error"
	}
	if os.Rename(file.Name(), filepath.Join(a.cacheDir, key+".json")) != nil {
		return "rename_error"
	}
	a.pruneCache(false)
	return "stored"
}

// pruneCache requires cacheMu to be held for writing. The periodic sweep also checks
// file contents for entries with shorter explicit expirations, such as partial results.
func (a *aggregator) pruneCache(checkExpiry bool) {
	if a.cacheDir == "" {
		return
	}
	entries, err := os.ReadDir(a.cacheDir)
	if err != nil {
		return
	}
	now := time.Now()
	expiredBefore := now.Add(-a.cacheTTL)
	files := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		stem, ok := strings.CutSuffix(entry.Name(), ".json")
		if !entry.Type().IsRegular() || !ok || len(stem) != 64 || strings.Trim(stem, "0123456789abcdef") != "" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(a.cacheDir, info.Name())
		if !info.ModTime().After(expiredBefore) || info.Size() > aggregateCacheFileSize || (checkExpiry && cacheEntryExpired(path, now)) {
			_ = os.Remove(path)
			continue
		}
		files = append(files, info)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().After(files[j].ModTime()) })
	var size int64
	for index, file := range files {
		size += file.Size()
		if index >= aggregateCacheEntries || size > aggregateCacheBytes {
			_ = os.Remove(filepath.Join(a.cacheDir, file.Name()))
		}
	}
}

func cacheEntryExpired(path string, now time.Time) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 128))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	if token, err := decoder.Token(); err != nil || token != "expiresAt" {
		return false
	}
	var expiresAt time.Time
	return decoder.Decode(&expiresAt) == nil && !now.Before(expiresAt)
}
