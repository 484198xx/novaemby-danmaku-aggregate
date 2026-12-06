package main

import (
	"encoding/json"
	"os"
	"testing"
)

// Every route NovaEmby exposes must have a handler, otherwise a player gets a
// silent 404 that never reaches the plugin diagnostics.
func TestManifestRoutesHaveHandlers(t *testing.T) {
	data, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Routes []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	handlers := (&plugin{}).routes()
	for _, route := range parsed.Routes {
		if handlers[route.Method+" "+route.Path] == nil {
			t.Fatalf("manifest route %s %s has no handler", route.Method, route.Path)
		}
	}
	if len(handlers) != len(parsed.Routes) {
		declared := make(map[string]bool, len(parsed.Routes))
		for _, route := range parsed.Routes {
			declared[route.Method+" "+route.Path] = true
		}
		for key := range handlers {
			if !declared[key] {
				t.Fatalf("handler %q is not declared in manifest.json", key)
			}
		}
		t.Fatalf("handlers = %d, manifest routes = %d", len(handlers), len(parsed.Routes))
	}
}
