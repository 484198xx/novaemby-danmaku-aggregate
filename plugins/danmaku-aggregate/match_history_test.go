package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func seriesPlan(number int) matchPlan {
	m := matchPlan{Kind: "episode", workID: "31", Season: 2, Episode: number}
	m.addTitle("长夜", "媒体库剧名")
	m.addTitle("Night", "剧集原名")
	m.addSearch()
	return m
}

func TestHistoryOrdersOnlyCurrentNamesForTheSameWorkAndSource(t *testing.T) {
	var history matchHistory
	const first, second = "https://first.invalid", "https://second.invalid"
	start, next := seriesPlan(1), seriesPlan(2)
	history.record(first, start, start.Names[1], true)
	key := aggregateCacheKey([]source{{URL: first}}, "merge", next, -1, 0)
	picked, preferred, skipped := history.order(first, next)
	if !preferred || skipped || picked.Names[0].FileName != "Night S02E02.mkv" || picked.Names[1] != next.Names[0] || picked.Names[2] != next.Names[2] {
		t.Fatalf("next episode did not use its own ID and alias: %+v", picked)
	}
	if !reflect.DeepEqual(next, seriesPlan(2)) || key != aggregateCacheKey([]source{{URL: first}}, "merge", next, -1, 0) {
		t.Fatal("a source reordered another source's names or changed the comment cache key")
	}
	otherShow := seriesPlan(2)
	otherShow.workID = "32"
	otherSeason := seriesPlan(2)
	otherSeason.Season = 1
	withoutAlias := seriesPlan(2)
	withoutAlias.Names = slices.Delete(withoutAlias.Names, 1, 2)
	for _, tt := range []struct {
		url  string
		plan matchPlan
	}{{second, next}, {first, otherShow}, {first, otherSeason}, {first, withoutAlias}} {
		if ordered, ok, _ := history.order(tt.url, tt.plan); ok || !reflect.DeepEqual(ordered, tt.plan) {
			t.Fatalf("inappropriate alias appeared: %+v", ordered)
		}
	}
	history.record(first, next, picked.Names[0], false)
	if _, ok, _ := history.order(first, next); ok {
		t.Fatal("unsuccessful alias was retained")
	}
	history.record(first, start, start.Names[2], true)
	picked, preferred, _ = history.order(first, next)
	if !preferred || !picked.Names[0].Search || picked.Names[1] != next.Names[0] || picked.Names[2] != next.Names[1] {
		t.Fatal("verified search was not moved to the front in stable order")
	}
	history.picks[next.historyKey(first)] = matchPick{method: methodKey(next.Names[1]), until: time.Now().Add(-time.Second)}
	if _, ok, _ := history.order(first, next); ok {
		t.Fatal("expired preference was used")
	}
	movie := matchPlan{Kind: "movie", Year: 2021}
	movie.addTitle("沙丘", "媒体库片名")
	movie.addBareTitle()
	history.record(first, movie, movie.Names[1], true)
	if chosen, ok, _ := history.order(first, movie); !ok || !chosen.Names[0].WithoutYear {
		t.Fatal("did not prefer verified title")
	}
	movie.Year = 1984
	if _, ok, _ := history.order(first, movie); ok {
		t.Fatal("shared a title across remakes")
	}
}

func TestHistoryRelearnsAfterNoMatchWithoutMultiplyingRequests(t *testing.T) {
	var mu sync.Mutex
	var names []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/comment/") {
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/comment/")
			if id == "1" {
				fmt.Fprint(w, `{"comments":[]}`)
			} else {
				fmt.Fprintf(w, `{"comments":[{"p":"0,1,123","m":"episode-%s"}]}`, id)
			}
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/match") {
			t.Errorf("unexpected search fallback: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var req struct{ FileName string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		mu.Lock()
		names = append(names, req.FileName)
		mu.Unlock()
		id := map[string]int{"Night S02E01.mkv": 1, "Night S02E02.mkv": 2, "Night S02E03.mkv": 3, "长夜 S02E04.mkv": 4, "长夜 S02E05.mkv": 5}[req.FileName]
		if id == 0 {
			fmt.Fprint(w, `{"isMatched":false}`)
			return
		}
		fmt.Fprintf(w, `{"isMatched":true,"matches":[{"episodeId":%d,"episodeNumber":%d}]}`, id, id)
	}))
	defer server.Close()
	sources := []source{{URL: server.URL, Concurrency: 1}}
	client := sourceClient{client: server.Client(), limiter: newSourceLimiter(sources)}
	a := newAggregatorWithCachePolicy(t.TempDir(), client, false, aggregateCacheTTL)
	var logs diagnosticLog
	for i := 1; i <= 5; i++ {
		got, err := a.resolvePlan(logs.start(t.Context()), sources, "merge", seriesPlan(i), -1, 0)
		if err != nil || i == 1 && len(got) > 0 || i > 1 && (len(got) != 1 || got[0].Text != fmt.Sprintf("episode-%d", i)) {
			t.Fatalf("episode %d = %v, %v", i, got, err)
		}
	}
	want := []string{"长夜 S02E01.mkv", "Night S02E01.mkv", "长夜 S02E02.mkv", "Night S02E02.mkv", "Night S02E03.mkv", "Night S02E04.mkv", "长夜 S02E04.mkv", "长夜 S02E05.mkv"}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(names, want) {
		t.Fatalf("names=%q want=%q", names, want)
	}
	n := 0
	for _, row := range logs.snapshot() {
		if row.Event == "aggregate.match.result" && row.Fields["preferredMatch"] == true {
			n++
			if row.Fields["attempts"] != 1 || row.Fields["matchedTitle"] != "Night" {
				t.Fatalf("unexpected log: %+v", row)
			}
		}
	}
	if n != 1 {
		t.Fatalf("expected one reuse in logs, saw %d", n)
	}
}

func TestHistorySearchCooldownIsScopedAndReversible(t *testing.T) {
	var h matchHistory
	a, b := seriesPlan(1), seriesPlan(2)
	b.Names[0].Title = "另一部"
	h.observeSearch("first", 404)
	h.observeSearch("first", 404)
	if _, _, skip := h.order("first", b); skip {
		t.Fatal("404s disabled other titles' searches")
	}
	h.observeSearch("first", 405)
	if names, _, skip := h.order("first", a); !skip || len(names.Names) != 2 {
		t.Fatal("repeated unsupported searches were not suppressed")
	}
	if _, _, skip := h.order("other", a); skip {
		t.Fatal("different source was suppressed")
	}
	h.observeSearch("first", 200)
	h.observeSearch("first", 404)
	h.observeSearch("first", 404)
	if _, _, skip := h.order("first", b); skip {
		t.Fatal("known good search suppressed on title errors")
	}
	h.observeSearch("other", 405)
	if _, _, skip := h.order("other", b); !skip {
		t.Fatal("method not allowed was ignored")
	}
	for key := range h.searchRetryAt {
		h.searchRetryAt[key] = time.Now().Add(-time.Second)
	}
	if _, _, skip := h.order("other", a); skip {
		t.Fatal("stale unsupported status was reused")
	}
}

func TestPlayerUsesCleanNameThenRawAndRespectsExplicitPlatform(t *testing.T) {
	for _, raw := range []string{"Orbit.S02E03.1080p.mkv", "Orbit.2021.2160p.WEB-DL.mp4"} {
		p := playerMatchPlan(raw)
		if len(p.Names) < 2 || p.Names[0].Via != "整理后的文件名" || p.Names[1].FileName != raw {
			t.Errorf("bad candidates: %+v", p.Names)
		}
	}
	for _, raw := range []string{"剧名@qq S01E03", "剧名 S01E03@qiyi", "Orbit.2021.WEB-DL.mkv@qq", "1917.mkv", "剧名 E01.mkv", "剧名.S02E01-E02.WEB-DL.mkv"} {
		if p := playerMatchPlan(raw); p.Names[0].FileName != raw {
			t.Errorf("unsupported cleanup for %q: %+v", raw, p)
		}
	}
}

func TestPlayerMatchReturnsBeforeLowerPriorityAndCancelsIt(t *testing.T) {
	lowStarted := make(chan struct{})
	lowStopped := make(chan struct{})
	transport := fallbackBudgetTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "lower.invalid" {
			close(lowStarted)
			<-req.Context().Done()
			close(lowStopped)
			return nil, req.Context().Err()
		}
		select {
		case <-lowStarted:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return jsonMatchResponse(51), nil
	})
	p := plugin{client: sourceClient{client: &http.Client{Transport: transport}}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, index, ok := p.firstPlayerMatch(ctx, []source{{URL: "https://primary.invalid"}, {URL: "https://lower.invalid"}}, singleMatch("测试"))
	if !ok || index != 0 || result.episode.ID != 51 || ctx.Err() != nil {
		t.Fatalf("blocked on unused source: %+v, index=%d, ok=%v", result, index, ok)
	}
	select {
	case <-lowStopped:
	case <-ctx.Done():
		t.Fatal("lower priority query not canceled")
	}
}

func TestPlayerMatchPreservesPriorityWhenBackupAnswersFirst(t *testing.T) {
	for _, status := range []int{200, 404, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			backup := make(chan struct{})
			transport := fallbackBudgetTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "lower.invalid" {
					close(backup)
					return jsonMatchResponse(2), nil
				}
				select {
				case <-backup:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				result := jsonMatchResponse(1)
				result.StatusCode = status
				return result, nil
			})
			p := plugin{client: sourceClient{client: &http.Client{Transport: transport}}}
			result, index, ok := p.firstPlayerMatch(t.Context(), []source{{URL: "https://primary.invalid"}, {URL: "https://lower.invalid"}}, singleMatch("测试"))
			want := 0
			if status != 200 {
				want = 1
			}
			if !ok || index != want || result.episode.ID != int64(want+1) {
				t.Fatalf("priority: %v, %v, %v", result, index, ok)
			}
		})
	}
}

func jsonMatchResponse(id int) *http.Response {
	body := fmt.Sprintf(`{"isMatched":true,"matches":[{"episodeId":%d}]}`, id)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
