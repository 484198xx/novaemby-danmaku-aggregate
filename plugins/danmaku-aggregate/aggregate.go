package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	client    sourceClient
	cacheDir  string
	timings   sourceTimings
	history   matchHistory
	assistant atomic.Pointer[titleAssistant]

	mu           sync.Mutex
	inflight     map[string]*aggregateFlight
	cacheMu      sync.RWMutex
	cacheEnabled bool
	cacheTTL     time.Duration
}

type aggregateFlight struct {
	requestID    string
	diagnostics  *diagnosticLog
	waiters      int // protected by aggregator.mu
	cancel       context.CancelFunc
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
	return a.resolvePlan(ctx, sources, mode, singleMatch(fileName), seedSource, seedID)
}

func (a *aggregator) resolvePlan(ctx context.Context, sources []source, mode string, plan matchPlan, seedSource int, seedID int64) ([]comment, error) {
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
	if plan.native && seedSource < 0 {
		plan.assistant = a.assistant.Load()
	}
	key := aggregateCacheKey(sources, mode, plan, seedSource, seedID)
	lookupStarted := time.Now()
	comments, cacheStatus := a.readCache(key)
	switch cacheStatus {
	case cacheHit:
		trace(ctx, "aggregate.cache.hit", "读取弹幕缓存", "commentCount", len(comments),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
		plan.skipAI(ctx, "已命中弹幕缓存")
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
		flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &aggregateFlight{requestID: request.id, diagnostics: request.log, done: make(chan struct{}), cancel: cancel}
		if mode == "progressive" {
			flight.previewReady = make(chan struct{})
		}
		a.inflight[key] = flight
		// Multiple viewers can wait for the same upstream requests independently.
		go a.runFlight(flightCtx, flight, key, sources, mode, plan, seedSource, seedID)
	}
	flight.waiters++
	a.mu.Unlock()
	defer a.leaveFlight(key, flight)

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

func (a *aggregator) leaveFlight(key string, flight *aggregateFlight) {
	a.mu.Lock()
	defer a.mu.Unlock()
	flight.waiters--
	if flight.waiters == 0 && a.inflight[key] == flight && !a.cacheActive() {
		// A fresh playback must not join a canceled download. Other viewers
		// and cached progressive previews may still need their shared query.
		delete(a.inflight, key)
		flight.cancel()
	}
}

func (a *aggregator) runFlight(ctx context.Context, flight *aggregateFlight, key string, sources []source, mode string, plan matchPlan, seedSource int, seedID int64) {
	defer func() {
		flight.cancel()
		a.mu.Lock()
		if a.inflight[key] == flight {
			delete(a.inflight, key)
		}
		close(flight.done)
		a.mu.Unlock()
	}()
	// A prior request may have populated the cache between the caller's read and lock.
	lookupStarted := time.Now()
	comments, cacheStatus := a.readCache(key)
	if cacheStatus == cacheHit {
		trace(ctx, "aggregate.cache.hit", "读取刚写入的弹幕缓存", "commentCount", len(comments),
			"elapsedMs", time.Since(lookupStarted).Milliseconds())
		plan.skipAI(ctx, "已命中弹幕缓存")
		flight.comments = comments
		return
	}
	ctx, cancel := context.WithTimeout(ctx, aggregateTimeout)
	defer cancel()
	var publishPreview func([]comment)
	if flight.previewReady != nil && cacheStatus != cacheDisabled {
		publishPreview = func(comments []comment) {
			flight.preview = comments
			close(flight.previewReady)
		}
	}
	comments, complete, err := a.fetch(ctx, sources, mode, plan, seedSource, seedID, publishPreview)
	flight.comments, flight.err = comments, err
	if cacheStatus == cacheDisabled || err != nil {
		return
	}
	if len(comments) == 0 {
		trace(ctx, "aggregate.cache.skipped", "未取得弹幕，不缓存空结果，下次请求会重新查询")
		return
	}
	if complete || mode == "progressive" {
		writeStarted := time.Now()
		outcome := a.writeCache(key, comments, complete)
		if outcome != "disabled" {
			trace(ctx, "aggregate.cache.write", "弹幕缓存写入结果", "outcome", outcome,
				"commentCount", len(comments), "elapsedMs", time.Since(writeStarted).Milliseconds())
		} else {
			trace(ctx, "aggregate.cache.disabled", "弹幕缓存已关闭")
		}
	} else {
		trace(ctx, "aggregate.cache.skipped", "有弹幕源未完成，本次结果不写缓存")
	}
}

type aggregateSourceResult struct {
	index        int
	comments     []comment
	err          error
	matched      bool
	fromCatalog  bool
	missedTitles []string
	tiedTitles   bool
	rejected     bool
}

type aggregateBatch struct {
	groups               [][]comment
	completed, successes int
	complete             bool
	alias                aiLookup
}

func (a *aggregator) fetch(ctx context.Context, sources []source, mode string, plan matchPlan, seedSource int, seedID int64, publishPreview func([]comment)) ([]comment, bool, error) {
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
	// One writer per source. The second pass cannot start until every
	// first-pass worker has finished. Nothing is stored across playbacks.
	var excluded []rejectedIssues
	if plan.hasLocalIssue() && plan.assistant != nil {
		excluded = make([]rejectedIssues, len(sources))
		for i := range excluded {
			excluded[i] = make(rejectedIssues)
		}
	}
	batch := a.fetchSources(ctx, sources, order, excluded, mode, plan, seedSource, seedID, publishPreview)
	// Wait until all ordinary workers release their permits. Never send
	// another request to a failed source or renumber sources in the log.
	if plan.native && seedSource < 0 {
		if retry, ok := batch.alias.followUp(ctx, plan, batch.completed, len(order)); ok {
			indices := batch.alias.indices
			sort.Ints(indices)
			next := a.fetchSources(ctx, sources, indices, excluded, mode, retry, -1, 0, publishPreview)
			// The second pass replaces only the healthy misses. Keep initial
			// failures, total elapsed time, and progressive/cache semantics.
			batch.completed += next.completed - len(indices)
			batch.successes += next.successes - len(indices)
			batch.complete = batch.complete && next.complete
			batch.groups = next.groups
		}
	}
	if ctx.Err() == context.Canceled {
		trace(ctx, "aggregate.canceled", "所有等待者都已取消，停止上游查询", "elapsedMs", time.Since(started).Milliseconds())
		return nil, false, context.Canceled
	}
	if batch.successes == 0 {
		trace(ctx, "aggregate.failed", "没有弹幕源成功响应", "mode", mode,
			"sourceCount", len(order), "failedSourceCount", batch.completed,
			"unfinishedSourceCount", len(order)-batch.completed, "elapsedMs", time.Since(started).Milliseconds())
		return nil, false, errSourcesUnavailable
	}
	comments, inputCount, uniqueCount := combineComments(batch.groups)
	trace(ctx, "aggregate.completed", "弹幕聚合完成", "mode", mode, "sourceCount", len(order),
		"successfulSourceCount", batch.successes, "failedSourceCount", batch.completed-batch.successes,
		"complete", batch.complete, "inputCommentCount", inputCount, "deduplicatedCommentCount", uniqueCount,
		"commentCount", len(comments), "elapsedMs", time.Since(started).Milliseconds())
	return comments, batch.complete, nil
}

func (a *aggregator) fetchSources(ctx context.Context, sources []source, order []int, excluded []rejectedIssues, mode string, plan matchPlan, seedSource int, seedID int64, publishPreview func([]comment)) aggregateBatch {
	fetchOne := func(sourceCtx context.Context, position, index int) aggregateSourceResult {
		// Upstream client errors contain fixed descriptions and numeric status codes.
		ordinal := index + 1
		upstream := sources[index]
		queueStarted := time.Now()
		queueCtx := sourceCtx
		if !plan.verifyUntil.IsZero() {
			var cancel context.CancelFunc
			queueCtx, cancel = context.WithDeadline(sourceCtx, plan.verifyUntil)
			defer cancel()
		}
		release, err := a.client.limiter.acquire(queueCtx, upstream.URL)
		if err != nil {
			if sourceCtx.Err() == context.Canceled {
				return aggregateSourceResult{index: position, err: context.Canceled}
			}
			trace(sourceCtx, "aggregate.source.skipped", "等候上游请求名额时已结束",
				"sourceOrdinal", ordinal, "elapsedMs", time.Since(queueStarted).Milliseconds(), "error", err.Error(),
				"failure", sourceFailure(err))
			return aggregateSourceResult{index: position, err: err}
		}
		defer release()
		queueMs := time.Since(queueStarted).Milliseconds()
		// This copy is used only for the source whose permit is held here.
		client := a.client
		client.limiter = nil
		id := seedID
		var chosen matchName
		if index != seedSource {
			// Keep part of the source budget for reading comments after a successful match.
			remaining := remainingAggregateBudget(sourceCtx)
			matchBudget := min(sourceHTTPTimeout, remaining-remaining/4)
			if mode == "fallback" {
				estimate, _ := a.timings.budget(upstream.URL)
				matchBudget = max(matchBudget, min(estimate, remaining-remaining/8))
			}
			if !plan.verifyUntil.IsZero() {
				matchBudget = min(matchBudget, max(time.Duration(0), time.Until(plan.verifyUntil)))
			}
			matchContext, cancelMatch := context.WithTimeout(sourceCtx, matchBudget)
			trace(sourceCtx, "aggregate.match.started", "开始匹配弹幕剧集", "sourceOrdinal", ordinal,
				"budgetMs", matchBudget.Milliseconds(), "queueMs", queueMs)
			matchStarted := time.Now()
			ordered, preferred, skipped := a.history.order(upstream.URL, plan)
			if excluded != nil {
				ordered.rejectedIssues = excluded[index]
			}
			match, err := client.identifyPlan(matchContext, upstream, ordered)
			cancelMatch()
			if sourceCtx.Err() == context.Canceled {
				return aggregateSourceResult{index: position, err: context.Canceled}
			}
			a.history.observeSearch(upstream.URL, match.searchStatus)
			usedPreferred := preferred && match.attempts == 1 && methodKey(match.name) == methodKey(ordered.Names[0])
			if preferred && (!usedPreferred || err == nil && match.episode.ID == 0) {
				a.history.record(upstream.URL, plan, ordered.Names[0], false)
			}
			matchElapsed := time.Since(matchStarted)
			a.timings.observe(upstream.URL, false, matchElapsed, err)
			elapsed := matchElapsed.Milliseconds()
			if err != nil {
				trace(sourceCtx, "aggregate.match.error", "匹配弹幕失败", "sourceOrdinal", ordinal,
					"elapsedMs", elapsed, "error", err.Error(), "attempts", match.attempts, "matchMethod", match.name.Via,
					"matchCalls", match.calls, "failure", sourceFailure(err))
				return aggregateSourceResult{index: position, err: err}
			}
			id = match.episode.ID
			chosen = match.name
			alias := ""
			if id != 0 && match.name.Title != plan.Names[0].Title {
				alias = match.name.Title
			}
			if skipped && id == 0 && match.reason == "" {
				match.reason = "已跳过近期不可用的分集搜索"
			}
			trace(sourceCtx, "aggregate.match.result", "弹幕匹配完成", "sourceOrdinal", ordinal,
				"matched", id > 0, "elapsedMs", elapsed, "attempts", match.attempts,
				"matchMethod", match.name.Via, "matchedTitle", alias, "reason", match.reason,
				"preferredMatch", usedPreferred && id > 0, "matchCalls", match.calls)
			if id == 0 {
				if plan.hasLocalIssue() && !match.issueMissing {
					// Distinguish a catalog conflict from an unsupported search.
					return aggregateSourceResult{index: position, rejected: match.rejected && match.searchStatus == http.StatusOK}
				}
				if !match.rejected && !skipped && (match.searchStatus == 0 || match.searchStatus == http.StatusOK) {
					return aggregateSourceResult{index: position, missedTitles: match.triedTitles, tiedTitles: match.tiedTitles}
				}
				return aggregateSourceResult{index: position, rejected: match.rejected}
			}
		} else {
			trace(sourceCtx, "aggregate.match.skipped", "沿用已选弹幕剧集", "sourceOrdinal", ordinal,
				"reason", "selected_episode", "elapsedMs", 0, "queueMs", queueMs)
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
		read := client.commentRead(readCtx, len(order) == 1)
		trace(readCtx, "aggregate.comments.started", "开始读取上游弹幕", "sourceOrdinal", ordinal,
			"operation", "GET /api/v2/comment/{id}?format=json",
			"budgetMs", read.budget.Milliseconds())
		commentsStarted := time.Now()
		comments, err := client.readComments(readCtx, upstream, id, ordinal, read)
		if readCtx.Err() == context.Canceled {
			return aggregateSourceResult{index: position, err: context.Canceled}
		}
		readElapsed := time.Since(commentsStarted)
		a.timings.observe(upstream.URL, true, readElapsed, err)
		elapsed := readElapsed.Milliseconds()
		if err != nil {
			read.trace(readCtx, "aggregate.comments.error", "读取上游弹幕失败", "sourceOrdinal", ordinal,
				"elapsedMs", elapsed, "error", err.Error(), "failure", sourceFailure(err))
		} else {
			if index != seedSource {
				a.history.record(upstream.URL, plan, chosen, len(comments) > 0)
			}
			read.trace(readCtx, "aggregate.comments.result", "上游弹幕读取完成", "sourceOrdinal", ordinal,
				"commentCount", len(comments), "elapsedMs", elapsed)
		}
		return aggregateSourceResult{index: position, matched: true, fromCatalog: chosen.catalog, comments: comments, err: err}
	}

	var batch aggregateBatch
	record := func(r aggregateSourceResult) {
		batch.completed++
		if r.err == nil {
			batch.successes++
		}
		if plan.assistant != nil {
			batch.alias.record(order[r.index], r)
		}
	}
	finish := func(groups [][]comment, complete bool) aggregateBatch {
		batch.groups, batch.complete = groups, complete
		return batch
	}
	if len(order) == 1 {
		// No racing workers or preview for a single source. Record a queue
		// deadline before summarizing the request, even at the overall limit.
		trace(ctx, "aggregate.started", "查询单个弹幕源", "mode", mode, "sourceCount", 1)
		result := fetchOne(ctx, 0, order[0])
		record(result)
		return finish([][]comment{result.comments}, result.err == nil)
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
			record(result)
			if result.err != nil {
				continue
			}
			if len(result.comments) > 0 {
				trace(ctx, "aggregate.fallback.selected", "采用已返回弹幕的来源", "sourceOrdinal", index+1,
					"skippedSourceCount", len(order)-position-1)
				return finish([][]comment{result.comments}, batch.successes == position+1)
			}
		}
		return finish(nil, batch.successes == len(order))
	}

	trace(ctx, "aggregate.started", "并行查询并合并弹幕源", "mode", mode,
		"sourceCount", len(order), "workerCount", len(order))
	results := make(chan aggregateSourceResult, len(order))
	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	for position, index := range order {
		go func() {
			results <- fetchOne(workerCtx, position, index)
		}()
	}
	groups := make([][]comment, len(order))
	var previewTimer *time.Timer
	var previewDeadline <-chan time.Time
collect:
	for batch.completed < len(order) {
		select {
		case result := <-results:
			record(result)
			if result.err == nil {
				groups[result.index] = result.comments
				if mode == "progressive" && previewTimer == nil && len(result.comments) > 0 {
					previewTimer = time.NewTimer(progressiveWindow)
					defer previewTimer.Stop()
					previewDeadline = previewTimer.C
				}
			}
		case <-previewDeadline:
			// Without a cache, late comments have no consumer. Finish the
			// flight so a replay cannot reuse this preview while sources stall.
			if publishPreview == nil || !a.cacheActive() {
				stopWorkers()
				trace(ctx, "aggregate.progressive.stopped", "快速聚合已结束，弹幕缓存已关闭，停止等待其余来源",
					"stoppedSourceCount", len(order)-batch.completed, "sourceCount", len(sources))
				return finish(groups, false)
			}
			comments, _, _ := combineComments(groups)
			publishPreview(comments)
			previewDeadline = nil
		case <-ctx.Done():
			break collect
		}
	}
	return finish(groups, batch.successes == len(order))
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

func aggregateCacheKey(sources []source, mode string, plan matchPlan, seedSource int, seedID int64) string {
	if plan.assistant != nil {
		// Keep existing non-AI keys byte-for-byte compatible. An opt-in
		// result cannot be replayed after disabling AI or changing models.
		mode += "\x00title-ai\x00" + plan.assistant.endpoint + "\x00" + plan.assistant.model
	}
	key, _ := json.Marshal(struct {
		Sources    []source
		Mode       string
		Plan       matchPlan
		SeedSource int
		SeedID     int64
	}{sources, mode, plan, seedSource, seedID})
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}
