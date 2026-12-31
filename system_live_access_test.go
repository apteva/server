package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Exercise the same project diff/apply path as a full document import. The
// fake Core records only the live PUT and can reject a catalog replacement.
func TestSystemLiveAccess(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, nil)
	useTeamCore(t, s, pid)
	app := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	if err := s.registerAppMCP(app); err != nil {
		t.Fatal(err)
	}
	s.catalog = createTestCatalog(t)
	conn := seedProjectConnection(t, s, pid, "pushover")
	if _, err := s.connectionMCPServer(1, conn.ID, pid, true); err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	updates := make(chan []map[string]any, 8)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/config" {
			t.Errorf("unexpected Core request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		if e := json.NewDecoder(r.Body).Decode(&body); e != nil || len(body) != 1 {
			t.Error("expected a tools-only patch")
		}
		updates <- mcpMaps(body["mcp_servers"])
		if fail.Load() {
			w.WriteHeader(503)
		}
	}))
	t.Cleanup(core.Close)
	port := testHTTPServerPort(t, core.URL)
	s.agents.processes[m.ID] = &runningAgent{port: port, coreAPIKey: "test", reattached: true}
	t.Cleanup(func() { delete(s.agents.processes, m.ID) })
	if _, e := s.store.db.Exec("UPDATE agents SET status='running',port=? WHERE id=?", port, m.ID); e != nil {
		t.Fatal(e)
	}
	edit := func(changes ...accessEdit) spec.Snapshot {
		t.Helper()
		st, e := s.store.systemCheckpoint(pid, 1, "test")
		if e != nil {
			t.Fatal(e)
		}
		doc, e := s.accessDocument(pid, 1, st, changes)
		if e != nil {
			t.Fatal(e)
		}
		return applyOffice(t, c, pid, doc)
	}
	check := func(wantApp, wantConnection bool) string {
		t.Helper()
		var entries []map[string]any
		select {
		case entries = <-updates:
		default:
			t.Fatal("missing live tools update")
		}
		var gotApp, gotConnection, gotSystem bool
		var url string
		for _, entry := range entries {
			if entry["name"] == systemMCPName {
				gotSystem = true
				continue
			}
			if appInstallIDFromMCPConfig(entry) == app {
				gotApp = true
			}
			if _, ok := localMCPServerIDFromConfig(entry); ok {
				gotConnection = true
				url, _ = entry["url"].(string)
			}
		}
		if gotApp != wantApp || gotConnection != wantConnection || !gotSystem || s.agents.GetPort(m.ID) != port {
			t.Fatalf("app=%t connection=%t system=%t", gotApp, gotConnection, gotSystem)
		}
		return url
	}
	ask := []spec.PermissionRule{{Permission: "tool", Resource: "*", Effect: "ask"}}
	weather := accessEdit{AgentID: m.ID, ConnectionID: conn.ID, Rules: ask}
	v := edit(accessEdit{AgentID: m.ID, InstallID: app, Rules: ask}, weather)
	first := check(true, true)
	a := v.Definition.Agents["manager"]
	a.Instructions += " Changed"
	a.Permissions = nil
	v.Definition.Agents["manager"] = a
	if plan, e := c.Diff(t.Context(), pid, spec.Request{Document: systemJSON(v.Definition)}); e != nil || !strings.Contains(strings.Join(plan.Problems, " "), "stop this agent") {
		t.Fatal("mixed edits must still require stopping", e)
	}
	weather.Rules = []spec.PermissionRule{{Permission: "tool", Resource: "*", Effect: "deny"}}
	edit(weather)
	if first == check(true, true) {
		t.Fatal("policy change did not refresh discovery")
	}
	rules := toolRules{kind: policyConnection, id: conn.ID}
	if _, err := s.accessGeneration(t.Context(), m.ID, rules); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	v = edit(accessEdit{AgentID: m.ID, ConnectionID: conn.ID, Remove: true}, accessEdit{AgentID: m.ID, InstallID: app, Remove: true})
	check(false, false)
	if !strings.Contains(strings.Join(v.Warnings, " "), "retry") {
		t.Fatal("missing pending refresh warning")
	}
	for _, tool := range []toolRules{rules, {kind: policyApp, id: app}} {
		if err := s.gateTool(t.Context(), m.ID, "main", tool, "list", nil); err == nil {
			t.Fatal("cached tool remained callable after revocation")
		}
	}
	fail.Store(false)
	row, err := s.store.GetAgentByID(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.syncAccessCatalog(row); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	if err = s.syncAccessCatalog(row); err != nil || len(updates) != 0 {
		t.Fatal("repeated a completed refresh", err)
	}
}

func TestSystemLiveAccessRevokedApproval(t *testing.T) {
	s, pid, agent, call, calls, c := gatedApp(t, "{default: ask}")
	args := map[string]any{"number": 7}
	call("remove", args)
	open, e := s.store.ownerRequests(t.Context(), pid, "", agent.ID)
	if e != nil || len(open) != 1 {
		t.Fatal("expected approval", e)
	}
	if _, e = s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: open[0].ID, Decision: "approve"}, false); e != nil {
		t.Fatal(e)
	}
	v, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	old := systemJSON(v.Definition)
	a := v.Definition.Agents["desk"]
	a.Capabilities = nil
	a.Permissions = nil
	v.Definition.Agents["desk"] = a
	applyOffice(t, c, pid, systemJSON(v.Definition))
	if out := call("remove", args); calls() != 0 {
		t.Fatal("detached signed route executed", out)
	}
	applyOffice(t, c, pid, old)
	if out := call("remove", args); calls() != 0 || !strings.Contains(out, "approval") {
		t.Fatal("old approval survived reattachment", out)
	}
}

// Simulate a server exit between committing a revocation and replacing the
// catalog. Startup must recover from the agent system before reading Core's file.
func TestSystemLiveAccessRecovery(t *testing.T) {
	s, pid, agent, call, calls, c := gatedApp(t, "{default: ask}")
	old, err := s.currentAgentMCPServers(agent, 0)
	if err != nil || len(old) == 0 {
		t.Fatal("missing initial app", err)
	}
	v, err := c.Export(t.Context(), pid)
	if err != nil {
		t.Fatal(err)
	}
	a := v.Definition.Agents["desk"]
	a.Capabilities = nil
	a.Permissions = nil
	v.Definition.Agents["desk"] = a
	applyOffice(t, c, pid, systemJSON(v.Definition))
	if err = s.writeStoppedConfigAtomic(agent.ID, func(cfg map[string]any) error {
		cfg["mcp_servers"] = mcpMapsAsAny(old)
		cfg["directive"] = "preserve"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.store.db.Exec("UPDATE system_access_sync SET pending=1 WHERE agent_id=?", agent.ID); err != nil {
		t.Fatal(err)
	}
	s.reconcileAllAgentAppBindings()
	entries, err := s.currentAgentMCPServers(agent, 0)
	if err != nil || len(entries) != 0 {
		t.Fatal("revoked tools returned after recovery", err)
	}
	if out := call("remove", nil); calls() != 0 {
		t.Fatal("old route still active", out)
	}
	var pending bool
	if err = s.store.db.QueryRow("SELECT pending FROM system_access_sync WHERE agent_id=?", agent.ID).Scan(&pending); err != nil || pending {
		t.Fatal("incomplete recovery", err)
	}
}
