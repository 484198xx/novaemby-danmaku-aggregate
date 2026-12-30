package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestOnlySingleSourceCommentReadUsesRemainingBudget(t *testing.T) {
	for _, mode := range []string{"merge", "fallback", "progressive"} {
		t.Run(mode, func(t *testing.T) {
			// Simulate a match that has already used just over two seconds.
			ctx, cancel := context.WithTimeout(t.Context(), 19680*time.Millisecond)
			defer cancel()
			var calls atomic.Int32
			c := sourceClient{client: &http.Client{Transport: fallbackBudgetTransport(func(r *http.Request) (*http.Response, error) {
				deadline, ok := r.Context().Deadline()
				if !ok {
					t.Error("missing HTTP deadline")
				}
				remaining := time.Until(deadline)
				calls.Add(1)
				var response string
				switch r.URL.Path {
				case "/api/v2/match":
					if remaining > sourceHTTPTimeout || remaining < 11*time.Second {
						t.Errorf("match deadline: %v", remaining)
					}
					response = `{"isMatched":true,"matches":[{"episodeId":44}]}`
				case "/api/v2/comment/44":
					if remaining <= 18*time.Second || remaining >= 19680*time.Millisecond {
						t.Errorf("comment deadline: %v", remaining)
					}
					response = `{"comments":[{"p":"1,1,25","m":"ok"}]}`
				default:
					t.Errorf("unexpected endpoint %q", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
			})}}
			a := newAggregatorWithCachePolicy(t.TempDir(), c, false, aggregateCacheTTL)
			data, complete, err := a.fetch(ctx, []source{{URL: "https://example.invalid"}}, mode, singleMatch("节目"), -1, 0, nil)
			if err != nil || !complete || len(data) != 1 || calls.Load() != 2 {
				t.Fatalf("got %v %v %v, calls %d", data, complete, err, calls.Load())
			}
			if c.client.Timeout != 0 || c.commentRead(ctx, false).budget != sourceHTTPTimeout {
				t.Fatal("single-source read changed the shared client or multi-source budget")
			}
		})
	}
	short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if d := (sourceClient{}).commentRead(short, true).budget; d <= 0 || d >= 2*time.Second {
		t.Fatalf("shorter deadline ignored: %v", d)
	}
	client := sourceClient{client: &http.Client{Timeout: 100 * time.Millisecond}}
	if d := client.commentRead(t.Context(), true).budget; d != 100*time.Millisecond {
		t.Fatalf("shorter HTTP timeout ignored: %v", d)
	}
}

func TestCommentReadDistinguishesEmptyMalformedAndRejected(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantCount  int
		wantError  string
	}{
		{"empty list", `{"success":true,"comments":[]}`, 0, ""},
		{"empty array", `[]`, 0, ""},
		{"empty XML", `<i/>`, 0, ""},
		{"API failure", `{"errorCode":403,"errorMessage":"private-message","comments":[]}`, 0, "代码 403"},
		{"null", `{"success":true,"comments":null}`, 0, "没有返回可读取的弹幕列表"},
		{"invalid", `{"comments":[{"p":"bad","m":"private-message"}]}`, 0, "所有条目"},
		{"invalid XML", `<i><d p="0">private-message</d></i>`, 0, "所有条目"},
		{"mixed", `[{"p":"broken","m":"invalid"},{"p":"2,1,4","m":"ok"}]`, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := sourceClient{client: &http.Client{Transport: fallbackBudgetTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			read := client.commentRead(t.Context(), true)
			items, err := client.readComments(t.Context(), source{URL: "https://example.invalid/private-message"}, 5, 1, read)
			if len(items) != tc.wantCount || (err == nil) != (tc.wantError == "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, %v", items, err)
			}
			var log diagnosticLog
			read.trace(log.start(t.Context()), "test", "test")
			fields := log.snapshot()[0].Fields
			if fields["upstreamStatus"] != 200 || fields["bodyBytes"] != len(tc.body) || fields["parseMs"] == nil || fields["downloadMs"] == nil {
				t.Fatalf("missing response timings: %v", fields)
			}
			if tc.name == "mixed" && fields["invalidCommentCount"] != 1 {
				t.Fatalf("missing invalid count: %v", fields)
			}
			if strings.Contains(fmt.Sprint(fields, err), "private-message") {
				t.Fatalf("private value in result: %v, %v", fields, err)
			}
		})
	}
}

func TestCommentReadRequestTimingsAndFailureTypes(t *testing.T) {
	for _, tc := range []struct {
		status   int
		slowBody bool
		want     string
	}{
		{0, false, "等待响应超时"}, {200, true, "下载超时"}, {429, false, "上游限流"}, {502, false, "上游 HTTP 502"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					if !tc.slowBody {
						return
					}
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer srv.Close()
			c := sourceClient{client: srv.Client()}
			read := &commentRead{budget: 300 * time.Millisecond}
			_, err := c.readComments(t.Context(), source{URL: srv.URL}, 1, 1, read)
			if sourceFailure(err) != tc.want {
				t.Fatalf("%s: %v", tc.want, err)
			}
			var log diagnosticLog
			read.trace(log.start(t.Context()), "test", "test")
			f := log.snapshot()[0].Fields
			if f["waitHeadersMs"] == nil || f["sendMs"] == nil {
				t.Fatalf("no send / wait timing: %v", f)
			}
			if tc.status == 0 && (f["upstreamStatus"] != nil || f["waitHeadersMs"].(int64) < 100) {
				t.Fatalf("unexpected header data: %v", f)
			}
			if tc.status > 0 && f["upstreamStatus"] != tc.status {
				t.Fatalf("wrong upstream HTTP: %v", f)
			}
			if tc.slowBody && f["downloadMs"].(int64) < 100 {
				t.Fatalf("missing body timing: %v", f)
			}
		})
	}
}

func TestNativeMatchLogShowsOnlySanitizedAttempts(t *testing.T) {
	var matches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if matches.Add(1) == 1 {
			io.WriteString(w, `{"isMatched":false,"matches":[]}`)
		} else {
			io.WriteString(w, `{"isMatched":true,"matches":[{"episodeId":5}]}`)
		}
	}))
	defer srv.Close()
	client := sourceClient{client: srv.Client()}
	upstream := source{URL: srv.URL + "/private-dir?token=private-token"}
	plan, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Episode", SeriesName: "长夜 / Night", SeasonNumber: num(2), EpisodeNumber: num(5), Path: "/private-dir/path.mkv?token=private-token"}, playbackHint{}, nil)
	match, err := client.identifyPlan(t.Context(), upstream, plan)
	if err != nil || len(match.calls) != 2 || match.calls[0].Name != "长夜 S02E05.mkv" || match.calls[1].Name != "Night S02E05.mkv" || match.calls[1].Outcome != "已匹配" {
		t.Fatalf("native attempts: %v %v", match.calls, err)
	}
	b, _ := json.Marshal(match.calls)
	if strings.Contains(string(b), "private-") {
		t.Fatalf("sensitive data: %s", b)
	}
	for _, foreign := range []matchPlan{playerMatchPlan("secret.S02E05.mkv"), singleMatch("secret")} {
		got, err := client.identifyPlan(t.Context(), upstream, foreign)
		if err != nil || len(got.calls) != 0 {
			t.Fatalf("private inputs in diagnostics: %v, %v", got.calls, err)
		}
	}
}

func TestNoCacheCancellationStopsOnlyAbandonedRead(t *testing.T) {
	var calls atomic.Int32
	reading, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(reading)
			<-r.Context().Done()
			close(stopped)
			return
		}
		io.WriteString(w, `[{"p":"1,1,7","m":"replayed"}]`)
	}))
	defer server.Close()
	sources := []source{{URL: server.URL, Concurrency: 1}}
	a := newAggregatorWithCachePolicy(t.TempDir(), sourceClient{client: server.Client(), limiter: newSourceLimiter(sources)}, false, aggregateCacheTTL)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	key := aggregateCacheKey(sources, "merge", singleMatch("replay"), 0, 5)
	play := func() (context.CancelFunc, <-chan error) {
		viewer, leave := context.WithCancel(ctx)
		resolved := make(chan error, 1)
		go func() { _, err := a.resolveSeed(viewer, sources, "merge", "replay", 0, 5); resolved <- err }()
		return leave, resolved
	}
	cancelOne, first := play()
	defer cancelOne()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("read did not start")
	}
	cancelTwo, second := play()
	defer cancelTwo()
	for {
		a.mu.Lock()
		shared := a.inflight[key] != nil && a.inflight[key].waiters == 2
		a.mu.Unlock()
		if shared {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("waiter did not join")
		}
		time.Sleep(time.Millisecond)
	}
	cancelOne()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first viewer: %v", err)
	}
	select {
	case <-stopped:
		t.Fatal("interrupted the other viewer")
	default:
	}
	cancelTwo()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("second viewer: %v", err)
	}
	data, err := a.resolveSeed(ctx, sources, "merge", "replay", 0, 5)
	if err != nil || len(data) != 1 || data[0].Text != "replayed" || calls.Load() != 2 {
		t.Fatalf("replay: %+v, %v (%d calls)", data, err, calls.Load())
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("abandoned request not stopped")
	}
}
