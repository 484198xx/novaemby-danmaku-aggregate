package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestNewerRelease(t *testing.T) {
	for _, test := range []struct {
		latest, installed string
		want              bool
	}{
		{"0.1.10", "0.1.9", true},
		{"1.0.0", "v0.99.0", true},
		{"0.1.21", "0.1.21", false},
		{"0.1.17", "0.1.21", false},
		{"0.1.22-rc.1", "0.1.21", false},
		{"0.1.22", "", false},
	} {
		if got := newerRelease(test.latest, test.installed); got != test.want {
			t.Errorf("newerRelease(%q, %q) = %v, want %v", test.latest, test.installed, got, test.want)
		}
	}
}

func TestFetchPublishedRelease(t *testing.T) {
	for _, test := range []struct {
		name       string
		tag        string
		asset      string
		prerelease bool
		want       string
	}{
		{"formal with matching ZIP", "danmaku-aggregate-v0.1.22", "danmaku-aggregate-0.1.22.zip", false, "0.1.22"},
		{"prerelease", "danmaku-aggregate-v0.1.22", "danmaku-aggregate-0.1.22.zip", true, ""},
		{"different ZIP version", "danmaku-aggregate-v0.1.22", "danmaku-aggregate-0.1.21.zip", false, ""},
		{"unexpected tag", "other-plugin-v0.1.22", "danmaku-aggregate-0.1.22.zip", false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"tag_name":%q, "prerelease":%t, "assets":[{"name":%q,"state":"uploaded"}]}`,
					test.tag, test.prerelease, test.asset)
			}))
			defer server.Close()

			got, err := fetchPublishedRelease(server.Client(), server.URL)
			if err != nil || got.LatestVersion != test.want {
				t.Fatalf("fetchPublishedRelease() = %+v, %v, want version %q", got, err, test.want)
			}
			if test.want != "" && got.ReleaseURL != "https://github.com/"+releaseRepo+"/releases/tag/"+test.tag {
				t.Errorf("unexpected release URL %q", got.ReleaseURL)
			}
		})
	}
}

func TestPluginUpdatesSharesFailedCheck(t *testing.T) {
	var updates pluginUpdates
	var visitors sync.WaitGroup
	checks := 0
	unavailable := errors.New("GitHub unavailable")
	visitors.Add(8)
	for range 8 {
		go func() {
			defer visitors.Done()
			_, err := updates.check(false, func() (updateNotice, error) {
				checks++
				return updateNotice{}, unavailable
			})
			if !errors.Is(err, unavailable) {
				t.Errorf("check() error = %v, want %v", err, unavailable)
			}
		}()
	}
	visitors.Wait()
	if checks != 1 {
		t.Errorf("ran %d GitHub checks, want 1", checks)
	}
}

func TestPluginUpdateManualCheckRefreshesAutomaticCache(t *testing.T) {
	var updates pluginUpdates
	current := updateNotice{}
	checks := 0
	fetch := func() (updateNotice, error) {
		checks++
		return current, nil
	}
	assertCheck := func(refresh bool, version string, wantChecks int) {
		t.Helper()
		got, err := updates.check(refresh, fetch)
		if err != nil || got.LatestVersion != version || checks != wantChecks {
			t.Fatalf("check(refresh=%t) = %+v, %v after %d lookups, want version %q after %d lookups", refresh, got, err, checks, version, wantChecks)
		}
	}
	assertCheck(false, "", 1)
	current.LatestVersion = "0.1.24"
	assertCheck(false, "", 1)
	assertCheck(true, "0.1.24", 2)
	assertCheck(true, "0.1.24", 2)
	assertCheck(false, "0.1.24", 2)

	updates.nextRefresh = time.Now().Add(-time.Second)
	current.LatestVersion = "0.1.25"
	assertCheck(true, "0.1.25", 3)
	assertCheck(false, "0.1.25", 3)
}
