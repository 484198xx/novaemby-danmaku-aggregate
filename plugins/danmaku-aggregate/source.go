package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxSources               = 8
	defaultSourceConcurrency = 4
	maxSourceConcurrency     = 8
	maxUpstreamCommentBody   = 16 << 20
	maxUpstreamMetadata      = 256 << 10
	maxUpstreamComments      = 25000
	maxUpstreamCommentText   = 1 << 20
)

type source struct {
	Name        string
	URL         string
	Concurrency int `json:"-"`
}

func parseSources(raw string) ([]source, error) {
	var sources []source
	seen := make(map[string]bool)
	for index, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, address, named := strings.Cut(line, "|")
		if !named {
			address, name = name, ""
		}
		upstream, err := url.Parse(strings.TrimSpace(address))
		if err != nil || (upstream.Scheme != "http" && upstream.Scheme != "https") ||
			upstream.Hostname() == "" || upstream.User != nil || upstream.Fragment != "" {
			return nil, fmt.Errorf("第 %d 行需要填写有效的 HTTP 或 HTTPS 弹幕接口地址", index+1)
		}
		if _, err := url.ParseQuery(upstream.RawQuery); err != nil {
			return nil, fmt.Errorf("第 %d 行的弹幕接口地址包含无法解析的查询参数", index+1)
		}
		name = strings.TrimSpace(name)
		if name == "" {
			name = upstream.Host
		}
		normalized := strings.TrimRight(upstream.EscapedPath(), "/")
		upstream.Path, _ = url.PathUnescape(normalized)
		upstream.RawPath = normalized
		address = upstream.String()
		if !seen[address] {
			if len(sources) == maxSources {
				return nil, fmt.Errorf("最多配置 %d 个不同的弹幕源", maxSources)
			}
			seen[address] = true
			sources = append(sources, source{Name: name, URL: address})
		}
	}
	return sources, nil
}

type sourceClient struct {
	client  *http.Client
	limiter *sourceLimiter
}

type upstreamPhase uint32

const (
	upstreamConnecting upstreamPhase = iota
	upstreamDNS
	upstreamTLS
	upstreamSending
	upstreamHeaders
	upstreamBody
	upstreamQueue
)

// upstreamTimeout carries only a local phase, without the transport error,
// which may contain the source URL, proxy credentials, or query.
type upstreamTimeout struct {
	phase upstreamPhase
}

func (e upstreamTimeout) Error() string {
	switch e.phase {
	case upstreamDNS:
		return "解析上游弹幕源域名超时（DNS）"
	case upstreamTLS:
		return "上游弹幕接口 TLS 握手超时"
	case upstreamSending:
		return "发送上游弹幕请求超时"
	case upstreamHeaders:
		return "等待上游弹幕接口响应头超时"
	case upstreamBody:
		return "读取上游弹幕响应体超时"
	case upstreamQueue:
		return "等候弹幕源请求名额超时"
	default:
		return "连接上游弹幕接口超时（TCP 或代理）"
	}
}

func (e upstreamTimeout) Unwrap() error { return context.DeadlineExceeded }

func traceUpstream(ctx context.Context, started time.Time, sent *atomic.Int64) (context.Context, *atomic.Uint32) {
	phase := new(atomic.Uint32)
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			sent.Store(-1)
			phase.Store(uint32(upstreamConnecting))
		},
		DNSStart: func(httptrace.DNSStartInfo) {
			phase.CompareAndSwap(uint32(upstreamConnecting), uint32(upstreamDNS))
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			if info.Err == nil {
				phase.CompareAndSwap(uint32(upstreamDNS), uint32(upstreamConnecting))
			}
		},
		ConnectStart: func(string, string) {
			phase.CompareAndSwap(uint32(upstreamDNS), uint32(upstreamConnecting))
		},
		TLSHandshakeStart: func() {
			phase.Store(uint32(upstreamTLS))
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				// An HTTPS proxy may still need to open a CONNECT tunnel.
				phase.CompareAndSwap(uint32(upstreamTLS), uint32(upstreamConnecting))
			}
		},
		GotConn: func(httptrace.GotConnInfo) {
			phase.Store(uint32(upstreamSending))
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sent.Store(int64(time.Since(started)))
				phase.CompareAndSwap(uint32(upstreamSending), uint32(upstreamHeaders))
			}
		},
		GotFirstResponseByte: func() {
			phase.Store(uint32(upstreamHeaders))
		},
	}
	return httptrace.WithClientTrace(ctx, trace), phase
}

type sourceAnime struct {
	ID              int64
	Title           string
	Type            string
	TypeDescription string
	ImageURL        string
	StartDate       string
	EpisodeCount    int
	Rating          float64
	IsFavorited     bool
	Seasons         []sourceSeason
}

type sourceSeason struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	AirDate      string `json:"airDate"`
	EpisodeCount int    `json:"episodeCount"`
}

// Some compatible sources use numeric season IDs. They are opaque keys
// into this title's seasons table, never the season ordinal itself.
func (s *sourceSeason) UnmarshalJSON(data []byte) error {
	type plain sourceSeason
	var value struct {
		plain
		ID upstreamText `json:"id"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*s = sourceSeason(value.plain)
	s.ID = string(value.ID)
	return nil
}

type sourceEpisode struct {
	ID              int64
	AnimeID         int64
	AnimeTitle      string
	Title           string
	Type            string
	TypeDescription string
	SeasonID        string
	Number          string
	AirDate         string
	StartDate       string
	SeasonNumber    string
	SeriesSeason    string
	SeasonName      string
	Year            string
	Aliases         []string
	Suggested       bool
	confirmed       bool   // explicit positive /match, required for an AI-proposed alias
	basis           string // Local verification summary only, never taken from a source.
}

type comment struct {
	Time  float64
	Mode  int
	Color int
	Text  string
}

// Compatible servers return some counters as either a string or a number.
type upstreamText string

func (v *upstreamText) UnmarshalJSON(data []byte) error {
	var text string
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
	} else {
		var number json.Number
		if err := json.Unmarshal(data, &number); err != nil {
			return err
		}
		text = number.String()
	}
	*v = upstreamText(text)
	return nil
}

type upstreamEpisode struct {
	ID           json.Number  `json:"episodeId"`
	Title        string       `json:"episodeTitle"`
	SeasonID     upstreamText `json:"seasonId"`
	SeasonNumber upstreamText `json:"seasonNumber"`
	Number       upstreamText `json:"episodeNumber"`
	AirDate      string       `json:"airDate"`
}

// Optional aliases vary by implementation. Use only short, plain string
// values; unsupported alias formats must not break an otherwise valid reply.
type upstreamAliases []string

func (a *upstreamAliases) UnmarshalJSON(data []byte) error {
	var labels []string
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		labels = strings.Split(s, " / ")
	} else if json.Unmarshal(data, &labels) != nil {
		return nil
	}
	for _, label := range labels {
		if len(*a) >= 8 {
			break
		}
		if label = mediaLabel(label); label != "" {
			*a = append(*a, label)
		}
	}
	return nil
}

type upstreamAnime struct {
	ID              json.Number       `json:"animeId"`
	Title           string            `json:"animeTitle"`
	Type            string            `json:"type"`
	TypeDescription string            `json:"typeDescription"`
	ImageURL        string            `json:"imageUrl"`
	StartDate       string            `json:"startDate"`
	Year            upstreamText      `json:"year"`
	SeasonNumber    upstreamText      `json:"seasonNumber"`
	Aliases         upstreamAliases   `json:"aliases"`
	EpisodeCount    int               `json:"episodeCount"`
	Rating          float64           `json:"rating"`
	IsFavorited     bool              `json:"isFavorited"`
	Seasons         []sourceSeason    `json:"seasons"`
	Episodes        []upstreamEpisode `json:"episodes"`
	EpisodeList     []upstreamEpisode `json:"episodeList"`
}

func (a upstreamAnime) anime() sourceAnime {
	id, _ := a.ID.Int64()
	return sourceAnime{
		ID: id, Title: a.Title, Type: a.Type, TypeDescription: a.TypeDescription,
		ImageURL: a.ImageURL, StartDate: a.StartDate, EpisodeCount: a.EpisodeCount,
		Rating: a.Rating, IsFavorited: a.IsFavorited, Seasons: a.Seasons,
	}
}

func (a upstreamAnime) episodes() []sourceEpisode {
	anime := a.anime()
	items := a.Episodes
	if len(items) == 0 {
		items = a.EpisodeList
	}
	seasonNames := make(map[string]string, len(a.Seasons))
	for _, s := range a.Seasons {
		if s.ID != "" {
			if old, ok := seasonNames[s.ID]; ok && old != s.Name {
				seasonNames[s.ID] = ""
			} else {
				seasonNames[s.ID] = s.Name
			}
		}
	}
	var episodes []sourceEpisode
	for _, item := range items {
		id, _ := item.ID.Int64()
		if id > 0 {
			episodes = append(episodes, sourceEpisode{
				ID: id, AnimeID: anime.ID, AnimeTitle: anime.Title,
				Title: item.Title, Type: anime.Type, TypeDescription: anime.TypeDescription,
				SeasonID: string(item.SeasonID), Number: string(item.Number), AirDate: item.AirDate, StartDate: anime.StartDate,
				SeasonNumber: string(item.SeasonNumber), SeriesSeason: string(a.SeasonNumber),
				SeasonName: seasonNames[string(item.SeasonID)], Year: string(a.Year), Aliases: a.Aliases,
			})
		}
	}
	return episodes
}

type upstreamResult struct {
	Success   *bool `json:"success"`
	ErrorCode int   `json:"errorCode"`
}

type upstreamCode int

func (code upstreamCode) Error() string {
	return fmt.Sprintf("上游接口返回失败（代码 %d）", code)
}

func (r upstreamResult) check() error {
	if r.ErrorCode != 0 || r.Success != nil && !*r.Success {
		return upstreamCode(r.ErrorCode)
	}
	return nil
}

func (c sourceClient) match(ctx context.Context, s source, fileName string) (int64, bool, error) {
	episode, matched, err := c.identify(ctx, s, fileName)
	return episode.ID, matched, err
}

func (c sourceClient) identify(ctx context.Context, s source, fileName string) (sourceEpisode, bool, error) {
	result, err := c.identifyPlan(ctx, s, singleMatch(fileName))
	return result.episode, result.episode.ID > 0, err
}

type matchListing struct {
	episodes    []sourceEpisode
	dandanEmpty bool
}

func (c sourceClient) matchCandidates(ctx context.Context, s source, fileName string) (matchListing, error) {
	body := struct {
		FileName      string  `json:"fileName"`
		FileHash      *string `json:"fileHash"`
		FileSize      int64   `json:"fileSize"`
		VideoDuration float64 `json:"videoDuration"`
		MatchMode     string  `json:"matchMode"`
	}{FileName: fileName, MatchMode: "fileNameOnly"}
	var result struct {
		upstreamResult
		IsMatched    *bool           `json:"isMatched"`
		ErrorMessage json.RawMessage `json:"errorMessage"`
		Matches      []struct {
			upstreamEpisode
			AnimeID         json.Number     `json:"animeId"`
			AnimeTitle      string          `json:"animeTitle"`
			Type            string          `json:"type"`
			TypeDescription string          `json:"typeDescription"`
			StartDate       string          `json:"startDate"`
			Year            upstreamText    `json:"year"`
			Aliases         upstreamAliases `json:"aliases"`
		} `json:"matches"`
	}
	if err := c.json(ctx, s, "/match", nil, body, &result); err != nil {
		return matchListing{}, err
	}
	if err := result.check(); err != nil {
		return matchListing{}, err
	}
	if result.IsMatched == nil && result.Matches == nil {
		return matchListing{}, errors.New("上游没有返回可读取的匹配结果")
	}
	var episodes []sourceEpisode
	for _, match := range result.Matches {
		id, err := match.ID.Int64()
		if err == nil && id > 0 {
			animeID, _ := match.AnimeID.Int64()
			episodes = append(episodes, sourceEpisode{
				ID: id, AnimeID: animeID, AnimeTitle: match.AnimeTitle,
				Title: match.Title, Type: match.Type, TypeDescription: match.TypeDescription,
				SeasonID: string(match.SeasonID), Number: string(match.Number), AirDate: match.AirDate, StartDate: match.StartDate,
				SeasonNumber: string(match.SeasonNumber), Year: string(match.Year), Aliases: match.Aliases,
				Suggested: result.IsMatched != nil && !*result.IsMatched,
				confirmed: result.IsMatched != nil && *result.IsMatched,
			})
		}
	}
	// This envelope is a hint for choosing one existing fallback, never
	// evidence that a candidate is right or a request to add another retry.
	empty := result.Success != nil && *result.Success && result.IsMatched != nil && !*result.IsMatched &&
		result.Matches != nil && len(result.Matches) == 0 && string(result.ErrorMessage) == `""`
	return matchListing{episodes: episodes, dandanEmpty: empty}, nil
}

func (c sourceClient) search(ctx context.Context, s source, keyword string, season ...string) ([]sourceAnime, error) {
	query := url.Values{"keyword": {keyword}}
	if len(season) > 0 && season[0] != "" {
		query.Set("season", season[0])
	}
	animes, _, err := c.searchAnimes(ctx, s, "/search/anime", query)
	if err != nil {
		return nil, err
	}
	var results []sourceAnime
	for _, candidate := range animes {
		if anime := candidate.anime(); anime.ID > 0 && strings.TrimSpace(anime.Title) != "" {
			results = append(results, anime)
		}
	}
	return results, nil
}

func (c sourceClient) episodes(ctx context.Context, s source, keyword string, number ...string) ([]sourceEpisode, error) {
	animes, _, err := c.episodeListings(ctx, s, keyword, number...)
	if err != nil {
		return nil, err
	}
	var results []sourceEpisode
	for _, anime := range animes {
		results = append(results, anime.episodes()...)
	}
	return results, nil
}

// Preserve catalog boundaries for order checks. Combining episodes from
// different shows or platforms can create a spurious continuous sequence.
func (c sourceClient) episodeListings(ctx context.Context, s source, keyword string, number ...string) ([]upstreamAnime, bool, error) {
	query := url.Values{"anime": {keyword}, "keyword": {keyword}}
	if len(number) > 0 && number[0] != "" {
		query.Set("episode", number[0])
	}
	return c.searchAnimes(ctx, s, "/search/episodes", query)
}

func (c sourceClient) searchAnimes(ctx context.Context, s source, path string, query url.Values) ([]upstreamAnime, bool, error) {
	var result struct {
		upstreamResult
		Animes  []upstreamAnime `json:"animes"`
		HasMore json.RawMessage `json:"hasMore"`
	}
	if err := c.json(ctx, s, path, query, nil, &result); err != nil {
		return nil, false, err
	}
	// Implementations also use 0/1 or strings. Malformed pagination must
	// not invalidate regular searches, or prove a directory complete.
	more := strings.ToLower(strings.Trim(string(result.HasMore), " \t\r\n\""))
	partial := more != "" && more != "false" && more != "0" && more != "null"
	return result.Animes, partial, result.check()
}

func (c sourceClient) bangumi(ctx context.Context, s source, id int64) (sourceAnime, []sourceEpisode, error) {
	var result struct {
		upstreamResult
		Bangumi *upstreamAnime `json:"bangumi"`
	}
	if err := c.json(ctx, s, "/bangumi/"+strconv.FormatInt(id, 10), nil, nil, &result); err != nil {
		return sourceAnime{}, nil, err
	}
	if err := result.check(); err != nil {
		return sourceAnime{}, nil, err
	}
	if result.Bangumi == nil {
		return sourceAnime{}, nil, errors.New("上游接口没有返回作品详情")
	}
	anime := result.Bangumi.anime()
	if anime.ID == 0 {
		result.Bangumi.ID = json.Number(strconv.FormatInt(id, 10))
		anime.ID = id
	}
	episodes := result.Bangumi.episodes()
	if anime.EpisodeCount == 0 {
		anime.EpisodeCount = len(episodes)
	}
	return anime, episodes, nil
}

type upstreamComment struct {
	P     string       `json:"p"`
	M     string       `json:"m"`
	Time  *json.Number `json:"time"`
	Mode  *json.Number `json:"mode"`
	Color *json.Number `json:"color"`
	Text  string       `json:"text"`
}

type invalidComments string

func (e invalidComments) Error() string { return string(e) }

func (c sourceClient) comments(ctx context.Context, s source, id int64, ordinal int) ([]comment, error) {
	return c.readComments(ctx, s, id, ordinal, c.commentRead(ctx, false))
}

func (c sourceClient) readComments(ctx context.Context, s source, id int64, ordinal int, read *commentRead) ([]comment, error) {
	body, err := c.fetchRequest(ctx, s, "/comment/"+strconv.FormatInt(id, 10), url.Values{"format": {"json"}}, nil, maxUpstreamCommentBody, read)
	if err != nil {
		return nil, err
	}
	decoding := time.Now()
	defer func() {
		read.fields = append(read.fields, "parseMs", time.Since(decoding).Milliseconds())
	}()
	body = bytes.TrimSpace(bytes.TrimPrefix(body, []byte{0xef, 0xbb, 0xbf}))
	if len(body) == 0 {
		return nil, invalidComments("上游没有返回弹幕数据")
	}
	var collector commentCollector
	if body[0] == '<' {
		err = decodeXMLComments(ctx, body, &collector)
	} else {
		if body[0] != '[' {
			var envelope struct {
				upstreamResult
				Comments json.RawMessage `json:"comments"`
			}
			if err := json.Unmarshal(body, &envelope); err != nil {
				return nil, invalidComments("上游返回的弹幕 JSON 无法读取")
			}
			if err := envelope.check(); err != nil {
				return nil, err
			}
			if len(envelope.Comments) == 0 || bytes.Equal(envelope.Comments, []byte("null")) {
				return nil, invalidComments("上游没有返回可读取的弹幕列表")
			}
			body = envelope.Comments
		}
		err = decodeJSONComments(ctx, body, &collector)
	}
	if err != nil {
		return nil, err
	}
	if collector.invalid > 0 {
		read.fields = append(read.fields, "invalidCommentCount", collector.invalid)
		if collector.received == 0 {
			return nil, invalidComments("上游返回了弹幕，但所有条目的时间、格式或内容均无效")
		}
	}
	if collector.received > 0 && collector.shortest.Text == "" {
		return nil, invalidComments("上游返回的单条弹幕均超过大小限制")
	}
	return collector.result(ctx, ordinal), nil
}

type commentCollector struct {
	items       []comment
	ranks       []uint64
	received    int
	invalid     int
	textBytes   int
	sampleShift uint
	shortest    comment
}

func (b *commentCollector) add(item upstreamComment) {
	entry, ok := item.comment()
	if !ok {
		b.invalid++
		return
	}
	b.received++
	size := len(entry.Text)
	if size > maxUpstreamCommentText {
		return
	}
	if b.shortest.Text == "" || size < len(b.shortest.Text) {
		b.shortest = entry
	}

	// Multiplication by the golden-ratio constant spreads consecutive input
	// positions across the rank range. Lowering the cutoff thins the entire
	// list instead of omitting the rest of the episode after the limit is hit.
	rank := uint64(b.received) * 0x9e3779b97f4a7c15
	for b.includes(rank) {
		if len(b.items) < maxUpstreamComments && b.textBytes+size <= maxUpstreamCommentText {
			b.items = append(b.items, entry)
			b.ranks = append(b.ranks, rank)
			b.textBytes += size
			return
		}
		b.sampleShift++
		items, ranks := b.items[:0], b.ranks[:0]
		for index, existing := range b.items {
			if b.includes(b.ranks[index]) {
				items = append(items, existing)
				ranks = append(ranks, b.ranks[index])
			} else {
				b.textBytes -= len(existing.Text)
			}
		}
		clear(b.items[len(items):])
		b.items, b.ranks = items, ranks
	}
}

func (b *commentCollector) includes(rank uint64) bool {
	return rank>>(64-b.sampleShift) == 0
}

func (b *commentCollector) result(ctx context.Context, ordinal int) []comment {
	items := b.items
	if len(items) == 0 && b.shortest.Text != "" {
		items = []comment{b.shortest}
	}
	if b.received > len(items) {
		trace(ctx, "source.comments.sampled", "弹幕超过解析上限，已保留限额内的弹幕",
			"sourceOrdinal", ordinal, "upstreamCommentCount", b.received, "commentCount", len(items))
	}
	return items
}

func decodeJSONComments(ctx context.Context, body []byte, collector *commentCollector) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	invalid := invalidComments("上游返回的弹幕 JSON 无法读取")
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return invalid
	}
	for decoder.More() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var item upstreamComment
		if err := decoder.Decode(&item); err != nil {
			return invalid
		}
		collector.add(item)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return invalid
	}
	return ctx.Err()
}

func decodeXMLComments(ctx context.Context, body []byte, collector *commentCollector) error {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	invalid := invalidComments("上游返回的弹幕 XML 无法读取")
	var seenRoot bool
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.Token()
		if err == io.EOF && seenRoot {
			return nil
		}
		if err != nil {
			return invalid
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if !seenRoot {
			if start.Name.Local != "i" {
				return invalid
			}
			seenRoot = true
			continue
		}
		if start.Name.Local != "d" {
			continue
		}
		var item struct {
			P string `xml:"p,attr"`
			M string `xml:",chardata"`
		}
		if err := decoder.DecodeElement(&item, &start); err != nil {
			return invalid
		}
		fields := strings.SplitN(item.P, ",", 5)
		if len(fields) < 4 {
			collector.invalid++
			continue
		}
		collector.add(upstreamComment{
			Time: numberField(fields[0]), Mode: numberField(fields[1]),
			Color: numberField(fields[3]), Text: item.M,
		})
	}
}

func (item upstreamComment) comment() (comment, bool) {
	result := comment{Mode: 1, Color: 0xffffff, Text: item.Text}
	if item.P != "" {
		fields := strings.SplitN(item.P, ",", 4)
		if len(fields) < 3 {
			return comment{}, false
		}
		item.Time = numberField(fields[0])
		item.Mode = numberField(fields[1])
		item.Color = numberField(fields[2])
	}
	if item.Time == nil {
		return comment{}, false
	}
	seconds, err := item.Time.Float64()
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return comment{}, false
	}
	result.Time = seconds
	if item.Mode != nil {
		mode, err := item.Mode.Int64()
		if err != nil || mode < 1 || mode > 9 {
			return comment{}, false
		}
		result.Mode = int(mode)
	}
	if item.Color != nil {
		color, err := item.Color.Int64()
		if err != nil || color < 0 || color > 0xffffff {
			return comment{}, false
		}
		result.Color = int(color)
	}
	if result.Text == "" {
		result.Text = item.M
	}
	return result, strings.TrimSpace(result.Text) != ""
}

func numberField(field string) *json.Number {
	number := json.Number(strings.TrimSpace(field))
	return &number
}

func (c sourceClient) json(ctx context.Context, s source, path string, query url.Values, body, out any) error {
	data, err := c.fetch(ctx, s, path, query, body, maxUpstreamMetadata)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), out); err != nil {
		return errors.New("上游返回的 JSON 无法读取")
	}
	return nil
}

func (c sourceClient) fetch(ctx context.Context, s source, endpoint string, query url.Values, body any, limit int64) ([]byte, error) {
	return c.fetchRequest(ctx, s, endpoint, query, body, limit, nil)
}

func (c sourceClient) fetchRequest(ctx context.Context, s source, endpoint string, query url.Values, body any, limit int64, read *commentRead) ([]byte, error) {
	target, err := url.Parse(s.URL)
	if err != nil {
		return nil, errors.New("弹幕接口地址无法解析")
	}
	path := strings.TrimRight(target.EscapedPath(), "/")
	if !strings.HasSuffix(strings.ToLower(path), "/api/v2") {
		path += "/api/v2"
	}
	path += endpoint
	target.Path, _ = url.PathUnescape(path)
	target.RawPath = path
	if len(query) > 0 {
		values := target.Query()
		for key, items := range query {
			values[key] = items
		}
		target.RawQuery = values.Encode()
	}

	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, errors.New("无法编码上游弹幕请求")
		}
		reader = bytes.NewReader(payload)
	}
	if c.limiter != nil {
		queueStarted := time.Now()
		queueContext, cancelQueue := context.WithTimeout(ctx, sourceHTTPTimeout)
		release, err := c.limiter.acquire(queueContext, s.URL)
		cancelQueue()
		if read != nil {
			read.fields = append(read.fields, "queueMs", time.Since(queueStarted).Milliseconds())
		}
		if err != nil {
			return nil, err
		}
		defer release()
	}
	timeout := sourceHTTPTimeout
	if read != nil {
		timeout = read.budget
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()
	var sent atomic.Int64
	sent.Store(-1)
	requestContext, phase := traceUpstream(ctx, started, &sent)
	request, err := http.NewRequestWithContext(requestContext, method, target.String(), reader)
	if err != nil {
		return nil, errors.New("无法创建上游弹幕请求")
	}
	request.Header.Set("Accept", "application/json, application/xml;q=0.9")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := c.client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if read != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		read.headers(time.Since(started), time.Duration(sent.Load()), status)
	}
	if err != nil {
		return nil, upstreamConnectionError(ctx, err, upstreamPhase(phase.Load()))
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, upstreamStatus(response.StatusCode)
	}
	download := time.Now()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if read != nil {
		read.fields = append(read.fields, "downloadMs", time.Since(download).Milliseconds(), "bodyBytes", len(data))
	}
	if err != nil {
		if failure := upstreamTimingError(ctx, err, upstreamBody); failure != nil {
			return nil, failure
		}
		return nil, errors.New("无法读取上游弹幕响应")
	}
	if int64(len(data)) > limit {
		return nil, upstreamBodyTooLarge{limit: limit}
	}
	return data, nil
}

type upstreamStatus int

func (s upstreamStatus) Error() string {
	return fmt.Sprintf("上游弹幕接口返回 HTTP %d", s)
}

type upstreamBodyTooLarge struct {
	limit int64
}

func (e upstreamBodyTooLarge) Error() string {
	if e.limit >= 1<<20 {
		return fmt.Sprintf("上游弹幕响应超过大小限制（上限 %d MiB）", e.limit>>20)
	}
	return fmt.Sprintf("上游弹幕响应超过大小限制（上限 %d KiB）", e.limit>>10)
}

func upstreamTimingError(ctx context.Context, err error, phase upstreamPhase) error {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var timeout net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &timeout) && timeout.Timeout()) {
		return upstreamTimeout{phase: phase}
	}
	return nil
}

func upstreamConnectionError(ctx context.Context, err error, phase upstreamPhase) error {
	var dns *net.DNSError
	isDNS := errors.As(err, &dns)
	if isDNS {
		phase = upstreamDNS
	}
	if failure := upstreamTimingError(ctx, err, phase); failure != nil {
		return failure
	}
	var certificate *tls.CertificateVerificationError
	switch {
	case isDNS:
		return errors.New("无法解析上游弹幕源域名")
	case errors.As(err, &certificate):
		return errors.New("上游弹幕源的 HTTPS 证书校验失败")
	default:
		return errors.New("无法连接上游弹幕接口")
	}
}
