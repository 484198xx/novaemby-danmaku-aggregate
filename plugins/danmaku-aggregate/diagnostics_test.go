package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestDiagnosticRequestPreservesViewerAfterLogRollover(t *testing.T) {
	p := &plugin{}
	request := &sdk.Request{
		Context:    t.Context(),
		Method:     http.MethodGet,
		Route:      itemRoute,
		Params:     map[string]string{"id": "12"},
		Query:      url.Values{"api_key": {"test-private-key"}},
		RemoteAddr: "198.51.100.22",
		User:       &sdk.User{ID: "42", Name: "观众", DeviceName: "客厅电视", Client: "Hills"},
	}
	ctx, finish := p.beginTrace(request, "媒体服务器弹幕")
	for range diagnosticLimit {
		trace(ctx, "aggregate.cache.hit", "读取弹幕缓存", "commentCount", 15)
	}
	finish(sdk.Status(http.StatusOK))
	rows := p.diagnostics.snapshot()
	if len(rows) != diagnosticLimit || rows[0].Event == "request.start" {
		t.Fatalf("request start should have rolled out of the log, got %d rows", len(rows))
	}
	for _, row := range rows {
		if row.Fields["userId"] != "42" || row.Fields["userName"] != "观众" ||
			row.Fields["device"] != "客厅电视" || row.Fields["itemId"] != "12" ||
			row.Fields["client"] != "Hills" {
			t.Fatalf("viewer metadata missing from %s: %v", row.Event, row.Fields)
		}
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"test-private-key", "198.51.100.22"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("diagnostic log contains %q", secret)
		}
	}
}

func TestDiagnosticRequestOmitsIdentityWithoutMediaLogin(t *testing.T) {
	for _, tt := range []struct {
		label string
		route string
		user  *sdk.User
	}{
		{"shared endpoint", compatPrefix + "/match", &sdk.User{ID: "42", Name: "管理员"}},
		{"admin API key", itemRoute, &sdk.User{ID: "42", Name: "管理员", IsAPIKey: true}},
		{"missing login", itemRoute, nil},
	} {
		t.Run(tt.label, func(t *testing.T) {
			p := &plugin{}
			p.beginTrace(&sdk.Request{Context: t.Context(), Route: tt.route, User: tt.user}, "弹幕")
			row := p.diagnostics.snapshot()[0]
			for _, key := range []string{"userId", "userName", "device"} {
				if _, ok := row.Fields[key]; ok {
					t.Errorf("unexpected %s in %v", key, row.Fields)
				}
			}
		})
	}
}

func TestDiagnosticPlaybackMetadata(t *testing.T) {
	p := &plugin{}
	p.observe(nil, sdk.Event{
		Name: "playback.started",
		Data: json.RawMessage(`{"Session":{"UserID":9007199254740993,"UserName":"观众","ItemID":"12","DeviceName":"客厅电视","Client":"WWPlayer"},"ItemName":"第一集"}`),
	})
	row := p.diagnostics.snapshot()[0]
	if row.Fields["userId"] != "9007199254740993" || row.Fields["userName"] != "观众" ||
		row.Fields["itemId"] != "12" || row.Fields["mediaTitle"] != "第一集" ||
		row.Fields["device"] != "客厅电视" || row.Fields["client"] != "WWPlayer" {
		t.Fatalf("playback metadata missing: %v", row.Fields)
	}
}

func TestDiagnosticSourceNamesStayWithOriginalRequest(t *testing.T) {
	sources := []source{
		{Name: "自建主源", URL: "https://primary.invalid/private"},
		{Name: "家庭备用", URL: "https://secondary.invalid/provider?key=private"},
		{Name: "private.invalid", URL: "https://private.invalid/path"},
		{Name: "private", URL: "https://other.invalid/provider?access=private"},
		{Name: "https://private.invalid", URL: "https://private.invalid"},
		{Name: "private", URL: "https://other.invalid/private"},
	}
	log := &diagnosticLog{}
	ctx := withDiagnosticSources(log.start(t.Context()), sources)
	sources[0], sources[1] = sources[1], sources[0]
	for index := range sources {
		trace(ctx, "aggregate.match.started", "开始匹配弹幕剧集", "sourceOrdinal", index+1)
	}
	trace(ctx, "aggregate.match.result", "弹幕匹配完成", "sourceOrdinal", 0)
	newRequest := withDiagnosticSources(log.start(t.Context()), sources)
	trace(newRequest, "probe.start", "测试", "sourceOrdinal", 1)
	rows := log.snapshot()
	if len(rows) != 8 || rows[0].Fields["sourceLabel"] != "自建主源" || rows[1].Fields["sourceLabel"] != "家庭备用" || rows[7].Fields["sourceLabel"] != "家庭备用" {
		t.Fatal("display order changed earlier logs")
	}
	body, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(body), "private") || strings.Contains(string(body), ".invalid") {
		t.Fatal("private address, path or query was used as a display label")
	}
}
