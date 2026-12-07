package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"html/template"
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
	At        time.Time      `json:"at"`
	RequestID string         `json:"requestId"`
	Event     string         `json:"event"`
	Message   string         `json:"message"`
	Fields    map[string]any `json:"fields,omitempty"`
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
}

func (log *diagnosticLog) start(ctx context.Context, fields ...any) context.Context {
	id := strconv.FormatUint(log.sequence.Add(1), 10)
	return context.WithValue(ctx, diagnosticContextKey{}, diagnosticRequest{log: log, id: id, fields: fields})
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
	for _, client := range []string{"Hills", "SenPlayer", "Yamby", "Switchfin", "Infuse", "VidHub", "WWPlayer", "Rex"} {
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
			"itemId", stringID(session.ItemID), "mediaTitle", compatText(playback.ItemName),
		}
		fields = appendDiagnosticUser(fields, stringID(session.UserID), session.UserName, session.DeviceName)
		ctx := p.diagnostics.start(context.Background())
		trace(ctx, "playback.started", "NovaEmby 收到开始播放事件", fields...)
	}
}

func (p *plugin) addDiagnosticRoutes(routes map[string]sdk.HandlerFunc) {
	for name, contentType := range map[string]string{
		"": "text/html; charset=utf-8", "diagnostics.css": "text/css; charset=utf-8", "diagnostics.js": "text/javascript; charset=utf-8",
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

func (p *plugin) diagnosticSnapshot(_ *sdk.Host, _ *sdk.Request) *sdk.Response {
	configuration := p.settings()
	labels := make([]string, len(configuration.sources))
	for index, upstream := range configuration.sources {
		address, err := url.Parse(upstream.URL)
		if err == nil && upstream.Name != address.Host && utf8.RuneCountInString(upstream.Name) <= 48 && !strings.ContainsAny(upstream.Name, "/\\?#@\r\n") {
			labels[index] = upstream.Name
		}
	}
	return sdk.JSON(http.StatusOK, struct {
		Entries    []diagnosticEntry `json:"entries"`
		Sources    int               `json:"sourceCount"`
		Labels     []string          `json:"sourceLabels"`
		APIEnabled bool              `json:"apiEnabled"`
		Mode       string            `json:"mode"`
	}{p.diagnostics.snapshot(), len(configuration.sources), labels, configuration.accessKey != "", configuration.mode})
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
	ctx, cancel := context.WithTimeout(p.diagnostics.start(r.Context), 2*sourceHTTPTimeout+2*time.Second)
	defer cancel()
	requestID := ctx.Value(diagnosticContextKey{}).(diagnosticRequest).id
	upstream := config.sources[input.SourceOrdinal-1]
	start := time.Now()
	trace(ctx, "probe.start", "单独测试一个弹幕源，直接查询上游", "sourceOrdinal", input.SourceOrdinal, "timeoutMs", sourceHTTPTimeout.Milliseconds())
	id, found, err := p.client.match(ctx, upstream, fileName)
	if err != nil {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "error", "匹配失败。"+err.Error(), 0, start)
	}
	if !found {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "unmatched", "该源没有匹配到作品或分集。", 0, start)
	}
	trace(ctx, "probe.matched", "源已匹配到分集，正在读取弹幕", "sourceOrdinal", input.SourceOrdinal, "elapsedMs", time.Since(start).Milliseconds())
	comments, err := p.client.comments(ctx, upstream, id, input.SourceOrdinal)
	if err != nil {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "error", "弹幕读取失败。"+err.Error(), 0, start)
	}
	if len(comments) == 0 {
		return finishProbe(ctx, requestID, input.SourceOrdinal, "empty", "已匹配分集，但源返回了 0 条可用弹幕。", 0, start)
	}
	return finishProbe(ctx, requestID, input.SourceOrdinal, "ok", "匹配成功并收到弹幕。", len(comments), start)
}

func finishProbe(ctx context.Context, id string, ordinal int, outcome, message string, count int, start time.Time) *sdk.Response {
	trace(ctx, "probe."+outcome, message, "sourceOrdinal", ordinal, "commentCount", count, "elapsedMs", time.Since(start).Milliseconds())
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
