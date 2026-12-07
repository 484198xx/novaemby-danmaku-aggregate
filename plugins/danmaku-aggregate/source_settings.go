package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	maxSourceSettingsBody         = 160 << 10
	maxSourceSettingsText         = 12000
	legacySourceSettingsFile      = "sources.json"
	sourceConcurrencySettingsFile = "sources-v2.json"
	sourceProgressiveSettingsFile = "sources-progressive.json"
)

var errSourceSettingsConflict = errors.New("弹幕源设置已更新，请重新载入后再修改")

type sourceSettingsValues struct {
	Sources     string `json:"sources"`
	Mode        string `json:"mode"`
	Concurrency []int  `json:"concurrency,omitempty"`
}

func sourceSettingsValuesFromConfig(config sdk.Config) sourceSettingsValues {
	values := sourceSettingsValues{Sources: config.String("sources"), Mode: config.String("mode")}
	if values.Mode == "" {
		values.Mode = "merge"
	}
	return values
}

func (v sourceSettingsValues) sourceList() ([]source, error) {
	if !utf8.ValidString(v.Sources) || utf8.RuneCountInString(v.Sources) > maxSourceSettingsText {
		return nil, errors.New("弹幕源设置的文本最多 12000 字")
	}
	if v.Mode != "merge" && v.Mode != "fallback" && v.Mode != "progressive" {
		return nil, errors.New("请选择快速聚合、合并去重或按优先级回退")
	}
	sources, err := parseSources(v.Sources)
	if err != nil || len(v.Concurrency) == 0 {
		return sources, err
	}
	lineCount := 0
	for line := range strings.SplitSeq(v.Sources, "\n") {
		if strings.TrimSpace(line) != "" {
			lineCount++
		}
	}
	if len(v.Concurrency) != len(sources) || len(sources) != lineCount {
		return nil, errors.New("每个不同的弹幕源须对应一个并发上限")
	}
	for index, limit := range v.Concurrency {
		if limit < 1 || limit > maxSourceConcurrency {
			return nil, fmt.Errorf("来源 %d 的并发上限须为 1 到 %d 的整数", index+1, maxSourceConcurrency)
		}
		sources[index].Concurrency = limit
	}
	return sources, nil
}

func (v sourceSettingsValues) normalized() sourceSettingsValues {
	for _, limit := range v.Concurrency {
		if limit != defaultSourceConcurrency {
			return v
		}
	}
	v.Concurrency = nil
	return v
}

func (v sourceSettingsValues) equal(other sourceSettingsValues) bool {
	return v.Sources == other.Sources && v.Mode == other.Mode && slices.Equal(v.Concurrency, other.Concurrency)
}

type sourceSettingsStore struct {
	mu        sync.RWMutex
	path      string
	values    sourceSettingsValues
	persisted bool
	onSave    func([]source)
}

func openSourceSettingsStore(dataDir string) (*sourceSettingsStore, error) {
	store := &sourceSettingsStore{values: sourceSettingsValues{Mode: "merge"}}
	if dataDir == "" {
		return store, nil
	}
	store.path = filepath.Join(dataDir, sourceProgressiveSettingsFile)
	file, err := os.Open(store.path)
	if errors.Is(err, os.ErrNotExist) {
		store.path = filepath.Join(dataDir, sourceConcurrencySettingsFile)
		file, err = os.Open(store.path)
	}
	if errors.Is(err, os.ErrNotExist) {
		store.path = filepath.Join(dataDir, legacySourceSettingsFile)
		file, err = os.Open(store.path)
	}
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
	values := saved.values()
	if _, err := values.sourceList(); err != nil {
		return nil, errors.New("插件保存的弹幕源设置内容无效")
	}
	store.values, store.persisted = values.normalized(), true
	return store, nil
}

func (s *sourceSettingsStore) snapshot() sourceSettingsValues {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.values
}

func (s *sourceSettingsStore) migrate(values sourceSettingsValues) error {
	sources, err := values.sourceList()
	if err != nil {
		return err
	}
	return s.save(values, nil, sources)
}

func (s *sourceSettingsStore) save(values sourceSettingsValues, previous *sourceSettingsValues, sources []source) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous != nil && !s.values.equal(*previous) {
		return errSourceSettingsConflict
	}
	values = values.normalized()
	if s.persisted && s.values.equal(values) {
		return nil
	}
	path := s.path
	if path != "" {
		// Official builds can still read their previous settings after a rollback.
		if values.Mode == "progressive" {
			path = filepath.Join(filepath.Dir(path), sourceProgressiveSettingsFile)
		} else if filepath.Base(path) == legacySourceSettingsFile && len(values.Concurrency) > 0 {
			path = filepath.Join(filepath.Dir(path), sourceConcurrencySettingsFile)
		}
	}
	if err := s.write(path, values); err != nil {
		return err
	}
	s.path, s.values, s.persisted = path, values, true
	if s.onSave != nil {
		s.onSave(sources)
	}
	return nil
}

func (s *sourceSettingsStore) write(path string, values sourceSettingsValues) error {
	if path == "" {
		return errors.New("插件数据目录不可用")
	}
	directory := filepath.Dir(path)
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
	if err := os.Rename(file.Name(), path); err != nil {
		return errors.New("无法替换弹幕源设置文件")
	}
	return nil
}

type sourceSettingsFields struct {
	Sources     *string `json:"sources"`
	Mode        *string `json:"mode"`
	Concurrency []int   `json:"concurrency"`
}

func (f sourceSettingsFields) values() sourceSettingsValues {
	return sourceSettingsValues{Sources: *f.Sources, Mode: *f.Mode, Concurrency: f.Concurrency}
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
	values := input.sourceSettingsFields.values()
	sources, err := values.sourceList()
	if err != nil {
		return probeError(http.StatusBadRequest, err.Error())
	}
	previous := input.Previous.values()
	err = p.sourceSettings.save(values, &previous, sources)
	if errors.Is(err, errSourceSettingsConflict) {
		return probeError(http.StatusConflict, err.Error())
	}
	if err != nil {
		return probeError(http.StatusInternalServerError, "无法保存弹幕源设置")
	}
	return sourceSettingsResponse(values.normalized(), false)
}
