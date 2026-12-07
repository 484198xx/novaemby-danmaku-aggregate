package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	releaseRepo      = "484198xx/novaemby-danmaku-aggregate"
	releaseAPI       = "https://api.github.com/repos/" + releaseRepo + "/releases/latest"
	releaseTagPrefix = "danmaku-aggregate-v"
	updateRefreshMin = 5 * time.Second
)

var releaseHTTPClient = &http.Client{
	Timeout: 4 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type updateNotice struct {
	LatestVersion string `json:"latestVersion,omitempty"`
	ReleaseURL    string `json:"releaseURL,omitempty"`
}

type pluginUpdates struct {
	mu          sync.Mutex
	nextCheck   time.Time
	nextRefresh time.Time
	latest      updateNotice
	err         error
}

func (p *plugin) updateStatus(h *sdk.Host, r *sdk.Request) *sdk.Response {
	latest, err := p.updates.check(r.Method == http.MethodPost, func() (updateNotice, error) {
		return fetchPublishedRelease(releaseHTTPClient, releaseAPI)
	})
	if err != nil {
		return sdk.JSON(http.StatusBadGateway, map[string]string{"error": "暂时无法检查 GitHub 更新"})
	}
	if !newerRelease(latest.LatestVersion, h.Version()) {
		latest = updateNotice{}
	}
	return sdk.JSON(http.StatusOK, latest)
}

func (u *pluginUpdates) check(refresh bool, fetch func() (updateNotice, error)) (updateNotice, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	when := u.nextCheck
	if refresh {
		when = u.nextRefresh
	}
	if time.Now().Before(when) {
		return u.latest, u.err
	}
	u.latest, u.err = fetch()
	delay := 15 * time.Minute
	if u.err != nil {
		delay = 5 * time.Minute
	}
	finished := time.Now()
	u.nextCheck = finished.Add(delay)
	if refresh {
		u.nextRefresh = finished.Add(updateRefreshMin)
	}
	return u.latest, u.err
}

func fetchPublishedRelease(client *http.Client, endpoint string) (updateNotice, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return updateNotice{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "NovaEmby-Danmaku-Aggregate")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return updateNotice{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return updateNotice{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return updateNotice{}, fmt.Errorf("GitHub Releases returned HTTP %d", resp.StatusCode)
	}

	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release); err != nil {
		return updateNotice{}, err
	}
	version, ok := strings.CutPrefix(release.Tag, releaseTagPrefix)
	if _, valid := stableVersion(version); !ok || !valid || release.Draft || release.Prerelease {
		return updateNotice{}, nil
	}
	for _, asset := range release.Assets {
		if asset.Name == "danmaku-aggregate-"+version+".zip" && asset.State == "uploaded" {
			return updateNotice{
				LatestVersion: version,
				ReleaseURL:    "https://github.com/" + releaseRepo + "/releases/tag/" + release.Tag,
			}, nil
		}
	}
	return updateNotice{}, nil
}

func newerRelease(latest, installed string) bool {
	remote, remoteOK := stableVersion(latest)
	local, localOK := stableVersion(strings.TrimPrefix(installed, "v"))
	if !remoteOK || !localOK {
		return false
	}
	for i, part := range remote {
		if part != local[i] {
			return part > local[i]
		}
	}
	return false
}

func stableVersion(version string) ([3]uint64, bool) {
	var parsed [3]uint64
	parts := strings.Split(version, ".")
	if len(parts) != len(parsed) {
		return parsed, false
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil || strconv.FormatUint(value, 10) != part {
			return parsed, false
		}
		parsed[i] = value
	}
	return parsed, true
}
