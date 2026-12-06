package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"unicode/utf8"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	maxSourceSettingsBody = 160 << 10
	maxSourceSettingsText = 12000
)

var errSourceSettingsConflict = errors.New("弹幕源设置已更新，请重新载入后再修改")

type sourceSettingsValues struct {
	Sources string `json:"sources"`
	Mode    string `json:"mode"`
}

func sourceSettingsValuesFromConfig(config sdk.Config) sourceSettingsValues {
	values := sourceSettingsValues{Sources: config.String("sources"), Mode: config.String("mode")}
	if values.Mode == "" {
		values.Mode = "merge"
	}
	return values
}

func (v sourceSettingsValues) validate() error {
	if !utf8.ValidString(v.Sources) || utf8.RuneCountInString(v.Sources) > maxSourceSettingsText {
		return errors.New("弹幕源设置的文本最多 12000 字")
	}
	if v.Mode != "merge" && v.Mode != "fallback" {
		return errors.New("请选择合并去重或按优先级回退")
	}
	_, err := parseSources(v.Sources)
	return err
}

type sourceSettingsStore struct {
	mu        sync.RWMutex
	path      string
	values    sourceSettingsValues
	persisted bool
}

func openSourceSettingsStore(dataDir string) (*sourceSettingsStore, error) {
	store := &sourceSettingsStore{values: sourceSettingsValues{Mode: "merge"}}
	if dataDir == "" {
		return store, nil
	}
	store.path = filepath.Join(dataDir, "sources.json")
	file, err := os.Open(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, errors.New("无法打开插件保存的弹幕源设置")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSourceSettingsBody+1))
	if err != nil {
		return nil, errors.New("无法读取插件保存的弹幕源设置")
	}
	var saved sourceSettingsFields
	if decodeSourceSettings(data, &saved) != nil || saved.Sources == nil || saved.Mode == nil {
		return nil, errors.New("插件保存的弹幕源设置格式无效")
	}
	values := sourceSettingsValues{Sources: *saved.Sources, Mode: *saved.Mode}
	if err := values.validate(); err != nil {
		return nil, errors.New("插件保存的弹幕源设置内容无效")
	}
	store.values, store.persisted = values, true
	return store, nil
}

func (s *sourceSettingsStore) snapshot() sourceSettingsValues {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.values
}

func (s *sourceSettingsStore) migrate(values sourceSettingsValues) error {
	if err := values.validate(); err != nil {
		return err
	}
	return s.save(values, nil)
}

func (s *sourceSettingsStore) save(values sourceSettingsValues, previous *sourceSettingsValues) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous != nil && s.values != *previous {
		return errSourceSettingsConflict
	}
	if s.persisted && s.values == values {
		return nil
	}
	if err := s.write(values); err != nil {
		return err
	}
	s.values, s.persisted = values, true
	return nil
}

func (s *sourceSettingsStore) write(values sourceSettingsValues) error {
	if s.path == "" {
		return errors.New("插件数据目录不可用")
	}
	directory := filepath.Dir(s.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return errors.New("无法创建弹幕源设置目录")
	}
	file, err := os.CreateTemp(directory, ".sources-*.tmp")
	if err != nil {
		return errors.New("无法创建弹幕源设置文件")
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	writeErr := encoder.Encode(values)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return errors.New("无法写入弹幕源设置文件")
	}
	if err := os.Rename(file.Name(), s.path); err != nil {
		return errors.New("无法替换弹幕源设置文件")
	}
	return nil
}

type sourceSettingsFields struct {
	Sources *string `json:"sources"`
	Mode    *string `json:"mode"`
}

func decodeSourceSettings(data []byte, target any) error {
	if len(data) > maxSourceSettingsBody || !utf8.Valid(data) {
		return errors.New("弹幕源设置请求格式无效")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("弹幕源设置请求格式无效")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("弹幕源设置请求格式无效")
	}
	return nil
}

func isSourceSettingsBridge(h *sdk.Host) bool {
	return h != nil && h.Version() == "0.1.5"
}

func sourceSettingsResponse(values sourceSettingsValues, native bool) *sdk.Response {
	return sdk.JSON(http.StatusOK, struct {
		Values sourceSettingsValues `json:"values"`
		Native bool                 `json:"native"`
	}{Values: values, Native: native})
}

func (p *plugin) getSourceSettings(h *sdk.Host, _ *sdk.Request) *sdk.Response {
	if isSourceSettingsBridge(h) {
		return sourceSettingsResponse(sourceSettingsValuesFromConfig(h.Config()), true)
	}
	return sourceSettingsResponse(p.sourceSettings.snapshot(), false)
}

func (p *plugin) putSourceSettings(h *sdk.Host, r *sdk.Request) *sdk.Response {
	if isSourceSettingsBridge(h) {
		return probeError(http.StatusMethodNotAllowed, "过渡版请通过 NovaEmby 保存弹幕源设置")
	}
	var input struct {
		sourceSettingsFields
		Previous sourceSettingsFields `json:"previous"`
	}
	if err := decodeSourceSettings(r.Body, &input); err != nil || input.Sources == nil || input.Mode == nil ||
		input.Previous.Sources == nil || input.Previous.Mode == nil {
		return probeError(http.StatusBadRequest, "弹幕源设置请求格式无效")
	}
	values := sourceSettingsValues{Sources: *input.Sources, Mode: *input.Mode}
	if err := values.validate(); err != nil {
		return probeError(http.StatusBadRequest, err.Error())
	}
	previous := sourceSettingsValues{Sources: *input.Previous.Sources, Mode: *input.Previous.Mode}
	err := p.sourceSettings.save(values, &previous)
	if errors.Is(err, errSourceSettingsConflict) {
		return probeError(http.StatusConflict, err.Error())
	}
	if err != nil {
		return probeError(http.StatusInternalServerError, "无法保存弹幕源设置")
	}
	return sourceSettingsResponse(values, false)
}
