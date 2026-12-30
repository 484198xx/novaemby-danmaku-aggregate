package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestCleanWorkNamesAndRetainMovieIdentity(t *testing.T) {
	for _, tc := range []struct {
		label string
		year  int
		want  []string
	}{
		{"《春潮》（国语版）", 2020, []string{"春潮"}},
		{"《遠方》 (2018) [简繁中字]", 2018, []string{"遠方", "远方"}},
		{"尋夢環遊記 (Coco)", 2017, []string{"尋夢環遊記", "Coco"}},
		{"天外 / 原野 / Outer", 2021, []string{"天外", "原野", "Outer"}},
		{"The Office (US)", 2017, []string{"The Office (US)"}},
		{"ＡＢＣ　１９８４", 2020, []string{"ABC 1984"}},
		{"1917", 2019, []string{"1917"}},
		{"Blade Runner 2049", 2017, []string{"Blade Runner 2049"}},
		{"慶餘年", 2019, []string{"慶餘年", "庆余年"}},
		{"[字幕组] 春风 (高清) (2020)", 2020, []string{"春风"}},
		{"第一部：序章 (2022)", 2022, []string{"第一部：序章"}},
		{"劇場版 の 物語", 2020, []string{"劇場版 の 物語"}},
		{"2001: A Space Odyssey", 1968, []string{"2001: A Space Odyssey"}},
		{"双城 (1982)", 2022, nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", Name: tc.label, Year: tc.year}, playbackHint{}, nil)
			var got []string
			for _, name := range p.Names {
				if !name.Search && !name.WithoutYear {
					got = append(got, name.Title)
				}
			}
			if !slices.Equal(got, tc.want) || len(p.Names) > maxMatchNames {
				t.Fatalf("%+v, want %q", p.Names, tc.want)
			}
		})
	}
	for _, label := range []string{"影 / 名 / /var/private/movie.mkv", "影 / 名 / auth＝secret", "影 / 另一部 / https://private.invalid/file", "影 / 名 / tok\u200ben=secret", "影／private／name.mkv", "影 / 名 / name%2Fprivate"} {
		if got := libraryLabel(label); got != "" {
			t.Errorf("unsafe label retained: %q", got)
		}
	}
}

func TestFilenameAndSeasonEvidence(t *testing.T) {
	for _, tc := range []struct {
		label, path, title string
		season             *int
		want               string
	}{
		{"cross", "River.Bend.2x03.1080p.mkv", "", nil, "River Bend S02E03.mkv"},
		{"repeat", "Joy of Life (高清) (2019) - S01E01 - Episode 1 [WEBDL-2160p].mkv", "", nil, "Joy of Life S01E01.mkv"},
		{"english", "Autumn 2nd Season EP3.mkv", "", nil, "Autumn S02E03.mkv"},
		{"fullwidth", "山海 Ｓ０２Ｅ１１.strm", "", nil, "山海 S02E11.mkv"},
		{"round", "山海 第二季 第十六回.strm", "", nil, "山海 S02E16.mkv"},
		{"issue", "山海 第二季 第12期.mp4", "", nil, "山海 S02E12.mkv"},
		{"team", "[字幕组] 星海 - 05 [1080p].mkv", "", num(3), "星海 S03E05.mkv"},
		{"bracket", "[Team] 星海 [03] [1080p].mkv", "星海", num(1), "星海 S01E03.mkv"},
		{"part", "风 第三部 第三集.mkv", "", nil, "风 S03E03.mkv"},
		{"number", "02.strm", "星海", num(1), "星海 S01E02.mkv"},
		{"dot", "星海.32.strm", "星海", num(1), "星海 S01E32.mkv"},
		{"dash", "星海-33.mp4", "星海", num(1), "星海 S01E33.mkv"},
		{"underscore", "星海_31.mkv", "星海", num(1), "星海 S01E31.mkv"},
		{"no-season", "星海_31.mkv", "星海", nil, ""},
		{"audio", "星海.5.1.mkv", "星海", num(1), ""},
		{"date", "星海 2024-02-03.mkv", "星海", num(1), ""},
		{"quality", "星海.1080p.mkv", "星海", num(1), ""},
		{"multi", "星海 1x03-04.mkv", "星海", nil, ""},
		{"season-only", "星海 Season 2.mkv", "星海", nil, ""},
		{"inconsistent", "星海 - 第二季 S03E04.mkv", "星海", nil, ""},
		{"file-other-show", "另一部.05.mkv", "星海", num(1), ""},
		{"date-only", "20241219.mkv", "星海", num(1), ""},
		{"special", "星海.SP03.mkv", "星海", num(1), ""},
		{"extra", "星海.预告片.03.mkv", "星海", num(1), ""},
		{"episode-decimal", "星海.S02E03.5.mkv", "星海", num(2), ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			item := sdk.Item{Type: "Episode", SeriesName: tc.title, SeasonNumber: tc.season, Path: "/private-folder/" + tc.path}
			m, reason := mediaMatchPlan(t.Context(), &item, playbackHint{}, nil)
			var got string
			if len(m.Names) > 0 {
				got = m.Names[0].FileName
			}
			if got != tc.want {
				t.Errorf("got %q want %q, %q", got, tc.want, reason)
			}
		})
	}
}

func TestSeasonNameMustBelongToTheRightShow(t *testing.T) {
	ep := sdk.Item{ID: "5", Type: "Episode", SeriesID: "7", SeriesName: "四季", SeasonID: "8", EpisodeNumber: num(2)}
	for _, tc := range []struct {
		name, series string
		season       *int
		want         int
	}{
		{"第二季", "7", nil, 2}, {"Season 4", "7", nil, 4}, {"春", "7", nil, -1}, {"Season 2", "9", nil, -1}, {"Season 0", "7", nil, 0}, {"第三季", "7", num(4), 4},
	} {
		m, _ := mediaMatchPlan(t.Context(), &ep, playbackHint{}, func(_ context.Context, id string) (*sdk.Item, error) {
			return &sdk.Item{ID: id, Type: "Season", SeriesID: tc.series, SeasonNumber: tc.season, Name: tc.name}, nil
		})
		if m.Season != tc.want || (len(m.Names) == 0) != (tc.want < 0) {
			t.Errorf("%+v: got %+v", tc, m)
		}
	}
}

func TestYearSuffixPriorityLearnsOnlyFromUsefulComments(t *testing.T) {
	var lock sync.Mutex
	var seen []string
	var reads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		switch r.URL.Path {
		case "/api/v2/match":
			var input struct{ FileName string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				return
			}
			seen = append(seen, input.FileName)
			if input.FileName == "心海.2024.mkv" {
				fmt.Fprint(w, `{"success":true,"isMatched":true,"matches":[{"episodeId":5,"type":"movie","animeTitle":"心海(2024)【电影】from qq"}]}`)
			} else {
				fmt.Fprint(w, `{"success":true,"errorCode":0,"errorMessage":"","isMatched":false,"matches":[]}`)
			}
		case "/api/v2/comment/5":
			reads++
			if reads == 1 {
				fmt.Fprint(w, `{"comments":[]}`)
				return
			}
			fmt.Fprintf(w, `{"comments":[{"p":"1,1,1","m":"version-%d"}]}`, reads)
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	plan, _ := mediaMatchPlan(t.Context(), &sdk.Item{Type: "Movie", ID: "3", Name: "心海", Year: 2024}, playbackHint{}, nil)
	agg := newAggregatorWithCachePolicy(t.TempDir(), sourceClient{client: server.Client()}, false, aggregateCacheTTL)
	for i := 1; i <= 3; i++ {
		results, err := agg.resolvePlan(t.Context(), []source{{URL: server.URL}}, "merge", plan, -1, 0)
		if err != nil || i == 1 && len(results) != 0 || i > 1 && (len(results) != 1 || results[0].Text != fmt.Sprintf("version-%d", i)) {
			t.Fatalf("run %d: %+v %v", i, results, err)
		}
	}
	lock.Lock()
	defer lock.Unlock()
	if reads != 3 || !slices.Equal(seen, []string{"心海 (2024).mkv", "心海.2024.mkv", "心海 (2024).mkv", "心海.2024.mkv", "心海.2024.mkv"}) {
		t.Fatalf("unexpected requests %q, %d reads", seen, reads)
	}
	if other, used, _ := agg.history.order("other", plan); used || strings.Contains(other.Names[0].FileName, ".2024.") {
		t.Fatal("source hints crossed sources")
	}
}

func TestStrictEvidenceForAutomaticMatching(t *testing.T) {
	film := matchPlan{Kind: "movie", Year: 2022}
	film.addTitle("长风", "媒体库片名")
	film.addTitle("Long Wind", "原片名")
	film.addSearch()
	makePlan := func(season int) matchPlan {
		p := matchPlan{Kind: "episode", Season: season, Episode: 3}
		p.addTitle("长风", "媒体库剧名")
		p.addSearch()
		return p
	}
	one, two, special := makePlan(1), makePlan(2), makePlan(0)
	for _, tc := range []struct {
		label      string
		p          matchPlan
		search, ok bool
		ep         sourceEpisode
	}{
		{"unrelated Han", film, false, false, sourceEpisode{AnimeTitle: "长夜 (2022)"}},
		{"unrelated Latin original", film, false, false, sourceEpisode{AnimeTitle: "Lost World (2022)"}},
		{"movie original", film, true, true, sourceEpisode{AnimeTitle: "Long Wind (2022)【电影】from qq", Type: "movie"}},
		{"date clash", film, false, false, sourceEpisode{AnimeTitle: "长风 (2022)", Year: "2015"}},
		{"fully identified suggestion", film, false, true, sourceEpisode{AnimeTitle: "長風", Year: "2022", Type: "movie", Suggested: true}},
		{"not confirmed as movie", film, false, false, sourceEpisode{AnimeTitle: "長風", Year: "2022", Suggested: true}},
		{"missing year", film, false, false, sourceEpisode{AnimeTitle: "長風", Type: "movie", Suggested: true}},
		{"alternate from source", film, true, true, sourceEpisode{AnimeTitle: "The Gale", Aliases: []string{"長風"}, Year: "2022", Type: "movie"}},
		{"conflicting year on alias", film, true, false, sourceEpisode{AnimeTitle: "The Gale", Aliases: []string{"長風 (2019)"}, Year: "2022", Type: "movie"}},
		{"sequel claims same alias", film, false, false, sourceEpisode{AnimeTitle: "长风2 (2022)", Aliases: []string{"长风"}}},
		{"preview", film, false, false, sourceEpisode{AnimeTitle: "长风", Title: "【内地】预告片"}},
		{"incorrect title type", film, false, false, sourceEpisode{AnimeTitle: "长风", TypeDescription: "电视剧"}},
		{"single sparse", film, false, true, sourceEpisode{}},
		{"zero info suggestion", film, false, false, sourceEpisode{Suggested: true}},
		{"first season omitted", one, true, true, sourceEpisode{AnimeTitle: "长风(2020)【电视剧】from iqiyi", Type: "tvseries", Title: "【爱奇艺】03"}},
		{"omitted type and season", one, true, false, sourceEpisode{AnimeTitle: "长风", Title: "第3话"}},
		{"unresolved ID", one, true, false, sourceEpisode{AnimeTitle: "长风", Type: "tvseries", SeasonID: "2", Title: "第3集"}},
		{"season missing in suggestion", one, false, false, sourceEpisode{AnimeTitle: "长风", Type: "tvseries", Title: "第3集", Suggested: true}},
		{"season missing in second", two, true, false, sourceEpisode{AnimeTitle: "长风", Type: "tvseries", Title: "第3集"}},
		{"season ID alone", two, true, false, sourceEpisode{AnimeTitle: "长风", SeasonID: "2", Title: "第3集"}},
		{"season ID with name", two, true, true, sourceEpisode{AnimeTitle: "长风", SeasonID: "9", SeasonName: "第2季", Number: "EP3"}},
		{"two different seasons", two, false, false, sourceEpisode{AnimeTitle: "长风第二季", SeasonNumber: "1", Title: "第3话"}},
		{"different series season", two, false, false, sourceEpisode{AnimeTitle: "长风", SeasonNumber: "2", SeriesSeason: "1", Number: "3"}},
		{"wrong text episode", two, false, false, sourceEpisode{AnimeTitle: "长风", SeasonNumber: "2", Title: "【站点】04", Number: "3"}},
		{"wrong numeric episode", two, false, false, sourceEpisode{AnimeTitle: "长风", Title: "第3集", Number: "EP04"}},
		{"wrong number portion", two, false, false, sourceEpisode{AnimeTitle: "长风", Number: "3.5"}},
		{"preview of episode", two, false, false, sourceEpisode{AnimeTitle: "长风", Title: "第3期 看点预告"}},
		{"multiple", two, false, false, sourceEpisode{AnimeTitle: "长风", Title: "第3-4集"}},
		{"same episode fields", two, true, true, sourceEpisode{AnimeTitle: "長風", Title: "【腾讯】第3期", Number: "3.0", SeasonNumber: "S02"}},
		{"same regular suggestion", two, false, true, sourceEpisode{AnimeTitle: "长风 第二季", Title: "第3回", Type: "tvseries", Suggested: true}},
		{"standalone episode in name", two, true, true, sourceEpisode{AnimeTitle: "长风 S02E03", Type: "tvseries"}},
		{"normal rejects extra", two, false, false, sourceEpisode{AnimeTitle: "长风", Title: "SP03"}},
		{"special", special, false, true, sourceEpisode{AnimeTitle: "长风", Title: "SP03"}},
		{"special label", special, false, true, sourceEpisode{AnimeTitle: "长风 特别篇", Title: "第3集"}},
		{"special cannot be regular", special, false, false, sourceEpisode{AnimeTitle: "长风", Title: "第3集", Type: "tvseries"}},
		{"series numbered sequel", one, false, false, sourceEpisode{AnimeTitle: "长风2", Title: "第3集"}},
		{"explicit part", two, true, true, sourceEpisode{AnimeTitle: "长风 Part 2", Title: "第3集", Type: "tvseries"}},
		{"roman numeral", two, true, true, sourceEpisode{AnimeTitle: "长风 Ⅱ", Title: "第3话", Type: "tvseries"}},
		{"no part II as first season", one, false, false, sourceEpisode{AnimeTitle: "长风 Part 2", Title: "第3集"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			n := tc.p.Names[0]
			if tc.search {
				n = tc.p.Names[len(tc.p.Names)-1]
			}
			ep := tc.ep
			ep.ID = 7
			got, reason := tc.p.selectMatch(n, []sourceEpisode{ep})
			if (got.ID == 7) != tc.ok || (reason == "") != tc.ok {
				t.Fatalf("matched %d: %s", got.ID, reason)
			}
		})
	}
}

func TestOptionalMetadataDecodingRespectsSeasonIDs(t *testing.T) {
	var a upstreamAnime
	if err := json.Unmarshal([]byte(`{"animeTitle":"风云","aliases":["风雲","/private/secret","token=secret"],"type":"tvseries","seasons":[{"id":90,"name":"Season 2"},{"id":"2","name":"Season 1"}],"episodes":[{"episodeId":"1","seasonId":2,"episodeNumber":"03"},{"episodeId":2,"seasonId":"90","episodeNumber":"3.0"},{"episodeId":3,"seasonId":4,"episodeNumber":3}]}`), &a); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.Aliases, []string{"风雲"}) {
		t.Fatalf("bad aliases %q", a.Aliases)
	}
	p := matchPlan{Kind: "episode", Season: 2, Episode: 3}
	p.addTitle("風雲", "媒体库剧名")
	p.addSearch()
	episodes := a.episodes()
	got, _ := p.selectMatch(p.Names[1], episodes)
	if got.ID != 2 || episodes[1].SeasonID != "90" || episodes[0].SeasonName != "Season 1" || episodes[2].SeasonName != "" {
		t.Fatalf("join error: %+v", episodes)
	}
	if err := json.Unmarshal([]byte(`{"animeTitle":"风云","aliases":{"en":"Clouds"}}`), &upstreamAnime{}); err != nil {
		t.Errorf("unexpected alias format broke lookup: %v", err)
	}
}

func TestSearchRemembersLocallyResolvedParentAlias(t *testing.T) {
	const private = "other-local-name"
	lookup := func(ctx context.Context, id string) (*sdk.Item, error) {
		return &sdk.Item{Type: "Series", ID: id, Name: "漫游 / Journey", OriginalTitle: "漫游"}, nil
	}
	p, _ := mediaMatchPlan(t.Context(), &sdk.Item{ID: "51", Type: "Episode", SeriesName: "漫游", SeriesID: "90", SeasonNumber: num(2), EpisodeNumber: num(3)}, playbackHint{}, lookup)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/search/episodes" {
			fmt.Fprint(w, `{"success":true,"animes":[{"animeTitle":"Journey 第二季(2022)【TV动画】from qq","type":"tvseries","aliases":["other-local-name"],"episodes":[{"episodeTitle":"【qq】第3集","episodeId":18}]}]}`)
			return
		}
		fmt.Fprint(w, `{"isMatched":false,"matches":[]}`)
	}))
	defer server.Close()
	r, err := (sourceClient{client: server.Client()}).identifyPlan(t.Context(), source{URL: server.URL}, p)
	if err != nil || r.episode.ID != 18 || r.attempts != 3 || !r.name.Search || r.calls[1].Name != "Journey S02E03.mkv" || r.calls[2].Basis != "剧名、季号和集号一致" {
		t.Fatalf("%+v %v", r, err)
	}
	b, _ := json.Marshal(r.calls)
	if strings.Contains(string(b), private) || p.Names[1].Title != "" {
		t.Fatalf("a source's local work leaked to the shared plan or log: %+v %s", p.Names, b)
	}
}

func TestStrictNegativeResponseAndMultipleStrongSuggestions(t *testing.T) {
	show := matchPlan{Kind: "episode", Season: 2, Episode: 3}
	show.addTitle("归途", "媒体库剧名")
	ep := sourceEpisode{ID: 1, AnimeTitle: "归途", SeasonNumber: "第二季", Number: "第3话", Type: "tvseries", Suggested: true}
	other := ep
	other.ID = 2
	mismatch := ep
	mismatch.ID = 3
	mismatch.Number = "第四集"
	for _, tc := range []struct {
		plan matchPlan
		eps  []sourceEpisode
		want int64
	}{
		{show, []sourceEpisode{ep, other}, 0},
		{show, []sourceEpisode{ep, mismatch}, 1},
		{show, []sourceEpisode{mismatch, ep}, 1},
		{show, []sourceEpisode{mismatch}, 0},
		{singleMatch("data.mkv"), []sourceEpisode{ep}, 0},
	} {
		got, why := tc.plan.selectMatch(tc.plan.Names[0], tc.eps)
		if got.ID != tc.want {
			t.Fatalf("%v matched %d instead of %d (%s)", tc.eps, got.ID, tc.want, why)
		}
	}
}
