package main

import (
	"context"
	"encoding/json"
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

func TestTitleAIConfigOptIn(t *testing.T) {
	for _, tc := range []struct{ base, want string }{
		{"http://localhost:11434", "http://localhost:11434/v1/chat/completions"},
		{"http://llm:8123/v1/", "http://llm:8123/v1/chat/completions"},
		{"https://llm.invalid/prefix/chat/completions/", "https://llm.invalid/prefix/chat/completions"},
		{"https://llm.invalid/compatible-mode/v1", "https://llm.invalid/compatible-mode/v1/chat/completions"},
		{"https://user:private@llm.invalid/v1", ""},
		{"https://llm.invalid/v1?key=private", ""},
		{"https://llm.invalid/v1#private", ""},
		{"file:///private", ""},
		{"", ""},
	} {
		cfg := sdk.Config{"aiBaseURL": tc.base, "aiModel": "test:model", "aiApiKey": "private"}
		if v, err := readTitleAI(cfg); v != (titleAISettings{}) || err != nil {
			t.Fatal("active by default")
		}
		cfg["aiTitleEnabled"] = true
		v, err := readTitleAI(cfg)
		if v.endpoint != tc.want || (err != nil) != (tc.want == "") || (err != nil && strings.Contains(err.Error(), "private")) {
			t.Errorf("invalid config handling, want %q", tc.want)
		}
	}
	if _, err := readTitleAI(sdk.Config{"aiTitleEnabled": true, "aiBaseURL": "http://localhost", "aiApiKey": "private"}); err == nil {
		t.Fatal("allowed missing model")
	}
	if _, err := readTitleAI(sdk.Config{"aiTitleEnabled": true, "aiBaseURL": "http://localhost", "aiModel": "local", "aiApiKey": "key\r\nX-Other: xx"}); err == nil {
		t.Fatal("allowed malformed key")
	}
}

func TestAIOnlyAcceptsOneTitle(t *testing.T) {
	for _, s := range []string{
		`{"title":"新片","title":"另一个片名"}`, `{"title":"新片","episodeId":900}`, `{"title":null}`, `{"title":55}`,
		`{"title":"新片"}{}`, `["题目"]`, `raw data`, `{"title":"第六集"}`, `{"title":"剧名 第二季"}`,
		`{"title":"剧名 S01E06"}`, `{"title":"第3期下"}`, `{"title":"剧名@优酷"}`, `{"title":"https://host.invalid/path"}`,
		`{"title":"某个名字\n另一个"}`, `{"title":"abc\\secret"}`, `{"title":"private%2Ffilename"}`, `{"title":"剧名.2025.mkv"}`,
		`{"title":"abc?token=private"}`, `{"title":"\u202eabc"}`, `{"title":"改名 (2020)"}`, `{"title":"影片 4K"}`,
	} {
		if got, why := parseAIReply(s); got != "" || why == "" || strings.Contains(why, "private") {
			t.Errorf("unsafe response accepted %q: %q", s, got)
		}
	}
	if got, why := parseAIReply(`{"title":"風之旅人"}`); got != "風之旅人" || why != "" {
		t.Fatal(got, why)
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"穿月星河", "穿越星河", true}, {"劇名：沿途旅行", "剧名 沿途旅行", true},
		{"未知故事", "未知的故事", true}, {"A", "B", false}, {"未知的故事", "未知的故事2", false},
		{"星际旅行2", "星际旅行3", false}, {"星际旅行", "星际旅行Ⅱ", false}, {"风之旅人", "风云再起", false},
	} {
		if closeAITitle(tc.a, tc.b) != tc.want || closeAITitle(tc.b, tc.a) != tc.want {
			t.Fatalf("wrong title distance %q %q", tc.a, tc.b)
		}
	}
}

func TestAIRejectsRedirectsAndPausesAfterFailures(t *testing.T) {
	for _, status := range []int{307, 401, 429, 503, 200} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var requests, redirects atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					redirects.Add(1)
					return
				}
				requests.Add(1)
				if status == 307 {
					w.Header().Set("Location", "/private")
				}
				w.WriteHeader(status)
				fmt.Fprint(w, strings.Repeat("private", aiMaxBody))
			}))
			defer srv.Close()
			cfg := titleAISettings{endpoint: srv.URL + "/v1/chat/completions", model: "local", key: "private"}
			a := newAggregator("", sourceClient{})
			a.setTitleAI(cfg)
			defer a.setTitleAI(titleAISettings{})
			for range 2 {
				a.setTitleAI(cfg)
				got, reason := a.assistant.Load().suggest(t.Context(), aiTitleInput{Title: "测试", Kind: "episode"}, nil)
				if got != "" || reason == "" || strings.Contains(reason, "private") {
					t.Fatalf("unsafe error %q", reason)
				}
			}
			if redirects.Load() != 0 || (status >= 400 && requests.Load() != 1) {
				t.Fatalf("redirects %d, requests %d", redirects.Load(), requests.Load())
			}
		})
	}
}

func TestAIConfigChangeCancelsPendingAndLimitsWork(t *testing.T) {
	entered := make(chan struct{}, aiMaxActive+1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	a := newAggregator("", sourceClient{})
	a.setTitleAI(titleAISettings{endpoint: srv.URL, model: "test"})
	old := a.assistant.Load()
	complete := make(chan string, aiMaxActive)
	in := aiTitleInput{Title: "测试", Kind: "movie", Year: 2025}
	for range aiMaxActive {
		go func() { _, why := old.suggest(t.Context(), in, nil); complete <- why }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("no request")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, why := old.suggest(ctx, in, nil); !strings.Contains(why, "正忙") {
		t.Fatalf("did not skip busy service: %s", why)
	}
	a.setTitleAI(titleAISettings{})
	for range aiMaxActive {
		select {
		case why := <-complete:
			if !strings.Contains(why, "取消") {
				t.Fatal(why)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("disabling AI left request running")
		}
	}
	if a.assistant.Load() != nil {
		t.Fatal("AI still enabled")
	}
}

func TestTitleAIOnlyAfterAllSourcesMiss(t *testing.T) {
	for _, mode := range []string{"merge", "fallback", "progressive"} {
		t.Run(mode, func(t *testing.T) {
			var suggestions, matches, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				if r.URL.Path == "/v1/chat/completions" {
					suggestions.Add(1)
					var body struct {
						Messages []struct {
							Content string `json:"content"`
						} `json:"messages"`
					}
					if json.Unmarshal(data, &body) != nil || len(body.Messages) != 2 || body.Messages[1].Content != `{"title":"穿月星河","type":"episode"}` ||
						r.Header.Get("Authorization") != "Bearer test-private" {
						t.Error("model received wrong payload or credentials")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"title\":\"穿越星河\"}"}}]}`)
					return
				}
				if r.Header.Get("Authorization") != "" || strings.Contains(string(data), "test-private") {
					t.Error("model credentials reached a source")
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/match"):
					matches.Add(1)
					if strings.Contains(string(data), "穿越星河 S01E06.mkv") {
						fmt.Fprint(w, `{"success":true,"isMatched":true,"matches":[{"animeTitle":"穿越星河 第一季","episodeTitle":"第六集","episodeId":330,"type":"tvseries"}]}`)
					} else {
						fmt.Fprint(w, `{"success":true,"isMatched":false,"matches":[]}`)
					}
				case strings.HasSuffix(r.URL.Path, "/search/episodes"):
					fmt.Fprint(w, `{"success":true,"animes":[]}`)
				case strings.HasSuffix(r.URL.Path, "/comment/330"):
					reads.Add(1)
					fmt.Fprint(w, `{"success":true,"comments":[{"p":"1,1,16777215","m":"ok"}]}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer server.Close()
			up := []source{{URL: server.URL + "/one"}, {URL: server.URL + "/two"}}
			client := sourceClient{client: server.Client(), limiter: newSourceLimiter(up)}
			a := newAggregatorWithCachePolicy(t.TempDir(), client, false, aggregateCacheTTL)
			plan, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Episode", Name: "第6集", SeriesName: "穿月星河", SeasonNumber: num(1), EpisodeNumber: num(6), Path: "/private-folder/item.mkv"}, playbackHint{}, nil)
			log := &diagnosticLog{}
			a.setTitleAI(titleAISettings{endpoint: server.URL + "/v1/chat/completions", model: "private-model", key: "test-private"})
			defer a.setTitleAI(titleAISettings{})
			items, err := a.resolvePlan(log.start(t.Context()), up, mode, plan, -1, 0)
			want := int32(2)
			if mode == "fallback" {
				want = 1
			}
			if err != nil || len(items) != 1 || suggestions.Load() != 1 || matches.Load() != 2+want || reads.Load() != want {
				t.Fatalf("items %d, errors %v, model %d matches %d reads %d", len(items), err, suggestions.Load(), matches.Load(), reads.Load())
			}
			buf, _ := json.Marshal(log.snapshot())
			if strings.Contains(string(buf), "private") || strings.Contains(string(buf), "127.0.0.1") {
				t.Fatal("sensitive fields present in log")
			}
			normalKey := aggregateCacheKey(up, mode, plan, -1, 0)
			plan.assistant = a.assistant.Load()
			if normalKey == aggregateCacheKey(up, mode, plan, -1, 0) {
				t.Fatal("AI-disabled playback can reuse an AI result")
			}
		})
	}
}
