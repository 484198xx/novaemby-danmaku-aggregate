package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestKnownIssueRequiresUniqueVerifiedCatalogEntry(t *testing.T) {
	plan := issueTestPlan(t, sdk.Item{Name: "第1期"})
	plan.Episode = 1
	search := plan.Names[1]
	if !search.Search || !search.catalog {
		t.Fatal("a local issue must reserve a directory lookup")
	}
	good := func() upstreamAnime {
		return issueListing("第3期", "第1期预告", "第1期纯享", "第1期花絮", "第1期加更版",
			"第1期先导", "第1期预热", "第2期", "2026-11-28 第一 期：启程")
	}
	for _, tc := range []struct {
		name    string
		change  func(*upstreamAnime)
		want    int64
		missing bool
	}{
		{"reversed with extras", func(*upstreamAnime) {}, 908, false},
		{"another platform shares the same issue", func(a *upstreamAnime) {
			a.Episodes[0].Title = "【qq】第1期"
		}, 0, false},
		{"only other issues and extras", func(a *upstreamAnime) { a.Episodes = a.Episodes[:8] }, 0, true},
		{"missing issue", func(a *upstreamAnime) { a.Episodes[8].Title = "第1集" }, 0, true},
		{"episode field is an issue", func(a *upstreamAnime) { a.Episodes[8].Title = "启程"; a.Episodes[8].Number = "第1期" }, 908, false},
		{"first row is the wrong issue", func(a *upstreamAnime) { a.Episodes[8].Title = "第2期" }, 0, true},
		{"split only", func(a *upstreamAnime) { a.Episodes[8].Title = "第1期（上）" }, 0, false},
		{"conflicting explicit episode", func(a *upstreamAnime) { a.Episodes[8].Number = "3" }, 0, false},
		{"conflicting season", func(a *upstreamAnime) { a.SeasonNumber = "2" }, 0, false},
		{"unidentified season", func(a *upstreamAnime) { a.Episodes[8].SeasonID = "55" }, 0, false},
		{"wrong series", func(a *upstreamAnime) { a.Title = "相似的其他节目" }, 0, false},
		{"sequel with alias", func(a *upstreamAnime) { a.Title = "沿途旅行 2"; a.Aliases = upstreamAliases{"沿途旅行"} }, 0, false},
		{"wrong type", func(a *upstreamAnime) { a.Type = "movie" }, 0, false},
		{"no type", func(a *upstreamAnime) { a.Type = "" }, 0, false},
		{"same id recycled", func(a *upstreamAnime) { a.Episodes[0].ID = a.Episodes[8].ID }, 0, false},
		{"invalid id", func(a *upstreamAnime) { a.Episodes[8].ID = "0" }, 0, false},
		{"over limit", func(a *upstreamAnime) { a.Episodes = append(a.Episodes, make([]upstreamEpisode, maxIssueCatalog)...) }, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := good()
			tc.change(&a)
			got := plan.findRequestedIssue(search, []upstreamAnime{a})
			if got.episode.ID != tc.want || got.missing != tc.missing || (got.reason == "") != (tc.want != 0) {
				t.Fatalf("got id %d, missing %v (%s)", got.episode.ID, got.missing, got.reason)
			}
		})
	}
	if v := plan.findRequestedIssue(search, []upstreamAnime{good(), good()}); v.episode.ID != 0 || v.missing {
		t.Fatal("ambiguous multi-platform response")
	}
	if v := plan.findRequestedIssue(search, nil); v.episode.ID != 0 || v.missing {
		t.Fatal("a missing catalog is not a healthy empty result")
	}
	if v := plan.findRequestedIssue(search, []upstreamAnime{}); !v.missing {
		t.Fatal("an explicit empty result can be retried with a new title")
	}
	plan.rejectedIssues = rejectedIssues{908: true}
	if v := plan.findRequestedIssue(search, []upstreamAnime{good()}); v.episode.ID != 0 || v.missing {
		t.Fatal("an ID with conflicting metadata must not be reused")
	}
}

func TestKnownSplitIssueMustAgreeWithIndependentOrder(t *testing.T) {
	a := issueListing("第1期", "第2期", "第3期上", "第3期下", "第4期上", "第4期下")
	for _, tc := range []struct {
		local string
		want  int64
	}{
		{"第4期（下）", 905}, {"第4期（上）", 0}, {"第4期", 0},
	} {
		p := issueTestPlan(t, sdk.Item{Name: tc.local})
		r := p.findRequestedIssue(p.Names[1], []upstreamAnime{a})
		if r.episode.ID != tc.want || r.missing {
			t.Fatalf("%s: got %d (%s)", tc.local, r.episode.ID, r.reason)
		}
	}
}

func TestLocalIssuePreservesFirstMatchAndAttemptLimit(t *testing.T) {
	p := matchPlan{Kind: "episode", native: true, Season: 1, Episode: 1, Issue: issueLabel{Number: 1}}
	for _, title := range []string{"旅行日记", "旅行日誌", "旅行手记"} {
		p.addTitle(title, "媒体库剧名")
	}
	p.addSearch()
	if len(p.Names) != maxMatchNames || !p.Names[2].catalog || p.Names[0].Search || p.Names[2].Title != p.Names[0].Title {
		t.Fatalf("unexpected attempt order %+v", p.Names)
	}
	other := p
	other.Issue = issueLabel{}
	other.Names = append([]matchName(nil), p.Names[:2]...)
	other.addSearch()
	var history matchHistory
	history.record("local", other, other.Names[2], true)
	ordered, preferred, _ := history.order("local", p)
	if preferred || ordered.Names[0].Search {
		t.Fatal("a preferred episode filter should not promote a catalog")
	}
	history.observeSearch("local", http.StatusMethodNotAllowed)
	ordered, _, skipped := history.order("local", p)
	if !skipped || len(ordered.Names) != 2 {
		t.Fatal("unsupported catalog must respect the search cooldown")
	}
}

func TestKnownIssueFallbackWithUnhealthySources(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ai, reads int32
	}{
		{"catalog", 0, 1}, {"missing", 1, 1}, {"wrong issue", 1, 0},
		{"missing issue", 1, 0}, {"recycled", 1, 0}, {"wrong part", 1, 0},
		{"duplicate", 0, 0}, {"unsupported", 0, 0}, {"disabled", 0, 0},
		{"partial", 0, 0}, {"empty page", 0, 0}, {"invalid", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var models, tries, catalogs, retries, reads, offline atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path
				raw, _ := io.ReadAll(r.Body)
				switch {
				case path == "/v1/chat/completions":
					models.Add(1)
					var body struct{ Messages []struct{ Content string } }
					if json.Unmarshal(raw, &body) != nil || len(body.Messages) != 2 ||
						body.Messages[1].Content != `{"title":"沿途旅行","type":"episode"}` {
						t.Error("sent unexpected data to the model")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"title\":\"星光旅行\"}"}}]}`)
				case strings.HasPrefix(path, "/busy/"):
					offline.Add(1)
					w.WriteHeader(http.StatusTooManyRequests)
				case strings.HasSuffix(path, "/match"):
					if strings.Contains(string(raw), "星光旅行 S01E01.mkv") {
						retries.Add(1)
						id, label := 810, "第1期"
						switch tc.name {
						case "wrong issue":
							label = "第3期"
						case "missing issue":
							label = "第1集"
						case "recycled":
							id = 900
						case "wrong part":
							label = "第1期下"
						}
						fmt.Fprintf(w, `{"isMatched":true,"matches":[{"episodeId":%d,"animeTitle":"星光旅行","aliases":["沿途旅行"],"type":"综艺","episodeTitle":"%s"}]}`, id, label)
						return
					}
					tries.Add(1)
					fmt.Fprint(w, `{"isMatched":true,"matches":[{"episodeId":804,"animeTitle":"沿途旅行","type":"综艺","episodeTitle":"第1期至第2期"}]}`)
				case strings.HasSuffix(path, "/search/episodes"):
					catalogs.Add(1)
					if r.URL.Query().Has("episode") || r.URL.Query().Get("anime") != "沿途旅行" {
						t.Error("filtered by an unreliable episode number")
					}
					a := issueListing("第3期", "第1期预告", "第1期加更")
					switch tc.name {
					case "catalog", "partial":
						a = issueListing("第3期", "第1期预告", "第1期")
					case "empty page":
						fmt.Fprint(w, `{"success":true,"animes":[],"hasMore":1}`)
						return
					case "invalid":
						fmt.Fprint(w, `{"success":true}`)
						return
					case "duplicate":
						a = issueListing("第3期", "第1期", "第1期")
					case "unsupported":
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"success": true, "hasMore": tc.name == "partial", "animes": []upstreamAnime{a}})
				case strings.HasSuffix(path, "/comment/902") && tc.name == "catalog" || strings.HasSuffix(path, "/comment/810") && tc.name == "missing":
					reads.Add(1)
					fmt.Fprint(w, `{"comments":[{"p":"1,1,1","m":"confirmed"}]}`)
				default:
					t.Errorf("unexpected read %s", path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			sources := []source{{URL: srv.URL + "/busy"}, {URL: srv.URL + "/healthy"}}
			a := newAggregatorWithCachePolicy(t.TempDir(), sourceClient{client: srv.Client(), limiter: newSourceLimiter(sources)}, false, aggregateCacheTTL)
			if tc.name != "disabled" {
				a.setTitleAI(titleAISettings{endpoint: srv.URL + "/v1/chat/completions", model: "mock"})
				defer a.setTitleAI(titleAISettings{})
			}
			item := &sdk.Item{Type: "Episode", Name: "第1期", SeriesName: "沿途旅行", SeasonNumber: num(1), EpisodeNumber: num(1)}
			p, why := mediaMatchPlan(t.Context(), item, playbackHint{}, nil)
			if why != "" {
				t.Fatal(why)
			}
			log := &diagnosticLog{}
			got, err := a.resolvePlan(log.start(t.Context()), sources, "progressive", p, -1, 0)
			if err != nil || int32(len(got)) != tc.reads || reads.Load() != tc.reads || models.Load() != tc.ai ||
				retries.Load() != tc.ai || offline.Load() != 1 || tries.Load() != 1 || catalogs.Load() != 1 {
				t.Fatalf("err %v comments %d, reads %d, calls %d, retries %d, busy %d, matches %d, directories %d",
					err, len(got), reads.Load(), models.Load(), retries.Load(), offline.Load(), tries.Load(), catalogs.Load())
			}
			var decisions int
			for _, row := range log.snapshot() {
				switch row.Event {
				case "aggregate.ai.started":
					decisions++
					if tc.ai != 1 || row.Fields["eligibleSourceCount"] != 1 || row.Fields["excludedSourceCount"] != 1 || !strings.Contains(fmt.Sprint(row.Fields["reason"]), "第1期") {
						t.Fatal(row.Fields)
					}
				case "aggregate.ai.skipped":
					decisions++
					unavailable := tc.name == "unsupported" || tc.name == "partial" || tc.name == "invalid" || tc.name == "empty page"
					if tc.ai != 0 || unavailable && !strings.Contains(fmt.Sprint(row.Fields["reason"]), "目录不可用") {
						t.Fatal(row.Fields)
					}
				}
			}
			if decisions != 1 {
				t.Fatalf("expected one AI decision, got %d", decisions)
			}
		})
	}
}
