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
)

const (
	maxSources             = 8
	maxUpstreamBody        = 4 << 20
	maxUpstreamMetadata    = 256 << 10
	maxUpstreamComments    = 25000
	maxUpstreamCommentText = 1 << 20
)

type source struct {
	Name string
	URL  string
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
	client *http.Client
}

type upstreamPhase uint32

const (
	upstreamConnecting upstreamPhase = iota
	upstreamDNS
	upstreamTLS
	upstreamSending
	upstreamHeaders
	upstreamBody
)

// upstreamTimeout carries only a local phase enum. It discards the transport
// error, which may contain the source URL, proxy credentials, or query.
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
	default:
		return "连接上游弹幕接口超时（TCP 或代理）"
	}
}

func (e upstreamTimeout) Unwrap() error { return context.DeadlineExceeded }

func traceUpstream(ctx context.Context) (context.Context, *atomic.Uint32) {
	phase := new(atomic.Uint32)
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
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
}

type comment struct {
	Time  float64
	Mode  int
	Color int
	Text  string
}

type upstreamEpisode struct {
	ID       json.Number `json:"episodeId"`
	Title    string      `json:"episodeTitle"`
	SeasonID string      `json:"seasonId"`
	Number   string      `json:"episodeNumber"`
	AirDate  string      `json:"airDate"`
}

type upstreamAnime struct {
	ID              json.Number       `json:"animeId"`
	Title           string            `json:"animeTitle"`
	Type            string            `json:"type"`
	TypeDescription string            `json:"typeDescription"`
	ImageURL        string            `json:"imageUrl"`
	StartDate       string            `json:"startDate"`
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
	var episodes []sourceEpisode
	for _, item := range items {
		id, _ := item.ID.Int64()
		if id > 0 {
			episodes = append(episodes, sourceEpisode{
				ID: id, AnimeID: anime.ID, AnimeTitle: anime.Title,
				Title: item.Title, Type: anime.Type, TypeDescription: anime.TypeDescription,
				SeasonID: item.SeasonID, Number: item.Number, AirDate: item.AirDate,
			})
		}
	}
	return episodes
}

type upstreamResult struct {
	Success   *bool `json:"success"`
	ErrorCode int   `json:"errorCode"`
}

func (r upstreamResult) check() error {
	if r.Success != nil && !*r.Success {
		return fmt.Errorf("上游接口返回失败（代码 %d）", r.ErrorCode)
	}
	return nil
}

func (c sourceClient) match(ctx context.Context, s source, fileName string) (int64, bool, error) {
	episode, matched, err := c.identify(ctx, s, fileName)
	return episode.ID, matched, err
}

// matchRequest carries the hints a player sends to the dandanplay match API.
// The official library is the only place a file hash can resolve, but compatible
// servers also read the size, duration and mode while matching a file name.
type matchRequest struct {
	FileName      string  `json:"fileName"`
	FileHash      string  `json:"fileHash,omitempty"`
	FileSize      int64   `json:"fileSize,omitempty"`
	VideoDuration float64 `json:"videoDuration,omitempty"`
	MatchMode     string  `json:"matchMode,omitempty"`
}

func (c sourceClient) identify(ctx context.Context, s source, fileName string) (sourceEpisode, bool, error) {
	return c.identifyWith(ctx, s, matchRequest{FileName: fileName, MatchMode: "fileNameOnly"})
}

func (c sourceClient) identifyWith(ctx context.Context, s source, request matchRequest) (sourceEpisode, bool, error) {
	if request.MatchMode == "" {
		request.MatchMode = "fileNameOnly"
	}
	var result struct {
		upstreamResult
		IsMatched *bool `json:"isMatched"`
		Matches   []struct {
			upstreamEpisode
			AnimeID         json.Number `json:"animeId"`
			AnimeTitle      string      `json:"animeTitle"`
			Type            string      `json:"type"`
			TypeDescription string      `json:"typeDescription"`
		} `json:"matches"`
	}
	if err := c.json(ctx, s, "/match", nil, request, &result); err != nil {
		return sourceEpisode{}, false, err
	}
	if err := result.check(); err != nil {
		return sourceEpisode{}, false, err
	}
	if result.IsMatched != nil && !*result.IsMatched {
		return sourceEpisode{}, false, nil
	}
	for _, match := range result.Matches {
		id, _ := match.ID.Int64()
		if id > 0 {
			animeID, _ := match.AnimeID.Int64()
			return sourceEpisode{
				ID: id, AnimeID: animeID, AnimeTitle: match.AnimeTitle,
				Title: match.Title, Type: match.Type, TypeDescription: match.TypeDescription,
				SeasonID: match.SeasonID, Number: match.Number, AirDate: match.AirDate,
			}, true, nil
		}
	}
	return sourceEpisode{}, false, nil
}

// identifyByTitle matches through the search API instead of the file name the
// player supplied. Clients such as Yamby post the raw media file name, which many
// upstreams reject once it carries release tags, so the title and episode number
// parsed from that name are used as a second attempt.
func (c sourceClient) identifyByTitle(ctx context.Context, s source, fileName string) (sourceEpisode, bool, error) {
	title, episode, ok := parseEpisodeTitle(fileName)
	if !ok {
		return sourceEpisode{}, false, nil
	}
	items, err := c.episodes(ctx, s, title, strconv.Itoa(episode))
	if err != nil {
		return sourceEpisode{}, false, err
	}
	for _, item := range items {
		if episodeNumber(item.Number) == episode || episodeNumber(item.Title) == episode {
			return item, true, nil
		}
	}
	return sourceEpisode{}, false, nil
}

func (c sourceClient) search(ctx context.Context, s source, keyword string, season ...string) ([]sourceAnime, error) {
	query := url.Values{"keyword": {keyword}}
	if len(season) > 0 && season[0] != "" {
		query.Set("season", season[0])
	}
	animes, err := c.searchAnimes(ctx, s, "/search/anime", query)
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
	query := url.Values{"anime": {keyword}, "keyword": {keyword}}
	if len(number) > 0 && number[0] != "" {
		query.Set("episode", number[0])
	}
	animes, err := c.searchAnimes(ctx, s, "/search/episodes", query)
	if err != nil {
		return nil, err
	}
	var results []sourceEpisode
	for _, anime := range animes {
		results = append(results, anime.episodes()...)
	}
	return results, nil
}

func (c sourceClient) searchAnimes(ctx context.Context, s source, path string, query url.Values) ([]upstreamAnime, error) {
	var result struct {
		upstreamResult
		Animes []upstreamAnime `json:"animes"`
	}
	if err := c.json(ctx, s, path, query, nil, &result); err != nil {
		return nil, err
	}
	return result.Animes, result.check()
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

func (c sourceClient) comments(ctx context.Context, s source, id int64) ([]comment, error) {
	body, err := c.fetch(ctx, s, "/comment/"+strconv.FormatInt(id, 10), url.Values{"format": {"json"}}, nil, maxUpstreamBody)
	if err != nil {
		return nil, err
	}
	body = bytes.TrimSpace(bytes.TrimPrefix(body, []byte{0xef, 0xbb, 0xbf}))
	if len(body) == 0 {
		return nil, errors.New("上游没有返回弹幕数据")
	}
	if body[0] == '<' {
		return decodeXMLComments(body)
	}
	if body[0] != '[' {
		var envelope struct {
			upstreamResult
			Comments json.RawMessage `json:"comments"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			return nil, errors.New("上游返回的弹幕 JSON 无法读取")
		}
		if err := envelope.check(); err != nil {
			return nil, err
		}
		if len(envelope.Comments) == 0 {
			return nil, errors.New("上游没有返回可读取的弹幕列表")
		}
		body = envelope.Comments
	}
	return decodeJSONComments(body)
}

type commentCollector struct {
	items     []comment
	textBytes int
}

func (b *commentCollector) add(item upstreamComment) error {
	parsed, ok := item.comment()
	if !ok {
		return nil
	}
	b.textBytes += len(parsed.Text)
	if len(b.items) >= maxUpstreamComments || b.textBytes > maxUpstreamCommentText {
		return errors.New("上游弹幕超过条数或文本大小限制")
	}
	b.items = append(b.items, parsed)
	return nil
}

func decodeJSONComments(body []byte) ([]comment, error) {
	if bytes.Equal(body, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	invalid := errors.New("上游返回的弹幕 JSON 无法读取")
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return nil, invalid
	}
	var collector commentCollector
	for decoder.More() {
		var item upstreamComment
		if err := decoder.Decode(&item); err != nil {
			return nil, invalid
		}
		if err := collector.add(item); err != nil {
			return nil, err
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return nil, invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, invalid
	}
	return collector.items, nil
}

func decodeXMLComments(body []byte) ([]comment, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	invalid := errors.New("上游返回的弹幕 XML 无法读取")
	var collector commentCollector
	var seenRoot bool
	for {
		token, err := decoder.Token()
		if err == io.EOF && seenRoot {
			return collector.items, nil
		}
		if err != nil {
			return nil, invalid
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if !seenRoot {
			if start.Name.Local != "i" {
				return nil, invalid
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
			return nil, invalid
		}
		fields := strings.SplitN(item.P, ",", 5)
		if len(fields) < 4 {
			continue
		}
		if err := collector.add(upstreamComment{
			Time: numberField(fields[0]), Mode: numberField(fields[1]),
			Color: numberField(fields[3]), Text: item.M,
		}); err != nil {
			return nil, err
		}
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
	requestContext, phase := traceUpstream(ctx)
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
	if err != nil {
		return nil, upstreamConnectionError(ctx, err, upstreamPhase(phase.Load()))
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("上游弹幕接口返回 HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		if failure := upstreamTimingError(ctx, err, upstreamBody); failure != nil {
			return nil, failure
		}
		return nil, errors.New("无法读取上游弹幕响应")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("上游弹幕响应超过大小限制")
	}
	return data, nil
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
