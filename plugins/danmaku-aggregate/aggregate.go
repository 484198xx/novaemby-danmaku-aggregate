package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	aggregateTimeout       = 22 * time.Second
	mergeWorkers           = 4
	concurrentSourceReads  = 4
	aggregateCacheTTL      = 12 * time.Hour
	aggregateEmptyCacheTTL = 15 * time.Minute
	aggregateCacheEntries  = 256
	aggregateCacheBytes    = 64 << 20
	aggregateCacheFileSize = 4 << 20
	aggregateCommentLimit  = 20000
)

var errSourcesUnavailable = errors.New("all danmaku sources failed")

type aggregator struct {
	client   sourceClient
	cacheDir string
	upstream chan struct{}

	mu       sync.Mutex
	inflight map[string]*aggregateFlight
	cacheMu  sync.Mutex
}

type aggregateFlight struct {
	done     chan struct{}
	comments []comment
	err      error
}

type aggregateCacheEntry struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Comments  []comment `json:"comments"`
}

func newAggregator(dataDir string, client sourceClient) *aggregator {
	a := &aggregator{
		client: client, upstream: make(chan struct{}, concurrentSourceReads),
		inflight: make(map[string]*aggregateFlight),
	}
	if dataDir != "" {
		a.cacheDir = filepath.Join(dataDir, "aggregate-cache-v1")
	}
	return a
}

func (a *aggregator) resolve(ctx context.Context, sources []source, mode, fileName string) ([]comment, error) {
	return a.resolveSeed(ctx, sources, mode, fileName, -1, 0)
}

func (a *aggregator) resolveSeed(ctx context.Context, sources []source, mode, fileName string, seedSource int, seedID int64) ([]comment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		trace(ctx, "aggregate.no_sources", "未配置弹幕源")
		return []comment{}, nil
	}
	if seedSource < 0 || seedSource >= len(sources) || seedID <= 0 {
		seedSource, seedID = -1, 0
	}
	key := aggregateCacheKey(sources, mode, fileName, seedSource, seedID)
	lookupStarted := time.Now()
	if comments, found := a.readCache(key); found {
		trace(ctx, "aggregate.cache.hit", "读取弹幕缓存", "commentCount", len(comments),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
		return comments, nil
	}
	trace(ctx, "aggregate.cache.miss", "弹幕缓存未命中", "sourceCount", len(sources),
		"elapsedMs", time.Since(lookupStarted).Milliseconds())

	a.mu.Lock()
	flight := a.inflight[key]
	shared := flight != nil
	if flight == nil {
		flight = &aggregateFlight{done: make(chan struct{})}
		a.inflight[key] = flight
		// Multiple viewers can wait for the same upstream requests independently.
		go a.runFlight(context.WithoutCancel(ctx), flight, key, sources, mode, fileName, seedSource, seedID)
	}
	a.mu.Unlock()

	if shared {
		trace(ctx, "aggregate.shared.wait", "等待同一请求进行中的弹幕聚合", "sourceCount", len(sources))
	}
	select {
	case <-flight.done:
		return flight.comments, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *aggregator) runFlight(ctx context.Context, flight *aggregateFlight, key string, sources []source, mode, fileName string, seedSource int, seedID int64) {
	defer func() {
		a.mu.Lock()
		delete(a.inflight, key)
		close(flight.done)
		a.mu.Unlock()
	}()
	// A prior request may have populated the cache between the caller's read and lock.
	lookupStarted := time.Now()
	if comments, found := a.readCache(key); found {
		trace(ctx, "aggregate.cache.hit", "读取刚写入的弹幕缓存", "commentCount", len(comments),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
		flight.comments = comments
		return
	}
	ctx, cancel := context.WithTimeout(ctx, aggregateTimeout)
	defer cancel()
	comments, complete, err := a.fetch(ctx, sources, mode, fileName, seedSource, seedID)
	flight.comments, flight.err = comments, err
	if err == nil && complete {
		writeStarted := time.Now()
		outcome := a.writeCache(key, comments)
		trace(ctx, "aggregate.cache.write", "弹幕缓存写入结果", "outcome", outcome,
			"commentCount", len(comments), "elapsedMs", time.Since(writeStarted).Milliseconds())
	} else if err == nil {
		trace(ctx, "aggregate.cache.skipped", "有弹幕源未完成，本次结果不写缓存")
	}
}

type aggregateSourceResult struct {
	index    int
	comments []comment
	err      error
}

func (a *aggregator) fetch(ctx context.Context, sources []source, mode, fileName string, seedSource int, seedID int64) ([]comment, bool, error) {
	started := time.Now()
	order := make([]int, 0, len(sources))
	if seedSource >= 0 {
		order = append(order, seedSource)
	}
	for index := range sources {
		if index != seedSource {
			order = append(order, index)
		}
	}
	fetchOne := func(ctx context.Context, position, index int) aggregateSourceResult {
		// Upstream client errors contain fixed descriptions and numeric status codes.
		ordinal := index + 1
		queueStarted := time.Now()
		select {
		case a.upstream <- struct{}{}:
			defer func() { <-a.upstream }()
		case <-ctx.Done():
			trace(ctx, "aggregate.source.skipped", "等候上游请求名额时已结束",
				"sourceOrdinal", ordinal, "elapsedMs", time.Since(queueStarted).Milliseconds(), "error", ctx.Err().Error())
			return aggregateSourceResult{index: position, err: ctx.Err()}
		}
		id := seedID
		if index != seedSource {
			// Keep part of the source budget for reading comments after a successful match.
			remaining := remainingAggregateBudget(ctx)
			matchBudget := min(sourceHTTPTimeout, remaining-remaining/4)
			matchContext, cancelMatch := context.WithTimeout(ctx, matchBudget)
			trace(ctx, "aggregate.match.started", "开始匹配弹幕剧集", "sourceOrdinal", ordinal,
				"budgetMs", matchBudget.Milliseconds())
			matchStarted := time.Now()
			matchedID, found, err := a.client.match(matchContext, sources[index], fileName)
			cancelMatch()
			elapsed := time.Since(matchStarted).Milliseconds()
			if err != nil {
				trace(ctx, "aggregate.match.error", "匹配弹幕剧集失败", "sourceOrdinal", ordinal,
					"elapsedMs", elapsed, "error", err.Error())
				return aggregateSourceResult{index: position, err: err}
			}
			trace(ctx, "aggregate.match.result", "弹幕剧集匹配完成", "sourceOrdinal", ordinal,
				"matched", found, "elapsedMs", elapsed)
			if !found {
				return aggregateSourceResult{index: position}
			}
			id = matchedID
		} else {
			trace(ctx, "aggregate.match.skipped", "沿用已选弹幕剧集", "sourceOrdinal", ordinal,
				"reason", "selected_episode", "elapsedMs", 0)
		}
		trace(ctx, "aggregate.comments.started", "开始读取上游弹幕", "sourceOrdinal", ordinal,
			"budgetMs", min(sourceHTTPTimeout, remainingAggregateBudget(ctx)).Milliseconds())
		commentsStarted := time.Now()
		comments, err := a.client.comments(ctx, sources[index], id)
		elapsed := time.Since(commentsStarted).Milliseconds()
		if err != nil {
			trace(ctx, "aggregate.comments.error", "读取上游弹幕失败", "sourceOrdinal", ordinal,
				"elapsedMs", elapsed, "error", err.Error())
		} else {
			trace(ctx, "aggregate.comments.result", "上游弹幕读取完成", "sourceOrdinal", ordinal,
				"commentCount", len(comments), "elapsedMs", elapsed)
		}
		return aggregateSourceResult{index: position, comments: comments, err: err}
	}

	successes, completed := 0, 0
	finish := func(groups [][]comment, complete bool) ([]comment, bool, error) {
		if successes == 0 {
			trace(ctx, "aggregate.failed", "没有弹幕源成功响应", "mode", mode,
				"sourceCount", len(order), "failedSourceCount", completed,
				"unfinishedSourceCount", len(order)-completed, "elapsedMs", time.Since(started).Milliseconds())
			return nil, false, errSourcesUnavailable
		}
		comments, inputCount, uniqueCount := combineComments(groups)
		trace(ctx, "aggregate.completed", "弹幕聚合完成", "mode", mode, "sourceCount", len(order),
			"successfulSourceCount", successes, "failedSourceCount", completed-successes,
			"complete", complete, "inputCommentCount", inputCount, "deduplicatedCommentCount", uniqueCount,
			"commentCount", len(comments), "elapsedMs", time.Since(started).Milliseconds())
		return comments, complete, nil
	}
	if mode == "fallback" {
		trace(ctx, "aggregate.started", "按优先级查询弹幕源", "mode", mode, "sourceCount", len(order))
		for position, index := range order {
			if ctx.Err() != nil {
				break
			}
			// Share the remaining time so a slow source cannot exhaust later candidates' budget.
			budget := remainingAggregateBudget(ctx) / time.Duration(len(order)-position)
			trace(ctx, "aggregate.fallback.attempt", "尝试优先级队列中的弹幕源",
				"sourceOrdinal", index+1, "budgetMs", budget.Milliseconds())
			sourceContext, cancel := context.WithTimeout(ctx, budget)
			result := fetchOne(sourceContext, position, index)
			cancel()
			completed++
			if result.err != nil {
				continue
			}
			successes++
			if len(result.comments) > 0 {
				trace(ctx, "aggregate.fallback.selected", "采用已返回弹幕的来源", "sourceOrdinal", index+1,
					"skippedSourceCount", len(order)-position-1)
				return finish([][]comment{result.comments}, successes == position+1)
			}
		}
		return finish(nil, successes == len(order))
	}

	workerCount := min(mergeWorkers, len(order))
	trace(ctx, "aggregate.started", "并行查询并合并弹幕源", "mode", mode,
		"sourceCount", len(order), "workerCount", workerCount)
	results := make(chan aggregateSourceResult, len(order))
	jobs := make(chan int, len(order))
	for position := range order {
		jobs <- position
	}
	close(jobs)
	for range workerCount {
		go func() {
			for position := range jobs {
				if ctx.Err() != nil {
					return
				}
				// Leave time for queued sources even when the first workers stall.
				waves := 1 + (len(order)-position-1)/workerCount
				budget := remainingAggregateBudget(ctx) / time.Duration(waves)
				sourceContext, cancel := context.WithTimeout(ctx, budget)
				result := fetchOne(sourceContext, position, order[position])
				cancel()
				results <- result
			}
		}()
	}
	groups := make([][]comment, len(order))
collect:
	for range order {
		select {
		case result := <-results:
			completed++
			if result.err == nil {
				successes++
				groups[result.index] = result.comments
			}
		case <-ctx.Done():
			break collect
		}
	}
	return finish(groups, successes == len(order))
}

func remainingAggregateBudget(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return min(aggregateTimeout, time.Until(deadline))
	}
	return aggregateTimeout
}

func combineComments(groups [][]comment) ([]comment, int, int) {
	total := 0
	for _, group := range groups {
		total += len(group)
	}
	combined := make([]comment, 0, total)
	for _, group := range groups {
		combined = append(combined, group...)
	}
	sort.SliceStable(combined, func(i, j int) bool {
		return combined[i].Time < combined[j].Time
	})

	unique := combined[:0]
	recent := make(map[string]float64)
	for _, entry := range combined {
		text := strings.ToLower(strings.Join(strings.Fields(entry.Text), " "))
		if last, found := recent[text]; found && entry.Time-last <= 0.5 {
			continue
		}
		recent[text] = entry.Time
		unique = append(unique, entry)
	}
	if len(unique) > aggregateCommentLimit {
		limited := make([]comment, aggregateCommentLimit)
		for i := range limited {
			limited[i] = unique[i*(len(unique)-1)/(len(limited)-1)]
		}
		return limited, total, len(unique)
	}
	return unique, total, len(unique)
}

func aggregateCacheKey(sources []source, mode, fileName string, seedSource int, seedID int64) string {
	key, _ := json.Marshal(struct {
		Sources    []source
		Mode       string
		FileName   string
		SeedSource int
		SeedID     int64
	}{sources, mode, fileName, seedSource, seedID})
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

func (a *aggregator) readCache(key string) ([]comment, bool) {
	if a.cacheDir == "" {
		return nil, false
	}
	file, err := os.Open(filepath.Join(a.cacheDir, key+".json"))
	if err != nil {
		return nil, false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, aggregateCacheFileSize+1))
	if err != nil || len(data) > aggregateCacheFileSize {
		return nil, false
	}
	var entry aggregateCacheEntry
	if json.Unmarshal(data, &entry) != nil || !time.Now().Before(entry.ExpiresAt) || entry.Comments == nil || len(entry.Comments) > aggregateCommentLimit {
		return nil, false
	}
	return entry.Comments, true
}

func (a *aggregator) writeCache(key string, comments []comment) string {
	if a.cacheDir == "" {
		return "disabled"
	}
	ttl := aggregateCacheTTL
	if len(comments) == 0 {
		ttl = aggregateEmptyCacheTTL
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

	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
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
	a.pruneCache()
	return "stored"
}

func (a *aggregator) pruneCache() {
	entries, err := os.ReadDir(a.cacheDir)
	if err != nil {
		return
	}
	expiredBefore := time.Now().Add(-aggregateCacheTTL)
	files := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() || len(entry.Name()) != 64+len(".json") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(expiredBefore) || info.Size() > aggregateCacheFileSize {
			_ = os.Remove(filepath.Join(a.cacheDir, info.Name()))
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
