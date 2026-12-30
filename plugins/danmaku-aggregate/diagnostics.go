package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	diagnosticPath  = "/danmaku-aggregate/"
	diagnosticLimit = 240
)

//go:embed ui/*
var diagnosticAssets embed.FS

var diagnosticPage = template.Must(template.ParseFS(diagnosticAssets, "ui/index.html"))

type diagnosticEntry struct {
	At           time.Time      `json:"at"`
	RequestID    string         `json:"requestId"`
	Event        string         `json:"event"`
	Message      string         `json:"message"`
	Fields       map[string]any `json:"fields,omitempty"`
	titleChecked bool
}

type diagnosticLog struct {
	sequence atomic.Uint64
	mu       sync.Mutex
	rows     [diagnosticLimit]diagnosticEntry
	next     int
	count    int
}

type diagnosticContextKey struct{}

type diagnosticRequest struct {
	log    *diagnosticLog
	id     string
	fields []any
	labels []string
}

func (log *diagnosticLog) start(ctx context.Context, fields ...any) context.Context {
	id := strconv.FormatUint(log.sequence.Add(1), 10)
	return context.WithValue(ctx, diagnosticContextKey{}, diagnosticRequest{log: log, id: id, fields: fields})
}

// Bind names to the order used by this request, not the current order in
// the editor. Only carry explicit display labels, never a fallback host.
func diagnosticSourceLabels(sources []source) []string {
	labels := make([]string, len(sources))
	for i, upstream := range sources {
		name := strings.TrimSpace(upstream.Name)
		if name == "" || utf8.RuneCountInString(name) > 48 || strings.ContainsAny(name, "/\\?#@=:%\r\n") {
			continue
		}
		u, err := url.Parse(upstream.URL)
		if err != nil || u.Host == "" || strings.EqualFold(name, u.Host) || strings.EqualFold(name, u.Hostname()) ||
			strings.Contains(u.Path, name) || strings.Contains(u.RawQuery, name) {
			continue
		}
		labels[i] = name
	}
	return labels
}

func withDiagnosticSources(ctx context.Context, sources []source) context.Context {
	request, ok := ctx.Value(diagnosticContextKey{}).(diagnosticRequest)
	if !ok || request.log == nil || len(sources) == 0 {
		return ctx
	}
	request.labels = diagnosticSourceLabels(sources)
	return context.WithValue(ctx, diagnosticContextKey{}, request)
}

func (log *diagnosticLog) snapshot() []diagnosticEntry {
	log.mu.Lock()
	defer log.mu.Unlock()
	rows := make([]diagnosticEntry, log.count)
	for i := range rows {
		rows[i] = log.rows[(log.next-log.count+i+diagnosticLimit)%diagnosticLimit]
	}
	return rows
}

// Trace fields contain operation names, numbers, display labels and sanitized outcomes.
// Call sites must keep request paths, source URLs and payloads out of fields.
func trace(ctx context.Context, event, message string, fields ...any) {
	if ctx == nil {
		return
	}
	request, ok := ctx.Value(diagnosticContextKey{}).(diagnosticRequest)
	if !ok {
		return
	}
	row := diagnosticEntry{At: time.Now(), RequestID: request.id, Event: event, Message: message}
	if size := (len(request.fields) + len(fields)) / 2; size > 0 {
		row.Fields = make(map[string]any, size)
		// Keep request metadata on every row in case its first step is evicted.
		for _, values := range [][]any{request.fields, fields} {
			for i := 0; i+1 < len(values); i += 2 {
				key, valid := values[i].(string)
				if valid {
					row.Fields[key] = values[i+1]
				}
			}
		}
		if ordinal, ok := row.Fields["sourceOrdinal"].(int); ok && ordinal > 0 && ordinal <= len(request.labels) {
			if label := request.labels[ordinal-1]; label != "" {
				row.Fields["sourceLabel"] = label
			}
		}
	}
	log := request.log
	log.mu.Lock()
	log.rows[log.next] = row
	log.next = (log.next + 1) % diagnosticLimit
	log.count = min(log.count+1, diagnosticLimit)
	log.mu.Unlock()
}

func (p *plugin) beginTrace(r *sdk.Request, entry string) (context.Context, func(*sdk.Response)) {
	start := time.Now()
	operation := strings.TrimPrefix(r.Route, compatPrefix)
	client := requestPlayer(r)
	var identity []any
	if r.Route == itemRoute || r.Route == rawRoute {
		if id := r.Params["id"]; id != "0" && itemIDPattern.MatchString(id) {
			identity = append(identity, "itemId", id)
		}
		if user := r.User; user != nil && !user.IsAPIKey {
			client = firstText(client, user.Client)
			identity = appendDiagnosticUser(identity, user.ID, user.Name, user.DeviceName)
		}
	}
	fields := append([]any{"entry", entry, "client", client, "route", operation, "method", r.Method}, identity...)
	ctx := p.diagnostics.start(r.Context, fields...)
	trace(ctx, "request.start", "收到播放器弹幕请求")
	return ctx, func(response *sdk.Response) {
		if r.Context.Err() == context.Canceled {
			trace(ctx, "request.canceled", "宿主已取消本次弹幕请求", "elapsedMs", time.Since(start).Milliseconds())
			return
		}
		if response != nil {
			trace(ctx, "request.end", "已向播放器返回响应", "status", response.Status, "elapsedMs", time.Since(start).Milliseconds(), "bytes", len(response.Body))
		}
	}
}

func requestPlayer(r *sdk.Request) string {
	client := knownPlayer(r.Header.Get("User-Agent"))
	if client == "" && r.User != nil {
		client = knownPlayer(r.User.Client)
	}
	return client
}

func knownPlayer(value string) string {
	value = strings.ToLower(value)
	for _, client := range []string{"Hills", "SenPlayer", "CapyPlayer", "Yamby", "Switchfin", "Infuse", "VidHub", "WWPlayer", "Rex"} {
		if strings.Contains(value, strings.ToLower(client)) {
			return client
		}
	}
	return ""
}

func appendDiagnosticUser(fields []any, id, name, device string) []any {
	if id == "0" || id == "null" || !itemIDPattern.MatchString(id) {
		return fields
	}
	return append(fields, "userId", id, "userName", compatText(name), "device", compatText(device))
}

func (p *plugin) observe(h *sdk.Host, event sdk.Event) {
	p.playback.observe(h, event)
	if event.Name != "playback.started" {
		return
	}
	var playback struct {
		Session struct {
			Client     string          `json:"Client"`
			ItemID     json.RawMessage `json:"ItemID"`
			UserID     json.RawMessage `json:"UserID"`
			UserName   string          `json:"UserName"`
			DeviceName string          `json:"DeviceName"`
		} `json:"Session"`
		ItemName string `json:"ItemName"`
	}
	if event.Decode(&playback) == nil {
		session := playback.Session
		fields := []any{
			"client", firstText(knownPlayer(session.Client), session.Client),
			"itemId", stringID(session.ItemID), "mediaTitle", mediaLabel(playback.ItemName),
		}
		fields = appendDiagnosticUser(fields, stringID(session.UserID), session.UserName, session.DeviceName)
		ctx := p.diagnostics.start(context.Background())
		trace(ctx, "playback.started", "NovaEmby 收到开始播放事件", fields...)
	}
}

func (p *plugin) addDiagnosticRoutes(routes map[string]sdk.HandlerFunc) {
	for name, contentType := range map[string]string{
		"": "text/html; charset=utf-8", "diagnostics.css": "text/css; charset=utf-8", "diagnostics.js": "text/javascript; charset=utf-8",
		"ai.css": "text/css; charset=utf-8", "ai.js": "text/javascript; charset=utf-8",
		"sources.css": "text/css; charset=utf-8", "sources.js": "text/javascript; charset=utf-8",
		"gaps.css": "text/css; charset=utf-8", "gaps.js": "text/javascript; charset=utf-8",
	} {
		routes["GET "+diagnosticPath+name] = diagnosticAdmin(func(h *sdk.Host, _ *sdk.Request) *sdk.Response {
			var content []byte
			if name == "" {
				var page bytes.Buffer
				data := struct{ Version string }{Version: strings.TrimPrefix(h.Version(), "v")}
				if err := diagnosticPage.Execute(&page, data); err != nil {
					return sdk.Status(http.StatusInternalServerError)
				}
				content = page.Bytes()
			} else {
				var err error
				content, err = diagnosticAssets.ReadFile("ui/" + name)
				if err != nil {
					return sdk.Status(http.StatusNotFound)
				}
			}
			response := sdk.Bytes(http.StatusOK, contentType, content)
			response.Header.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'self'")
			return response
		})
	}
	routes["GET "+diagnosticPath+"logs"] = diagnosticAdmin(p.diagnosticSnapshot)
	routes["GET "+diagnosticPath+"update"] = diagnosticAdmin(p.updateStatus)
	routes["POST "+diagnosticPath+"update"] = diagnosticAdmin(p.updateStatus)
	routes["POST "+diagnosticPath+"probe"] = diagnosticAdmin(p.diagnosticProbe)
	routes["GET "+diagnosticPath+"source-settings"] = diagnosticAdmin(p.getSourceSettings)
	routes["PUT "+diagnosticPath+"source-settings"] = diagnosticAdmin(p.putSourceSettings)
	routes["GET "+diagnosticPath+"ai-settings"] = diagnosticAdmin(p.getAISettings)
	routes["POST "+diagnosticPath+"ai-test"] = diagnosticAdmin(p.testAI)
}

func diagnosticAdmin(handler sdk.HandlerFunc) sdk.HandlerFunc {
	return func(h *sdk.Host, r *sdk.Request) *sdk.Response {
		if r.User == nil {
			return sdk.Status(http.StatusUnauthorized)
		}
		if !r.User.IsAdmin {
			return sdk.Status(http.StatusForbidden)
		}
		response := handler(h, r)
		if response.Header == nil {
			response.Header = make(http.Header)
		}
		response.Header.Set("Cache-Control", "no-store")
		response.Header.Set("X-Content-Type-Options", "nosniff")
		response.Header.Set("Referrer-Policy", "no-referrer")
		return response
	}
}

// A player can report a start without making a danmaku request. Resolve only
// when the administrator is viewing logs, never on the event processing loop.
// Reuse media requests, including those arriving before the start event.
func (log *diagnosticLog) fillPlaybackTitles(ctx context.Context, lookup itemLookup) {
	type label struct{ title, via string }
	known := make(map[string]label)
	pending := make(map[string]bool)
	log.mu.Lock()
	for i := 0; i < log.count; i++ {
		row := &log.rows[(log.next-log.count+i+diagnosticLimit)%diagnosticLimit]
		if row.Event != "media.match" && row.Event != "media.link" && row.Event != "playback.started" && row.Event != "media.metadata_missing" {
			continue
		}
		id, _ := row.Fields["itemId"].(string)
		if id == "" {
			continue
		}
		via, _ := row.Fields["titleSource"].(string)
		title, _ := row.Fields["mediaTitle"].(string)
		if row.Event == "media.metadata_missing" {
			known[id] = label{}
		} else if via != "" && title != "" && via != "开播片名" {
			known[id] = label{title, via}
		}
	}
	for i := 0; i < log.count; i++ {
		row := &log.rows[(log.next-1-i+diagnosticLimit)%diagnosticLimit]
		if row.Event != "playback.started" || row.titleChecked {
			continue
		}
		id, _ := row.Fields["itemId"].(string)
		if _, checked := known[id]; id == "" || checked || !pending[id] && len(pending) >= 4 {
			continue
		}
		row.titleChecked = true
		pending[id] = true
	}
	log.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	for id := range pending {
		if ctx.Err() != nil {
			break
		}
		item, err := lookup(ctx, id)
		if err != nil || item == nil || item.ID != "" && item.ID != id {
			continue
		}
		plan, _ := mediaMatchPlan(ctx, item, playbackHint{}, lookup)
		if len(plan.Names) > 0 {
			name := plan.Names[0]
			known[id] = label{strings.TrimSuffix(name.FileName, ".mkv"), name.Via}
		}
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	for i := range log.rows {
		row := &log.rows[i]
		if row.Event != "playback.started" {
			continue
		}
		id, _ := row.Fields["itemId"].(string)
		if name := known[id]; name.title != "" && (row.Fields["mediaTitle"] != name.title || row.Fields["titleSource"] != name.via) {
			// Earlier snapshots can still be encoding the old map.
			row.Fields = maps.Clone(row.Fields)
			row.Fields["mediaTitle"], row.Fields["titleSource"] = name.title, name.via
			row.titleChecked = true
		}
	}
}

func (p *plugin) diagnosticSnapshot(h *sdk.Host, r *sdk.Request) *sdk.Response {
	if h != nil && p.items.read != nil {
		p.diagnostics.fillPlaybackTitles(r.Context, p.items.lookup)
	}
	configuration := p.settings()
	labels := diagnosticSourceLabels(configuration.sources)
	return sdk.JSON(http.StatusOK, struct {
		Entries        []diagnosticEntry `json:"entries"`
		Sources        int               `json:"sourceCount"`
		Labels         []string          `json:"sourceLabels"`
		APIEnabled     bool              `json:"apiEnabled"`
		AITitleEnabled bool              `json:"aiTitleEnabled"`
		AIRevision     uint64            `json:"aiRevision"`
		Mode           string            `json:"mode"`
	}{p.diagnostics.snapshot(), len(configuration.sources), labels, configuration.accessKey != "",
		p.aggregator != nil && p.aggregator.assistant.Load() != nil, p.aiRevision.Load(), configuration.mode})
}

func (p *plugin) diagnosticProbe(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	var input struct {
		SourceOrdinal int    `json:"sourceOrdinal"`
		FileName      string `json:"fileName"`
	}
	if len(r.Body) > 4096 || json.Unmarshal(r.Body, &input) != nil {
		return probeError(http.StatusBadRequest, "测试请求格式无效")
	}
	config := p.settings()
	if input.SourceOrdinal < 1 || input.SourceOrdinal > len(config.sources) {
		return probeError(http.StatusBadRequest, "请选择已配置的弹幕源")
	}
	fileName := strings.TrimSpace(input.FileName)
	if fileName == "" || utf8.RuneCountInString(fileName) > 180 || strings.ContainsAny(fileName, "/\\\r\n\x00") {
		return probeError(http.StatusBadRequest, "请填写片名或带季集的文件名")
	}
	ctx, cancel := context.WithTimeout(p.diagnostics.start(r.Context), aggregateTimeout)
	defer cancel()
	ctx = withDiagnosticSources(ctx, config.sources)
	requestID := ctx.Value(diagnosticContextKey{}).(diagnosticRequest).id
	upstream := config.sources[input.SourceOrdinal-1]
	start := time.Now()
	trace(ctx, "probe.start", "单独测试一个弹幕源，直接查询上游", "sourceOrdinal", input.SourceOrdinal, "budgetMs", aggregateTimeout.Milliseconds())
	client := p.client
	release, err := client.limiter.acquire(ctx, upstream.URL)
	if err != nil {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "error", err.Error(), 0, start, "failure", sourceFailure(err))
	}
	defer release()
	client.limiter = nil
	matchStart := time.Now()
	remaining := remainingAggregateBudget(ctx)
	matchCtx, cancelMatch := context.WithTimeout(ctx, min(sourceHTTPTimeout, remaining-remaining/4))
	id, found, err := client.match(matchCtx, upstream, fileName)
	cancelMatch()
	matchFields := []any{"queueMs", matchStart.Sub(start).Milliseconds(), "matchMs", time.Since(matchStart).Milliseconds()}
	if err != nil {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "error", "匹配失败。"+err.Error(), 0, start, append(matchFields, "failure", sourceFailure(err))...)
	}
	if !found {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "unmatched", "该源没有匹配到作品或分集。", 0, start, matchFields...)
	}
	read := client.commentRead(ctx, true)
	trace(ctx, "probe.matched", "源已匹配到分集，正在读取弹幕", append(matchFields,
		"sourceOrdinal", input.SourceOrdinal, "budgetMs", read.budget.Milliseconds())...)
	readStart := time.Now()
	comments, err := client.readComments(ctx, upstream, id, input.SourceOrdinal, read)
	read.fields = append(read.fields, "readMs", time.Since(readStart).Milliseconds())
	if err != nil {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "error", "弹幕读取失败。"+err.Error(), 0, start, append(read.fields, "failure", sourceFailure(err))...)
	}
	if len(comments) == 0 {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "empty", "已匹配分集，但源返回了 0 条可用弹幕。", 0, start, read.fields...)
	}
	return finishProbe(ctx, requestID, input.SourceOrdinal, "ok", "匹配成功并收到弹幕。", len(comments), start, read.fields...)
}

func finishProbe(ctx context.Context, id string, ordinal int, outcome, message string, count int, start time.Time, fields ...any) *sdk.Response {
	trace(ctx, "probe."+outcome, message, append(fields, "sourceOrdinal", ordinal, "commentCount", count, "elapsedMs", time.Since(start).Milliseconds())...)
	return sdk.JSON(http.StatusOK, struct {
		RequestID    string `json:"requestId"`
		Outcome      string `json:"outcome"`
		Message      string `json:"message"`
		CommentCount int    `json:"commentCount"`
	}{id, outcome, message, count})
}

func probeError(status int, message string) *sdk.Response {
	return sdk.JSON(status, map[string]string{"error": message})
}
