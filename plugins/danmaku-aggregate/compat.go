package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	compatIndexCapacity = 8192
	compatTextLimit     = 512
	compatSearchLimit   = 500
	compatDetailLimit   = 1500
)

type compatStatus struct {
	Success      bool   `json:"success"`
	ErrorCode    int    `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

type compatEpisode struct {
	ID    int64  `json:"episodeId"`
	Title string `json:"episodeTitle"`
}

type compatAnime struct {
	ID              int64           `json:"animeId"`
	BangumiID       string          `json:"bangumiId"`
	Title           string          `json:"animeTitle"`
	Type            string          `json:"type"`
	TypeDescription string          `json:"typeDescription"`
	ImageURL        string          `json:"imageUrl,omitempty"`
	StartDate       *string         `json:"startDate"`
	EpisodeCount    int             `json:"episodeCount"`
	Rating          float64         `json:"rating"`
	IsFavorited     bool            `json:"isFavorited"`
	Episodes        []compatEpisode `json:"episodes,omitempty"`
}

type compatMatch struct {
	AnimeID         int64   `json:"animeId"`
	AnimeTitle      string  `json:"animeTitle"`
	EpisodeID       int64   `json:"episodeId"`
	EpisodeTitle    string  `json:"episodeTitle"`
	Type            string  `json:"type"`
	TypeDescription string  `json:"typeDescription"`
	Shift           float64 `json:"shift"`
}

type compatBangumi struct {
	compatAnime
	Episodes []compatDetailEpisode `json:"episodes"`
	Seasons  []compatSeason        `json:"seasons"`
}

type compatDetailEpisode struct {
	compatEpisode
	SeasonID string  `json:"seasonId"`
	Number   string  `json:"episodeNumber"`
	AirDate  *string `json:"airDate"`
}

type compatSeason struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	AirDate      *string `json:"airDate"`
	EpisodeCount int     `json:"episodeCount"`
}

type compatComment struct {
	ID         int    `json:"cid"`
	Parameters string `json:"p"`
	Text       string `json:"m"`
}

func compatFailure(status int, message string) *sdk.Response {
	return sdk.JSON(status, compatStatus{ErrorCode: status, ErrorMessage: message})
}

func (p *plugin) compat(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	return p.compatResponse(r, p.authorizeKey)
}

// compatAnonymous serves the key-less address an admin can enable for players on
// the local network, so a player only needs http://server:port/api/danmu-source.
func (p *plugin) compatAnonymous(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	return p.compatResponse(r, p.authorizePublic)
}

type compatAuthorizer func(ctx context.Context, request *sdk.Request, config settings) bool

func (p *plugin) compatResponse(r *sdk.Request, authorize compatAuthorizer) *sdk.Response {
	ctx, finish := p.beginTrace(r, "自定义弹幕 API")
	request := *r
	request.Context = ctx
	config := p.settings()
	var response *sdk.Response
	if !authorize(ctx, &request, config) {
		response = compatFailure(http.StatusNotFound, "此弹幕 API 地址不可用")
	} else {
		response = p.handleCompat(config, &request)
		operation := compatOperation(request.Route)
		if response.Status == http.StatusOK && operation != "/comment/{episodeId}" && operation != "/version" &&
			p.compatIDs.flush() != nil {
			trace(ctx, "compat.alias.write_failed", "保存播放器条目索引失败")
			response = compatFailure(http.StatusInternalServerError, "无法保存弹幕条目索引")
		}
	}
	response.Header.Set("Cache-Control", "private, no-store")
	response.Header.Set("X-Content-Type-Options", "nosniff")
	finish(response)
	return response
}

func (p *plugin) authorizeKey(ctx context.Context, request *sdk.Request, config settings) bool {
	switch {
	case config.accessKey == "":
		trace(ctx, "compat.authorization.disabled", "未配置播放器接入密钥")
		return false
	case subtle.ConstantTimeCompare([]byte(config.accessKey), []byte(request.Params["key"])) != 1:
		trace(ctx, "compat.authorization.invalid", "播放器接入密钥不匹配")
		return false
	}
	trace(ctx, "compat.authorization.ok", "播放器接入密钥校验通过", "sourceCount", len(config.sources))
	return true
}

// authorizePublic keeps the key-less entry closed unless the admin enabled it and
// the caller is on the local network.
func (p *plugin) authorizePublic(ctx context.Context, request *sdk.Request, config settings) bool {
	if !config.public {
		trace(ctx, "compat.public.disabled", "未开启内网免密钥接入")
		return false
	}
	if !privateRemote(request.RemoteAddr) {
		trace(ctx, "compat.public.refused", "免密钥接入只允许局域网来源")
		return false
	}
	trace(ctx, "compat.public.ok", "内网免密钥接入通过", "sourceCount", len(config.sources))
	return true
}

func privateRemote(remoteAddr string) bool {
	host := remoteAddr
	if parsed, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = parsed
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		// NovaEmby did not report the caller; the admin switch already gates this.
		return strings.TrimSpace(remoteAddr) == ""
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// compatOperation maps both route families onto the operation suffix handled below.
func compatOperation(route string) string {
	for _, prefix := range []string{compatPrefix, publicPrefix} {
		if operation, ok := strings.CutPrefix(route, prefix); ok {
			return operation
		}
	}
	switch route {
	case "/api/danmu-source/{key}/version", "/api/danmu-source/version":
		return "/version"
	}
	return ""
}

func (p *plugin) handleCompat(config settings, r *sdk.Request) *sdk.Response {
	switch operation := compatOperation(r.Route); operation {
	case "/search/anime":
		return p.compatSearch(config.sources, r)
	case "/search/episodes":
		return p.compatEpisodes(config.sources, r)
	case "/bangumi/{animeId}":
		return p.compatBangumi(config.sources, r)
	case "/comment/{episodeId}":
		return p.compatComments(config, r)
	case "/match":
		return p.compatIdentify(config.sources, r)
	case "/version":
		return p.compatVersion(r.Context)
	default:
		trace(r.Context, "compat.route.unknown", "未识别自定义弹幕 API 路由")
		return compatFailure(http.StatusNotFound, "此弹幕 API 地址不可用")
	}
}

func (p *plugin) compatVersion(ctx context.Context) *sdk.Response {
	version := ""
	if p.host != nil {
		version = p.host.Version()
	}
	trace(ctx, "compat.version.ok", "播放器版本探测已响应")
	return sdk.JSON(http.StatusOK, struct {
		Success    bool   `json:"success"`
		ServerName string `json:"serverName"`
		Version    string `json:"version"`
		ServerTime string `json:"serverTime"`
	}{Success: true, ServerName: "NovaEmby 弹幕聚合", Version: version, ServerTime: time.Now().UTC().Format(time.RFC3339)})
}

func (p *plugin) compatSearch(sources []source, r *sdk.Request) *sdk.Response {
	const operation = "search.anime"
	// Clients differ: Yamby sends keyword, some players send anime or title.
	keyword := firstText(r.Query.Get("keyword"), r.Query.Get("anime"), r.Query.Get("title"))
	if keyword == "" {
		trace(r.Context, "compat.input.invalid", "作品搜索缺少搜索词", "operation", operation)
		return compatFailure(http.StatusBadRequest, "请输入搜索词 keyword")
	}
	trace(r.Context, "compat.input.ok", "已解析作品搜索请求", "operation", operation)
	results, ok := queryCompatSources(r.Context, sources, operation, func(ctx context.Context, source source) ([]sourceAnime, error) {
		return p.client.search(ctx, source, keyword)
	}, func(items []sourceAnime) int { return len(items) })
	if !ok {
		return compatFailure(http.StatusBadGateway, "弹幕源暂时无法搜索")
	}
	animes := make([]compatAnime, 0)
	for i, list := range results {
		for _, anime := range list {
			if len(animes) == compatSearchLimit {
				break
			}
			if anime.ID > 0 {
				animes = append(animes, p.compatAnime(sources[i], anime))
			}
		}
	}
	if len(animes) == 0 {
		trace(r.Context, "compat.result.empty", "弹幕源未返回可用的作品", "operation", operation)
	}
	return compatJSON(r.Context, operation, len(animes), struct {
		compatStatus
		Animes []compatAnime `json:"animes"`
	}{compatStatus: compatStatus{Success: true}, Animes: animes})
}

func (p *plugin) compatEpisodes(sources []source, r *sdk.Request) *sdk.Response {
	const operation = "search.episodes"
	keyword := compatText(r.Query.Get("anime"))
	if keyword == "" {
		keyword = compatText(r.Query.Get("keyword"))
	}
	if keyword == "" {
		trace(r.Context, "compat.input.invalid", "分集搜索缺少片名", "operation", operation)
		return compatFailure(http.StatusBadRequest, "请输入片名 anime")
	}
	episodeFilter := compatText(r.Query.Get("episode"))
	trace(r.Context, "compat.input.ok", "已解析分集搜索请求", "operation", operation)
	results, ok := queryCompatSources(r.Context, sources, operation, func(ctx context.Context, source source) ([]sourceEpisode, error) {
		return p.client.episodes(ctx, source, keyword, episodeFilter)
	}, func(items []sourceEpisode) int { return len(items) })
	if !ok {
		return compatFailure(http.StatusBadGateway, "弹幕源暂时无法搜索分集")
	}
	animes := make([]compatAnime, 0)
	remaining := compatSearchLimit
	for i, list := range results {
		groups := make(map[string]int)
		for _, episode := range list {
			if remaining == 0 {
				break
			}
			if episode.ID <= 0 {
				continue
			}
			title := firstText(episode.AnimeTitle, keyword)
			groupKey := strconv.FormatInt(episode.AnimeID, 10) + "/" + title
			group, found := groups[groupKey]
			if !found {
				group = len(animes)
				groups[groupKey] = group
				animes = append(animes, p.compatAnime(sources[i], sourceAnime{
					ID: episode.AnimeID, Title: title, Type: episode.Type, TypeDescription: episode.TypeDescription,
				}))
			}
			mapped := p.compatEpisode(sources[i], episode, title, compatText(title+" "+episode.Title))
			animes[group].Episodes = append(animes[group].Episodes, mapped)
			animes[group].EpisodeCount++
			remaining--
		}
	}
	if remaining == compatSearchLimit {
		trace(r.Context, "compat.result.empty", "弹幕源未返回可用的分集", "operation", operation)
	}
	return compatJSON(r.Context, operation, compatSearchLimit-remaining, struct {
		compatStatus
		Animes []compatAnime `json:"animes"`
	}{compatStatus: compatStatus{Success: true}, Animes: animes})
}

func (p *plugin) compatBangumi(sources []source, r *sdk.Request) *sdk.Response {
	const operation = "bangumi"
	ref, sourceIndex, ok := p.compatIDs.lookup(r.Params["animeId"], "anime", sources)
	if !ok {
		trace(r.Context, "compat.alias.missing", "作品 ID 无效、未登记，或对应弹幕源已移除", "operation", operation)
		return compatFailure(http.StatusNotFound, "找不到该条目，请重新搜索")
	}
	trace(r.Context, "compat.input.ok", "已解析作品详情请求", "operation", operation, "sourceOrdinal", sourceIndex+1)
	source := sources[sourceIndex]
	started := time.Now()
	anime, episodes, err := p.client.bangumi(r.Context, source, ref.UpstreamID)
	traceCompatSource(r.Context, operation, sourceIndex, len(episodes), started, err)
	if err != nil {
		return compatFailure(http.StatusBadGateway, "弹幕源暂时无法读取分集")
	}
	anime.ID = ref.UpstreamID
	anime.Title = firstText(anime.Title, ref.Query)
	mapped := compatBangumi{
		compatAnime: p.compatAnime(source, anime),
		Episodes:    []compatDetailEpisode{},
		Seasons:     []compatSeason{},
	}
	seasonIDs := make(map[string]string, len(anime.Seasons))
	for _, season := range anime.Seasons {
		if len(mapped.Seasons) == compatDetailLimit {
			break
		}
		if _, duplicate := seasonIDs[season.ID]; duplicate {
			continue
		}
		localID := ""
		if season.ID != "" {
			digest := sha256.Sum256([]byte(mapped.BangumiID + "\x00" + season.ID))
			localID = hex.EncodeToString(digest[:8])
		}
		seasonIDs[season.ID] = localID
		mapped.Seasons = append(mapped.Seasons, compatSeason{
			ID: localID, Name: compatText(season.Name), AirDate: compatDate(season.AirDate), EpisodeCount: max(0, season.EpisodeCount),
		})
	}
	// Some upstreams only carry the episode number inside the episode title, and
	// players such as Yamby pick the episode by number.
	numbered := false
	for _, episode := range episodes {
		if compatText(episode.Number) != "" || episodeNumber(episode.Title) > 0 {
			numbered = true
			break
		}
	}
	for index, episode := range episodes {
		if len(mapped.Episodes) == compatDetailLimit {
			break
		}
		if episode.ID > 0 {
			detail := compatDetailEpisode{
				compatEpisode: p.compatEpisode(source, episode, anime.Title, compatText(anime.Title+" "+episode.Title)),
				SeasonID:      seasonIDs[episode.SeasonID],
				Number:        compatText(episode.Number),
				AirDate:       compatDate(episode.AirDate),
			}
			if detail.Number == "" {
				if number := episodeNumber(episode.Title); number > 0 {
					detail.Number = strconv.Itoa(number)
				}
			}
			if detail.Number == "" && !numbered && len(episodes) > 1 && !isMovieType(anime.Type) {
				detail.Number = strconv.Itoa(index + 1)
			}
			mapped.Episodes = append(mapped.Episodes, detail)
		}
	}
	if len(mapped.Episodes) == 0 {
		trace(r.Context, "compat.result.empty", "作品详情未返回可用的分集", "operation", operation)
	}
	return compatJSON(r.Context, operation, len(mapped.Episodes), struct {
		compatStatus
		Bangumi compatBangumi `json:"bangumi"`
	}{compatStatus: compatStatus{Success: true}, Bangumi: mapped})
}

func (p *plugin) compatIdentify(sources []source, r *sdk.Request) *sdk.Response {
	const operation = "match"
	var input struct {
		FileName      string  `json:"fileName"`
		FileHash      string  `json:"fileHash"`
		FileSize      int64   `json:"fileSize"`
		VideoDuration float64 `json:"videoDuration"`
		MatchMode     string  `json:"matchMode"`
	}
	if len(r.Body) > 8192 {
		trace(r.Context, "compat.input.invalid", "匹配请求超过大小限制", "operation", operation)
		return compatFailure(http.StatusBadRequest, "匹配请求格式无效")
	}
	if json.Unmarshal(r.Body, &input) != nil {
		trace(r.Context, "compat.input.invalid", "匹配请求的 JSON 无法解析", "operation", operation)
		return compatFailure(http.StatusBadRequest, "匹配请求格式无效")
	}
	fileName := strings.ReplaceAll(input.FileName, "\\", "/")
	if link, err := url.Parse(fileName); err == nil && link.Host != "" {
		fileName = link.Path
	}
	fileName = compatText(path.Base(fileName))
	if fileName == "" || fileName == "." || fileName == "/" {
		trace(r.Context, "compat.input.invalid", "匹配请求缺少可用的文件名", "operation", operation)
		return compatFailure(http.StatusBadRequest, "请输入媒体文件名 fileName")
	}
	trace(r.Context, "compat.input.ok", "已解析自动匹配请求", "operation", operation)
	request := matchRequest{
		FileName: fileName, FileHash: compatText(input.FileHash), FileSize: max(0, input.FileSize),
		VideoDuration: input.VideoDuration, MatchMode: compatText(input.MatchMode),
	}
	results, ok := queryCompatSources(r.Context, sources, operation, func(ctx context.Context, source source) (sourceEpisode, error) {
		episode, matched, err := p.client.identifyWith(ctx, source, request)
		if matched && err == nil {
			return episode, nil
		}
		// The player only sent a file name; when the upstream cannot match it,
		// search by the title and episode number recovered from that name.
		fallback, fallbackMatched, fallbackErr := p.client.identifyByTitle(ctx, source, fileName)
		if fallbackMatched {
			trace(ctx, "compat.match.fallback", "上游未匹配到该文件名，改用片名和集数搜索", "operation", operation)
			return fallback, nil
		}
		if err != nil {
			return sourceEpisode{}, err
		}
		if fallbackErr != nil {
			// A source without a usable search endpoint must still answer as a
			// plain "no match" instead of failing the whole match request.
			trace(ctx, "compat.match.fallback_error", "改用片名和集数搜索失败", "operation", operation,
				"reason", compatErrorReason(fallbackErr))
		}
		return sourceEpisode{}, nil
	}, func(episode sourceEpisode) int {
		if episode.ID > 0 {
			return 1
		}
		return 0
	})
	if !ok {
		return compatFailure(http.StatusBadGateway, "弹幕源暂时无法匹配")
	}
	matches := make([]compatMatch, 0, 1)
	for i, episode := range results {
		if episode.ID <= 0 {
			continue
		}
		animeTitle := firstText(episode.AnimeTitle, fileName)
		anime := p.compatAnime(sources[i], sourceAnime{ID: episode.AnimeID, Title: animeTitle})
		mapped := p.compatEpisode(sources[i], episode, animeTitle, fileName)
		matches = append(matches, compatMatch{
			AnimeID: anime.ID, AnimeTitle: anime.Title, EpisodeID: mapped.ID, EpisodeTitle: mapped.Title,
			Type: compatText(episode.Type), TypeDescription: compatText(episode.TypeDescription),
		})
		trace(r.Context, "compat.match.selected", "已选出匹配的弹幕分集", "sourceOrdinal", i+1)
		break
	}
	if len(matches) == 0 {
		trace(r.Context, "compat.result.empty", "弹幕源没有匹配的分集", "operation", operation)
	}
	return compatJSON(r.Context, operation, len(matches), struct {
		compatStatus
		IsMatched bool          `json:"isMatched"`
		Matches   []compatMatch `json:"matches"`
	}{compatStatus: compatStatus{Success: true}, IsMatched: len(matches) > 0, Matches: matches})
}

func (p *plugin) compatComments(config settings, r *sdk.Request) *sdk.Response {
	const operation = "comment"
	format := strings.ToLower(r.Query.Get("format"))
	if format != "" && format != "json" && format != "xml" {
		trace(r.Context, "compat.input.invalid", "不支持请求的弹幕格式", "operation", operation)
		return compatFailure(http.StatusBadRequest, "弹幕格式支持 json 或 xml")
	}
	if format == "" {
		format = "json"
	}
	ref, sourceIndex, ok := p.compatIDs.lookup(r.Params["episodeId"], "episode", config.sources)
	if !ok {
		trace(r.Context, "compat.alias.missing", "分集 ID 无效、未登记，或对应弹幕源已移除", "operation", operation, "format", format)
		return compatFailure(http.StatusNotFound, "找不到该分集，请重新搜索或匹配")
	}
	trace(r.Context, "compat.input.ok", "已解析弹幕下载请求", "operation", operation, "format", format, "sourceOrdinal", sourceIndex+1)
	started := time.Now()
	comments, err := p.aggregator.resolveSeed(r.Context, config.sources, config.mode, ref.Query, sourceIndex, ref.UpstreamID)
	if err != nil {
		trace(r.Context, "compat.comments.failed", "聚合弹幕失败", "elapsedMs", time.Since(started).Milliseconds(), "reason", compatErrorReason(err))
		return compatFailure(http.StatusBadGateway, "弹幕源暂时无法读取弹幕")
	}
	trace(r.Context, "compat.comments.loaded", "聚合弹幕已读取", "elapsedMs", time.Since(started).Milliseconds(), "commentCount", len(comments))
	if len(comments) == 0 {
		trace(r.Context, "compat.result.empty", "匹配的弹幕源没有可用弹幕", "operation", operation)
	}
	if format == "xml" {
		document, err := renderXML(comments)
		if err != nil {
			trace(r.Context, "compat.encode.failed", "XML 弹幕编码失败", "operation", operation, "format", format)
			return compatFailure(http.StatusInternalServerError, "无法生成 XML 弹幕")
		}
		trace(r.Context, "compat.encode.ok", "XML 弹幕已编码", "operation", operation, "format", format, "commentCount", len(comments))
		return sdk.Bytes(http.StatusOK, "application/xml; charset=utf-8", document)
	}
	formatted := make([]compatComment, 0, len(comments))
	for i, c := range comments {
		formatted = append(formatted, compatComment{
			ID:         i + 1,
			Parameters: strconv.FormatFloat(c.Time, 'f', 3, 64) + "," + strconv.Itoa(c.Mode) + "," + strconv.Itoa(c.Color) + ",0",
			Text:       c.Text,
		})
	}
	return compatJSON(r.Context, operation, len(formatted), struct {
		compatStatus
		Count    int             `json:"count"`
		Comments []compatComment `json:"comments"`
	}{compatStatus: compatStatus{Success: true}, Count: len(formatted), Comments: formatted})
}

func (p *plugin) compatAnime(source source, anime sourceAnime) compatAnime {
	title := compatText(anime.Title)
	id := p.compatIDs.alias(source, "anime", anime.ID, title)
	bangumiID := ""
	if id > 0 {
		bangumiID = strconv.FormatInt(id, 10)
	}
	return compatAnime{
		ID: id, BangumiID: bangumiID, Title: title, Type: compatText(anime.Type), TypeDescription: compatText(anime.TypeDescription),
		ImageURL: compatImage(anime.ImageURL, source.URL), StartDate: compatDate(anime.StartDate),
		EpisodeCount: max(0, anime.EpisodeCount), Rating: anime.Rating, IsFavorited: anime.IsFavorited,
	}
}

func (p *plugin) compatEpisode(source source, episode sourceEpisode, animeTitle, query string) compatEpisode {
	return compatEpisode{
		ID:    p.compatIDs.alias(source, "episode", episode.ID, query),
		Title: firstText(episode.Title, animeTitle),
	}
}

func compatJSON(ctx context.Context, operation string, count int, payload any) *sdk.Response {
	response := sdk.JSON(http.StatusOK, payload)
	if response.Status != http.StatusOK {
		trace(ctx, "compat.encode.failed", "JSON 响应编码失败", "operation", operation, "format", "json")
		return response
	}
	trace(ctx, "compat.encode.ok", "JSON 响应已编码", "operation", operation, "format", "json", "resultCount", count)
	return response
}

func queryCompatSources[T any](ctx context.Context, sources []source, operation string, query func(context.Context, source) (T, error), count func(T) int) ([]T, bool) {
	results := make([]T, len(sources))
	if len(sources) == 0 {
		trace(ctx, "compat.source.none", "插件尚未配置弹幕源", "operation", operation)
		return results, true
	}
	completed := make(chan bool, len(sources))
	for i, source := range sources {
		go func() {
			started := time.Now()
			result, err := query(ctx, source)
			traceCompatSource(ctx, operation, i, count(result), started, err)
			if err == nil {
				results[i] = result
			}
			completed <- (err == nil)
		}()
	}
	var success bool
	for range sources {
		if <-completed {
			success = true
		}
	}
	return results, success
}

func traceCompatSource(ctx context.Context, operation string, index, count int, started time.Time, err error) {
	fields := []any{"operation", operation, "sourceOrdinal", index + 1, "elapsedMs", time.Since(started).Milliseconds()}
	if err != nil {
		trace(ctx, "compat.source.failed", "弹幕源查询失败", append(fields, "reason", compatErrorReason(err))...)
		return
	}
	trace(ctx, "compat.source.ok", "弹幕源查询完成", append(fields, "resultCount", count)...)
}

func compatErrorReason(err error) string {
	var timeout upstreamTimeout
	if errors.As(err, &timeout) {
		return timeout.Error()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "查询超时"
	case errors.Is(err, context.Canceled):
		return "请求已取消"
	}
	message := err.Error()
	switch message {
	case "无法连接上游弹幕接口", "连接上游弹幕接口超时", "无法解析上游弹幕源域名", "上游弹幕源的 HTTPS 证书校验失败",
		"无法读取上游弹幕响应", "上游弹幕响应超过大小限制",
		"上游返回的 JSON 无法读取", "上游接口没有返回作品详情", "上游没有返回弹幕数据",
		"上游返回的弹幕 JSON 无法读取", "上游没有返回可读取的弹幕列表", "上游弹幕超过条数或文本大小限制",
		"上游返回的弹幕 XML 无法读取", "弹幕接口地址无法解析", "无法创建上游弹幕请求":
		return message
	}
	if status, found := strings.CutPrefix(message, "上游弹幕接口返回 HTTP "); found {
		if code, parseErr := strconv.Atoi(status); parseErr == nil && code >= 100 && code < 600 {
			return "上游 HTTP " + strconv.Itoa(code)
		}
	}
	if code, found := strings.CutPrefix(message, "上游接口返回失败（代码 "); found {
		if safeCode, parseErr := strconv.Atoi(strings.TrimSuffix(code, "）")); parseErr == nil {
			return "上游 API 错误码 " + strconv.Itoa(safeCode)
		}
	}
	return "上游查询或聚合失败"
}

// isMovieType reports whether an upstream type marks a single film, where an
// index-based episode number would be misleading.
func isMovieType(value string) bool {
	value = strings.ToLower(value)
	return strings.Contains(value, "movie") || strings.Contains(value, "电影") || strings.Contains(value, "剧场版")
}

func firstText(values ...string) string {
	for _, value := range values {
		if result := compatText(value); result != "" {
			return result
		}
	}
	return ""
}

func compatText(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > compatTextLimit {
		value = value[:compatTextLimit]
	}
	return strings.TrimSpace(strings.Map(func(character rune) rune {
		if character == utf8.RuneError || unicode.IsControl(character) {
			return -1
		}
		return character
	}, value))
}

func compatDate(value string) *string {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339, time.DateOnly} {
		if _, err := time.Parse(layout, value); err == nil {
			return &value
		}
	}
	return nil
}

func compatImage(raw, upstream string) string {
	if len(raw) > 2048 {
		return ""
	}
	image, err := url.Parse(raw)
	if err != nil || image.Host == "" || image.User != nil || (image.Scheme != "http" && image.Scheme != "https") {
		return ""
	}
	base, _ := url.Parse(upstream)
	if base != nil && strings.EqualFold(image.Hostname(), base.Hostname()) {
		return ""
	}
	image.RawQuery = ""
	image.ForceQuery = false
	image.Fragment = ""
	return image.String()
}

type compatReference struct {
	Source     string `json:"source"`
	Kind       string `json:"kind"`
	UpstreamID int64  `json:"upstreamId"`
	Query      string `json:"query"`
	Order      uint64 `json:"order"`
}

type compatIndex struct {
	mu      sync.Mutex
	file    string
	entries map[int64]compatReference
	order   uint64
	dirty   bool
}

func newCompatIndex(dataDir string) *compatIndex {
	index := &compatIndex{entries: make(map[int64]compatReference)}
	if dataDir == "" {
		return index
	}
	index.file = filepath.Join(dataDir, "compat-ids.json")
	file, err := os.Open(index.file)
	if err != nil {
		return index
	}
	defer file.Close()
	var stored map[int64]compatReference
	decoder := json.NewDecoder(io.LimitReader(file, 16<<20))
	if decoder.Decode(&stored) != nil || len(stored) > compatIndexCapacity {
		return index
	}
	for id, ref := range stored {
		if id > 0 && id <= 0x7fffffff && ref.UpstreamID > 0 && len(ref.Source) == sha256.Size*2 && (ref.Kind == "anime" || ref.Kind == "episode") {
			ref.Query = compatText(ref.Query)
			index.entries[id] = ref
			index.order = max(index.order, ref.Order)
		}
	}
	return index
}

func compatSourceID(source source) string {
	hash := sha256.Sum256([]byte(source.URL))
	return hex.EncodeToString(hash[:])
}

func (index *compatIndex) alias(source source, kind string, upstreamID int64, query string) int64 {
	if upstreamID <= 0 {
		return 0
	}
	sourceID := compatSourceID(source)
	query = compatText(query)
	index.mu.Lock()
	defer index.mu.Unlock()
	base := sourceID + "/" + kind + "/" + strconv.FormatInt(upstreamID, 10) + "/"
	for attempt := 0; ; attempt++ {
		hash := sha256.Sum256([]byte(base + strconv.Itoa(attempt)))
		id := int64(binary.BigEndian.Uint32(hash[:4]) & 0x7fffffff)
		if id == 0 {
			continue
		}
		ref, exists := index.entries[id]
		if exists && (ref.Source != sourceID || ref.Kind != kind || ref.UpstreamID != upstreamID) {
			continue
		}
		if !exists && len(index.entries) >= compatIndexCapacity {
			index.evictOldest()
		}
		if !exists || (ref.Query != query && query != "") {
			index.order++
			index.entries[id] = compatReference{Source: sourceID, Kind: kind, UpstreamID: upstreamID, Query: query, Order: index.order}
			index.dirty = true
		}
		return id
	}
}

func (index *compatIndex) evictOldest() {
	ids := make([]int64, 0, len(index.entries))
	for id := range index.entries {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return index.entries[ids[i]].Order < index.entries[ids[j]].Order
	})
	for _, id := range ids[:len(ids)/8] {
		delete(index.entries, id)
	}
}

func (index *compatIndex) lookup(rawID, kind string, sources []source) (compatReference, int, bool) {
	id, err := strconv.ParseInt(rawID, 10, 32)
	if err != nil || id <= 0 {
		return compatReference{}, 0, false
	}
	index.mu.Lock()
	ref, exists := index.entries[id]
	index.mu.Unlock()
	if exists && ref.Kind == kind {
		for i, source := range sources {
			if compatSourceID(source) == ref.Source {
				return ref, i, true
			}
		}
	}
	return compatReference{}, 0, false
}

func (index *compatIndex) flush() error {
	index.mu.Lock()
	defer index.mu.Unlock()
	if index.file == "" || !index.dirty {
		return nil
	}
	directory := filepath.Dir(index.file)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".compat-ids-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	writeErr := encoder.Encode(index.entries)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), index.file); err != nil {
		return err
	}
	index.dirty = false
	return nil
}
