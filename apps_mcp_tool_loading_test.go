package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

// setAppTools replaces the tools in an app's stored manifest, as an upgrade
// to a new version of the app does.
func setAppTools(t *testing.T, s *Server, appName string, tools []sdk.MCPToolSpec) {
	t.Helper()
	manifest := sdk.Manifest{
		Schema: sdk.SchemaCurrent, Name: appName, DisplayName: appName, Version: "0.2.0",
		Provides: sdk.Provides{MCPTools: tools},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`UPDATE apps SET manifest_json=? WHERE name=?`, string(raw), appName); err != nil {
		t.Fatal(err)
	}
}

func appMCPEntry(t *testing.T, s *Server, installID int64) map[string]any {
	t.Helper()
	row := readMCPRow(t, s, installID)
	record, err := s.store.GetMCPServerByIDUnscoped(row["id"].(int64))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := gatewayMCPConfigFromRecord(*record, "proj-1", localServerPort(), "")
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

// A tool whose manifest entry says load: always is kept loaded in every
// attached agent: the app's connection entry carries Core's tool_loading
// block, keyed by the tool's own name.
func TestAppToolLoadModeReachesTheAgentConfigEntry(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	installID := seedAppWithTools(t, s, "chat", "proj-1", []string{"send", "history"})
	if err := s.registerAppMCP(installID); err != nil {
		t.Fatal(err)
	}
	if entry := appMCPEntry(t, s, installID); len(entry) != 3 || entry["tool_loading"] != nil {
		t.Fatalf("an app that declares no load mode changed its entry: %#v", entry)
	}

	setAppTools(t, s, "chat", []sdk.MCPToolSpec{
		{Name: "send", Description: "Send", Load: sdk.ToolLoadAlways},
		{Name: "export", Description: "Export", Load: sdk.ToolLoadDeferred},
		{Name: "history", Description: "History"},
		{Name: "inbox_post", Description: "Internal", Exposure: sdk.ToolExposureAppOnly},
	})
	if err := s.registerAppMCP(installID); err != nil {
		t.Fatal(err)
	}
	entry := appMCPEntry(t, s, installID)
	want := map[string]any{"tools": map[string]any{"send": "always", "export": "deferred"}}
	if !reflect.DeepEqual(entry["tool_loading"], want) {
		t.Fatalf("tool_loading = %#v, want %#v", entry["tool_loading"], want)
	}
	// The entry is one Core accepts in a config update.
	raw, _ := json.Marshal(map[string]any{"mcp_servers": []any{entry}})
	var patch map[string]any
	_ = json.Unmarshal(raw, &patch)
	if err := checkCoreConfigSettings(patch); err != nil {
		t.Fatalf("Core would refuse the entry: %v", err)
	}

	// A later version that drops the mode drops the block.
	setAppTools(t, s, "chat", []sdk.MCPToolSpec{{Name: "send", Description: "Send"}})
	if err := s.registerAppMCP(installID); err != nil {
		t.Fatal(err)
	}
	if entry := appMCPEntry(t, s, installID); entry["tool_loading"] != nil {
		t.Fatalf("tool_loading stayed after the app dropped it: %#v", entry)
	}
}

// A running agent gets the new load mode when the app is upgraded, without a
// restart, even when the app's tools themselves did not change.
func TestAppToolLoadModeReachesARunningAgent(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	installID := seedAppWithTools(t, s, "chat-live", "proj-1", []string{"send"})
	surface := appMCPSurfaceSnapshot{Available: true, Tools: []installMCPToolInfo{{
		Name: "send", Description: "Send", InputSchema: map[string]any{"type": "object"},
	}}}
	if err := s.registerAppMCPWithSurface(installID, surface); err != nil {
		t.Fatal(err)
	}
	oldEntry := appMCPEntry(t, s, installID)

	agent, err := s.store.CreateAgent(1, "chat-live-agent", "directive", "autonomous", "{}", "proj-1")
	if err != nil {
		t.Fatal(err)
	}
	current := map[string]any{"mcp_servers": []any{oldEntry}}
	var applied map[string]any
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/config" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(current)
		case http.MethodPut:
			if err := json.NewDecoder(r.Body).Decode(&applied); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			current["mcp_servers"] = applied["mcp_servers"]
			writeJSON(w, map[string]string{"status": "updated"})
		}
	}))
	defer core.Close()
	s.agents.processes[agent.ID] = &runningAgent{port: core.Listener.Addr().(*net.TCPAddr).Port, coreAPIKey: "core-key", reattached: true}

	setAppTools(t, s, "chat-live", []sdk.MCPToolSpec{{Name: "send", Description: "Send", Load: sdk.ToolLoadAlways}})
	if err := s.registerAppMCPWithSurface(installID, surface); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRunningAgentAppMCP(context.Background(), agent.ID, installID); err != nil {
		t.Fatal(err)
	}
	servers := mcpMaps(applied["mcp_servers"])
	if len(servers) != 1 {
		t.Fatalf("running Core got %#v", applied)
	}
	loading, _ := servers[0]["tool_loading"].(map[string]any)
	tools, _ := loading["tools"].(map[string]any)
	if tools["send"] != "always" {
		t.Fatalf("running Core's entry = %#v", servers[0])
	}
}
