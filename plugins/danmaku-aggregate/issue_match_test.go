package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestIssueLabelsAreIndependentOfEpisodeMarkers(t *testing.T) {
	for _, tc := range []struct {
		label          string
		episode, issue int
		part           string
		reject         bool
	}{
		{"第 6 集", 6, 0, "", false},
		{"【imgo】 2026-12-16 第3期：出发Ⅱ（下)", -1, 3, "下", false},
		{"【imgo】 20261216 第三期上：出发", -1, 3, "上", false},
		{"第 ４ 期（中）· 特别任务", -1, 4, "中", false},
		{"第十六期(下半场)", -1, 16, "下", false},
		{"第3期-一次旅行", -1, 3, "", false},
		{"第3期中途换乘", -1, 3, "", false},
		{"S01E06 第三期 下半期", 6, 3, "下", false},
		{"第3期下 第六集", 6, 3, "下", false},
		{"S01E06第6集 第三期（下）", 6, 3, "下", false},
		{"第3期：第5集", 5, 3, "", false},
		{"S01E06 第5集 第四期上", 0, 0, "", true},
		{"第3期上、下", 0, 0, "", true},
		{"第3期上（下）", 0, 0, "", true},
		{"第3期：故事（上、下）", 0, 0, "", true},
		{"第3期（上）（下）", 0, 0, "", true},
		{"第3-4期", 0, 0, "", true},
		{"第3期至第4期", 0, 0, "", true},
		{"第3期（上）第3期（下）", 0, 0, "", true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got := numberedEpisode(tc.label)
			if got.multiple != tc.reject || !tc.reject && (got.episode != tc.episode || got.issue != (issueLabel{tc.issue, tc.part})) {
				t.Fatalf("unexpected parts: %+v", got)
			}
		})
	}
}

func issueTestPlan(t *testing.T, item sdk.Item) matchPlan {
	t.Helper()
	item.Type = "Episode"
	item.SeriesName = "沿途旅行"
	item.SeasonNumber = num(1)
	item.EpisodeNumber = num(6)
	p, reason := mediaMatchPlan(t.Context(), &item, playbackHint{}, nil)
	if reason != "" || len(p.Names) != 2 || p.Names[0].FileName != "沿途旅行 S01E06.mkv" {
		t.Fatalf("unexpected plan %+v, %s", p, reason)
	}
	return p
}

func TestLocalIssueInformationIsPrivateAndScoped(t *testing.T) {
	base := issueTestPlan(t, sdk.Item{Name: "第 6 集"})
	down := issueTestPlan(t, sdk.Item{Name: "第 6 集", OriginalTitle: "第4期（下）"})
	up := issueTestPlan(t, sdk.Item{Name: "第 6 集", Path: "/private-folder/沿途旅行.S01E06.第4期上.mkv"})
	conflict := issueTestPlan(t, sdk.Item{Name: "第4期（上）", OriginalTitle: "第4期（下）"})
	for _, p := range []matchPlan{base, down, up, conflict} {
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "private-folder") || (p.Issue.Number == 0 && strings.Contains(string(raw), "Issue")) {
			t.Fatalf("unsafe or incompatible key %s", raw)
		}
	}
	if down.Issue != (issueLabel{4, "下"}) || up.Issue != (issueLabel{4, "上"}) || conflict.Issue.Number >= 0 ||
		aggregateCacheKey(nil, "merge", down, -1, 0) == aggregateCacheKey(nil, "merge", up, -1, 0) {
		t.Fatalf("local issue hints lost: %v %v %v", down.Issue, up.Issue, conflict.Issue)
	}
	candidate := sourceEpisode{ID: 21, AnimeTitle: "沿途旅行(N/A)【综艺】from imgo", Type: "综艺", Title: "【imgo】2026-11-09 第4期：标题（下）"}
	for _, tc := range []struct {
		p  matchPlan
		ok bool
	}{{base, false}, {down, true}, {up, false}, {conflict, false}} {
		got, _ := tc.p.selectMatch(tc.p.Names[0], []sourceEpisode{candidate})
		if (got.ID == 21) != tc.ok {
			t.Fatalf("unexpected selection %d for %v", got.ID, tc.p.Issue)
		}
	}
}

func TestIssueCannotOverrideExplicitNumbersOrExtras(t *testing.T) {
	p := issueTestPlan(t, sdk.Item{Name: "第 6 集"})
	for _, tc := range []struct {
		title, num, season string
		ok                 bool
	}{
		{"第3期（下）", "6", "1", true},
		{"第6期上", "6", "1", true},
		{"第6集 第4期（中）", "", "1", true},
		{"第6期", "", "1", true},
		{"第4期（下）", "5", "1", false},
		{"第4期（下）", "6", "2", false},
		{"第5集 第4期（下）", "6", "1", false},
		{"第4期（下） S02E06", "6", "1", false},
		{"第4期 第二季 第6集", "6", "", false},
		{"第4期（下）", "6.5", "1", false},
		{"第4期（下）预告", "6", "1", false},
		{"第4期上加更版", "6", "1", false},
		{"第4期（下）纯享", "6", "1", false},
		{"第4期（下）", "第5期", "1", false},
		{"第6期上", "", "1", false},
	} {
		x := sourceEpisode{ID: 22, AnimeTitle: "沿途旅行", Type: "tvseries", Title: tc.title, Number: tc.num, SeasonNumber: tc.season}
		got, why := p.selectMatch(p.Names[0], []sourceEpisode{x})
		if (got.ID > 0) != tc.ok {
			t.Fatalf("for %+v got %d: %s", tc, got.ID, why)
		}
	}
	for _, label := range []string{"S02E06 secret-name", "第5集 /private-folder", "EP05 token=hidden"} {
		x := sourceEpisode{ID: 23, AnimeTitle: "沿途旅行", Title: label}
		_, reason := p.selectMatch(p.Names[0], []sourceEpisode{x})
		if !strings.Contains(reason, "S01E06") || !(strings.Contains(reason, "第5集") || strings.Contains(reason, "S02E06")) || strings.ContainsAny(reason, "=/") || strings.Contains(reason, "secret") {
			t.Fatalf("missing or unsafe reason %q", reason)
		}
	}
}

func issueListing(labels ...string) upstreamAnime {
	a := upstreamAnime{ID: "18", Title: "沿途旅行(2026)【综艺】from imgo", Type: "综艺"}
	for i, label := range labels {
		a.Episodes = append(a.Episodes, upstreamEpisode{ID: json.Number(strconv.Itoa(900 + i)), Title: "【imgo】 " + label})
	}
	return a
}

func TestIssueCatalogNeedsContinuousCompleteAndUniqueRows(t *testing.T) {
	p := issueTestPlan(t, sdk.Item{Name: "第 6 集"})
	good := func() upstreamAnime {
		return issueListing("第1期", "第2期", "第3期（上）", "第3期（下）", "第4期上", "第4期下")
	}
	anchor := p.reviewMatches(p.Names[0], good().episodes()[5:]).pending
	if anchor == nil {
		t.Fatal("expected a pending order check")
	}
	for _, tc := range []struct {
		label  string
		change func(*upstreamAnime)
		ok     bool
	}{
		{"mixed", func(*upstreamAnime) {}, true},
		{"wrong show", func(a *upstreamAnime) { a.Title = "其他作品" }, false},
		{"wrong provider identity", func(a *upstreamAnime) { a.ID = "77" }, false},
		{"wrong season", func(a *upstreamAnime) { a.SeasonNumber = "2" }, false},
		{"swapped rows", func(a *upstreamAnime) { a.Episodes[3], a.Episodes[2] = a.Episodes[2], a.Episodes[3] }, false},
		{"duplicate ID", func(a *upstreamAnime) { a.Episodes[1].ID = a.Episodes[0].ID }, false},
		{"missing ID", func(a *upstreamAnime) { a.Episodes[1].ID = "" }, false},
		{"missing part", func(a *upstreamAnime) { a.Episodes[3].Title = "【imgo】 第3期中" }, false},
		{"extra", func(a *upstreamAnime) { a.Episodes[0].Title += " 加更版" }, false},
		{"ambiguous platform", func(a *upstreamAnime) { a.Episodes[1].Title = "【qq】 第2期" }, false},
		{"wrong order", func(a *upstreamAnime) { a.Episodes[4].Number = "3" }, false},
		{"other candidate", func(a *upstreamAnime) { a.Episodes[5].ID = "915" }, false},
		{"inconsistent title", func(a *upstreamAnime) { a.Episodes[5].Title = "【imgo】 第4期上" }, false},
		{"wrong episode", func(a *upstreamAnime) { a.Episodes[5].Number = "5" }, false},
		{"explicit catalog number", func(a *upstreamAnime) { a.Episodes = a.Episodes[5:]; a.Episodes[0].Number = "6" }, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			a := good()
			tc.change(&a)
			got, why := p.verifyIssueCatalog(p.Names[1], *anchor, []upstreamAnime{a})
			if (got.ID == 905) != tc.ok {
				t.Fatalf("unexpected match %d, %s", got.ID, why)
			}
		})
	}
	if e, _ := p.verifyIssueCatalog(p.Names[1], *anchor, []upstreamAnime{good(), good()}); e.ID != 0 {
		t.Fatal("ambiguous catalogs")
	}
}

func TestIssueCatalogPreservesMatchBudgetAndSearchSemantics(t *testing.T) {
	for _, tc := range []struct {
		name          string
		firstMiss     bool
		status, count int
	}{
		{"first match has issue", false, 200, 2}, {"first issue in filtered search", true, 200, 3}, {"catalog unsupported", false, 405, 2}, {"limited", false, 429, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := issueTestPlan(t, sdk.Item{Name: "第 6 集"})
			a := issueListing("第1期上", "第1期中", "第1期下", "第2期上", "第2期中", "第2期下")
			var n atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				if strings.HasSuffix(r.URL.Path, "/match") {
					if tc.firstMiss {
						fmt.Fprint(w, `{"isMatched":false,"matches":[]}`)
						return
					}
					fmt.Fprint(w, `{"isMatched":true,"matches":[{"animeId":18,"episodeId":905,"type":"综艺","animeTitle":"沿途旅行","episodeTitle":"第2期下"}]}`)
					return
				}
				if r.URL.Path != "/api/v2/search/episodes" || r.URL.Query().Get("anime") != "沿途旅行" {
					t.Errorf("unexpected request %v", r.URL)
				}
				out := a
				if r.URL.Query().Get("episode") == "6" {
					out.Episodes = out.Episodes[5:]
				} else {
					w.WriteHeader(tc.status)
				}
				json.NewEncoder(w).Encode(map[string]any{"success": true, "animes": []upstreamAnime{out}})
			}))
			defer server.Close()
			result, err := (sourceClient{client: server.Client()}).identifyPlan(t.Context(), source{URL: server.URL}, p)
			if int(n.Load()) != tc.count || result.attempts != tc.count || !result.calls[tc.count-1].Catalog ||
				(tc.status == 200) != (result.episode.ID == 905) || (err != nil) != (tc.status == 429) {
				t.Fatalf("unexpected catalog result %+v, %v", result, err)
			}
		})
	}
}
