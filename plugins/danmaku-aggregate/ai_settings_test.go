package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestAdminAISettingsNeverReturnCredentials(t *testing.T) {
	cfg := sdk.Config{
		"aiTitleEnabled": true, "aiBaseURL": "http://local-model:11434/v1",
		"aiModel": "series:7b", "aiApiKey": "model-private-test", "accessKey": "player-private-test",
		"sources": "not-for-this-response", "cacheEnabled": true,
	}
	snapshot := publicAISettings(cfg, 9)
	if !snapshot.Enabled || !snapshot.HasKey || snapshot.Revision != 9 ||
		snapshot.BaseURL != cfg.String("aiBaseURL") || snapshot.Model != "series:7b" || snapshot.Warning != "" {
		t.Fatal("configured state is not usable")
	}
	for _, enabled := range []bool{false, true} {
		cfg["aiTitleEnabled"] = enabled
		for _, base := range []string{"https://example.invalid/v1", "https://user:invalid-private@host",
			"https://example.invalid/v1?token=invalid-private", "https://example.invalid/model-private-test/v1"} {
			cfg["aiBaseURL"] = base
			data := publicAISettings(cfg, 42)
			raw, err := json.Marshal(data)
			if err != nil || !data.HasKey || data.Enabled != enabled || data.Revision != 42 {
				t.Fatal("bad admin payload")
			}
			for _, omit := range []string{"private", "aiApiKey", "accessKey", "not-for-this-response", "cacheEnabled"} {
				if strings.Contains(string(raw), omit) {
					t.Fatal("unrelated setting or secret returned")
				}
			}
			if strings.Contains(base, "private") && (data.BaseURL != "" || data.Warning == "") {
				t.Fatal("unsafe address should be hidden")
			}
		}
	}
	plain := publicAISettings(sdk.Config{}, 0)
	if plain != (aiSettingsView{}) {
		t.Fatal("empty installation should default to off")
	}
}

func TestAIConfigChanges(t *testing.T) {
	from := sdk.Config{"aiTitleEnabled": true, "aiApiKey": "test-key", "aiBaseURL": "https://example.invalid/v1", "aiModel": "model"}
	for _, test := range []struct {
		field             string
		value             any
		changed, rejected bool
	}{
		{"aiBaseURL", "https://example.invalid/v1/chat/completions/", true, false},
		{"aiBaseURL", "https://other.invalid/v1", true, true},
		{"aiBaseURL", "https://example.invalid/unrelated", true, true},
		{"aiBaseURL", "http://example.invalid/v1", true, true},
		{"aiApiKey", "replacement", true, false},
		{"aiApiKey", "", true, false},
		{"aiTitleEnabled", false, true, false},
		{"aiModel", "local:7b", true, false},
		{"cacheEnabled", false, false, false},
		{"accessKey", "unrelated", false, false},
	} {
		to := sdk.Config{}
		for k, v := range from {
			to[k] = v
		}
		to[test.field] = test.value
		if aiConfigChanged(from, to) != test.changed || (validateAIKeyChange(from, to) != nil) != test.rejected {
			t.Errorf("wrong handling of %s", test.field)
		}
		if test.rejected {
			to["aiTitleEnabled"] = false
			if validateAIKeyChange(from, to) == nil {
				t.Fatal("an inactive secret could be reused on enable")
			}
			to["aiApiKey"] = "replacement"
			if validateAIKeyChange(from, to) != nil {
				t.Fatal("new endpoint with new key should be allowed")
			}
		}
	}
}

func TestAIPanelRoutesRequireAdmin(t *testing.T) {
	routes := (&plugin{}).routes()
	for _, path := range []string{"ai-settings", "ai.css", "ai.js"} {
		key := "GET " + diagnosticPath + path
		run := routes[key]
		if run == nil {
			t.Fatalf("missing %s", key)
		}
		for code, user := range map[int]*sdk.User{401: nil, 403: {}, 200: {IsAdmin: true}} {
			r := run(&sdk.Host{}, &sdk.Request{User: user, Context: t.Context(), Method: http.MethodGet})
			if r.Status != code {
				t.Fatalf("%s returned %d, want %d", key, r.Status, code)
			}
			if code == 200 && (r.Header.Get("Cache-Control") != "no-store" || len(r.Body) == 0) {
				t.Fatalf("%s missing body or no-store policy", key)
			}
		}
	}
	if routes["PUT "+diagnosticPath+"ai-settings"] != nil {
		t.Fatal("only the host may write credentials")
	}
}
