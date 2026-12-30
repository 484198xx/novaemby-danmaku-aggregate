package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestSelectOnlyVerifiedMatch(t *testing.T) {
	film, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", Name: "沙丘", OriginalTitle: "Dune", Year: 2021}, playbackHint{}, nil)
	withoutAlias, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", Name: "沙丘", Year: 2021}, playbackHint{}, nil)
	if !withoutAlias.Names[1].WithoutYear || !film.Names[2].Search {
		t.Fatal("the movie fallback must reserve one slot for search")
	}
	show, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Episode", SeriesName: "归途", SeasonNumber: num(2), EpisodeNumber: num(3)}, playbackHint{}, nil)
	for _, test := range []struct {
		label      string
		plan       matchPlan
		index      int
		candidates []sourceEpisode
		want       int64
	}{
		{"sparse positive", film, 0, []sourceEpisode{{ID: 1}}, 1},
		{"year collision", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘 (1984)"}, {ID: 2, AnimeTitle: "Dune (2021)【电影】from site"}}, 2},
		{"wrong year", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘", StartDate: "1984-01-01"}}, 0},
		{"year brackets", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘 [1984]"}}, 0},
		{"sequel", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘 2"}}, 0},
		{"unrelated title", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "星际穿越"}}, 0},
		{"unknown movie date", withoutAlias, 1, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘"}}, 0},
		{"verified bare title", withoutAlias, 1, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘", AirDate: "2021-12-01"}}, 1},
		{"search needs movie type", film, 2, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘", AirDate: "2021-12-01"}}, 0},
		{"wrong type", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘", Type: "tvseries"}}, 0},
		{"ambiguous", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘"}, {ID: 2, AnimeTitle: "沙丘"}}, 0},
		{"duplicate ID", film, 0, []sourceEpisode{{ID: 1, AnimeTitle: "沙丘"}, {ID: 1, AnimeTitle: "沙丘"}}, 1},
		{"wrong season", show, 0, []sourceEpisode{{ID: 1, AnimeTitle: "归途 第一季", Number: "3"}, {ID: 2, AnimeTitle: "归途 第二季", Number: "3"}}, 2},
		{"wrong episode", show, 0, []sourceEpisode{{ID: 1, Title: "第2话"}}, 0},
		{"no season in search", show, 1, []sourceEpisode{{ID: 1, AnimeTitle: "归途", Title: "第3集"}}, 0},
		{"wrong show in search", show, 1, []sourceEpisode{{ID: 1, AnimeTitle: "其他 第二季", Title: "第3集"}}, 0},
		{"exact search", show, 1, []sourceEpisode{{ID: 1, AnimeTitle: "归途 第二季(2022)【TV】from site", Title: "【站点】第3集"}}, 1},
		{"explicit search", show, 1, []sourceEpisode{{ID: 1, AnimeTitle: "归途", Title: "S02E03"}}, 1},
		{"ambiguous search", show, 1, []sourceEpisode{{ID: 1, AnimeTitle: "归途 S02", Number: "3"}, {ID: 2, AnimeTitle: "归途 S02", Number: "3"}}, 0},
	} {
		t.Run(test.label, func(t *testing.T) {
			got, reason := test.plan.selectMatch(test.plan.Names[test.index], test.candidates)
			if got.ID != test.want || (reason == "") != (test.want != 0) {
				t.Fatalf("match=%+v, reason=%q; want %d", got, reason, test.want)
			}
		})
	}
}

func TestRetryOnlyAnUnmatchedTitle(t *testing.T) {
	plan, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", Name: "译名", OriginalTitle: "Original", Year: 2022}, playbackHint{}, nil)
	for _, test := range []struct {
		label, first string
		status       int
		requests     int
		want         int64
		failed       bool
	}{
		{"first hit", `{"isMatched":true,"matches":[{"episodeId":1}]}`, 200, 1, 1, false},
		{"alternate", `{"isMatched":false,"matches":[{"episodeId":13}]}`, 200, 2, 2, false},
		{"no candidates", `{"success":true,"matches":[]}`, 200, 2, 2, false},
		{"rate limit", "{}", 429, 1, 0, true},
		{"outage", "{}", 502, 1, 0, true},
		{"application error", `{"success":false,"errorCode":429}`, 200, 1, 0, true},
		{"malformed", "{", 200, 1, 0, true},
		{"unknown response", "{}", 200, 1, 0, true},
	} {
		t.Run(test.label, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ FileName, MatchMode string }
				if r.URL.Path != "/api/v2/match" || json.NewDecoder(r.Body).Decode(&body) != nil || body.MatchMode != "fileNameOnly" {
					t.Error("invalid /match request")
				}
				n := requests.Add(1)
				if n == 1 {
					if body.FileName != "译名 (2022).mkv" {
						t.Error(body.FileName)
					}
					w.WriteHeader(test.status)
					fmt.Fprint(w, test.first)
				} else {
					if body.FileName != "Original (2022).mkv" {
						t.Error(body.FileName)
					}
					fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":"2","seasonId":9,"episodeNumber":1}]}`)
				}
			}))
			defer server.Close()
			result, err := (sourceClient{client: server.Client()}).identifyPlan(t.Context(), source{URL: server.URL}, plan)
			if (err != nil) != test.failed || result.episode.ID != test.want || result.attempts != test.requests || int(requests.Load()) != test.requests {
				t.Fatalf("got %+v, %v, calls=%d", result, err, requests.Load())
			}
		})
	}
}

func TestSearchGuardAndRequestLimit(t *testing.T) {
	plan, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", Name: "重逢", Year: 2022}, playbackHint{}, nil)
	for _, status := range []int{200, 404, 405, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var matches, searches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v2/match" {
					matches.Add(1)
					fmt.Fprint(w, `{"isMatched":false}`)
					return
				}
				q := r.URL.Query()
				if r.URL.Path != "/api/v2/search/episodes" || q.Get("anime") != "重逢" || q.Get("episode") != "movie" {
					t.Errorf("unexpected search: %s", r.URL)
				}
				searches.Add(1)
				w.WriteHeader(status)
				fmt.Fprint(w, `{"success":true,"animes":[{"animeTitle":"重逢","type":"movie","startDate":"1988-02-01","episodes":[{"episodeId":1}]},{"animeTitle":"重逢","type":"movie","startDate":"2022-01-01","episodes":[{"episodeId":2}]}]}`)
			}))
			defer server.Close()
			result, err := (sourceClient{client: server.Client()}).identifyPlan(t.Context(), source{URL: server.URL}, plan)
			if (status == 429) != (err != nil) || (status == 200) != (result.episode.ID == 2) || matches.Load() != 2 || searches.Load() != 1 {
				t.Fatalf("bad search outcome: %+v, err=%v", result, err)
			}
		})
	}
}

func TestAlternateNamesIsolateCacheAndDoNotLeakPaths(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.HasSuffix(r.URL.Path, "/comment/33") {
			fmt.Fprint(w, `{"comments":[{"p":"5,1,1","m":"播放成功"}]}`)
			return
		}
		var body struct{ FileName string }
		json.NewDecoder(r.Body).Decode(&body)
		if body.FileName == "Valid (2024).mkv" {
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":33}]}`)
		} else {
			fmt.Fprint(w, `{"isMatched":false}`)
		}
	}))
	defer server.Close()
	agg := newAggregator(t.TempDir(), sourceClient{client: server.Client()})
	var diag diagnosticLog
	sources := []source{{URL: server.URL + "/private-source"}}
	resolve := func(original string) int {
		m, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", Name: "同名", OriginalTitle: original, Year: 2024, Path: "/secret-folder/stream.mkv?token=secret-token"}, playbackHint{}, nil)
		items, err := agg.resolvePlan(diag.start(t.Context()), sources, "merge", m, -1, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}
	if resolve("Invalid") != 0 || resolve("Valid") != 1 || resolve("Valid") != 1 || calls.Load() != 6 {
		t.Fatalf("alternate title not isolated or cached: %d calls", calls.Load())
	}
	rows := diag.snapshot()
	var via bool
	for _, row := range rows {
		if row.Event == "aggregate.match.result" && row.Fields["matched"] == true {
			via = row.Fields["matchMethod"] == "原片名" && row.Fields["attempts"] == 2
		}
	}
	data, _ := json.Marshal(rows)
	if !via || strings.Contains(string(data), "secret-") || strings.Contains(string(data), "private-source") {
		t.Fatalf("diagnostics: %s", data)
	}
}

func TestDiagnosticTitlesReuseAndKeepSnapshotsImmutable(t *testing.T) {
	var log diagnosticLog
	trace(log.start(t.Context()), "playback.started", "开始播放", "itemId", "1", "mediaTitle", "第一集")
	trace(log.start(t.Context()), "playback.started", "开始播放", "itemId", "2", "mediaTitle", "序章")
	trace(log.start(t.Context()), "media.match", "识别完成", "itemId", "1", "mediaTitle", "剧名 S01E01", "titleSource", "媒体库剧名")
	before := log.snapshot()
	var calls []string
	lookup := func(_ context.Context, id string) (*sdk.Item, error) {
		calls = append(calls, id)
		return &sdk.Item{ID: id, Type: "Episode", SeriesName: "归途", SeasonNumber: num(2), EpisodeNumber: num(3)}, nil
	}
	log.fillPlaybackTitles(t.Context(), lookup)
	log.fillPlaybackTitles(t.Context(), lookup)
	after := log.snapshot()
	if !reflect.DeepEqual(calls, []string{"2"}) || before[0].Fields["mediaTitle"] != "第一集" || after[0].Fields["mediaTitle"] != "剧名 S01E01" || after[1].Fields["mediaTitle"] != "归途 S02E03" {
		t.Fatalf("lookups=%v, before=%v, after=%v", calls, before, after)
	}
}

func TestPlayerMatchUsesOnlyBasenameAndKeepsTheSelectedEpisode(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ FileName string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		switch calls.Add(1) {
		case 1:
			if input.FileName != "One Day S02E05.mkv" {
				t.Errorf("first request sent %q", input.FileName)
			}
			fmt.Fprint(w, `{"isMatched":true,"matches":[{"animeTitle":"One Day","animeId":31,"episodeNumber":5,"episodeId":88}]}`)
		default:
			t.Error("extra upstream request")
		}
	}))
	defer server.Close()
	p := &plugin{client: sourceClient{client: server.Client()}, compatIDs: newCompatIndex("")}
	sources := []source{{URL: server.URL}}
	r := &sdk.Request{Context: p.diagnostics.start(t.Context()), Body: []byte(`{"fileName":"https://secret.invalid/private/One.Day.S02E05.1080p.mkv?token=hidden"}`)}
	response := p.compatIdentify(sources, r)
	var result struct{ Matches []compatMatch }
	if response.Status != 200 || json.Unmarshal(response.Body, &result) != nil || len(result.Matches) != 1 {
		t.Fatalf("player response: %s", response.Body)
	}
	ref, index, ok := p.compatIDs.lookup(fmt.Sprint(result.Matches[0].EpisodeID), "episode", sources)
	if !ok || index != 0 || ref.UpstreamID != 88 || ref.Query != "One Day S02E05.mkv" {
		t.Fatalf("player selection: %+v", ref)
	}
	logs, _ := json.Marshal(p.diagnostics.snapshot())
	for _, secret := range []string{"secret.invalid", "private", "hidden", "One.Day"} {
		if strings.Contains(string(logs), secret) {
			t.Errorf("player diagnostics exposed %q", secret)
		}
	}
	for _, raw := range []string{"https://example.invalid/access-code?token=secret", "/a/b/", "https://host/"} {
		if got := mediaBase(raw, true); got != "" {
			t.Errorf("accepted non-media URL %q", got)
		}
	}
}
