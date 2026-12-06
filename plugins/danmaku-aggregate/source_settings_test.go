package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestSourceSettingsMigrateNativeValuesAndReload(t *testing.T) {
	dir := t.TempDir()
	bridge, err := openSourceSettingsStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if initial := bridge.snapshot(); initial != (sourceSettingsValues{Mode: "merge"}) {
		t.Fatalf("new store = %+v", initial)
	}
	legacy := sdk.Config{
		"sources":   "自建 | https://fixture.invalid/token%2Fpart/?key=alpha%2Bbeta\r\nhttps://backup.invalid/path",
		"mode":      "fallback",
		"accessKey": "player-key-must-not-be-written",
	}
	values := sourceSettingsValuesFromConfig(legacy)
	if err := bridge.migrate(values); err != nil {
		t.Fatal(err)
	}
	location := filepath.Join(dir, "sources.json")
	info, err := os.Stat(location)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("source-settings permissions = %#o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(location)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "player-key") || strings.Contains(string(raw), "accessKey") {
		t.Fatalf("snapshot contains native player key: %s", raw)
	}
	final, err := openSourceSettingsStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := final.snapshot(); got.Sources != legacy.String("sources") || got.Mode != "fallback" {
		t.Fatalf("restored config = %+v", got)
	}
	stored := final.snapshot()
	active, err := readSettings(sdk.Config{"sources": stored.Sources, "mode": stored.Mode})
	if err != nil || len(active.sources) != 2 || active.mode != "fallback" ||
		active.sources[0].URL != "https://fixture.invalid/token%2Fpart?key=alpha%2Bbeta" || active.accessKey != "" {
		t.Fatalf("restored runtime settings = %+v, error = %v", active, err)
	}
}

func TestSourceSettingsHTTPUpdateRejectsStaleAndPreservesClear(t *testing.T) {
	dir := t.TempDir()
	store, err := openSourceSettingsStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	app := &plugin{sourceSettings: store}
	host := &sdk.Host{}
	get := app.getSourceSettings(host, &sdk.Request{})
	if get.Status != http.StatusOK || string(get.Body) != `{"values":{"sources":"","mode":"merge"},"native":false}` {
		t.Fatalf("initial GET status = %d, body = %s", get.Status, get.Body)
	}
	put := func(body string, status int) {
		t.Helper()
		response := app.putSourceSettings(host, &sdk.Request{Body: []byte(body)})
		if response.Status != status {
			t.Fatalf("PUT status = %d, want %d: %s", response.Status, status, response.Body)
		}
	}
	put(`{"sources":"https://fixture.invalid/token","mode":"fallback","previous":{"sources":"","mode":"merge"}}`, http.StatusOK)
	put(`{"sources":"https://other.invalid","mode":"merge","previous":{"sources":"","mode":"merge"}}`, http.StatusConflict)
	put(`{"sources":"file:///malformed","mode":"fallback","previous":{"sources":"https://fixture.invalid/token","mode":"fallback"}}`, http.StatusBadRequest)
	put(`{"mode":"fallback","previous":{"sources":"https://fixture.invalid/token","mode":"fallback"}}`, http.StatusBadRequest)
	put(`{"sources":"","mode":"merge","previous":{"sources":"https://fixture.invalid/token","mode":"fallback"},"accessKey":"not-accepted"}`, http.StatusBadRequest)
	if got := store.snapshot(); got.Sources != "https://fixture.invalid/token" || got.Mode != "fallback" {
		t.Fatalf("rejected writes changed config: %+v", got)
	}
	put(`{"sources":"","mode":"merge","previous":{"sources":"https://fixture.invalid/token","mode":"fallback"}}`, http.StatusOK)
	final, err := openSourceSettingsStore(dir)
	if err != nil || final.snapshot() != (sourceSettingsValues{Mode: "merge"}) {
		t.Fatalf("intentional clear did not survive restart, error = %v", err)
	}
}

func TestSourceSettingsWriteFailureRetainsActiveSettings(t *testing.T) {
	dir := t.TempDir()
	store, err := openSourceSettingsStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sources.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(sourceSettingsValues{Sources: "https://fixture.invalid/token", Mode: "fallback"}); err == nil ||
		strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), dir) {
		t.Fatalf("unexpected failing write error: %v", err)
	}
	if got := store.snapshot(); got != (sourceSettingsValues{Mode: "merge"}) {
		t.Fatalf("failed write mutated active values: %+v", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "sources.json" {
		t.Fatalf("failed write left temporary data: %v, %v", entries, err)
	}
}

func TestSourceSettingsMigrateDefaultsAndRejectMalformedDisk(t *testing.T) {
	dir := t.TempDir()
	store, err := openSourceSettingsStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(sourceSettingsValuesFromConfig(nil)); err != nil {
		t.Fatal(err)
	}
	location := filepath.Join(dir, "sources.json")
	data, err := os.ReadFile(location)
	if err != nil {
		t.Fatal(err)
	}
	var values sourceSettingsValues
	if json.Unmarshal(data, &values) != nil || values != (sourceSettingsValues{Mode: "merge"}) {
		t.Fatalf("unset native config was not snapshotted with the default: %s", data)
	}
	if err := os.WriteFile(location, []byte(`{"mode":"merge"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openSourceSettingsStore(dir); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malformed stored config was treated as missing: %v", err)
	}
}
