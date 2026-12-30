package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	nativeSourceID   = "其他"
	nativeSourceName = "NovaEmby 弹幕聚合"
)

func nativeResponseFormat(r *sdk.Request) string {
	if r.Route == rawRoute {
		return "xml"
	}
	var option string
	for name, values := range r.Query {
		if strings.EqualFold(name, "option") && len(values) > 0 {
			option = strings.ToLower(strings.TrimSpace(values[0]))
			break
		}
	}
	switch option {
	case "getjsonbyid":
		return "emby-json"
	case "downloadxml":
		return "xml"
	case "select":
		return "sources"
	case "getallsupportsite":
		return "sites"
	case "":
		accept := strings.ToLower(r.Header.Get("Accept"))
		if requestPlayer(r) == "Hills" || strings.Contains(accept, "application/xml") || strings.Contains(accept, "text/xml") {
			return "xml"
		}
		return "link"
	default:
		return "unsupported"
	}
}

type nativeEvent struct {
	Parameters string `json:"p"`
	Message    string `json:"m"`
}

type nativeGroup struct {
	Source        string        `json:"source"`
	SourceName    string        `json:"sourceName"`
	Opened        bool          `json:"opened"`
	DanmakuEvents []nativeEvent `json:"danmuEvents,omitempty"`
}

type nativeEnvelope struct {
	HasNext bool          `json:"hasNext"`
	Data    []nativeGroup `json:"data"`
	Extra   any           `json:"extra"`
}

func nativeSourceList(format string, enabled bool) *sdk.Response {
	if format == "sites" {
		groups := make([]nativeGroup, 0, 1)
		if enabled {
			groups = append(groups, nativeGroup{Source: nativeSourceID, SourceName: nativeSourceName, Opened: true})
		}
		return privateMediaResponse(sdk.JSON(http.StatusOK, nativeEnvelope{Data: groups}))
	}
	type availableSource struct {
		Source string `json:"source"`
		Name   string `json:"name"`
	}
	sources := make([]availableSource, 0, 1)
	if enabled {
		sources = append(sources, availableSource{Source: nativeSourceID, Name: nativeSourceName})
	}
	return privateMediaResponse(sdk.JSON(http.StatusOK, struct {
		Sources []availableSource `json:"sources"`
	}{Sources: sources}))
}

func mediaResponse(format, id string, comments []comment) *sdk.Response {
	switch format {
	case "link":
		return mediaLink(id, len(comments) > 0)
	case "emby-json":
		groups := make([]nativeGroup, 0, 1)
		if len(comments) > 0 {
			events := make([]nativeEvent, 0, len(comments))
			for i, comment := range comments {
				events = append(events, nativeEvent{
					Parameters: fmt.Sprintf("%.3f,%d,25,%d,0,0,0,%d,0", comment.Time, comment.Mode, comment.Color, i+1),
					Message:    comment.Text,
				})
			}
			groups = append(groups, nativeGroup{Source: nativeSourceID, SourceName: nativeSourceName, Opened: true, DanmakuEvents: events})
		}
		return privateMediaResponse(sdk.JSON(http.StatusOK, nativeEnvelope{Data: groups}))
	default:
		data, err := renderXML(comments)
		if err != nil {
			return sdk.Status(http.StatusInternalServerError)
		}
		return privateMediaResponse(sdk.Bytes(http.StatusOK, "application/xml; charset=utf-8", data))
	}
}

func mediaLink(id string, available bool) *sdk.Response {
	link := ""
	if available {
		link = "/api/danmu/" + url.PathEscape(id) + "/raw"
	}
	return privateMediaResponse(sdk.JSON(http.StatusOK, map[string]string{"url": link}))
}

func nativeCommentParameters(comment comment) string {
	return fmt.Sprintf("%.3f,%d,25,%d,0,0,0,0", comment.Time, comment.Mode, comment.Color)
}

func privateMediaResponse(response *sdk.Response) *sdk.Response {
	response.Header.Set("Cache-Control", "private, no-store")
	response.Header.Set("X-Content-Type-Options", "nosniff")
	return response
}
