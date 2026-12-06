package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestCompatVersionProbes(t *testing.T) {
	app := &plugin{}
	for _, route := range []string{compatPrefix + "/version", "/api/danmu-source/{key}/version"} {
		response := app.handleCompat(settings{}, &sdk.Request{Context: t.Context(), Route: route})
		var result struct {
			Success    bool   `json:"success"`
			ServerName string `json:"serverName"`
			ServerTime string `json:"serverTime"`
		}
		if err := json.Unmarshal(response.Body, &result); err != nil || response.Status != http.StatusOK || !result.Success || result.ServerName == "" {
			t.Fatalf("%s: invalid version response %d %+v, %v", route, response.Status, result, err)
		}
		if _, err := time.Parse(time.RFC3339, result.ServerTime); err != nil {
			t.Fatalf("%s: invalid server time %v", route, err)
		}
	}
}

func TestCompatDiagnosticsExcludeArbitraryErrorText(t *testing.T) {
	for _, test := range []struct {
		input error
		want  string
	}{
		{context.DeadlineExceeded, "查询超时"},
		{errors.New("上游弹幕接口返回 HTTP 429"), "上游 HTTP 429"},
		{errors.New("上游接口返回失败（代码 404）"), "上游 API 错误码 404"},
		{errors.New("上游弹幕接口返回 HTTP 429 https://source.invalid/private-token?anime=private-title"), "上游查询或聚合失败"},
		{errors.New("unrecognized error https://source.invalid/private-token?anime=private-title"), "上游查询或聚合失败"},
	} {
		if got := compatErrorReason(test.input); got != test.want {
			t.Fatalf("reason = %q, want %q", got, test.want)
		}
	}
}

func TestCompatDiagnosticsKeepTimeoutPhaseWithoutUpstreamAddress(t *testing.T) {
	var diagnostics diagnosticLog
	ctx := diagnostics.start(t.Context())
	for _, phase := range []upstreamPhase{upstreamHeaders, upstreamBody} {
		err := &url.Error{
			Op:  http.MethodPost,
			URL: "https://private-source.invalid/private-token?keyword=private-title",
			Err: upstreamTimeout{phase: phase},
		}
		traceCompatSource(ctx, "match", 0, 0, time.Now(), err)
	}
	entries := diagnostics.snapshot()
	if len(entries) != 2 || entries[0].Fields["reason"] != "等待上游弹幕接口响应头超时" ||
		entries[1].Fields["reason"] != "读取上游弹幕响应体超时" {
		t.Fatalf("timeout phases were not preserved: %+v", entries)
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, sensitive := range []string{".invalid", "private-token", "private-title", "https://"} {
		if strings.Contains(string(encoded), sensitive) {
			t.Fatalf("diagnostics leaked request data: %s", encoded)
		}
	}
}

func TestCompatKeepsSourceIDsDistinctAndResolvesAfterRestart(t *testing.T) {
	mux := http.NewServeMux()
	for _, prefix := range []string{"/first", "/second"} {
		mux.HandleFunc("GET "+prefix+"/api/v2/search/anime", func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"animes":[{"animeId":10,"bangumiId":"upstream-only-anime-id","animeTitle":"示例","startDate":"2026-04-02T00:00:00+08:00","rating":8.25,"isFavorited":true}]}`)
		})
		mux.HandleFunc("GET "+prefix+"/api/v2/bangumi/10", func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"bangumi":{"animeId":10,"bangumiId":"upstream-only-anime-id","animeTitle":"示例","rating":8.25,"isFavorited":true,"seasons":[{"id":"upstream-only-season-id","name":"第1季","airDate":"2026-04-02","episodeCount":8}],"episodes":[{"seasonId":"upstream-only-season-id","episodeId":100,"episodeTitle":"第2集","episodeNumber":"2A","airDate":"2026-04-09T00:00:00+08:00","url":"https://upstream.invalid/private-playback?token=private-key"}]}}`)
		})
	}
	mux.HandleFunc("GET /first/api/v2/comment/100", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"comments":[{"p":"3,1,16777215","m":"First"}]}`)
	})
	mux.HandleFunc("POST /first/api/v2/match", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the first source is selected and should not be matched again")
		w.WriteHeader(http.StatusBadRequest)
	})
	mux.HandleFunc("POST /second/api/v2/match", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			FileName string `json:"fileName"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.FileName != "示例 第2集" {
			t.Errorf("match input = %+v, %v", input, err)
		}
		io.WriteString(w, `{"isMatched":true,"matches":[{"episodeId":200}]}`)
	})
	mux.HandleFunc("GET /second/api/v2/comment/200", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"comments":[{"p":"6,1,16777215","m":"Second"}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	directory := t.TempDir()
	client := sourceClient{client: server.Client()}
	app := plugin{client: client, aggregator: newAggregator(directory, client), compatIDs: newCompatIndex(directory)}
	config := settings{sources: []source{{URL: server.URL + "/first"}, {URL: server.URL + "/second"}}, mode: "merge"}
	call := func(route string, query url.Values, params map[string]string) *sdk.Response {
		t.Helper()
		response := app.handleCompat(config, &sdk.Request{Context: t.Context(), Route: compatPrefix + route, Query: query, Params: params})
		if response.Status != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", route, response.Status, response.Body)
		}
		return response
	}
	var search struct {
		Animes []compatAnime `json:"animes"`
	}
	response := call("/search/anime", url.Values{"keyword": {"示例"}}, nil)
	if err := json.Unmarshal(response.Body, &search); err != nil || len(search.Animes) != 2 || search.Animes[0].ID == search.Animes[1].ID {
		t.Fatalf("search = %+v, %v", search, err)
	}
	for _, anime := range search.Animes {
		if anime.BangumiID != strconv.FormatInt(anime.ID, 10) || anime.StartDate == nil ||
			*anime.StartDate != "2026-04-02T00:00:00+08:00" || anime.Rating != 8.25 || !anime.IsFavorited {
			t.Fatalf("search metadata = %+v", anime)
		}
	}
	var detail struct {
		Bangumi compatBangumi `json:"bangumi"`
	}
	response = call("/bangumi/{animeId}", nil, map[string]string{"animeId": search.Animes[0].BangumiID})
	if err := json.Unmarshal(response.Body, &detail); err != nil || len(detail.Bangumi.Episodes) != 1 || detail.Bangumi.Episodes[0].Title != "第2集" {
		t.Fatalf("bangumi = %+v, %v", detail, err)
	}
	if detail.Bangumi.BangumiID != search.Animes[0].BangumiID || detail.Bangumi.Rating != 8.25 || !detail.Bangumi.IsFavorited || len(detail.Bangumi.Seasons) != 1 {
		t.Fatalf("bangumi metadata = %+v", detail.Bangumi)
	}
	season := detail.Bangumi.Seasons[0]
	if season.ID == "" || season.Name != "第1季" || season.EpisodeCount != 8 || season.AirDate == nil || *season.AirDate != "2026-04-02" {
		t.Fatalf("season metadata = %+v", season)
	}
	episode := detail.Bangumi.Episodes[0]
	if episode.SeasonID != season.ID || episode.Number != "2A" || episode.AirDate == nil || *episode.AirDate != "2026-04-09T00:00:00+08:00" {
		t.Fatalf("episode metadata = %+v", episode)
	}
	for _, private := range []string{"upstream-only-anime-id", "upstream-only-season-id", "https://upstream.invalid", "private-key"} {
		if strings.Contains(string(response.Body), private) {
			t.Fatalf("bangumi response leaked private upstream fields: %s", response.Body)
		}
	}
	if err := app.compatIDs.flush(); err != nil {
		t.Fatal(err)
	}
	app.compatIDs = newCompatIndex(directory)
	config.sources[0], config.sources[1] = config.sources[1], config.sources[0]
	id := map[string]string{"episodeId": strconv.FormatInt(detail.Bangumi.Episodes[0].ID, 10)}
	response = call("/comment/{episodeId}", nil, id)
	var result struct {
		Count    int             `json:"count"`
		Comments []compatComment `json:"comments"`
	}
	if err := json.Unmarshal(response.Body, &result); err != nil || result.Count != 2 || len(result.Comments) != 2 || result.Comments[0].Text != "First" || result.Comments[1].Text != "Second" {
		t.Fatalf("comments = %+v, %v", result, err)
	}
	response = call("/comment/{episodeId}", url.Values{"format": {"xml"}}, id)
	var document struct {
		Comments []string `xml:"d"`
	}
	if err := xml.Unmarshal(response.Body, &document); err != nil || strings.Join(document.Comments, ",") != "First,Second" {
		t.Fatalf("XML comments = %+v, %v", document, err)
	}
}
