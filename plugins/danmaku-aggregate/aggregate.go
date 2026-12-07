package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	aggregateTimeout      = 22 * time.Second
	aggregateCommentLimit = 20000
	fallbackUnknownPhase  = 1500 * time.Millisecond
	progressiveWindow     = time.Second
)

var errSourcesUnavailable = errors.New("all danmaku sources failed")

type aggregator struct {
	client   sourceClient
	cacheDir string
	timings  sourceTimings

	mu           sync.Mutex
	inflight     map[string]*aggregateFlight
	cacheMu      sync.RWMutex
	cacheEnabled bool
	cacheTTL     time.Duration
}

type aggregateFlight struct {
	requestID    string
	diagnostics  *diagnosticLog
	previewReady chan struct{}
	preview      []comment
	done         chan struct{}
	comments     []comment
	err          error
}

func newAggregator(dataDir string, client sourceClient) *aggregator {
	return newAggregatorWithCachePolicy(dataDir, client, true, aggregateCacheTTL)
}

func newAggregatorWithCachePolicy(dataDir string, client sourceClient, enabled bool, ttl time.Duration) *aggregator {
	a := &aggregator{
		client:       client,
		inflight:     make(map[string]*aggregateFlight),
		cacheEnabled: enabled,
		cacheTTL:     ttl,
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
	comments, cacheStatus := a.readCache(key)
	switch cacheStatus {
	case cacheHit:
		trace(ctx, "aggregate.cache.hit", "读取弹幕缓存", "commentCount", len(comments),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
		return comments, nil
	case cacheDisabled:
		trace(ctx, "aggregate.cache.disabled", "弹幕缓存已关闭")
	case cacheMiss:
		trace(ctx, "aggregate.cache.miss", "弹幕缓存未命中", "sourceCount", len(sources),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
	}

	request, _ := ctx.Value(diagnosticContextKey{}).(diagnosticRequest)
	a.mu.Lock()
	flight := a.inflight[key]
	shared := flight != nil
	if flight == nil {
		flight = &aggregateFlight{requestID: request.id, diagnostics: request.log, done: make(chan struct{})}
		if mode == "progressive" {
			flight.previewReady = make(chan struct{})
		}
		a.inflight[key] = flight
		// Multiple viewers can wait for the same upstream requests independently.
		go a.runFlight(context.WithoutCancel(ctx), flight, key, sources, mode, fileName, seedSource, seedID)
	}
	a.mu.Unlock()

	if shared {
		sharedRequestID := ""
		if request.log == flight.diagnostics {
			sharedRequestID = flight.requestID
		}
		trace(ctx, "aggregate.shared.wait", "等待同一请求进行中的弹幕聚合",
			"sourceCount", len(sources), "sharedRequestId", sharedRequestID)
	}
	select {
	case <-flight.done:
		return flight.comments, flight.err
	case <-flight.previewReady:
		// Prefer the final result if background aggregation has already finished.
		select {
		case <-flight.done:
			return flight.comments, flight.err
		default:
			trace(ctx, "aggregate.preview", "已返回首批弹幕，继续后台聚合", "commentCount", len(flight.preview))
			return flight.preview, nil
		}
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
	comments, cacheStatus := a.readCache(key)
	if cacheStatus == cacheHit {
		trace(ctx, "aggregate.cache.hit", "读取刚写入的弹幕缓存", "commentCount", len(comments),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
		flight.comments = comments
		return
	}
	ctx, cancel := context.WithTimeout(ctx, aggregateTimeout)
	defer cancel()
	var publishPreview func([]comment)
	if flight.previewReady != nil {
		publishPreview = func(comments []comment) {
			flight.preview = comments
			close(flight.previewReady)
		}
	}
	comments, complete, err := a.fetch(ctx, sources, mode, fileName, seedSource, seedID, publishPreview)
	flight.comments, flight.err = comments, err
	if err == nil && (complete || mode == "progressive" && len(comments) > 0) {
		writeStarted := time.Now()
		outcome := a.writeCache(key, comments, complete)
		if outcome != "disabled" {
			trace(ctx, "aggregate.cache.write", "弹幕缓存写入结果", "outcome", outcome,
				"commentCount", len(comments), "elapsedMs", time.Since(writeStarted).Milliseconds())
		} else if cacheStatus != cacheDisabled {
			trace(ctx, "aggregate.cache.disabled", "弹幕缓存已关闭")
		}
	} else if err == nil && cacheStatus != cacheDisabled {
		trace(ctx, "aggregate.cache.skipped", "有弹幕源未完成，本次结果不写缓存")
	}
}

type aggregateSourceResult struct {
	index    int
	comments []comment
	err      error
}

func (a *aggregator) fetch(ctx context.Context, sources []source, mode, fileName string, seedSource int, seedID int64, publishPreview func([]comment)) ([]comment, bool, error) {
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
	fetchOne := func(sourceCtx context.Context, position, index int) aggregateSourceResult {
		// Upstream client errors contain fixed descriptions and numeric status codes.
		ordinal := index + 1
		upstream := sources[index]
		queueStarted := time.Now()
		release, err := a.client.limiter.acquire(sourceCtx, upstream.URL)
		if err != nil {
			trace(sourceCtx, "aggregate.source.skipped", "等候上游请求名额时已结束",
				"sourceOrdinal", ordinal, "elapsedMs", time.Since(queueStarted).Milliseconds(), "error", err.Error())
			return aggregateSourceResult{index: position, err: err}
		}
		defer release()
		// This copy is used only for the source whose permit is held here.
		client := a.client
		client.limiter = nil
		id := seedID
		if index != seedSource {
			// Keep part of the source budget for reading comments after a successful match.
			remaining := remainingAggregateBudget(sourceCtx)
			matchBudget := min(sourceHTTPTimeout, remaining-remaining/4)
			if mode == "fallback" {
				estimate, _ := a.timings.budget(upstream.URL)
				matchBudget = max(matchBudget, min(estimate, remaining-remaining/8))
			}
			matchContext, cancelMatch := context.WithTimeout(sourceCtx, matchBudget)
			trace(sourceCtx, "aggregate.match.started", "开始匹配弹幕剧集", "sourceOrdinal", ordinal,
				"budgetMs", matchBudget.Milliseconds())
			matchStarted := time.Now()
			matchedID, found, err := client.match(matchContext, upstream, fileName)
			cancelMatch()
			matchElapsed := time.Since(matchStarted)
			a.timings.observe(upstream.URL, false, matchElapsed, err)
			elapsed := matchElapsed.Milliseconds()
			if err != nil {
				trace(sourceCtx, "aggregate.match.error", "匹配弹幕剧集失败", "sourceOrdinal", ordinal,
					"elapsedMs", elapsed, "error", err.Error())
				return aggregateSourceResult{index: position, err: err}
			}
			trace(sourceCtx, "aggregate.match.result", "弹幕剧集匹配完成", "sourceOrdinal", ordinal,
				"matched", found, "elapsedMs", elapsed)
			if !found {
				return aggregateSourceResult{index: position}
			}
			id = matchedID
		} else {
			trace(sourceCtx, "aggregate.match.skipped", "沿用已选弹幕剧集", "sourceOrdinal", ordinal,
				"reason", "selected_episode", "elapsedMs", 0)
		}
		readCtx := sourceCtx
		if mode == "fallback" && index != seedSource && position+1 < len(order) {
			// Allocate the read from the remaining request budget after matching.
			remaining := remainingAggregateBudget(ctx)
			reserve := a.fallbackReserve(sources, order[position+1:], remaining)
			budget := min(sourceHTTPTimeout, remaining-reserve)
			if budget > remainingAggregateBudget(sourceCtx) {
				var cancelRead context.CancelFunc
				readCtx, cancelRead = context.WithTimeout(ctx, budget)
				defer cancelRead()
			}
		}
		trace(readCtx, "aggregate.comments.started", "开始读取上游弹幕", "sourceOrdinal", ordinal,
			"budgetMs", min(sourceHTTPTimeout, remainingAggregateBudget(readCtx)).Milliseconds())
		commentsStarted := time.Now()
		comments, err := client.comments(readCtx, upstream, id, ordinal)
		readElapsed := time.Since(commentsStarted)
		a.timings.observe(upstream.URL, true, readElapsed, err)
		elapsed := readElapsed.Milliseconds()
		if err != nil {
			trace(readCtx, "aggregate.comments.error", "读取上游弹幕失败", "sourceOrdinal", ordinal,
				"elapsedMs", elapsed, "error", err.Error())
		} else {
			trace(readCtx, "aggregate.comments.result", "上游弹幕读取完成", "sourceOrdinal", ordinal,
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
			remaining := remainingAggregateBudget(ctx)
			budget := remaining / time.Duration(len(order)-position)
			if index != seedSource && position+1 < len(order) {
				match, read := a.timings.budget(sources[index].URL)
				reserve := a.fallbackReserve(sources, order[position+1:], remaining)
				budget = max(budget, min(match+read, remaining-reserve))
			}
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

	trace(ctx, "aggregate.started", "并行查询并合并弹幕源", "mode", mode,
		"sourceCount", len(order), "workerCount", len(order))
	results := make(chan aggregateSourceResult, len(order))
	for position, index := range order {
		go func() {
			results <- fetchOne(ctx, position, index)
		}()
	}
	groups := make([][]comment, len(order))
	var previewTimer *time.Timer
	var previewDeadline <-chan time.Time
collect:
	for completed < len(order) {
		select {
		case result := <-results:
			completed++
			if result.err == nil {
				successes++
				groups[result.index] = result.comments
				if publishPreview != nil && previewTimer == nil && len(result.comments) > 0 {
					previewTimer = time.NewTimer(progressiveWindow)
					defer previewTimer.Stop()
					previewDeadline = previewTimer.C
				}
			}
		case <-previewDeadline:
			comments, _, _ := combineComments(groups)
			publishPreview(comments)
			previewDeadline = nil
		case <-ctx.Done():
			break collect
		}
	}
	return finish(groups, successes == len(order))
}

func (a *aggregator) fallbackReserve(sources []source, order []int, remaining time.Duration) time.Duration {
	var reserve time.Duration
	for _, index := range order {
		match, read := a.timings.budget(sources[index].URL)
		if match == 0 {
			match = fallbackUnknownPhase
		}
		if read == 0 {
			read = fallbackUnknownPhase
		}
		reserve += match + read
	}
	return min(remaining/2, reserve)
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
