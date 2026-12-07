package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	itemRoute         = "/api/danmu/{id}"
	rawRoute          = itemRoute + "/raw"
	compatPrefix      = "/api/danmu-source/{key}/api/v2"
	sourceHTTPTimeout = 12 * time.Second
	playbackWait      = 2 * time.Second
	senPlayerWait     = 5 * time.Second
	maxCacheMinutes   = 30 * 24 * 60
)

var (
	accessKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	itemIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

type settings struct {
	sources   []source
	mode      string
	accessKey string
}

func readSettings(config sdk.Config) (settings, error) {
	return readSettingsWithSources(config, sourceSettingsValuesFromConfig(config))
}

func readSettingsWithSources(config sdk.Config, values sourceSettingsValues) (settings, error) {
	sources, err := values.sourceList()
	if err != nil {
		return settings{}, err
	}
	key := strings.TrimSpace(config.String("accessKey"))
	if key != "" && !accessKeyPattern.MatchString(key) {
		return settings{}, errors.New("播放器接入密钥须为 16–128 位字母、数字、下划线或连字符")
	}
	return settings{sources: sources, mode: values.Mode, accessKey: key}, nil
}

func readCachePolicy(config sdk.Config) (enabled bool, ttl time.Duration, err error) {
	enabled, ttl = true, aggregateCacheTTL
	if value, exists := config["cacheEnabled"]; exists {
		var valid bool
		if enabled, valid = value.(bool); !valid {
			return false, 0, errors.New("请选择是否启用弹幕缓存")
		}
	}
	if _, exists := config["cacheRetentionMinutes"]; exists {
		minutes, err := strconv.ParseInt(config.String("cacheRetentionMinutes"), 10, 64)
		if err != nil || minutes < 1 || minutes > maxCacheMinutes {
			return false, 0, fmt.Errorf("弹幕缓存保留时长须为 1 到 %d 分钟的整数", maxCacheMinutes)
		}
		ttl = time.Duration(minutes) * time.Minute
	}
	return enabled, ttl, nil
}

type plugin struct {
	host           *sdk.Host
	client         sourceClient
	aggregator     *aggregator
	compatIDs      *compatIndex
	sourceSettings *sourceSettingsStore
	playback       playbackAccess
	diagnostics    diagnosticLog
	updates        pluginUpdates
	stopCache      context.CancelFunc
}

func main() {
	app := &plugin{client: sourceClient{client: &http.Client{
		Timeout: sourceHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return errors.New("弹幕源重定向次数过多")
			}
			req.Header.Del("Referer")
			return nil
		},
	}}}
	sdk.Run(&sdk.Plugin{
		OnInit:      app.start,
		OnConfigure: app.configure,
		OnShutdown:  app.stop,
		OnEvent:     app.observe,
		Routes:      app.routes(),
	})
}

func (p *plugin) start(h *sdk.Host) error {
	cacheEnabled, cacheTTL, err := readCachePolicy(h.Config())
	if err != nil {
		return err
	}
	saved, err := openSourceSettingsStore(h.DataDir())
	if err != nil {
		return err
	}
	if isSourceSettingsBridge(h) {
		if err := saved.migrate(sourceSettingsValuesFromConfig(h.Config())); err != nil {
			return err
		}
	}
	p.host = h
	p.sourceSettings = saved
	configuration := p.settings()
	p.client.limiter = newSourceLimiter(configuration.sources)
	saved.onSave = p.client.limiter.configure
	p.aggregator = newAggregatorWithCachePolicy(h.DataDir(), p.client, cacheEnabled, cacheTTL)
	cleanupContext, stopCache := context.WithCancel(context.Background())
	p.stopCache = stopCache
	go p.aggregator.runCacheCleanup(cleanupContext)
	p.compatIDs = newCompatIndex(h.DataDir())
	trace(p.diagnostics.start(context.Background()), "plugin.start", "弹幕插件已启动", "sourceCount", len(configuration.sources), "apiEnabled", configuration.accessKey != "")
	return nil
}

func (p *plugin) configure(h *sdk.Host, config sdk.Config) error {
	if _, err := readSettings(config); err != nil {
		return err
	}
	cacheEnabled, cacheTTL, err := readCachePolicy(config)
	if err != nil {
		return err
	}
	if isSourceSettingsBridge(h) {
		if err := p.sourceSettings.migrate(sourceSettingsValuesFromConfig(config)); err != nil {
			return err
		}
	}
	p.aggregator.setCachePolicy(cacheEnabled, cacheTTL)
	return nil
}

func (p *plugin) stop(h *sdk.Host) {
	if p.stopCache != nil {
		p.stopCache()
	}
	if isSourceSettingsBridge(h) && p.sourceSettings != nil {
		if err := p.sourceSettings.migrate(sourceSettingsValuesFromConfig(h.Config())); err != nil {
			h.Warn("停止插件时未能重新保存旧版弹幕源配置")
		}
	}
}

func (p *plugin) settings() settings {
	if p.host == nil {
		return settings{}
	}
	config := p.host.Config()
	if isSourceSettingsBridge(p.host) {
		current, _ := readSettings(config)
		return current
	}
	current, _ := readSettingsWithSources(config, p.sourceSettings.snapshot())
	return current
}

func (p *plugin) routes() map[string]sdk.HandlerFunc {
	routes := map[string]sdk.HandlerFunc{
		"GET " + itemRoute:                             p.mediaDanmaku,
		"GET " + rawRoute:                              p.mediaDanmaku,
		"GET " + compatPrefix + "/search/anime":        p.compat,
		"GET " + compatPrefix + "/search/episodes":     p.compat,
		"GET " + compatPrefix + "/bangumi/{animeId}":   p.compat,
		"GET " + compatPrefix + "/comment/{episodeId}": p.compat,
		"POST " + compatPrefix + "/match":              p.compat,
		"GET " + compatPrefix + "/version":             p.compat,
		"GET /api/danmu-source/{key}/version":          p.compat,
	}
	p.addDiagnosticRoutes(routes)
	return routes
}

func (p *plugin) mediaDanmaku(h *sdk.Host, r *sdk.Request) (response *sdk.Response) {
	requestContext, finish := p.beginTrace(r, "媒体服务器弹幕")
	defer func() { finish(response) }()
	if r.User == nil {
		trace(requestContext, "media.unauthorized", "媒体服务器弹幕请求缺少登录凭据")
		return sdk.Status(http.StatusUnauthorized)
	}
	format := nativeResponseFormat(r)
	trace(requestContext, "media.format", "已识别媒体接口的弹幕请求格式", "format", format)
	if format == "unsupported" {
		return sdk.JSON(http.StatusBadRequest, map[string]string{"error": "不支持该弹幕读取选项"})
	}
	config := p.settings()
	if format == "sources" || format == "sites" {
		return nativeSourceList(format, len(config.sources) > 0)
	}
	id := r.Params["id"]
	if id == "0" || !itemIDPattern.MatchString(id) {
		trace(requestContext, "media.invalid_id", "媒体 ID 无效")
		return sdk.Status(http.StatusNotFound)
	}
	wait := playbackWait
	if r.Route == rawRoute && requestPlayer(r) == "SenPlayer" {
		wait = senPlayerWait
		// Fit playback confirmation and upstream lookup within the host's 30s route timeout.
		var cancel context.CancelFunc
		requestContext, cancel = context.WithTimeout(requestContext, 29*time.Second)
		defer cancel()
	}
	waitStarted := time.Now()
	allowed := p.playback.allows(requestContext, r.User, id, wait)
	waited := time.Since(waitStarted)
	if !allowed {
		trace(requestContext, "media.playback_missing", "没有收到该账号和媒体条目对应的播放事件",
			"itemId", id, "elapsedMs", waited.Milliseconds(), "budgetMs", wait.Milliseconds())
		return sdk.Status(http.StatusNotFound)
	}
	if waited >= playbackWait {
		trace(requestContext, "media.playback_waited", "已收到稍后到达的播放事件",
			"itemId", id, "elapsedMs", waited.Milliseconds(), "budgetMs", wait.Milliseconds())
	}
	if len(config.sources) == 0 {
		trace(requestContext, "media.no_sources", "插件尚未配置上游弹幕源")
		return mediaResponse(format, id, nil)
	}
	ctx, cancel := context.WithTimeout(requestContext, 26*time.Second)
	defer cancel()
	itemCtx, cancelItem := context.WithTimeout(ctx, 3*time.Second)
	item, err := h.Item(itemCtx, id)
	cancelItem()
	switch {
	case errors.Is(err, sdk.ErrNotFound):
		trace(ctx, "media.item_missing", "NovaEmby 找不到对应媒体条目", "itemId", id)
		return sdk.Status(http.StatusNotFound)
	case err != nil:
		trace(ctx, "media.item_error", "读取 NovaEmby 媒体条目失败", "itemId", id)
		return sdk.JSON(http.StatusBadGateway, map[string]string{"error": "暂时无法读取媒体条目"})
	}
	title := firstText(item.Name, item.OriginalTitle, item.SeriesName)
	if series := compatText(item.SeriesName); series != "" && series != title {
		title = compatText(series + " · " + title)
	}
	fileName := matchFileName(item)
	if fileName == "" {
		trace(ctx, "media.metadata_missing", "缺少可用于电影或分集匹配的媒体资料", "mediaTitle", title, "seasonKnown", item.SeasonNumber != nil, "episodeKnown", item.EpisodeNumber != nil)
		return mediaResponse(format, id, nil)
	}
	trace(ctx, "media.match", "读取到媒体资料，开始匹配弹幕", "mediaTitle", title, "sourceCount", len(config.sources))
	comments, err := p.aggregator.resolve(ctx, config.sources, config.mode, fileName)
	if err != nil {
		trace(ctx, "media.resolve_error", "媒体弹幕匹配或读取失败，可查看本次请求的上游记录")
		return sdk.JSON(http.StatusBadGateway, map[string]string{"error": "弹幕源暂时不可用"})
	}
	trace(ctx, "media.result", "媒体弹幕处理完成", "commentCount", len(comments))
	return mediaResponse(format, id, comments)
}

func matchFileName(item *sdk.Item) string {
	switch strings.ToLower(item.Type) {
	case "movie":
		title := strings.TrimSpace(item.Name)
		if title == "" {
			title = strings.TrimSpace(item.OriginalTitle)
		}
		if title == "" {
			return ""
		}
		if item.Year > 0 {
			title += fmt.Sprintf(" (%d)", item.Year)
		}
		return title + ".mkv"
	case "episode":
		title := strings.TrimSpace(item.SeriesName)
		if title == "" || item.SeasonNumber == nil || item.EpisodeNumber == nil || *item.SeasonNumber < 0 || *item.EpisodeNumber < 0 {
			return ""
		}
		if item.EpisodeNumberEnd != nil && *item.EpisodeNumberEnd > *item.EpisodeNumber {
			return ""
		}
		return fmt.Sprintf("%s S%02dE%02d.mkv", title, *item.SeasonNumber, *item.EpisodeNumber)
	default:
		return ""
	}
}

func renderXML(comments []comment) ([]byte, error) {
	var buffer bytes.Buffer
	buffer.WriteString(xml.Header)
	encoder := xml.NewEncoder(&buffer)
	root := xml.StartElement{Name: xml.Name{Local: "i"}}
	if err := encoder.EncodeToken(root); err != nil {
		return nil, err
	}
	for _, entry := range comments {
		attributes := nativeCommentParameters(entry)
		line := struct {
			Attributes string `xml:"p,attr"`
			Text       string `xml:",chardata"`
		}{Attributes: attributes, Text: entry.Text}
		if err := encoder.EncodeElement(line, xml.StartElement{Name: xml.Name{Local: "d"}}); err != nil {
			return nil, err
		}
	}
	if err := encoder.EncodeToken(root.End()); err != nil {
		return nil, err
	}
	if err := encoder.Flush(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

type playbackItem struct {
	userID string
	itemID string
}

// SDK v1 does not provide a user-scoped item lookup. A playback event confirms
// that the authenticated viewer opened the media through NovaEmby.
type playbackAccess struct {
	mu      sync.Mutex
	items   map[playbackItem]time.Time
	changed chan struct{}
}

func (a *playbackAccess) observe(_ *sdk.Host, event sdk.Event) {
	var payload struct {
		Session struct {
			UserID json.RawMessage `json:"UserID"`
			ItemID json.RawMessage `json:"ItemID"`
		} `json:"Session"`
	}
	if event.Decode(&payload) != nil {
		return
	}
	userID := stringID(payload.Session.UserID)
	itemID := stringID(payload.Session.ItemID)
	if userID == "" || itemID == "" {
		return
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.items == nil {
		a.items = make(map[playbackItem]time.Time)
	}
	key := playbackItem{userID: userID, itemID: itemID}
	previous := a.items[key]
	if previous.IsZero() && len(a.items) >= 4096 {
		oldest := key
		oldestAt := now.Add(time.Hour)
		for entry, expireAt := range a.items {
			if !expireAt.After(now) {
				delete(a.items, entry)
			} else if expireAt.Before(oldestAt) {
				oldest, oldestAt = entry, expireAt
			}
		}
		if len(a.items) >= 4096 {
			delete(a.items, oldest)
		}
	}
	a.items[key] = now.Add(time.Hour)
	if !previous.After(now) && a.changed != nil {
		close(a.changed)
		a.changed = nil
	}
}

func (a *playbackAccess) allows(ctx context.Context, user *sdk.User, itemID string, wait time.Duration) bool {
	if user.IsAdmin {
		return true
	}
	if user.ID == "" {
		return false
	}
	key := playbackItem{userID: user.ID, itemID: itemID}
	// Clients may ask for XML just before their playback-start notification is delivered.
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		a.mu.Lock()
		if a.items[key].After(time.Now()) {
			a.mu.Unlock()
			return true
		}
		if a.changed == nil {
			a.changed = make(chan struct{})
		}
		changed := a.changed
		a.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

func stringID(data json.RawMessage) string {
	value := string(data)
	if strings.HasPrefix(value, `"`) {
		if json.Unmarshal(data, &value) != nil {
			return ""
		}
	}
	if value == "0" || value == "null" || !itemIDPattern.MatchString(value) {
		return ""
	}
	return value
}
