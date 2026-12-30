package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestMediaItemsJoinReadsAndKeepUserHintsSeparate(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	items := mediaItems{read: func(ctx context.Context, id string) (*sdk.Item, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &sdk.Item{Type: "Movie", Year: 2021, Path: "/private-folder/stream.mkv?key=secret", ProviderIDs: map[string]string{"imdb": "secret"}}, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	leader, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := items.lookup(leader, "12"); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("missing host call")
	}
	var wg sync.WaitGroup
	for i := 1; i <= 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			item, err := items.lookup(ctx, "12")
			if err != nil {
				t.Error(err)
				return
			}
			raw, _ := json.Marshal(item)
			if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "private-folder") || item.ProviderIDs != nil {
				t.Errorf("sensitive metadata retained: %s", raw)
			}
			name := fmt.Sprintf("电影%d", i)
			m, reason := mediaMatchPlan(ctx, item, playbackHint{kind: "movie", name: name}, nil)
			if len(m.Names) == 0 || m.Names[0].Title != name {
				t.Errorf("wrong event label: %+v, %q", m, reason)
			}
		}()
	}
	stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("leader: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("leader still blocked")
	}
	close(release)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("host calls=%d", got)
	}
}

func TestMediaItemsExpireAndNeverReuseFailedLookups(t *testing.T) {
	var calls atomic.Int32
	items := mediaItems{read: func(ctx context.Context, id string) (*sdk.Item, error) {
		switch calls.Add(1) {
		case 1:
			return nil, sdk.ErrNotFound
		case 2:
			return &sdk.Item{Type: "Movie", ID: "wrong"}, nil
		case 3:
			return &sdk.Item{Type: "Movie", Name: "片名 / Film", ID: id}, nil
		default:
			return &sdk.Item{Type: "Movie", Name: "修改后的片名", ID: id}, nil
		}
	}}
	for range 2 {
		if item, err := items.lookup(t.Context(), "1"); item != nil || !errors.Is(err, sdk.ErrNotFound) {
			t.Fatalf("unexpected lookup: %+v, %v", item, err)
		}
	}
	for range 2 {
		item, err := items.lookup(t.Context(), "1")
		if err != nil || item.Name != "片名 / Film" || calls.Load() != 3 {
			t.Fatalf("positive read not reused: %+v, %v", item, err)
		}
	}
	items.mu.Lock()
	items.entries["1"].expires = time.Now().Add(-time.Second)
	items.mu.Unlock()
	if item, err := items.lookup(t.Context(), "1"); err != nil || item.Name != "修改后的片名" || calls.Load() != 4 {
		t.Fatalf("expired item not refreshed: %+v, %v", item, err)
	}
	for i := 2; i < maxMediaItems+12; i++ {
		if _, err := items.lookup(t.Context(), fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(items.entries) > maxMediaItems {
		t.Fatalf("unbounded entries: %d", len(items.entries))
	}
}

func TestMissingSeriesAndSeasonReadInParallelAndReused(t *testing.T) {
	var calls atomic.Int32
	ready := make(chan struct{})
	items := mediaItems{read: func(ctx context.Context, id string) (*sdk.Item, error) {
		if calls.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		switch id {
		case "80":
			return &sdk.Item{Type: "Series", ID: id, Name: "长夜"}, nil
		case "81":
			return &sdk.Item{Type: "Season", ID: id, SeasonNumber: num(2), SeriesID: "80"}, nil
		}
		return nil, sdk.ErrNotFound
	}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, episode := range []int{1, 2, 3} {
		item := &sdk.Item{Type: "Episode", SeriesID: "80", SeasonID: "81", EpisodeNumber: num(episode)}
		plan, reason := mediaMatchPlan(ctx, item, playbackHint{}, items.lookup)
		if len(plan.Names) == 0 || plan.Names[0].FileName != fmt.Sprintf("长夜 S02E%02d.mkv", episode) || reason != "" {
			t.Fatalf("parallel lookup failed: %+v, %v", plan, reason)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("parent calls=%d", calls.Load())
	}
}

func TestUncachedEpisodeOnlyReadsSeriesOriginalAfterAMiss(t *testing.T) {
	var hostCalls atomic.Int32
	items := mediaItems{read: func(_ context.Context, id string) (*sdk.Item, error) {
		hostCalls.Add(1)
		return &sdk.Item{ID: id, Type: "Series", Name: "长夜", OriginalTitle: "Night"}, nil
	}}
	var mu sync.Mutex
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/comment/") {
			fmt.Fprintf(w, `{"comments":[{"p":"1,1,1","m":"%s"}]}`, strings.TrimPrefix(r.URL.Path, "/api/v2/comment/"))
			return
		}
		var body struct{ FileName string }
		if r.URL.Path != "/api/v2/match" || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		queries = append(queries, body.FileName)
		mu.Unlock()
		id := map[string]int{"长夜 S02E01.mkv": 1, "Night S02E02.mkv": 2, "Night S02E03.mkv": 3}[body.FileName]
		if id == 0 {
			fmt.Fprint(w, `{"isMatched":false}`)
			return
		}
		fmt.Fprintf(w, `{"isMatched":true,"matches":[{"episodeId":%d,"episodeNumber":%d}]}`, id, id)
	}))
	defer server.Close()
	a := newAggregatorWithCachePolicy(t.TempDir(), sourceClient{client: server.Client()}, false, aggregateCacheTTL)
	sources := []source{{URL: server.URL}}
	for i := 1; i <= 3; i++ {
		episode := &sdk.Item{ID: fmt.Sprint(i), Type: "Episode", SeriesName: "长夜", SeriesID: "88", OriginalTitle: "单集原名", SeasonNumber: num(2), EpisodeNumber: num(i)}
		plan, _ := mediaMatchPlan(t.Context(), episode, playbackHint{}, items.lookup)
		if len(plan.Names) != 3 || !plan.Names[2].Search || plan.Names[1].SeriesID != "88" {
			t.Fatalf("unexpected candidates: %+v", plan.Names)
		}
		got, err := a.resolvePlan(t.Context(), sources, "merge", plan, -1, 0)
		if err != nil || len(got) != 1 || got[0].Text != fmt.Sprint(i) {
			t.Fatalf("episode %d returned %v, %v", i, got, err)
		}
		if hostCalls.Load() != int32(min(i-1, 1)) {
			t.Fatalf("unnecessary host read at episode %d: %d", i, hostCalls.Load())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"长夜 S02E01.mkv", "长夜 S02E02.mkv", "Night S02E02.mkv", "Night S02E03.mkv"}
	if !slices.Equal(queries, want) {
		t.Fatalf("queries=%q want=%q", queries, want)
	}
}

func TestOptionalSeriesAliasRequiresValidParentAndDistinctName(t *testing.T) {
	for _, original := range []string{"", "长夜", "Night 第一季", "/private/path", "https://example.invalid/secret"} {
		lookup := func(_ context.Context, id string) (*sdk.Item, error) {
			return &sdk.Item{ID: id, Type: "Series", OriginalTitle: original}, nil
		}
		episode := &sdk.Item{Type: "Episode", SeriesName: "长夜", SeriesID: "88", SeasonNumber: num(2), EpisodeNumber: num(1)}
		plan, _ := mediaMatchPlan(t.Context(), episode, playbackHint{}, lookup)
		if name, ok := plan.seriesAlias(t.Context(), plan.Names[1]); ok {
			t.Errorf("should not try %q: %+v", original, name)
		}
	}
}
