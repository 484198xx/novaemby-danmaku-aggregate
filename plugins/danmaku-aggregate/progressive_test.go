package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProgressiveReturnsEarlyAndCachesLateComments(t *testing.T) {
	const fileName = "节目 S01E02"
	slowStarted := make(chan struct{})
	allowSlowResponse := make(chan struct{})
	signalSlowStarted := sync.OnceFunc(func() { close(slowStarted) })
	releaseSlowResponse := sync.OnceFunc(func() { close(allowSlowResponse) })
	var matchingCalls atomic.Int32

	mux := http.NewServeMux()
	for _, prefix := range []string{"/fast", "/slow"} {
		mux.HandleFunc("POST "+prefix+"/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
			matchingCalls.Add(1)
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
		})
	}
	mux.HandleFunc("GET /fast/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"4,1,16777215","m":"hello world"}]}`)
	})
	mux.HandleFunc("GET /slow/api/v2/comment/10", func(w http.ResponseWriter, r *http.Request) {
		signalSlowStarted()
		select {
		case <-allowSlowResponse:
			fmt.Fprint(w, `{"comments":[{"p":"4,1,16777215","m":"hello world"},{"p":"12,1,16777215","m":"ending"}]}`)
		case <-r.Context().Done():
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer releaseSlowResponse()

	dir := t.TempDir()
	client := sourceClient{client: server.Client()}
	agg := newAggregator(dir, client)
	sources := []source{{URL: server.URL + "/slow"}, {URL: server.URL + "/fast"}}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	viewer, closeViewer := context.WithCancel(ctx)
	defer closeViewer()

	started := time.Now()
	first, err := agg.resolve(viewer, sources, "progressive", fileName)
	wantFirst := []comment{{Time: 4, Mode: 1, Color: 16777215, Text: "hello world"}}
	if err != nil || !reflect.DeepEqual(first, wantFirst) {
		t.Fatalf("first response = %+v, %v, want %+v while the slow source is blocked", first, err, wantFirst)
	}
	if elapsed := time.Since(started); elapsed < time.Second {
		t.Fatalf("first response arrived after %v, before the one-second merge window was available", elapsed)
	}
	closeViewer()
	select {
	case <-slowStarted:
	case <-ctx.Done():
		t.Fatal("parallel request to the slow source did not start")
	}

	repeat, err := agg.resolve(ctx, sources, "progressive", fileName)
	if err != nil || !reflect.DeepEqual(repeat, wantFirst) || matchingCalls.Load() != 2 {
		t.Fatalf("overlapping response = %+v, %v with %d match calls, want the shared first response", repeat, err, matchingCalls.Load())
	}

	key := aggregateCacheKey(sources, "progressive", fileName, -1, 0)
	agg.mu.Lock()
	flight := agg.inflight[key]
	agg.mu.Unlock()
	if flight == nil {
		t.Fatal("slow source stopped running after the first response")
	}
	releaseSlowResponse()
	select {
	case <-flight.done:
	case <-ctx.Done():
		t.Fatal("background aggregation did not finish")
	}

	wantFinal := []comment{
		{Time: 4, Mode: 1, Color: 16777215, Text: "hello world"},
		{Time: 12, Mode: 1, Color: 16777215, Text: "ending"},
	}
	cached, err := newAggregator(dir, client).resolve(ctx, sources, "progressive", fileName)
	if err != nil || !reflect.DeepEqual(cached, wantFinal) || matchingCalls.Load() != 2 {
		t.Fatalf("cached response = %+v, %v with %d match calls, want %+v from disk", cached, err, matchingCalls.Load(), wantFinal)
	}
	if !reflect.DeepEqual(first, wantFirst) {
		t.Fatalf("first response changed after background aggregation: %+v", first)
	}
}

func TestProgressiveCachesAvailableCommentsWhenAnotherSourceFails(t *testing.T) {
	const fileName = "节目 S01E02"
	var matchingCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /good/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		matchingCalls.Add(1)
		fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":10}]}`)
	})
	mux.HandleFunc("GET /good/api/v2/comment/10", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"comments":[{"p":"4,1,16777215","m":"available"}]}`)
	})
	mux.HandleFunc("POST /failed/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		matchingCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	dir := t.TempDir()
	client := sourceClient{client: server.Client()}
	sources := []source{{URL: server.URL + "/good"}, {URL: server.URL + "/failed"}}
	want := []comment{{Time: 4, Mode: 1, Color: 16777215, Text: "available"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		got, err := newAggregator(dir, client).resolve(ctx, sources, "progressive", fileName)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("response = %+v, %v, want %+v", got, err, want)
		}
	}
	if got := matchingCalls.Load(); got != 2 {
		t.Fatalf("made %d match calls, want 2 with the available result cached", got)
	}
}
