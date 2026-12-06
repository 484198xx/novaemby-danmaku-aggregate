package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestParseSources(t *testing.T) {
	raw := "首选 | https://example.com/token%2F/path/?access=private\r\n\r\n" +
		"https://example.com/token%2F/path?access=private\nhttp://127.0.0.1:8970/\n"
	sources, err := parseSources(raw)
	if err != nil || len(sources) != 2 {
		t.Fatalf("parseSources returned %v, %v", sources, err)
	}
	if sources[0] != (source{Name: "首选", URL: "https://example.com/token%2F/path?access=private"}) ||
		sources[1] != (source{Name: "127.0.0.1:8970", URL: "http://127.0.0.1:8970"}) {
		t.Fatalf("unexpected sources %v", sources)
	}
	_, err = parseSources("https://example.com\nhttps://example.com/secret?query=%")
	if err == nil || !strings.Contains(err.Error(), "2") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("invalid source should report its line without exposing the URL, got %v", err)
	}
	var unique strings.Builder
	for i := 0; i <= maxSources; i++ {
		fmt.Fprintf(&unique, "https://example.com/source-%d\n", i)
	}
	if _, err := parseSources(unique.String()); err == nil {
		t.Fatal("expected a limit on unique sources")
	}
}

func TestSourceClientDandanplayEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "keep-me" {
			t.Errorf("%s did not preserve the configured token", r.URL)
		}
		switch r.URL.Path {
		case "/storage/credential/api/v2/match":
			var request struct {
				FileName string `json:"fileName"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				r.Method != http.MethodPost || request.FileName != "示例 S01E02.mkv" {
				t.Errorf("unexpected match request %s %v (%v)", r.Method, request, err)
			}
			fmt.Fprint(w, `{"success":true,"isMatched":true,"matches":[{"episodeId":"21","animeId":8,"animeTitle":"示例","episodeTitle":"第2话"}]}`)
		case "/storage/credential/api/v2/search/anime":
			if got := r.URL.Query().Get("keyword"); got != "示例" {
				t.Errorf("search keyword = %q", got)
			}
			if r.URL.Query().Get("season") == "2" {
				fmt.Fprint(w, `{"animes":[{"animeId":9,"bangumiId":"B9","animeTitle":"示例 第二季","type":"tvseries","startDate":"2026-04-03","episodeCount":12,"rating":8.4,"isFavorited":true}]}`)
				return
			}
			fmt.Fprint(w, `{"animes":[{"animeId":8,"animeTitle":"示例","type":"tvseries","episodeCount":12}]}`)
		case "/storage/credential/api/v2/search/episodes":
			if query := r.URL.Query(); query.Get("anime") != "示例" || query.Get("keyword") != "示例" || query.Get("episode") != "2" {
				t.Errorf("unexpected episode search parameters %v", query)
			}
			fmt.Fprint(w, `{"animes":[{"animeId":8,"animeTitle":"示例","episodes":[{"episodeId":21,"episodeTitle":"第2话"}]}]}`)
		case "/storage/credential/api/v2/bangumi/8":
			fmt.Fprint(w, `{"bangumi":{"animeId":8,"animeTitle":"示例","episodeList":[{"episodeId":21,"episodeTitle":"第2话"}]}}`)
		case "/storage/credential/api/v2/bangumi/9":
			fmt.Fprint(w, `{"bangumi":{"animeId":9,"bangumiId":"B9","animeTitle":"示例 第二季","seasons":[{"id":"season-9","airDate":"2026-04-03","name":"Season 2","episodeCount":12}],"episodes":[{"seasonId":"season-9","episodeId":22,"episodeTitle":"第2话","episodeNumber":"2","airDate":"2026-04-10","url":"https://example.invalid/private/credential"}]}}`)
		case "/storage/credential/api/v2/comment/21":
			if got := r.URL.Query().Get("format"); got != "json" {
				t.Errorf("comment format = %q", got)
			}
			fmt.Fprint(w, `{"comments":[{"p":"3.25,5,16777215,测试来源","m":"顶部"},{"time":4,"mode":4,"color":0,"text":"底部"},{"p":"NaN,1,16777215","m":"坏数据"}]}`)
		default:
			t.Errorf("unexpected URL %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	client := sourceClient{client: server.Client()}
	configured := source{Name: "测试源", URL: server.URL + "/storage/credential/api/v2/?token=keep-me"}
	match, matched, err := client.identify(ctx, configured, "示例 S01E02.mkv")
	if err != nil || !matched || match.ID != 21 || match.AnimeID != 8 || match.Title != "第2话" || match.AnimeTitle != "示例" {
		t.Fatalf("identify returned %+v, %v, %v", match, matched, err)
	}
	animes, err := client.search(ctx, configured, "示例")
	if err != nil || len(animes) != 1 || animes[0].EpisodeCount != 12 {
		t.Fatalf("search returned %v, %v", animes, err)
	}
	animes, err = client.search(ctx, configured, "示例", "2")
	if err != nil || len(animes) != 1 || animes[0].ID != 9 || animes[0].StartDate != "2026-04-03" ||
		animes[0].Rating != 8.4 || !animes[0].IsFavorited {
		t.Fatalf("search with season returned %v, %v", animes, err)
	}
	episodes, err := client.episodes(ctx, configured, "示例", "2")
	if err != nil || len(episodes) != 1 || episodes[0].AnimeID != 8 || episodes[0].ID != 21 {
		t.Fatalf("episode search returned %v, %v", episodes, err)
	}
	anime, episodes, err := client.bangumi(ctx, configured, 8)
	if err != nil || anime.Title != "示例" || anime.EpisodeCount != 1 || len(episodes) != 1 || episodes[0].ID != 21 {
		t.Fatalf("bangumi returned %v, %v, %v", anime, episodes, err)
	}
	anime, episodes, err = client.bangumi(ctx, configured, 9)
	if err != nil || len(anime.Seasons) != 1 ||
		anime.Seasons[0] != (sourceSeason{ID: "season-9", AirDate: "2026-04-03", Name: "Season 2", EpisodeCount: 12}) ||
		len(episodes) != 1 || episodes[0].ID != 22 || episodes[0].SeasonID != "season-9" ||
		episodes[0].Number != "2" || episodes[0].AirDate != "2026-04-10" {
		t.Fatalf("danmu_api metadata returned %v, %v, %v", anime, episodes, err)
	}
	if strings.Contains(fmt.Sprint(episodes), "credential") {
		t.Fatalf("unexpected upstream episode URL: %v", episodes)
	}
	comments, err := client.comments(ctx, configured, 21)
	if err != nil || len(comments) != 2 ||
		comments[0] != (comment{Time: 3.25, Mode: 5, Color: 0xffffff, Text: "顶部"}) ||
		comments[1] != (comment{Time: 4, Mode: 4, Color: 0, Text: "底部"}) {
		t.Fatalf("comments returned %v, %v", comments, err)
	}
}

func TestSourceClientXMLAndResponseLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/comment/3":
			fmt.Fprint(w, `<?xml version="1.0"?><i><d p="22.5,1,25,255,0,0,0,0">XML &amp; 弹幕</d></i>`)
		case "/api/v2/comment/4":
			fmt.Fprint(w, strings.Repeat("x", maxUpstreamBody+1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := sourceClient{client: server.Client()}
	configured := source{Name: "测试", URL: server.URL}
	comments, err := client.comments(context.Background(), configured, 3)
	if err != nil || len(comments) != 1 || comments[0] != (comment{Time: 22.5, Mode: 1, Color: 255, Text: "XML & 弹幕"}) {
		t.Fatalf("XML comments returned %v, %v", comments, err)
	}
	if _, err := client.comments(context.Background(), configured, 4); err == nil || !strings.Contains(err.Error(), "超过大小限制") {
		t.Fatalf("oversized response returned %v", err)
	}
}

func TestDecodedCommentLimits(t *testing.T) {
	tooMany := `[` + strings.Repeat(`{"p":"1,1,255","m":"x"},`, maxUpstreamComments) + `{"p":"1,1,255","m":"x"}]`
	if _, err := decodeJSONComments([]byte(tooMany)); err == nil {
		t.Fatal("expected a limit on accepted comment count")
	}
	tooLong := `<i><d p="1,1,25,255">` + strings.Repeat("x", maxUpstreamCommentText+1) + `</d></i>`
	if _, err := decodeXMLComments([]byte(tooLong)); err == nil {
		t.Fatal("expected a limit on total comment text")
	}
}

func TestSourceClientDialTimeouts(t *testing.T) {
	const secret = "test-diagnostic-secret"
	configured := source{URL: "https://upstream.invalid/" + secret + "?token=" + secret}
	tests := []struct {
		name  string
		phase upstreamPhase
	}{
		{"DNS", upstreamDNS},
		{"TCP or proxy", upstreamConnecting},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					if test.phase == upstreamDNS {
						httptrace.ContextClientTrace(ctx).DNSStart(httptrace.DNSStartInfo{Host: secret})
					}
					return nil, fmt.Errorf("%s: %w", secret, context.DeadlineExceeded)
				},
			}
			defer transport.CloseIdleConnections()
			client := sourceClient{client: &http.Client{Transport: transport}}
			_, err := client.search(context.Background(), configured, "查找")
			assertUpstreamTimeout(t, err, test.phase, secret)
		})
	}
}

func TestSourceClientHandshakeAndSendTimeouts(t *testing.T) {
	const secret = "test-diagnostic-secret"
	tests := []struct {
		name   string
		scheme string
		phase  upstreamPhase
	}{
		{"TLS", "https", upstreamTLS},
		{"send request", "http", upstreamSending},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientConn, peer := net.Pipe()
			defer clientConn.Close()
			defer peer.Close()
			transport := &http.Transport{
				TLSHandshakeTimeout: 50 * time.Millisecond,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return clientConn, nil
				},
			}
			defer transport.CloseIdleConnections()
			client := sourceClient{client: &http.Client{Transport: transport, Timeout: 250 * time.Millisecond}}
			configured := source{URL: test.scheme + "://upstream.invalid/" + secret + "?token=" + secret}
			// A small request fits in net/http's write buffer, so WroteRequest
			// can run just before the transport flushes the buffer.
			payload := map[string]string{"fileName": strings.Repeat("a", 16<<10)}
			_, err := client.fetch(context.Background(), configured, "/match", nil, payload, maxUpstreamMetadata)
			assertUpstreamTimeout(t, err, test.phase, secret)
		})
	}
}

func TestSourceClientSlowResponse(t *testing.T) {
	const secret = "test-diagnostic-secret"
	tests := []struct {
		name  string
		phase upstreamPhase
	}{
		{"response headers", upstreamHeaders},
		{"response body", upstreamBody},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.phase == upstreamBody {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			httpClient := server.Client()
			httpClient.Timeout = 250 * time.Millisecond
			client := sourceClient{client: httpClient}
			configured := source{URL: server.URL + "/" + secret + "?token=" + secret}
			_, err := client.comments(context.Background(), configured, 1)
			assertUpstreamTimeout(t, err, test.phase, secret)
		})
	}
}

func TestSourceClientKeepsSafeFailures(t *testing.T) {
	const secret = "test-diagnostic-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, secret, http.StatusTooManyRequests)
	}))
	defer server.Close()
	client := sourceClient{client: server.Client()}
	configured := source{URL: server.URL + "/" + secret + "?token=" + secret}
	_, err := client.comments(context.Background(), configured, 1)
	if err == nil || err.Error() != "上游弹幕接口返回 HTTP 429" {
		t.Fatalf("unexpected HTTP error: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = client.comments(ctx, configured, 1)
	if err != context.Canceled {
		t.Fatalf("unexpected cancellation: %v", err)
	}
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New(secret)
		},
	}
	defer transport.CloseIdleConnections()
	client = sourceClient{client: &http.Client{Transport: transport}}
	_, err = client.comments(context.Background(), configured, 1)
	if err == nil || err.Error() != "无法连接上游弹幕接口" {
		t.Fatalf("unexpected network error: %v", err)
	}
}

func assertUpstreamTimeout(t *testing.T, err error, want upstreamPhase, secret string) {
	t.Helper()
	var timeout upstreamTimeout
	if !errors.As(err, &timeout) || timeout.phase != want || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout in phase %d, got %v", want, err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "://") {
		t.Fatalf("timeout exposes upstream details: %v", err)
	}
}
