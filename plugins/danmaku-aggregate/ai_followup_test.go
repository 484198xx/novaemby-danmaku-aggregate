package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestAIRechecksOnlyEligibleSources(t *testing.T) {
	for _, mode := range []string{"merge", "fallback", "progressive"} {
		t.Run(mode, func(t *testing.T) {
			var calls, unavailable, retries, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				path := r.URL.Path
				switch {
				case path == "/v1/chat/completions":
					calls.Add(1)
					var payload struct{ Messages []struct{ Content string } }
					if json.Unmarshal(body, &payload) != nil || len(payload.Messages) != 2 ||
						payload.Messages[1].Content != `{"title":"虎口脱险","type":"movie","year":1966}` {
						t.Error("unexpected data in model request")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"title\":\"大进击\"}"}}]}`)
				case strings.HasPrefix(path, "/offline/"):
					unavailable.Add(1)
					w.WriteHeader(http.StatusTooManyRequests)
				case strings.HasSuffix(path, "/match"):
					if !strings.Contains(string(body), "大进击 (1966).mkv") {
						fmt.Fprint(w, `{"success":true,"isMatched":false,"matches":[]}`)
						return
					}
					retries.Add(1)
					year := 1966
					if strings.HasPrefix(path, "/first/") {
						year++
					}
					fmt.Fprintf(w, `{"isMatched":true,"matches":[{"episodeId":%d,"animeTitle":"大进击 (%d)","aliases":["虎口脱险"],"type":"movie"}]}`, year, year)
				case strings.HasSuffix(path, "/search/episodes"):
					fmt.Fprint(w, `{"success":true,"animes":[{"animeId":82,"animeTitle":"虎口脱险 (1966)","type":"movie","episodes":[{"episodeId":2},{"episodeId":3}]}]}`)
				case path == "/third/api/v2/comment/1966":
					reads.Add(1)
					fmt.Fprint(w, `{"comments":[{"p":"1,1,1","m":"verified"}]}`)
				default:
					t.Errorf("read an ambiguous or rejected candidate: %s", path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			sources := []source{{URL: server.URL + "/first"}, {URL: server.URL + "/offline"}, {Name: "影院", URL: server.URL + "/third"}}
			a := newAggregatorWithCachePolicy(t.TempDir(), sourceClient{client: server.Client(), limiter: newSourceLimiter(sources)}, false, aggregateCacheTTL)
			a.setTitleAI(titleAISettings{endpoint: server.URL + "/v1/chat/completions", model: "mock-only"})
			defer a.setTitleAI(titleAISettings{})
			plan, _ := movieMatchPlan(&sdk.Item{Name: "虎口脱险", Year: 1966, OriginalTitle: "La Grande Vadrouille"}, "", playbackHint{})
			log := &diagnosticLog{}
			comments, err := a.resolvePlan(withDiagnosticSources(log.start(t.Context()), sources), sources, mode, plan, -1, 0)
			if err != nil || len(comments) != 1 || comments[0].Text != "verified" || calls.Load() != 1 || unavailable.Load() != 1 || retries.Load() != 2 || reads.Load() != 1 {
				t.Fatalf("comments %d error %v, AI %d, failed source %d, retries %d, reads %d", len(comments), err, calls.Load(), unavailable.Load(), retries.Load(), reads.Load())
			}
			var decisions, ordinals []string
			var summaries int
			for _, row := range log.snapshot() {
				switch row.Event {
				case "aggregate.ai.started":
					if row.Fields["eligibleSourceCount"] != 2 || row.Fields["excludedSourceCount"] != 1 || !strings.Contains(row.Fields["reason"].(string), "多个候选") {
						t.Fatal(row.Fields)
					}
				case "aggregate.match.result":
					if row.Fields["matchMethod"] == "AI 别名" {
						ordinals = append(ordinals, fmt.Sprint(row.Fields["sourceOrdinal"]))
						if row.Fields["matched"] == true && row.Fields["sourceLabel"] != "影院" {
							t.Error("source label lost")
						}
					}
				case "aggregate.completed":
					summaries++
					if row.Fields["sourceCount"] != 3 || row.Fields["failedSourceCount"] != 1 || row.Fields["successfulSourceCount"] != 2 || row.Fields["complete"] != false {
						t.Fatalf("lost first-pass failure: %v", row.Fields)
					}
				}
				if strings.HasPrefix(row.Event, "aggregate.ai.") {
					decisions = append(decisions, row.Event)
				}
			}
			slices.Sort(ordinals)
			if !slices.Equal(ordinals, []string{"1", "3"}) || summaries != 1 || !slices.Equal(decisions, []string{"aggregate.ai.started", "aggregate.ai.result"}) {
				t.Fatalf("retries %v, summaries %d, decisions %v", ordinals, summaries, decisions)
			}
		})
	}
}

func TestAISkipsAreNotRequests(t *testing.T) {
	for _, tc := range []struct{ state, want string }{
		{"disabled", "未开启"}, {"short", "剩余时间不足"}, {"canceled", "已取消"},
		{"full", "正忙"}, {"pause", "秒后"}, {"changed", "配置已变更"},
		{"failed", "所有弹幕源均请求失败"}, {"matched", "已匹配作品"}, {"comments", "已取得弹幕"},
		{"unavailable", "搜索不可用"}, {"blocked", "冲突"}, {"partial", "时限内"}, {"year", "上映年份"}, {"unsafe", "安全发送"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			a := newAggregator("", sourceClient{})
			a.setTitleAI(titleAISettings{endpoint: "http://127.0.0.1:1/v1/chat/completions", model: "local-mock"})
			defer a.setTitleAI(titleAISettings{})
			plan, _ := movieMatchPlan(&sdk.Item{Name: "短片测试", Year: 2017}, "", playbackHint{})
			plan.assistant = a.assistant.Load()
			q := aiLookup{}
			q.record(0, aggregateSourceResult{missedTitles: []string{"短片测试"}})
			log := &diagnosticLog{}
			ctx := log.start(t.Context())
			completed := 2
			switch tc.state {
			case "disabled":
				plan.assistant = nil
			case "short":
				timeout, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
				defer cancel()
				ctx = timeout
			case "canceled":
				next, cancel := context.WithCancel(ctx)
				cancel()
				ctx = next
			case "full":
				for range aiMaxActive {
					plan.assistant.slots <- struct{}{}
				}
			case "pause":
				plan.assistant.retryAfter.Store(time.Now().Add(time.Minute).UnixMilli())
			case "changed":
				a.setTitleAI(titleAISettings{})
			case "failed":
				q = aiLookup{}
				q.record(0, aggregateSourceResult{err: upstreamStatus(503)})
			case "matched":
				q.record(1, aggregateSourceResult{matched: true, err: upstreamStatus(500)})
			case "comments":
				q.record(1, aggregateSourceResult{matched: true, comments: []comment{{Text: "ok"}}})
			case "unavailable":
				q = aiLookup{}
				q.record(1, aggregateSourceResult{})
			case "blocked":
				q.record(1, aggregateSourceResult{rejected: true})
			case "partial":
				completed = 1
			case "year":
				plan.Year = 0
			case "unsafe":
				plan.Names[0].Title = "https://invalid.invalid/secret"
			}
			if _, ok := q.followUp(ctx, plan, completed, 2); ok {
				t.Fatal("unexpected follow-up")
			}
			rows := log.snapshot()
			if len(rows) != 1 || rows[0].Event != "aggregate.ai.skipped" || !strings.Contains(fmt.Sprint(rows[0].Fields["reason"]), tc.want) {
				t.Fatalf("want a single skip containing %s, got %v", tc.want, rows)
			}
		})
	}
}

func TestAITitleTiesRequireIndependentEvidence(t *testing.T) {
	plan, _ := movieMatchPlan(&sdk.Item{Name: "星际旅程", Year: 2017}, "", playbackHint{})
	for _, tc := range []struct {
		title  string
		linked bool
	}{
		{"星际旅程 (2017)", true}, {"星际旅程 (2018)", false}, {"星际旅程 2 (2017)", false}, {"", false}, {"另一部电影 (2017)", false},
	} {
		candidates := []sourceEpisode{{ID: 4, AnimeTitle: tc.title, Type: "movie"}, {ID: 7, AnimeTitle: tc.title, Type: "movie"}}
		r := plan.reviewMatches(plan.Names[0], candidates)
		if r.tiedTitles != tc.linked || r.episode.ID != 0 {
			t.Fatalf("unexpected tie for %q: %+v", tc.title, r)
		}
	}
}

func TestAdminAITestUsesSavedConfigurationOnly(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) != 2 ||
			body.Messages[1].Content != `{"title":"星河邮局的第七封信","type":"movie","year":2025}` {
			t.Error("manual test used unexpected target or movie")
		}
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"title\":\"\"}"}}]}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"unexpected private text"}}]}`)
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, "private text")
		}
	}))
	defer srv.Close()
	p := &plugin{aggregator: newAggregator("", sourceClient{})}
	routes := p.routes()
	path := diagnosticPath + "ai-test"
	if routes["GET "+path] != nil || routes["POST "+path] == nil {
		t.Fatal("expected only a POST route")
	}
	run := routes["POST "+path]
	call := func(user *sdk.User, body string, code int) aiTestResult {
		t.Helper()
		response := run(nil, &sdk.Request{Context: t.Context(), Method: http.MethodPost, Body: []byte(body), User: user})
		if response.Status != code {
			t.Fatalf("got %d want %d", response.Status, code)
		}
		var result aiTestResult
		if code == 200 && (json.Unmarshal(response.Body, &result) != nil || response.Header.Get("Cache-Control") != "no-store") {
			t.Fatal("invalid response")
		}
		return result
	}
	admin := &sdk.User{IsAdmin: true}
	const valid = `{"revision":0}`
	if result := call(admin, valid, 200); result.Requested || result.OK {
		t.Fatal("ran with disabled AI")
	}
	p.aggregator.setTitleAI(titleAISettings{endpoint: srv.URL + "/v1/chat/completions", model: "private model", key: "test-key"})
	defer p.aggregator.setTitleAI(titleAISettings{})
	call(nil, valid, 401)
	call(&sdk.User{}, valid, 403)
	call(admin, `{"revision":1}`, 409)
	for _, body := range []string{`{}`, `{"revision":0,"title":"private"}`, `{"revision":0,"url":"test"}`, valid + valid} {
		call(admin, body, 400)
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected manual request")
	}
	for _, tc := range []struct {
		requested, ok bool
		message       string
	}{
		{true, true, "可用"}, {true, false, "单个片名"}, {true, false, "HTTP 429"}, {false, false, "秒后"},
	} {
		got := call(admin, valid, 200)
		if got.Requested != tc.requested || got.OK != tc.ok || !strings.Contains(got.Message, tc.message) {
			t.Fatalf("unexpected AI test result: %+v", got)
		}
	}
	rows := p.diagnostics.snapshot()
	raw, _ := json.Marshal(rows)
	if calls.Load() != 3 || len(rows) != 4 || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "test-key") ||
		strings.Contains(string(raw), srv.URL) || strings.Contains(string(raw), "星河邮局") {
		t.Fatal("wrong call count or private data in logs")
	}
}
