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
	"sync/atomic"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	itemRoute         = "/api/danmu/{id}"
	rawRoute          = itemRoute + "/raw"
	compatPrefix      = "/api/danmu-source/{key}/api/v2"
	sourceHTTPTimeout = 12 * time.Second
	playbackWait      = 2 * time.Second
	earlyRequestWait  = 5 * time.Second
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
	items          mediaItems
	diagnostics    diagnosticLog
	updates        pluginUpdates
	aiRevision     atomic.Uint64
	stopCache      context.CancelFunc
}

func main() {
	app := &plugin{client: sourceClient{client: &http.Client{
		// fetch applies an explicit deadline to each request, including redirects
		// and the response body. A fixed Client.Timeout would cut short slow reads.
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
	p.items.read = h.Item
	p.sourceSettings = saved
	configuration := p.settings()
	p.client.limiter = newSourceLimiter(configuration.sources)
	saved.onSave = p.client.limiter.configure
	p.aggregator = newAggregatorWithCachePolicy(h.DataDir(), p.client, cacheEnabled, cacheTTL)
	ai, aiErr := readTitleAI(h.Config())
	if aiErr == nil {
		p.aggregator.setTitleAI(ai)
	} else {
		// An invalid saved optional service must not disable normal playback.
		trace(p.diagnostics.start(context.Background()), "ai.invalid", "AI 别名配置无效，已停用", "reason", aiErr.Error())
	}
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
	ai, err := readTitleAI(config)
	if err != nil {
		return err
	}
	previous := h.Config()
	if err := validateAIKeyChange(previous, config); err != nil {
		return err
	}
	if isSourceSettingsBridge(h) {
		if err := p.sourceSettings.migrate(sourceSettingsValuesFromConfig(config)); err != nil {
			return err
		}
	}
	p.aggregator.setCachePolicy(cacheEnabled, cacheTTL)
	p.aggregator.setTitleAI(ai)
	if aiConfigChanged(previous, config) {
		p.aiRevision.Add(1)
	}
	return nil
}

func (p *plugin) stop(h *sdk.Host) {
	if p.aggregator != nil {
		p.aggregator.setTitleAI(titleAISettings{})
	}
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
	client := requestPlayer(r)
	// CapyPlayer can ask for JSON several seconds before playback.started.
	// This only changes the maximum wait. The user and item must still match.
	if (r.Route == rawRoute && client == "SenPlayer") || (format == "emby-json" && client == "CapyPlayer") {
		wait = earlyRequestWait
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
	itemCtx, cancelItem := context.WithTimeout(ctx, itemReadTimeout)
	defer cancelItem()
	started := time.Now()
	item, err := p.items.lookup(itemCtx, id)
	switch {
	case errors.Is(err, sdk.ErrNotFound):
		trace(ctx, "media.item_missing", "NovaEmby 找不到对应媒体条目", "itemId", id)
		return sdk.Status(http.StatusNotFound)
	case err != nil:
		trace(ctx, "media.item_error", "读取 NovaEmby 媒体条目失败", "itemId", id)
		return sdk.JSON(http.StatusBadGateway, map[string]string{"error": "暂时无法读取媒体条目"})
	}
	plan, reason := mediaMatchPlan(itemCtx, item, p.playback.hint(r.User.ID, id), p.items.lookup)
	if len(plan.Names) == 0 {
		trace(ctx, "media.metadata_missing", reason, "mediaTitle", firstText(mediaLabel(item.SeriesName), mediaLabel(item.Name)),
			"seasonKnown", item.SeasonNumber != nil, "episodeKnown", item.EpisodeNumber != nil)
		return mediaResponse(format, id, nil)
	}
	title := strings.TrimSuffix(plan.Names[0].FileName, ".mkv")
	// A two-step player will immediately request /raw. Without a comment
	// cache, fetching here would discard the entire first download. The raw
	// endpoint repeats authorization and resolves the actual current result.
	if format == "link" && !p.aggregator.cacheActive() {
		trace(ctx, "media.link", "已返回弹幕链接，等播放器请求 XML 时再查询来源",
			"mediaTitle", title, "titleSource", plan.Names[0].Via, "elapsedMs", time.Since(started).Milliseconds())
		trace(ctx, "aggregate.cache.disabled", "弹幕缓存已关闭")
		return mediaLink(id, true)
	}
	trace(ctx, "media.match", "已识别播放条目，开始匹配弹幕", "mediaTitle", title,
		"titleSource", plan.Names[0].Via, "candidateCount", len(plan.Names), "sourceCount", len(config.sources),
		"elapsedMs", time.Since(started).Milliseconds())
	comments, err := p.aggregator.resolvePlan(withDiagnosticSources(ctx, config.sources), config.sources, config.mode, plan, -1, 0)
	if errors.Is(err, context.Canceled) {
		return sdk.Status(http.StatusRequestTimeout)
	}
	if err != nil {
		trace(ctx, "media.resolve_error", "媒体弹幕匹配或读取失败，可查看本次请求的上游记录")
		return sdk.JSON(http.StatusBadGateway, map[string]string{"error": "弹幕源暂时不可用"})
	}
	trace(ctx, "media.result", "媒体弹幕处理完成", "commentCount", len(comments))
	return mediaResponse(format, id, comments)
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

type playbackHint struct {
	expires time.Time
	name    string
	kind    string
}

// SDK v1 does not provide a user-scoped item lookup. A playback event confirms
// that the authenticated viewer opened the media through NovaEmby.
type playbackAccess struct {
	mu      sync.Mutex
	items   map[playbackItem]playbackHint
	changed chan struct{}
}

func (a *playbackAccess) observe(_ *sdk.Host, event sdk.Event) {
	var payload struct {
		Session struct {
			UserID json.RawMessage `json:"UserID"`
			ItemID json.RawMessage `json:"ItemID"`
		} `json:"Session"`
		Name string `json:"ItemName"`
		Kind string `json:"ItemType"`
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
		a.items = make(map[playbackItem]playbackHint)
	}
	key := playbackItem{userID: userID, itemID: itemID}
	previous := a.items[key]
	if previous.expires.IsZero() && len(a.items) >= 4096 {
		oldest := key
		oldestAt := now.Add(time.Hour)
		for entry, hint := range a.items {
			expireAt := hint.expires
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
	hint := previous
	if event.Name == "playback.started" || !previous.expires.After(now) || previous.name == "" {
		hint = playbackHint{name: mediaLabel(payload.Name), kind: strings.ToLower(compatText(payload.Kind))}
	}
	hint.expires = now.Add(time.Hour)
	a.items[key] = hint
	if !previous.expires.After(now) && a.changed != nil {
		close(a.changed)
		a.changed = nil
	}
}

func (a *playbackAccess) hint(userID, itemID string) playbackHint {
	a.mu.Lock()
	defer a.mu.Unlock()
	if hint := a.items[playbackItem{userID: userID, itemID: itemID}]; hint.expires.After(time.Now()) {
		return hint
	}
	return playbackHint{}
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
		if a.items[key].expires.After(time.Now()) {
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
