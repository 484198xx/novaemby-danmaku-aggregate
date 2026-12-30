package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

// NovaEmby remains the only writer and store. The page must never receive
// the host config map, even if both the current user and route are admin.
type aiSettingsView struct {
	Enabled  bool   `json:"enabled"`
	BaseURL  string `json:"baseURL"`
	Model    string `json:"model"`
	HasKey   bool   `json:"hasKey"`
	Revision uint64 `json:"revision"`
	Warning  string `json:"warning,omitempty"`
}

func publicAISettings(cfg sdk.Config, revision uint64) aiSettingsView {
	key := strings.TrimSpace(cfg.String("aiApiKey"))
	view := aiSettingsView{
		Enabled: cfg.Bool("aiTitleEnabled"), BaseURL: strings.TrimSpace(cfg.String("aiBaseURL")),
		Model: strings.TrimSpace(cfg.String("aiModel")), HasKey: key != "", Revision: revision,
	}
	// Disabled installations can contain unfinished or invalid input. Never
	// reflect userinfo, query strings or an accidentally duplicated secret.
	containsKey := func(s string) bool {
		return (key != "" && key == s) || (len(key) >= 8 && strings.Contains(s, key))
	}
	if _, err := titleAIEndpoint(view.BaseURL); (err != nil && view.BaseURL != "") || containsKey(view.BaseURL) {
		view.BaseURL = ""
		view.Warning = "已隐藏无效的接口地址，请重新填写。密钥请单独填写。"
	}
	if containsKey(view.Model) {
		view.Model = ""
		view.Warning = "请重新填写模型名称，密钥请单独填写。"
	}
	if _, err := readTitleAI(cfg); err != nil {
		view.Warning = "AI 配置无效，当前未启用。请检查地址、模型和密钥后保存。"
	}
	return view
}

func (p *plugin) getAISettings(h *sdk.Host, _ *sdk.Request) *sdk.Response {
	return sdk.JSON(http.StatusOK, publicAISettings(h.Config(), p.aiRevision.Load()))
}

type aiTestResult struct {
	Requested bool   `json:"requested"`
	HTTP      int    `json:"httpStatus"`
	OK        bool   `json:"ok"`
	ElapsedMs int64  `json:"elapsedMs"`
	Message   string `json:"message"`
}

// This administrator action exercises exactly the configured playback client.
// Never accept a target, title, model or secret from the test request.
func (p *plugin) testAI(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	var input struct {
		Revision *uint64 `json:"revision"`
	}
	decoder := json.NewDecoder(bytes.NewReader(r.Body))
	decoder.DisallowUnknownFields()
	if len(r.Body) > 128 || decoder.Decode(&input) != nil || input.Revision == nil || decoder.Decode(new(any)) != io.EOF {
		return sdk.Status(http.StatusBadRequest)
	}
	assistant := p.aggregator.assistant.Load()
	if *input.Revision != p.aiRevision.Load() {
		return sdk.Status(http.StatusConflict)
	}
	if assistant == nil {
		return sdk.JSON(http.StatusOK, aiTestResult{Message: "请先开启并保存有效的 AI 配置"})
	}
	ctx, cancel := context.WithTimeout(p.diagnostics.start(r.Context), aiMaxWait)
	defer cancel()
	var call aiAttempt
	_, why := assistant.suggest(ctx, aiTitleInput{Title: "星河邮局的第七封信", Kind: "movie", Year: 2025}, &call)
	result := aiTestResult{Requested: !call.started.IsZero(), HTTP: call.status}
	if result.Requested {
		result.ElapsedMs = time.Since(call.started).Milliseconds()
	}
	if assistant.live.Err() != nil {
		why = "AI 配置已变更，请核对后重新测试"
	}
	// An empty alias is the expected, valid JSON answer for a fictitious movie.
	result.OK = call.status == http.StatusOK && (why == "" || why == aiNoAlias)
	result.Message = why
	if result.OK {
		result.Message = "AI 接口可用，回复格式正确"
	}
	trace(ctx, "ai.test", "AI 接口测试", "aiRequested", result.Requested, "aiTestOK", result.OK,
		"outcome", result.Message, "aiHTTP", call.status, "elapsedMs", result.ElapsedMs)
	return sdk.JSON(http.StatusOK, result)
}

// Track even key-only changes without sending the key or a hash of it to
// the browser. Updates to unrelated settings do not invalidate an AI draft.
func aiConfigChanged(from, to sdk.Config) bool {
	return from.Bool("aiTitleEnabled") != to.Bool("aiTitleEnabled") ||
		from.String("aiBaseURL") != to.String("aiBaseURL") ||
		from.String("aiModel") != to.String("aiModel") ||
		from.String("aiApiKey") != to.String("aiApiKey")
}

// Guard the native settings screen as well as the plugin's inline form.
// An omitted secret means "keep it", which is unsafe for a new destination.
func validateAIKeyChange(from, to sdk.Config) error {
	oldKey, newKey := strings.TrimSpace(from.String("aiApiKey")), strings.TrimSpace(to.String("aiApiKey"))
	oldBase, newBase := strings.TrimSpace(from.String("aiBaseURL")), strings.TrimSpace(to.String("aiBaseURL"))
	if oldKey == "" || newKey != oldKey || oldBase == newBase {
		return nil
	}
	before, beforeErr := titleAIEndpoint(oldBase)
	after, afterErr := titleAIEndpoint(newBase)
	if beforeErr == nil && afterErr == nil && before == after {
		return nil
	}
	return errors.New("更换 AI 地址时请填写新密钥，或先清除已保存的密钥")
}
