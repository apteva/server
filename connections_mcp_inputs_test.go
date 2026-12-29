package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestInputsOfAToolThatItsServerDescribes(t *testing.T) {
	var got map[string]any
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Params struct{ Arguments map[string]any }
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = in.Params.Arguments
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{}"}]}}`))
	}))
	defer remote.Close()
	app := &AppTemplate{Slug: "team", BaseURL: remote.URL}
	for _, c := range []struct {
		open any
		want map[string]any
	}{
		{nil, map[string]any{"listed": "a"}},
		{true, map[string]any{"listed": "a", "other": "b"}},
	} {
		schema := map[string]any{"type": "object", "properties": map[string]any{"listed": map[string]any{"type": "string"}}}
		if c.open != nil {
			schema["additionalProperties"] = c.open
		}
		tool := &AppToolDef{Name: "do", Method: "POST", MCPTool: "do", InputSchema: schema}
		if _, err := executeIntegrationTool(app, tool, map[string]string{}, map[string]any{"listed": "a", "other": "b", "_caller": "c"}, ""); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v", c.open, got)
		}
	}
}
