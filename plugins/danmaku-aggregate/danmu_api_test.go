package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// The token-prefixed routes and response envelopes follow the danmu_api README
// and its dandan-api.js implementation. Both upstreams here are local fixtures.
func TestDanmuAPIAggregate(t *testing.T) {
	const title = "示例作品"
	const episode = "第2集"
	const fileName = "示例作品 S01E02.mkv"
	const tokenPrefix = "/fixture-access/api/v2"
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, payload string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}
	mux.HandleFunc("GET "+tokenPrefix+"/search/anime", func(w http.ResponseWriter, r *http.Request) {
		if value := r.URL.Query().Get("keyword"); value != title {
			t.Errorf("search keyword = %q, want %q", value, title)
		}
		write(w, `{"success":true,"errorCode":0,"errorMessage":"","animes":[{"animeId":123,"bangumiId":"","animeTitle":"示例作品","type":"tvseries","typeDescription":"电视剧","episodeCount":6}]}`)
	})
	mux.HandleFunc("GET "+tokenPrefix+"/search/episodes", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("anime") != title || r.URL.Query().Get("episode") != "2" {
			t.Error("episode search did not forward the anime and episode parameters")
		}
		write(w, `{"success":true,"errorCode":0,"errorMessage":"","animes":[{"animeId":123,"animeTitle":"示例作品","type":"tvseries","typeDescription":"电视剧","episodes":[{"episodeId":"10002","episodeTitle":"第2集","url":"https://example.invalid/episode-2"}]}]}`)
	})
	mux.HandleFunc("GET "+tokenPrefix+"/bangumi/123", func(w http.ResponseWriter, _ *http.Request) {
		write(w, `{"success":true,"errorCode":0,"errorMessage":"","bangumi":{"animeId":123,"animeTitle":"示例作品","type":"tvseries","seasons":[],"episodes":[{"episodeId":10002,"episodeTitle":"第2集","episodeNumber":"2","url":"https://example.invalid/episode-2"}]}}`)
	})
	match := func(r *http.Request) {
		var input struct {
			FileName string `json:"fileName"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.FileName != fileName {
			t.Errorf("match input = %+v, error = %v", input, err)
		}
	}
	mux.HandleFunc("POST "+tokenPrefix+"/match", func(w http.ResponseWriter, r *http.Request) {
		match(r)
		write(w, `{"success":true,"errorCode":0,"errorMessage":"","isMatched":true,"matches":[{"animeId":123,"animeTitle":"示例作品","episodeId":10002,"episodeTitle":"第2集","type":"tvseries","typeDescription":"电视剧","shift":0,"url":"https://example.invalid/episode-2"}]}`)
	})
	checkFormat := func(r *http.Request) {
		if format := r.URL.Query().Get("format"); format != "json" {
			t.Errorf("comment format = %q, want json", format)
		}
	}
	mux.HandleFunc("GET "+tokenPrefix+"/comment/10002", func(w http.ResponseWriter, r *http.Request) {
		checkFormat(r)
		write(w, `{"count":2,"comments":[{"p":"8.125,5,16711680,[B站]","m":"第一个源","cid":0,"like":1},{"p":"12.25,1,16777215,[腾讯]","m":"重复弹幕","cid":1}]}`)
	})
	mux.HandleFunc("POST /second/api/v2/match", func(w http.ResponseWriter, r *http.Request) {
		match(r)
		write(w, `{"success":true,"isMatched":true,"matches":[{"animeId":456,"episodeId":20002}]}`)
	})
	mux.HandleFunc("GET /second/api/v2/comment/20002", func(w http.ResponseWriter, r *http.Request) {
		checkFormat(r)
		write(w, `{"count":2,"comments":[{"p":"12.4,1,16777215,[爱奇艺]","m":"重复弹幕","cid":0},{"p":"18.5,4,65280,[爱奇艺]","m":"第二个源","cid":1}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	sources, err := parseSources("danmu_api | " + server.URL + "/fixture-access\n备用 | " + server.URL + "/second/api/v2/")
	if err != nil || len(sources) != 2 {
		t.Fatalf("configured sources = %+v, error = %v", sources, err)
	}
	client := sourceClient{client: server.Client()}
	ctx := t.Context()
	animes, err := client.search(ctx, sources[0], title)
	if err != nil || len(animes) != 1 || animes[0].ID != 123 || animes[0].Title != title || animes[0].EpisodeCount != 6 {
		t.Fatalf("search = %+v, error = %v", animes, err)
	}
	episodes, err := client.episodes(ctx, sources[0], title, "2")
	if err != nil || len(episodes) != 1 || episodes[0].ID != 10002 || episodes[0].Title != episode {
		t.Fatalf("episode search = %+v, error = %v", episodes, err)
	}
	anime, detailEpisodes, err := client.bangumi(ctx, sources[0], 123)
	if err != nil || anime.Title != title || len(detailEpisodes) != 1 || detailEpisodes[0].ID != 10002 {
		t.Fatalf("detail = %+v, episodes = %+v, error = %v", anime, detailEpisodes, err)
	}
	merged, err := newAggregator(t.TempDir(), client).resolve(ctx, sources, "merge", fileName)
	want := []comment{
		{Time: 8.125, Mode: 5, Color: 16711680, Text: "第一个源"},
		{Time: 12.25, Mode: 1, Color: 16777215, Text: "重复弹幕"},
		{Time: 18.5, Mode: 4, Color: 65280, Text: "第二个源"},
	}
	if err != nil || !reflect.DeepEqual(merged, want) {
		t.Fatalf("aggregated comments = %+v, error = %v, want %+v", merged, err, want)
	}
}
