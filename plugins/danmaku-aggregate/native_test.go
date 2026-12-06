package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestNativePlayerFormats(t *testing.T) {
	for _, test := range []struct{ name, route, query, player, want string }{
		{"Hills Windows", itemRoute, "option=GetJsonById", "Hills Windows", "emby-json"},
		{"Emby query casing", itemRoute, "Option=GETJSONBYID", "", "emby-json"},
		{"explicit XML", itemRoute, "option=DownloadXml", "", "xml"},
		{"implicit Hills XML", itemRoute, "", "Hills", "xml"},
		{"SenPlayer", rawRoute, "", "SenPlayer", "xml"},
		{"existing URL metadata", itemRoute, "", "", "link"},
	} {
		t.Run(test.name, func(t *testing.T) {
			query, err := url.ParseQuery(test.query)
			if err != nil {
				t.Fatal(err)
			}
			r := &sdk.Request{Route: test.route, Query: query, User: &sdk.User{Client: test.player}}
			if got := nativeResponseFormat(r); got != test.want {
				t.Fatalf("format = %s, want %s", got, test.want)
			}
		})
	}
}

func TestNativeHillsGroupedJSON(t *testing.T) {
	comments := []comment{{Time: 12.5, Mode: 5, Color: 255, Text: "测试 <弹幕>"}}
	response := mediaResponse("emby-json", "918", comments)
	if response.Status != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("unexpected reply %d %v", response.Status, response.Header)
	}
	var result nativeEnvelope
	if err := json.Unmarshal(response.Body, &result); err != nil {
		t.Fatal(err)
	}
	if result.HasNext || result.Extra != nil || len(result.Data) != 1 || !result.Data[0].Opened || result.Data[0].Source == "" {
		t.Fatalf("unexpected groups: %+v", result)
	}
	events := result.Data[0].DanmakuEvents
	if len(events) != 1 || events[0].Message != comments[0].Text || events[0].Parameters != "12.500,5,25,255,0,0,0,1,0" {
		t.Fatalf("unexpected events: %+v", events)
	}
	empty := mediaResponse("emby-json", "918", nil)
	if string(empty.Body) != `{"hasNext":false,"data":[],"extra":null}` {
		t.Fatalf("unexpected empty payload: %s", empty.Body)
	}
}
