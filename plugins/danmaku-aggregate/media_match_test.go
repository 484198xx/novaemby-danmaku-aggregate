package main

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func num(n int) *int { return &n }

func TestBilingualLibraryNamesAreKeptWithoutDuplicateQueries(t *testing.T) {
	for _, tt := range []struct {
		item  sdk.Item
		alias string
	}{
		{sdk.Item{Type: "Movie", Name: "寻梦环游记 / Coco", OriginalTitle: "寻梦环游记", Year: 2017}, "Coco (2017).mkv"},
		{sdk.Item{Type: "Episode", SeriesName: "时光 / Time 第二季", SeasonNumber: num(2), EpisodeNumber: num(4)}, "Time S02E04.mkv"},
	} {
		m, reason := mediaMatchPlan(t.Context(), &tt.item, playbackHint{}, nil)
		if reason != "" || len(m.Names) < 2 || m.Names[1].FileName != tt.alias || m.Names[1].Via != "媒体库别名" {
			t.Fatalf("bad alternate: %v %s", m.Names, reason)
		}
	}
	for _, unsafe := range []string{"/private/video.mkv", "片名 / https://example.invalid/private", "片名 / a/b", "剧名 / access_key=secret"} {
		if label := libraryLabel(unsafe); label != "" {
			t.Errorf("unsafe label %q", label)
		}
	}
}

func TestMovieTitles(t *testing.T) {
	for _, tt := range []struct {
		label string
		item  sdk.Item
		hint  playbackHint
		want  string
	}{
		{"ordinary", sdk.Item{Name: "星际穿越", Year: 2014}, playbackHint{}, "星际穿越 (2014).mkv"},
		{"bilingual", sdk.Item{Name: "星际穿越 / Interstellar", Year: 2014}, playbackHint{}, "星际穿越 (2014).mkv"},
		{"duplicate year", sdk.Item{Name: "沙丘（2021）", Year: 2021}, playbackHint{}, "沙丘 (2021).mkv"},
		{"plain digits", sdk.Item{Name: "1917", Year: 2019}, playbackHint{}, "1917 (2019).mkv"},
		{"digits in title", sdk.Item{Name: "Blade Runner 2049", Year: 2017}, playbackHint{}, "Blade Runner 2049 (2017).mkv"},
		{"release suffix", sdk.Item{Name: "Arrival.2016.2160p.BluRay.x265.mkv", Year: 2016}, playbackHint{}, "Arrival (2016).mkv"},
		{"date", sdk.Item{Name: "星际穿越", PremiereDate: time.Date(2014, 11, 7, 0, 0, 0, 0, time.UTC).Unix()}, playbackHint{}, "星际穿越 (2014).mkv"},
		{"original", sdk.Item{Name: "未知", OriginalTitle: "Soul", Year: 2020}, playbackHint{}, "Soul (2020).mkv"},
		{"event", sdk.Item{Year: 2001}, playbackHint{kind: "movie", name: "千与千寻"}, "千与千寻 (2001).mkv"},
		{"event differs", sdk.Item{Name: "喜剧之王", Year: 1999}, playbackHint{kind: "movie", name: "其他名字"}, "喜剧之王 (1999).mkv"},
		{"Windows path", sdk.Item{Path: `D:\private\[Group] The.Martian.2015.1080p.WEB-DL.mkv`}, playbackHint{}, "The Martian (2015).mkv"},
		{"strm", sdk.Item{Path: "/mnt/private/流浪地球 (2019) {tmdb-99}.strm?token=private"}, playbackHint{}, "流浪地球 (2019).mkv"},
		{"URL", sdk.Item{Path: "https://private.invalid/test/private.mkv?key=private", Name: "/mnt/private/movie.mkv"}, playbackHint{}, ""},
		{"opaque", sdk.Item{Path: "/private/21ceac0a1a67216f1ab289e9decbc420.mkv"}, playbackHint{}, ""},
		{"conflicting file", sdk.Item{Year: 2022, Path: "/private/重逢.1988.mkv"}, playbackHint{}, ""},
		{"unknown video", sdk.Item{Type: "Video", Name: "片花"}, playbackHint{}, ""},
		{"other content", sdk.Item{Type: "Series", Name: "剧集"}, playbackHint{}, ""},
		{"wrong event", sdk.Item{Year: 2021}, playbackHint{kind: "episode", name: "序章"}, ""},
	} {
		t.Run(tt.label, func(t *testing.T) {
			if tt.item.Type == "" {
				tt.item.Type = "Movie"
			}
			m, reason := mediaMatchPlan(t.Context(), &tt.item, tt.hint, nil)
			if tt.want == "" {
				if len(m.Names) != 0 || reason == "" {
					t.Fatalf("expected no usable title: %+v, %q", m, reason)
				}
				return
			}
			if len(m.Names) == 0 || m.Names[0].FileName != tt.want || reason != "" || len(m.Names) > maxMatchNames {
				t.Fatalf("got %+v, %q; want %q", m, reason, tt.want)
			}
			raw, _ := json.Marshal(m)
			if strings.Contains(string(raw), "private") {
				t.Fatalf("leaked path: %s", raw)
			}
		})
	}
}

func TestEpisodeTitles(t *testing.T) {
	for _, tt := range []struct {
		label  string
		item   sdk.Item
		want   string
		reason string
	}{
		{"ordinary", sdk.Item{SeriesName: "巡航", Name: "序章", SeasonNumber: num(1), EpisodeNumber: num(2)}, "巡航 S01E02.mkv", ""},
		{"special", sdk.Item{SeriesName: "巡航", SeasonNumber: num(0), EpisodeNumber: num(1)}, "巡航 S00E01.mkv", ""},
		{"path", sdk.Item{Path: `\\nas\private\[Group] One.Day.S02E07.1080p.mkv`}, "One Day S02E07.mkv", ""},
		{"Han markers", sdk.Item{Name: "长夜第二季第十二集"}, "长夜 S02E12.mkv", ""},
		{"mixed markers", sdk.Item{SeriesName: "长夜", Name: "第105话", SeasonNumber: num(2)}, "长夜 S02E105.mkv", ""},
		{"path with no name", sdk.Item{SeriesName: "长夜", Path: "/private/S02E07.mkv"}, "长夜 S02E07.mkv", ""},
		{"quality after dash", sdk.Item{Path: "/private/长夜.S02E07-1080p.mkv"}, "长夜 S02E07.mkv", ""},
		{"season in series title", sdk.Item{SeriesName: "长夜 第二季", EpisodeNumber: num(7)}, "长夜 S02E07.mkv", ""},
		{"episode-only title", sdk.Item{Name: "序章", SeasonNumber: num(2), EpisodeNumber: num(1)}, "", "剧名"},
		{"episode only", sdk.Item{SeriesName: "长夜", Name: "第3集"}, "", "季号"},
		{"conflicting path", sdk.Item{SeriesName: "剧", SeasonNumber: num(2), Path: "/private/Other.S03E01.mkv"}, "", "集号"},
		{"metadata wins", sdk.Item{SeriesName: "剧", SeasonNumber: num(2), EpisodeNumber: num(1), Path: "/private/Other.S03E02.mkv"}, "剧 S02E01.mkv", ""},
		{"range", sdk.Item{SeriesName: "剧", SeasonNumber: num(1), EpisodeNumber: num(1), EpisodeNumberEnd: num(2)}, "", "多集"},
		{"file range", sdk.Item{Path: "/private/剧.S01E01-E02.mkv"}, "", "多集"},
		{"Chinese range", sdk.Item{Path: "/private/剧 第二季 第1-2集.mkv"}, "", "多集"},
		{"video", sdk.Item{Type: "Video", Path: "/private/剧.S02E03.mp4"}, "剧 S02E03.mkv", ""},
	} {
		t.Run(tt.label, func(t *testing.T) {
			if tt.item.Type == "" {
				tt.item.Type = "Episode"
			}
			m, reason := mediaMatchPlan(t.Context(), &tt.item, playbackHint{}, nil)
			if tt.want == "" {
				if len(m.Names) != 0 || !strings.Contains(reason, tt.reason) {
					t.Fatalf("expected %q: %+v, %q", tt.reason, m, reason)
				}
			} else if len(m.Names) == 0 || m.Names[0].FileName != tt.want || reason != "" {
				t.Fatalf("got %+v, %q; want %q", m, reason, tt.want)
			}
			for _, name := range m.Names {
				if strings.Contains(name.FileName, "Other") || strings.Contains(name.FileName, "private") {
					t.Errorf("conflicting or private name: %+v", name)
				}
			}
		})
	}
}

func TestParentLookupOnlyForMissingDetails(t *testing.T) {
	item := sdk.Item{Type: "Episode", ID: "100", SeriesID: "2", SeasonID: "3", EpisodeNumber: num(7), Name: "片尾"}
	var calls []string
	var mu sync.Mutex
	lookup := func(ctx context.Context, id string) (*sdk.Item, error) {
		mu.Lock()
		calls = append(calls, id)
		mu.Unlock()
		switch id {
		case "2":
			return &sdk.Item{Type: "Series", ID: id, Name: "归途", OriginalTitle: "Homebound"}, nil
		case "3":
			return &sdk.Item{Type: "Season", ID: id, SeriesID: "2", SeasonNumber: num(4)}, nil
		}
		return nil, sdk.ErrNotFound
	}
	m, reason := mediaMatchPlan(t.Context(), &item, playbackHint{}, lookup)
	slices.Sort(calls)
	if !reflect.DeepEqual(calls, []string{"2", "3"}) || len(m.Names) < 2 || m.Names[0].FileName != "归途 S04E07.mkv" || m.Names[1].FileName != "Homebound S04E07.mkv" {
		t.Fatalf("parents: %v, %+v, %q", calls, m, reason)
	}
	calls = nil
	item.SeriesName = "归途"
	item.SeasonNumber = num(4)
	mediaMatchPlan(t.Context(), &item, playbackHint{}, lookup)
	if len(calls) != 0 {
		t.Fatalf("unexpected parent calls: %v", calls)
	}
}

func TestPlaybackHintStaysWithAuthorizedViewer(t *testing.T) {
	var access playbackAccess
	access.observe(nil, sdk.Event{Name: "playback.started", Data: json.RawMessage(`{"Session":{"UserID":11,"ItemID":"80"},"ItemName":"测试片","ItemType":"Movie"}`)})
	access.observe(nil, sdk.Event{Name: "playback.progress", Data: json.RawMessage(`{"Session":{"UserID":11,"ItemID":"80"}}`)})
	if access.hint("11", "80").name != "测试片" || access.hint("12", "80").name != "" || access.hint("11", "81").name != "" {
		t.Fatal("playback name leaked between viewers or episodes, or was lost on progress")
	}
	if !access.allows(t.Context(), &sdk.User{ID: "11"}, "80", 0) || access.allows(t.Context(), &sdk.User{ID: "12"}, "80", 0) {
		t.Fatal("the playback access check changed")
	}
	key := playbackItem{userID: "11", itemID: "80"}
	hint := access.items[key]
	hint.expires = time.Now().Add(-time.Second)
	access.items[key] = hint
	if access.hint("11", "80").name != "" || access.allows(t.Context(), &sdk.User{ID: "11"}, "80", 0) {
		t.Fatal("expired playback was reused")
	}
}
