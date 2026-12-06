package main

import (
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestPrivateRemote(t *testing.T) {
	for _, test := range []struct {
		addr string
		want bool
	}{
		{"192.168.1.9:5000", true},
		{"10.0.0.4:80", true},
		{"172.16.3.4:443", true},
		{"127.0.0.1:8096", true},
		{"[::1]:8096", true},
		{"159.75.1.2:1234", false},
		{"203.0.113.9:80", false},
		{"not-an-address", false},
		{"", true},
	} {
		if got := privateRemote(test.addr); got != test.want {
			t.Fatalf("privateRemote(%q) = %v, want %v", test.addr, got, test.want)
		}
	}
}

func TestAuthorizePublicNeedsSwitchAndLocalCaller(t *testing.T) {
	app := &plugin{}
	local := &sdk.Request{RemoteAddr: "192.168.1.9:5000"}
	if app.authorizePublic(t.Context(), local, settings{public: false}) {
		t.Fatal("the key-less entry must stay closed while the switch is off")
	}
	if !app.authorizePublic(t.Context(), local, settings{public: true}) {
		t.Fatal("a local caller should pass once the switch is on")
	}
	public := &sdk.Request{RemoteAddr: "159.75.1.2:5000"}
	if app.authorizePublic(t.Context(), public, settings{public: true}) {
		t.Fatal("public callers still need the keyed address")
	}
}

func TestPublicRoutesServeTheSameOperations(t *testing.T) {
	app := &plugin{}
	routes := app.routes()
	for _, route := range []string{
		"GET /api/danmu-source/api/v2/search/anime",
		"GET /api/danmu-source/api/v2/search/episodes",
		"GET /api/danmu-source/api/v2/bangumi/{animeId}",
		"GET /api/danmu-source/api/v2/comment/{episodeId}",
		"POST /api/danmu-source/api/v2/match",
		"GET /api/danmu-source/api/v2/version",
		"GET /api/danmu-source/version",
	} {
		if routes[route] == nil {
			t.Fatalf("route %q is not registered", route)
		}
	}
	for route, want := range map[string]string{
		publicPrefix + "/match":                "/match",
		publicPrefix + "/bangumi/{animeId}":    "/bangumi/{animeId}",
		compatPrefix + "/comment/{episodeId}":  "/comment/{episodeId}",
		"/api/danmu-source/version":            "/version",
		"/api/danmu-source/{key}/version":      "/version",
		"/api/danmu-source/{key}/api/v2/match": "/match",
		"/api/danmu-missing/api/v2/match":      "",
	} {
		if got := compatOperation(route); got != want {
			t.Fatalf("compatOperation(%q) = %q, want %q", route, got, want)
		}
	}
}
