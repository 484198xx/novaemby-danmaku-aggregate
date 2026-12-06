package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestParseEpisodeTitle(t *testing.T) {
	for _, test := range []struct {
		name     string
		fileName string
		title    string
		episode  int
		ok       bool
	}{
		{"release name", "Show.Name.S01E03.2160p.WEB-DL.mkv", "Show Name", 3, true},
		{"group and han", "[Group] 示例作品 - 第3集 [1080p].mkv", "示例作品", 3, true},
		{"episode word", "示例作品 EP02.mkv", "示例作品", 2, true},
		{"year before marker", "示例作品 (2019) S01E02.mkv", "示例作品", 2, true},
		{"dotted han", "示例作品.第2集.mkv", "示例作品", 2, true},
		{"movie without marker", "Inception.2010.1080p.mkv", "", 0, false},
		{"digits in title", "Spider-Man.3.2020.mkv", "", 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			title, episode, ok := parseEpisodeTitle(test.fileName)
			if ok != test.ok || title != test.title || episode != test.episode {
				t.Fatalf("parseEpisodeTitle(%q) = %q, %d, %v", test.fileName, title, episode, ok)
			}
		})
	}
	if value := episodeNumber("第12话"); value != 12 {
		t.Fatalf("episodeNumber = %d", value)
	}
	if value := episodeNumber("S02E07"); value != 7 {
		t.Fatalf("episodeNumber = %d", value)
	}
}

func TestCompatSearchAcceptsAnimeParameter(t *testing.T) {
	server, _ := newFallbackUpstream(t)
	defer server.Close()
	app := newFallbackPlugin(t, server)
	response := app.handleCompat(settings{sources: []source{{URL: server.URL}}, mode: "merge"},
		&sdk.Request{Context: t.Context(), Route: compatPrefix + "/search/anime", Query: url.Values{"anime": {"示例作品"}}})
	var result struct {
		Success bool          `json:"success"`
		Animes  []compatAnime `json:"animes"`
	}
	if err := json.Unmarshal(response.Body, &result); err != nil || response.Status != http.StatusOK ||
		!result.Success || len(result.Animes) != 1 || result.Animes[0].Title != "示例作品" {
		t.Fatalf("search by anime parameter = %d %s", response.Status, response.Body)
	}
}

func TestCompatMatchFallsBackToTitleSearch(t *testing.T) {
	server, requests := newFallbackUpstream(t)
	defer server.Close()
	app := newFallbackPlugin(t, server)
	config := settings{sources: []source{{URL: server.URL}}, mode: "merge"}
	match := app.handleCompat(config, &sdk.Request{Context: t.Context(), Route: compatPrefix + "/match",
		Body: []byte(`{"fileName":"[Group] 示例作品 - 第3集 [1080p].mkv","fileHash":"d41d8cd98f00b204e9800998ecf8427e","fileSize":1234,"matchMode":"hashAndFileName"}`)})
	var result struct {
		IsMatched bool          `json:"isMatched"`
		Matches   []compatMatch `json:"matches"`
	}
	if err := json.Unmarshal(match.Body, &result); err != nil || match.Status != http.StatusOK ||
		!result.IsMatched || len(result.Matches) != 1 || result.Matches[0].EpisodeTitle != "第3集" {
		t.Fatalf("match fallback = %d %s", match.Status, match.Body)
	}
	if got := requests.matchMode; got != "hashAndFileName" {
		t.Fatalf("matchMode forwarded as %q", got)
	}
	if !requests.episodeSearch {
		t.Fatal("the title search fallback was not used")
	}
	comment := app.handleCompat(config, &sdk.Request{Context: t.Context(), Route: compatPrefix + "/comment/{episodeId}",
		Params: map[string]string{"episodeId": itoaReturn(result.Matches[0].EpisodeID)}})
	var comments struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(comment.Body, &comments); err != nil || comment.Status != http.StatusOK || comments.Count != 1 {
		t.Fatalf("comments after fallback = %d %s", comment.Status, comment.Body)
	}
	if !requests.matchSeen || !requests.commentSeen {
		t.Fatalf("upstream calls = %+v", requests)
	}
}

func TestCompatBangumiFillsMissingEpisodeNumber(t *testing.T) {
	served := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/bangumi/5":
			io.WriteString(w, served)
		case "/api/v2/search/anime":
			io.WriteString(w, `{"success":true,"animes":[{"animeId":5,"animeTitle":"示例","type":"tvseries"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	app := newFallbackPlugin(t, server)
	config := settings{sources: []source{{URL: server.URL}}, mode: "merge"}

	served = `{"bangumi":{"animeId":5,"animeTitle":"示例","type":"tvseries","episodes":[{"episodeId":1,"episodeTitle":"第1集"},{"episodeId":2,"episodeTitle":"第2集"}]}}`
	numbers := bangumiNumbers(t, app, config)
	if len(numbers) != 2 || numbers[0] != "1" || numbers[1] != "2" {
		t.Fatalf("numbers from titles = %v", numbers)
	}

	served = `{"bangumi":{"animeId":5,"animeTitle":"示例","type":"tvseries","episodes":[{"episodeId":1,"episodeTitle":"上"},{"episodeId":2,"episodeTitle":"下"}]}}`
	numbers = bangumiNumbers(t, app, config)
	if len(numbers) != 2 || numbers[0] != "1" || numbers[1] != "2" {
		t.Fatalf("numbers from position = %v", numbers)
	}

	served = `{"bangumi":{"animeId":5,"animeTitle":"示例","type":"movie","episodes":[{"episodeId":1,"episodeTitle":"正片"}]}}`
	numbers = bangumiNumbers(t, app, config)
	if len(numbers) != 1 || numbers[0] != "" {
		t.Fatalf("movie number = %v", numbers)
	}
}

func bangumiNumbers(t *testing.T, app *plugin, config settings) []string {
	t.Helper()
	search := app.handleCompat(config, &sdk.Request{Context: t.Context(), Route: compatPrefix + "/search/anime", Query: url.Values{"keyword": {"示例"}}})
	var found struct {
		Animes []compatAnime `json:"animes"`
	}
	if err := json.Unmarshal(search.Body, &found); err != nil || len(found.Animes) != 1 {
		t.Fatalf("search = %d %s", search.Status, search.Body)
	}
	detail := app.handleCompat(config, &sdk.Request{Context: t.Context(), Route: compatPrefix + "/bangumi/{animeId}",
		Params: map[string]string{"animeId": found.Animes[0].BangumiID}})
	var bangumi struct {
		Bangumi compatBangumi `json:"bangumi"`
	}
	if err := json.Unmarshal(detail.Body, &bangumi); err != nil {
		t.Fatalf("bangumi = %d %s", detail.Status, detail.Body)
	}
	numbers := make([]string, 0, len(bangumi.Bangumi.Episodes))
	for _, episode := range bangumi.Bangumi.Episodes {
		numbers = append(numbers, episode.Number)
	}
	return numbers
}

type fallbackRequests struct {
	matchMode     string
	matchSeen     bool
	episodeSearch bool
	commentSeen   bool
}

func newFallbackUpstream(t *testing.T) (*httptest.Server, *fallbackRequests) {
	t.Helper()
	requests := &fallbackRequests{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/search/anime", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"success":true,"animes":[{"animeId":77,"animeTitle":"示例作品","type":"tvseries","episodeCount":12}]}`)
	})
	mux.HandleFunc("GET /api/v2/search/episodes", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("anime") != "示例作品" || query.Get("episode") != "3" {
			t.Errorf("episode search parameters = %v", query)
		}
		requests.episodeSearch = true
		io.WriteString(w, `{"animes":[{"animeId":77,"animeTitle":"示例作品","type":"tvseries","episodes":[{"episodeId":303,"episodeTitle":"第3集"}]}]}`)
	})
	mux.HandleFunc("POST /api/v2/match", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			MatchMode string `json:"matchMode"`
		}
		_ = json.NewDecoder(r.Body).Decode(&input)
		requests.matchSeen = true
		requests.matchMode = input.MatchMode
		io.WriteString(w, `{"success":true,"errorCode":0,"isMatched":false,"matches":[]}`)
	})
	mux.HandleFunc("GET /api/v2/comment/303", func(w http.ResponseWriter, _ *http.Request) {
		requests.commentSeen = true
		io.WriteString(w, `{"success":true,"count":1,"comments":[{"cid":1,"p":"9.5,1,16777215,0","m":"回退弹幕"}]}`)
	})
	return httptest.NewServer(mux), requests
}

func newFallbackPlugin(t *testing.T, server *httptest.Server) *plugin {
	t.Helper()
	directory := t.TempDir()
	client := sourceClient{client: server.Client()}
	return &plugin{client: client, aggregator: newAggregator(directory, client), compatIDs: newCompatIndex(directory)}
}

func itoaReturn(value int64) string {
	return strconv.FormatInt(value, 10)
}
