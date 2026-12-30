package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAggregateMergesAndRestoresCompleteCache(t *testing.T) {
	mux := http.NewServeMux()
	var matches atomic.Int32
	for _, base := range []string{"/first", "/second"} {
		mux.HandleFunc("POST "+base+"/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
			matches.Add(1)
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
		})
	}
	mux.HandleFunc("GET /first/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"12,1,16777215","m":"Ending"},{"p":"4,1,16777215","m":"Hello  world"}]}`)
	})
	mux.HandleFunc("GET /second/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<i><d p="4.4,1,25,16777215">hello world</d><d p="2,1,25,16777215">Opening</d></i>`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	sources := []source{
		{Name: "private-source-label", URL: server.URL + "/first?token=private-query-token"},
		{Name: "second", URL: server.URL + "/second"},
	}
	client := sourceClient{client: server.Client()}
	dir := t.TempDir()
	var diagnostic diagnosticLog
	ctx := diagnostic.start(t.Context())

	want := []comment{
		{Time: 2, Mode: 1, Color: 16777215, Text: "Opening"},
		{Time: 4, Mode: 1, Color: 16777215, Text: "Hello  world"},
		{Time: 12, Mode: 1, Color: 16777215, Text: "Ending"},
	}
	for range 2 {
		got, err := newAggregator(dir, client).resolve(ctx, sources, "merge", "节目 S01E02")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("resolve = %+v, %v, want %+v", got, err, want)
		}
	}
	if got := matches.Load(); got != 2 {
		t.Fatalf("match requests = %d, want 2 even after restart", got)
	}
	events := make(map[string]int)
	ordinals := make(map[any]int)
	rows := diagnostic.snapshot()
	for _, row := range rows {
		events[row.Event]++
		switch row.Event {
		case "aggregate.match.started":
			ordinals[row.Fields["sourceOrdinal"]]++
		case "aggregate.completed":
			if row.Fields["inputCommentCount"] != 4 || row.Fields["deduplicatedCommentCount"] != 3 {
				t.Errorf("incorrect aggregation diagnostics: %+v", row.Fields)
			}
		}
	}
	if ordinals[1] != 1 || ordinals[2] != 1 {
		t.Errorf("source ordinals = %+v, want one log for each source in configured order", ordinals)
	}
	for _, event := range []string{"aggregate.cache.miss", "aggregate.cache.hit", "aggregate.cache.write", "aggregate.completed"} {
		if events[event] != 1 {
			t.Errorf("event %q appeared %d times, want once", event, events[event])
		}
	}
	serialized, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{server.URL, "private-source-label", "private-query-token", "Hello  world", "节目 S01E02"} {
		if strings.Contains(string(serialized), private) {
			t.Errorf("aggregation log contains private value %q", private)
		}
	}
}

func TestAggregateUsesExplicitSeedAndRetriesPartialResults(t *testing.T) {
	mux := http.NewServeMux()
	var matches atomic.Int32
	var offline atomic.Bool
	offline.Store(true)
	mux.HandleFunc("POST /first/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		matches.Add(1)
		if offline.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
	})
	mux.HandleFunc("GET /first/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"12,1,16777215","m":"From the first source"}]}`)
	})
	mux.HandleFunc("GET /second/api/v2/comment/20", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"4,1,16777215","m":"From the selected source"}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	sources := []source{{Name: "first", URL: server.URL + "/first"}, {Name: "second", URL: server.URL + "/second"}}
	agg := newAggregator(t.TempDir(), sourceClient{client: server.Client()})

	got, err := agg.resolveSeed(t.Context(), sources, "merge", "节目 S01E02", 1, 20)
	if err != nil || len(got) != 1 || got[0].Text != "From the selected source" {
		t.Fatalf("partial merge = %+v, %v", got, err)
	}
	offline.Store(false)
	got, err = agg.resolveSeed(t.Context(), sources, "merge", "节目 S01E02", 1, 20)
	if err != nil || len(got) != 2 || got[1].Text != "From the first source" {
		t.Fatalf("merge after recovery = %+v, %v", got, err)
	}
	var diagnostic diagnosticLog
	got, err = agg.resolveSeed(diagnostic.start(t.Context()), sources, "fallback", "节目 S01E02", 1, 20)
	if err != nil || len(got) != 1 || got[0].Text != "From the selected source" || matches.Load() != 2 {
		t.Fatalf("fallback = %+v, %v, first source requests = %d", got, err, matches.Load())
	}
	var seedSkipped, fallbackSelected bool
	for _, row := range diagnostic.snapshot() {
		switch row.Event {
		case "aggregate.match.skipped":
			seedSkipped = row.Fields["sourceOrdinal"] == 2
		case "aggregate.fallback.selected":
			fallbackSelected = row.Fields["sourceOrdinal"] == 2 && row.Fields["skippedSourceCount"] == 1
		}
	}
	if !seedSkipped || !fallbackSelected {
		t.Errorf("missing seed or fallback diagnostics: %+v", diagnostic.snapshot())
	}
}

func TestAggregateDistinguishesAnEmptyMatchFromOutage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/empty/api/v2/match" {
			fmt.Fprint(w, `{"isMatched":false,"matches":[]}`)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "private-upstream-response")
	}))
	defer server.Close()
	empty := source{Name: "empty", URL: server.URL + "/empty"}
	broken := source{Name: "broken", URL: server.URL + "/broken"}
	agg := newAggregator(t.TempDir(), sourceClient{client: server.Client()})
	var diagnostic diagnosticLog
	diagnosticCtx := diagnostic.start(t.Context())

	got, err := agg.resolve(t.Context(), []source{broken, empty}, "fallback", "节目 S01E02")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty resolve = %+v, %v", got, err)
	}
	got, err = agg.resolve(diagnosticCtx, []source{broken}, "fallback", "节目 S01E02")
	if got != nil || !errors.Is(err, errSourcesUnavailable) {
		t.Fatalf("all sources failed = %+v, %v", got, err)
	}
	var matchFailure, aggregateFailure bool
	rows := diagnostic.snapshot()
	for _, row := range rows {
		switch row.Event {
		case "aggregate.match.error":
			matchFailure = row.Fields["error"] == "上游弹幕接口返回 HTTP 502"
		case "aggregate.failed":
			aggregateFailure = row.Fields["failedSourceCount"] == 1
		}
	}
	if !matchFailure || !aggregateFailure {
		t.Errorf("missing matching or aggregate failure diagnostics: %+v", rows)
	}
	serialized, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "private-upstream-response") {
		t.Error("failure diagnostics contain the raw upstream response")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := agg.resolve(ctx, []source{empty}, "fallback", "节目 S01E02"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled resolve = %v", err)
	}
}

func TestAggregateSharedWaitReferencesOriginalRequest(t *testing.T) {
	var matchingCalls, readingCalls atomic.Int32
	reading := make(chan struct{})
	allowResponse := make(chan struct{})
	releaseResponse := sync.OnceFunc(func() { close(allowResponse) })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		matchingCalls.Add(1)
		fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
	})
	mux.HandleFunc("GET /api/v2/comment/10", func(w http.ResponseWriter, r *http.Request) {
		if readingCalls.Add(1) == 1 {
			close(reading)
		}
		select {
		case <-allowResponse:
			w.WriteHeader(http.StatusBadGateway)
		case <-r.Context().Done():
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer releaseResponse()

	agg := newAggregator(t.TempDir(), sourceClient{client: server.Client()})
	sources := []source{{URL: server.URL}}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var log, otherLog diagnosticLog
	owner := log.start(ctx, "userId", "viewer-a")
	waiter := log.start(ctx, "userId", "viewer-b")
	unrelatedWaiter := otherLog.start(ctx, "userId", "viewer-c")
	results := make(chan error, 3)
	resolve := func(requestContext context.Context) {
		_, err := agg.resolve(requestContext, sources, "merge", "节目 S01E02")
		results <- err
	}
	go resolve(owner)
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("original request did not start reading the upstream source")
	}
	go resolve(waiter)
	go resolve(unrelatedWaiter)

	waitEvent := func(log *diagnosticLog) diagnosticEntry {
		t.Helper()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			for _, row := range log.snapshot() {
				if row.Event == "aggregate.shared.wait" {
					return row
				}
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatal("waiter did not join the existing request")
			}
		}
	}
	wait := waitEvent(&log)
	if wait.RequestID != "2" || wait.Fields["userId"] != "viewer-b" || wait.Fields["sharedRequestId"] != "1" {
		t.Fatalf("shared wait did not reference the original request: %+v", wait)
	}
	if wait := waitEvent(&otherLog); wait.Fields["userId"] != "viewer-c" || wait.Fields["sharedRequestId"] != "" {
		t.Fatalf("wait in another diagnostic log exposes a cross-log reference: %+v", wait)
	}
	releaseResponse()

	for range 3 {
		if err := <-results; !errors.Is(err, errSourcesUnavailable) {
			t.Fatalf("resolve error = %v, want shared upstream failure", err)
		}
	}
	if matchingCalls.Load() != 1 || readingCalls.Load() != 1 {
		t.Fatalf("matching calls = %d, reading calls = %d, want one of each", matchingCalls.Load(), readingCalls.Load())
	}
	for _, row := range log.snapshot() {
		if row.Event == "aggregate.comments.error" && row.RequestID == "1" && row.Fields["userId"] == "viewer-a" {
			return
		}
	}
	t.Fatal("original request does not contain the upstream reading failure")
}

func TestFallbackReservesTimeForLaterSources(t *testing.T) {
	mux := http.NewServeMux()
	var unusedRequests atomic.Int32
	mux.HandleFunc("POST /slow/api/v2/match", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	mux.HandleFunc("POST /healthy/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
	})
	mux.HandleFunc("GET /healthy/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"12,1,16777215","m":"Healthy source"}]}`)
	})
	mux.HandleFunc("POST /unused/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		unusedRequests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	sources := []source{
		{Name: "slow", URL: server.URL + "/slow"},
		{Name: "healthy", URL: server.URL + "/healthy"},
		{Name: "unused", URL: server.URL + "/unused"},
	}
	agg := newAggregator("", sourceClient{client: server.Client()})
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()

	got, complete, err := agg.fetch(ctx, sources, "fallback", singleMatch("节目 S01E02"), -1, 0, nil)
	if err != nil || complete || len(got) != 1 || got[0].Text != "Healthy source" || unusedRequests.Load() != 0 {
		t.Fatalf("fallback = %+v, complete = %v, error = %v, unused source calls = %d", got, complete, err, unusedRequests.Load())
	}
}

func TestSingleSourceAllowsSlowMatchAndReservesCommentTime(t *testing.T) {
	for _, mode := range []string{"merge", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			transport := &aggregateBudgetTransport{}
			client := sourceClient{client: &http.Client{Transport: transport}}
			agg := newAggregator("", client)
			got, err := agg.resolve(t.Context(), []source{{URL: "https://source.example"}}, mode, "节目 S01E02")
			if err != nil || len(got) != 1 {
				t.Fatalf("resolve = %+v, %v", got, err)
			}
			if transport.matchBudget < 11*time.Second || transport.matchBudget > 12*time.Second {
				t.Errorf("the matching phase got %v, want roughly 12 seconds", transport.matchBudget)
			}
			if reserved := transport.commentDeadline.Sub(transport.matchDeadline); reserved < 9*time.Second {
				t.Errorf("the comment phase would have %v after a slow match, want at least 9 seconds", reserved)
			}
		})
	}
}

type aggregateBudgetTransport struct {
	matchBudget                    time.Duration
	matchDeadline, commentDeadline time.Time
}

func (transport *aggregateBudgetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, _ := r.Context().Deadline()
	var body string
	switch r.URL.Path {
	case "/api/v2/match":
		transport.matchDeadline = deadline
		transport.matchBudget = time.Until(deadline)
		body = `{"isMatched":true,"matches":[{"episodeId":10}]}`
	case "/api/v2/comment/10":
		transport.commentDeadline = deadline
		body = `{"comments":[{"p":"12,1,16777215","m":"Healthy source"}]}`
	default:
		return nil, errors.New("unexpected upstream endpoint")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMergeStartsOtherSourcesWhileFourSourcesWaitForPermits(t *testing.T) {
	mux := http.NewServeMux()
	heldResponses := make(chan struct{}, 4)
	allowBody := make(chan struct{})
	releaseBodies := sync.OnceFunc(func() { close(allowBody) })
	mux.HandleFunc("GET /busy/{source}/api/v2/hold", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		heldResponses <- struct{}{}
		select {
		case <-allowBody:
			fmt.Fprint(w, "{}")
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /busy/{source}/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-allowBody:
		default:
			t.Error("match reached a busy source before its HTTP body was released")
		}
		fmt.Fprint(w, `{"isMatched":false,"matches":[]}`)
	})
	mux.HandleFunc("POST /healthy/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
	})
	healthyRead := make(chan struct{}, 1)
	mux.HandleFunc("GET /healthy/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"12,1,16777215","m":"Independent source"}]}`)
		healthyRead <- struct{}{}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer releaseBodies()
	var sources []source
	for i := range 4 {
		sources = append(sources, source{URL: fmt.Sprintf("%s/busy/%d", server.URL, i), Concurrency: 1})
	}
	sources = append(sources, source{URL: server.URL + "/healthy"})
	client := sourceClient{client: server.Client(), limiter: newSourceLimiter(sources)}
	agg := newAggregator("", client)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	directErrors := make(chan error, 4)
	for _, upstream := range sources[:4] {
		go func() {
			_, err := client.fetch(ctx, upstream, "/hold", nil, nil, maxUpstreamMetadata)
			directErrors <- err
		}()
	}
	for range 4 {
		select {
		case <-heldResponses:
		case <-ctx.Done():
			t.Fatal("direct requests did not reach the busy sources")
		}
	}

	merged := make(chan error, 1)
	go func() {
		got, complete, err := agg.fetch(ctx, sources, "merge", singleMatch("节目 S01E02"), -1, 0, nil)
		if err != nil || !complete || len(got) != 1 || got[0].Text != "Independent source" {
			merged <- fmt.Errorf("merge = %+v, complete = %v, error = %v", got, complete, err)
			return
		}
		merged <- nil
	}()
	select {
	case <-healthyRead:
		releaseBodies()
	case <-ctx.Done():
		t.Fatal("a healthy source waited behind the busy sources")
	}
	for range 4 {
		if err := <-directErrors; err != nil {
			t.Fatalf("direct request: %v", err)
		}
	}
	if err := <-merged; err != nil {
		t.Fatal(err)
	}
}
