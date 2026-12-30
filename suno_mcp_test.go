package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type sunoTransport func(*http.Request) (*http.Response, error)

func (f sunoTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestSunoMusicRPC(t *testing.T) {
	for _, name := range []string{"generate_song", "music_list_tools", "delete_song"} {
		calls := 0
		client := &http.Client{Transport: sunoTransport(func(r *http.Request) (*http.Response, error) {
			var rpc struct {
				ID     int
				Method string
				Params map[string]any
			}
			if json.NewDecoder(r.Body).Decode(&rpc) != nil || r.Header.Get("Authorization") != "Bearer mock" || r.URL.String() != sunoEndpoint {
				t.Fatal("request")
			}
			if rpc.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "test" {
				t.Fatal("session")
			}
			out := "{}"
			switch rpc.Method {
			case "initialize":
				out = `{"protocolVersion":"2025-03-26"}`
			case "notifications/initialized":
			case "tools/list":
				out = `{"tools":[{"name":"generate_song"},{"name":"delete_song"}]}`
			case "tools/call":
				calls++
				if rpc.Params["name"] != "generate_song" {
					t.Fatal("tool")
				}
				out = `{"structuredContent":{"id":"job"}}`
			default:
				t.Fatal("method")
			}
			h := http.Header{}
			h.Set("Mcp-Session-Id", "test")
			h.Set("Content-Type", "application/json")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":%d,"result":%s}`, rpc.ID, out)))}, nil
		})}
		result, err := sunoMusicRPC(context.Background(), client, "Bearer mock", name, map[string]any{})
		if (err != nil) != (name == "delete_song") || (calls == 1) != (name == "generate_song") {
			t.Fatal(name, calls, err)
		}
		b, _ := json.Marshal(result)
		if strings.Contains(string(b), "delete_song") {
			t.Fatal("unfiltered")
		}
	}
}
