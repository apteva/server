package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func newGatewayAgentAPITestServer(s *Server) *httptest.Server {
	apiMux := http.NewServeMux()
	instancesCollectionHandler := s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.handleListInstances(w, r)
		case http.MethodPost:
			s.handleCreateInstance(w, r)
		default:
			http.Error(w, "GET or POST", http.StatusMethodNotAllowed)
		}
	})
	apiMux.HandleFunc("/agents", instancesCollectionHandler)
	apiMux.HandleFunc("/agents/", s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/agents/") {
			r.URL.Path = "/instances/" + strings.TrimPrefix(r.URL.Path, "/agents/")
		}
		path := strings.TrimPrefix(r.URL.Path, "/instances/")
		// Match the production item router's resource/role check.
		agentID, err := strconv.ParseInt(strings.SplitN(path, "/", 2)[0], 10, 64)
		if err != nil {
			http.Error(w, "invalid agent id", http.StatusBadRequest)
			return
		}
		need := ProjectViewer
		if r.Method != http.MethodGet {
			need = ProjectEditor
		}
		if _, ok := s.requireAgentAccess(w, r, agentID, need); !ok {
			return
		}
		switch {
		case strings.HasSuffix(path, "/config"):
			s.handleUpdateConfig(w, r)
		case strings.HasSuffix(path, "/mcp-servers"):
			s.handleAgentMCPServers(w, r)
		case strings.HasSuffix(path, "/server-tools"):
			s.handleAgentServerTools(w, r, agentID)
		case strings.HasSuffix(path, "/pause"), strings.HasSuffix(path, "/resume"):
			s.handleAgentPause(w, r, agentID, strings.HasSuffix(path, "/resume"))
		case strings.HasSuffix(path, "/start"):
			s.handleStartInstance(w, r)
		case strings.HasSuffix(path, "/stop"):
			s.handleStopInstance(w, r)
		default:
			s.handleInstance(w, r)
		}
	}))
	// apps_list and apps_get name the agents each app is attached to, so they
	// read the app list and the agent list from one API.
	apiMux.HandleFunc("/apps", s.authMiddleware(s.handleListApps))
	// The provider and model routes agents_models reads, as main.go routes them.
	apiMux.HandleFunc("/settings/new-agent-provider", s.authMiddleware(s.handleNewAgentProviderSettings))
	apiMux.HandleFunc("/connections/runtime", s.authMiddleware(s.handleListRuntimeConnections))
	apiMux.HandleFunc("/connections/", s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			s.handleConnectionModels(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	root := http.NewServeMux()
	root.Handle("/api/", http.StripPrefix("/api", apiMux))
	ts := httptest.NewServer(root)
	parsed, _ := url.Parse(ts.URL)
	s.port = parsed.Port()
	return ts
}

func newGatewayAppAPITestServer(s *Server) *httptest.Server {
	if s.installedApps == nil {
		s.installedApps = NewInstalledAppsRegistry()
	}
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/apps", s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.handleListApps(w, r)
			return
		}
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
	}))
	// apps_list and apps_get also read the agents each app is attached to.
	apiMux.HandleFunc("/agents", s.authMiddleware(s.handleListInstances))
	apiMux.HandleFunc("/apps/marketplace", s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.handleMarketplace(w, r)
			return
		}
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
	}))
	apiMux.HandleFunc("/apps/install", s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			s.handleInstallApp(w, r)
			return
		}
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
	}))
	apiMux.HandleFunc("/apps/installs/", s.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/apps/installs/")
		switch {
		case strings.HasSuffix(path, "/upgrade") && r.Method == http.MethodPost:
			s.handleUpgradeApp(w, r)
		case !strings.Contains(path, "/") && r.Method == http.MethodDelete:
			s.handleUninstallApp(w, r)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	root := http.NewServeMux()
	root.Handle("/api/", http.StripPrefix("/api", apiMux))
	return httptest.NewServer(root)
}

func TestGatewayAgentCreateToolUsesAgentsAPI(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	ts := newGatewayAgentAPITestServer(s)
	defer ts.Close()

	client := gatewayAPIClient{
		baseURL:        ts.URL + "/api",
		userID:         1,
		instanceSecret: "test-secret",
	}
	result, err := handleGatewayAgentTool("agents_create", map[string]any{
		"name":      "CRM Helper",
		"directive": "Help the CRM team triage and update account work.",
		"mode":      "cautious",
		"start":     "false",
		"global":    true,
	}, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("agents_create returned error: %v", err)
	}
	row, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %T", result)
	}
	if row["name"] != "CRM Helper" {
		t.Fatalf("expected created agent name from API response, got %#v", row["name"])
	}
	if row["scope"] != "global" || row["project_id"] != "" {
		t.Fatalf("expected a global receipt, got scope=%#v project_id=%#v", row["scope"], row["project_id"])
	}
	for _, forbidden := range []string{"directive", "config", "port", "pid", "user_id"} {
		if _, leaked := row[forbidden]; leaked {
			t.Fatalf("created-agent receipt leaked %s: %#v", forbidden, row)
		}
	}
	idFloat, ok := row["id"].(float64)
	if !ok || idFloat <= 0 {
		t.Fatalf("expected numeric created agent id, got %#v", row["id"])
	}

	created, err := s.store.GetAgent(1, int64(idFloat))
	if err != nil {
		t.Fatalf("created agent not persisted by server handler: %v", err)
	}
	if created.Mode != "cautious" {
		t.Fatalf("expected mode cautious, got %q", created.Mode)
	}
	if created.Status != "stopped" {
		t.Fatalf("expected start=false to leave agent stopped, got %q", created.Status)
	}
	includeGateway, includeChannels := readSystemMCPFlags(t, created)
	if includeGateway {
		t.Fatalf("expected agents_create MCP default to omit apteva-server, config=%s", created.Config)
	}
	// Replacement default: the conversations app owns the conversation
	// surface, so agents_create no longer injects the legacy channels
	// MCPs unless the caller opts in.
	if includeChannels {
		t.Fatalf("expected agents_create MCP default to omit channels, config=%s", created.Config)
	}

	listResult, err := handleGatewayAgentTool("agents_list", map[string]any{}, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("agents_list returned error: %v", err)
	}
	listPage, ok := listResult.(map[string]any)
	if !ok {
		t.Fatalf("expected paginated list result, got %T", listResult)
	}
	rows, ok := listPage["agents"].([]any)
	if !ok {
		t.Fatalf("expected agents array, got %#v", listPage)
	}
	found := false
	for _, item := range rows {
		obj, ok := item.(map[string]any)
		if ok && obj["name"] == "CRM Helper" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("agents_list did not include created agent: %#v", listResult)
	}
}

func TestGatewayAgentCreateToolReturnsExistingAgentForIdempotencyKey(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`); err != nil {
		t.Fatal(err)
	}
	ts := newGatewayAgentAPITestServer(s)
	defer ts.Close()
	client := gatewayAPIClient{baseURL: ts.URL + "/api", userID: 1, instanceSecret: "test-secret"}
	args := map[string]any{
		"name": "Managed worker", "directive": "Do managed work.", "project_id": "proj-a",
		"idempotency_key": "goal-1:agent:managed-worker", "start": "false",
	}

	first, err := handleGatewayAgentTool("agents_create", args, "proj-a", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	second, err := handleGatewayAgentTool("agents_create", args, "proj-a", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	firstID := int64(first.(map[string]any)["id"].(float64))
	secondRow := second.(map[string]any)
	secondID := int64(secondRow["id"].(float64))
	if secondID != firstID || secondRow["created"] != false || secondRow["idempotent_replay"] != true {
		t.Fatalf("unexpected replay response: first=%#v second=%#v", first, second)
	}
	var count int
	if err := s.store.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE project_id='proj-a'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("project agent count=%d err=%v", count, err)
	}
}

func TestGatewayAppToolsUseAppsAPI(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	s.store.db.Exec(`INSERT OR IGNORE INTO users (id, email, password_hash) VALUES (1, 'a@b.c', 'x')`)
	s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`)
	s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role, added_by) VALUES ('proj-a', 1, 'owner', 1)`)
	s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-b', 1, 'Project B', '')`)
	s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role, added_by) VALUES ('proj-b', 1, 'owner', 1)`)
	ts := newGatewayAppAPITestServer(s)
	defer ts.Close()

	client := gatewayAPIClient{
		baseURL:        ts.URL + "/api",
		userID:         1,
		instanceSecret: "test-secret",
	}
	manifest := `schema: apteva-app/v1
name: tiny-bills
display_name: Tiny Bills
version: 0.1.0
description: Minimal app fixture for gateway tests.
scopes: [project, global]
requires:
  permissions: []
provides:
  mcp_tools:
    - name: bills_search
      description: Search bills.
`

	if _, err := handleGatewayAppTool("apps_install", map[string]any{
		"manifest_yaml": manifest,
	}, "", client, s.store); err == nil {
		t.Fatalf("expected apps_install without project/global to fail")
	}

	installed, err := handleGatewayAppTool("apps_install", map[string]any{
		"manifest_yaml": manifest,
		"project_id":    "proj-a",
	}, "", client, s.store)
	if err != nil {
		t.Fatalf("apps_install returned error: %v", err)
	}
	installObj, ok := installed.(map[string]any)
	if !ok {
		t.Fatalf("expected install object, got %T", installed)
	}
	installID := int64(installObj["install_id"].(float64))
	if installID <= 0 {
		t.Fatalf("expected install_id, got %#v", installObj["install_id"])
	}

	listed, err := handleGatewayAppTool("apps_list", map[string]any{}, "proj-a", client, s.store)
	if err != nil {
		t.Fatalf("apps_list returned error: %v", err)
	}
	listPage, ok := listed.(map[string]any)
	if !ok {
		t.Fatalf("expected paginated apps result, got %T", listed)
	}
	rows, ok := listPage["apps"].([]any)
	if !ok {
		t.Fatalf("expected apps array, got %#v", listPage)
	}
	found := false
	for _, row := range rows {
		obj, ok := row.(map[string]any)
		if ok && obj["name"] == "tiny-bills" && obj["project_id"] == "proj-a" {
			if obj["description"] != "Minimal app fixture for gateway tests." {
				t.Fatalf("compact app description missing: %#v", obj)
			}
			if _, heavy := obj["ui_components"]; heavy {
				t.Fatalf("apps_list leaked dashboard UI schemas: %#v", obj)
			}
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("apps_list did not include project install: %#v", listed)
	}
	detail, err := handleGatewayAppTool("apps_get", map[string]any{"install_id": installID}, "proj-a", client, s.store)
	if err != nil {
		t.Fatalf("apps_get returned error: %v", err)
	}
	detailRow := detail.(map[string]any)
	if detailRow["description"] != "Minimal app fixture for gateway tests." || detailRow["surfaces"] == nil {
		t.Fatalf("unexpected app detail: %#v", detailRow)
	}
	for _, forbidden := range []string{"ui_components", "ui_panels", "ui_surfaces", "imports"} {
		if _, heavy := detailRow[forbidden]; heavy {
			t.Fatalf("apps_get leaked dashboard field %s: %#v", forbidden, detailRow)
		}
	}

	if _, err := handleGatewayAppTool("apps_uninstall", map[string]any{
		"install_id": strconv.FormatInt(installID, 10),
		"project_id": "proj-b",
	}, "", client, s.store); err == nil {
		t.Fatal("expected cross-project apps_uninstall to fail")
	}
	var stillInstalled int
	if err := s.store.db.QueryRow(`SELECT COUNT(*) FROM app_installs WHERE id = ?`, installID).Scan(&stillInstalled); err != nil {
		t.Fatalf("verify rejected uninstall: %v", err)
	}
	if stillInstalled != 1 {
		t.Fatalf("cross-project uninstall deleted install %d", installID)
	}

	uninstalled, err := handleGatewayAppTool("apps_uninstall", map[string]any{
		"install_id": strconv.FormatInt(installID, 10),
		"project_id": "proj-a",
	}, "", client, s.store)
	if err != nil {
		t.Fatalf("apps_uninstall returned error: %v", err)
	}
	obj, ok := uninstalled.(map[string]any)
	if !ok {
		t.Fatalf("expected uninstall receipt object, got %#v", uninstalled)
	}
	for key, want := range map[string]any{
		"status":       "uninstalled",
		"app_name":     "tiny-bills",
		"display_name": "Tiny Bills",
		"project_id":   "proj-a",
		"version":      "0.1.0",
	} {
		if obj[key] != want {
			t.Fatalf("uninstall receipt %s = %#v, want %#v; receipt=%#v", key, obj[key], want, obj)
		}
	}
	if int64(obj["install_id"].(float64)) != installID || obj["app_id"].(float64) <= 0 {
		t.Fatalf("unexpected uninstall result: %#v", uninstalled)
	}
}

func TestGatewayAppsMarketplaceAndUpgrade(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	s.store.db.Exec(`INSERT OR IGNORE INTO users (id, email, password_hash) VALUES (1, 'a@b.c', 'x')`)
	s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`)
	s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role, added_by) VALUES ('proj-a', 1, 'owner', 1)`)
	ts := newGatewayAppAPITestServer(s)
	defer ts.Close()

	client := gatewayAPIClient{
		baseURL:        ts.URL + "/api",
		userID:         1,
		instanceSecret: "test-secret",
	}
	manifestJSON := `{"schema":"apteva-app/v1","name":"tiny-market","display_name":"Tiny Market","version":"0.2.0","description":"fixture","scopes":["project"],"requires":{"permissions":[]},"provides":{"mcp_tools":[{"name":"search","description":"Search"}]}}`
	res, err := s.store.db.Exec(`INSERT INTO apps (name, source, manifest_json) VALUES ('tiny-market', 'builtin', ?)`, manifestJSON)
	if err != nil {
		t.Fatalf("insert app: %v", err)
	}
	appID, _ := res.LastInsertId()
	res, err = s.store.db.Exec(`INSERT INTO app_installs (app_id, project_id, status, version, permissions_json, installed_by) VALUES (?, 'proj-a', 'running', '0.1.0', '[]', 1)`, appID)
	if err != nil {
		t.Fatalf("insert install: %v", err)
	}
	installID, _ := res.LastInsertId()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"schema":"apteva-app-registry/v1","apps":[{"name":"tiny-market","display_name":"Tiny Market","version":"0.2.0","description":"fixture","author":"Apteva","repo":"github.com/apteva/apps","manifest_url":"https://example.invalid/tiny.yaml","official":true}]}`))
	}))
	defer registry.Close()

	marketplace, err := handleGatewayAppTool("apps_marketplace", map[string]any{
		"project_id":   "proj-a",
		"registry_url": registry.URL,
	}, "", client, s.store)
	if err != nil {
		t.Fatalf("apps_marketplace returned error: %v", err)
	}
	marketplaceObj, ok := marketplace.(map[string]any)
	if !ok {
		t.Fatalf("expected marketplace object, got %#v", marketplace)
	}
	entries, ok := marketplaceObj["apps"].([]any)
	if !ok || len(entries) != 1 {
		t.Fatalf("expected marketplace entry array, got %#v", marketplace)
	}
	entry, _ := entries[0].(map[string]any)
	if entry["name"] != "tiny-market" || entry["installed"] != true {
		t.Fatalf("expected installed tiny-market entry, got %#v", entry)
	}
	if _, heavy := entry["surfaces"]; heavy {
		t.Fatalf("marketplace leaked full surface model: %#v", entry)
	}

	upgraded, err := handleGatewayAppTool("apps_upgrade", map[string]any{
		"install_id": strconv.FormatInt(installID, 10),
	}, "", client, s.store)
	if err != nil {
		t.Fatalf("apps_upgrade returned error: %v", err)
	}
	obj, ok := upgraded.(map[string]any)
	if !ok || obj["status"] != "upgraded" || obj["version"] != "0.2.0" {
		t.Fatalf("unexpected upgrade result: %#v", upgraded)
	}
}

func readSystemMCPFlags(t *testing.T, agent *Agent) (includeGateway bool, includeChannels bool) {
	t.Helper()
	var cfg map[string]any
	if agent.Config != "" {
		if err := json.Unmarshal([]byte(agent.Config), &cfg); err != nil {
			t.Fatalf("parse agent config: %v", err)
		}
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	includeGateway, okGateway := cfg["include_apteva_server"].(bool)
	includeChannels, okChannels := cfg["include_channels"].(bool)
	if !okGateway {
		includeGateway = false
	}
	if !okChannels {
		includeChannels = true
	}
	return includeGateway, includeChannels
}

func TestGatewayAgentUpdateAndStopToolsUseAgentsAPI(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	ts := newGatewayAgentAPITestServer(s)
	defer ts.Close()

	client := gatewayAPIClient{
		baseURL:        ts.URL + "/api",
		userID:         1,
		instanceSecret: "test-secret",
	}
	created, err := handleGatewayAgentTool("agents_create", map[string]any{
		"name":      "CRM Helper",
		"directive": "Help the CRM team triage and update account work.",
		"start":     "false",
		"global":    true,
	}, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("agents_create returned error: %v", err)
	}
	row, ok := created.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %T", created)
	}
	idFloat, ok := row["id"].(float64)
	if !ok || idFloat <= 0 {
		t.Fatalf("expected numeric created agent id, got %#v", row["id"])
	}
	id := int64(idFloat)

	if _, err := handleGatewayAgentTool("agents_update", map[string]any{
		"id":        id,
		"name":      "Renamed CRM Helper",
		"directive": "Updated directive from MCP.",
		"mode":      "learn",
	}, "", client, s.store, "/tmp/apteva-server"); err != nil {
		t.Fatalf("agents_update returned error: %v", err)
	}
	updated, err := s.store.GetAgent(1, id)
	if err != nil {
		t.Fatalf("updated agent not found: %v", err)
	}
	if updated.Name != "Renamed CRM Helper" {
		t.Fatalf("expected renamed agent, got %q", updated.Name)
	}
	if updated.Directive != "Updated directive from MCP." {
		t.Fatalf("expected directive update, got %q", updated.Directive)
	}
	if updated.Mode != "learn" {
		t.Fatalf("expected mode learn, got %q", updated.Mode)
	}

	if _, err := handleGatewayAgentTool("agents_stop", map[string]any{"id": id}, "", client, s.store, "/tmp/apteva-server"); err != nil {
		t.Fatalf("agents_stop returned error: %v", err)
	}
	stopped, err := s.store.GetAgent(1, id)
	if err != nil {
		t.Fatalf("stopped agent not found: %v", err)
	}
	if stopped.Status != "stopped" || stopped.Port != 0 || stopped.Pid != 0 {
		t.Fatalf("expected stopped agent status/port/pid reset, got status=%q port=%d pid=%d", stopped.Status, stopped.Port, stopped.Pid)
	}

	if _, err := handleGatewayAgentTool("agents_delete", map[string]any{"id": id}, "", client, s.store, "/tmp/apteva-server"); err != nil {
		t.Fatalf("agents_delete returned error: %v", err)
	}
	if _, err := s.store.GetAgent(1, id); err != sql.ErrNoRows {
		t.Fatalf("expected deleted agent to be gone, got err=%v", err)
	}
}

func TestGatewayAgentSendEventUsesAgentEventAPIAndEnforcesProjectScope(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role, added_by) VALUES ('proj-a', 1, 'owner', 1)`); err != nil {
		t.Fatal(err)
	}
	agent, err := s.store.CreateAgent(1, "Project worker", "Do project work.", "cautious", `{"mcp_servers":[{"name":"tables"},{"name":"tables"}]}`, "proj-a")
	if err != nil {
		t.Fatal(err)
	}

	type requestRecord struct {
		Method string
		Path   string
		Body   map[string]any
	}
	requests := make(chan requestRecord, 2)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		requests <- requestRecord{Method: r.Method, Path: r.URL.Path, Body: body}
		writeJSON(w, map[string]any{"status": "injected", "thread_id": "builder-goal-1"})
	}))
	defer ts.Close()
	client := gatewayAPIClient{baseURL: ts.URL + "/api", userID: 1, instanceSecret: "test-secret"}

	result, err := handleGatewayAgentTool("agents_send_event", map[string]any{
		"id":         agent.ID,
		"message":    "Materialize the synthetic records.",
		"project_id": "proj-a",
		"thread_id":  "builder-goal-1",
	}, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("agents_send_event returned error: %v", err)
	}
	receipt, ok := result.(map[string]any)
	if !ok || receipt["accepted"] != true || receipt["agent_id"] != agent.ID || receipt["project_id"] != "proj-a" {
		t.Fatalf("unexpected delivery receipt: %#v", result)
	}
	request := <-requests
	if request.Method != http.MethodPost || request.Path != "/api/agents/"+strconv.FormatInt(agent.ID, 10)+"/event" {
		t.Fatalf("unexpected API request: %+v", request)
	}
	if request.Body["message"] != "Materialize the synthetic records." || request.Body["thread_id"] != "builder-goal-1" {
		t.Fatalf("unexpected event body: %#v", request.Body)
	}

	_, err = handleGatewayAgentTool("agents_send_event", map[string]any{
		"id": agent.ID, "message": "wrong project", "project_id": "proj-b",
	}, "", client, s.store, "/tmp/apteva-server")
	if err == nil || !strings.Contains(err.Error(), "does not belong to project") {
		t.Fatalf("expected project mismatch rejection, got %v", err)
	}
	select {
	case unexpected := <-requests:
		t.Fatalf("scope-rejected event reached server API: %+v", unexpected)
	default:
	}
}

func TestGatewayAgentSendEventRequiresEditorForProjectAgent(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO users (id, email, password_hash, role) VALUES (2, 'viewer@example.com', 'x', 'user')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role, added_by) VALUES ('proj-a', 2, 'viewer', 1)`); err != nil {
		t.Fatal(err)
	}
	agent, err := s.store.CreateAgent(1, "Project worker", "Do project work.", "cautious", `{}`, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	client := gatewayAPIClient{baseURL: "http://unused.invalid/api", userID: 2, instanceSecret: "test-secret"}

	_, err = handleGatewayAgentTool("agents_send_event", map[string]any{
		"id": agent.ID, "message": "mutate project", "project_id": "proj-a",
	}, "", client, s.store, "/tmp/apteva-server")
	if err == nil || !strings.Contains(err.Error(), "editor access") {
		t.Fatalf("expected viewer rejection, got %v", err)
	}
}

func TestGatewayAgentSendEventTrackedDeliverySupportsMain(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`); err != nil {
		t.Fatal(err)
	}
	agent, err := s.store.CreateAgent(1, "Project worker", "Do project work.", "cautious", `{"mcp_servers":[{"name":"tables"},{"name":"tables"}]}`, "proj-a")
	if err != nil {
		t.Fatal(err)
	}

	var requests int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid event body", http.StatusBadRequest)
			return
		}
		coreEventID := "mcp:1:goal-1:count"
		if r.Method != http.MethodPost || r.URL.Path != "/api/agents/"+strconv.FormatInt(agent.ID, 10)+"/event" ||
			body["event_id"] != coreEventID || body["message"] != "Count rows." || body["thread_id"] != "main" || body["track_lifecycle"] != true {
			http.Error(w, "invalid event body", http.StatusBadRequest)
			return
		}
		if requests == 1 {
			writeJSON(w, map[string]any{"events": map[string]any{
				"accepted": []string{coreEventID}, "duplicates": []string{},
				"executions": map[string]string{coreEventID: "exe_goal_1"},
			}})
			return
		}
		writeJSON(w, map[string]any{"events": map[string]any{
			"accepted": []string{}, "duplicates": []string{coreEventID},
			"executions": map[string]string{coreEventID: "exe_goal_1"},
		}})
	}))
	defer ts.Close()
	client := gatewayAPIClient{baseURL: ts.URL + "/api", userID: 1, instanceSecret: "test-secret"}
	args := map[string]any{
		"id": agent.ID, "message": "Count rows.", "project_id": "proj-a",
		"event_id": "goal-1:count",
	}

	first, err := handleGatewayAgentTool("agents_send_event", args, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("first idempotent delivery: %v", err)
	}
	firstReceipt := first.(map[string]any)
	if firstReceipt["accepted"] != true || firstReceipt["duplicate"] != false || firstReceipt["execution_id"] != "exe_goal_1" || firstReceipt["thread_id"] != "main" {
		t.Fatalf("unexpected first receipt: %#v", firstReceipt)
	}
	second, err := handleGatewayAgentTool("agents_send_event", args, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("duplicate idempotent delivery: %v", err)
	}
	secondReceipt := second.(map[string]any)
	if secondReceipt["accepted"] != false || secondReceipt["duplicate"] != true || secondReceipt["execution_id"] != "exe_goal_1" {
		t.Fatalf("unexpected duplicate receipt: %#v", secondReceipt)
	}
	if requests != 2 {
		t.Fatalf("tracked event requests = %d, want 2", requests)
	}
}

func TestGatewayAgentUpdateCanUpdateMCPServers(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	s.store.db.Exec(`INSERT OR IGNORE INTO projects (id, user_id, name, description) VALUES ('proj-a', 1, 'Project A', '')`)
	s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role, added_by) VALUES ('proj-a', 1, 'owner', 1)`)
	ts := newGatewayAgentAPITestServer(s)
	defer ts.Close()

	client := gatewayAPIClient{
		baseURL:        ts.URL + "/api",
		userID:         1,
		instanceSecret: "test-secret",
	}
	created, err := handleGatewayAgentTool("agents_create", map[string]any{
		"name":       "MCP Worker",
		"directive":  "Use selected tools.",
		"start":      "false",
		"project_id": "proj-a",
	}, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("agents_create returned error: %v", err)
	}
	row, ok := created.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %T", created)
	}
	agentID := int64(row["id"].(float64))

	conn, err := s.store.CreateConnection(1, "github", "GitHub", "github-tools", "api_key", "enc", "proj-a")
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	mcpID, err := s.store.CreateMCPServerFromConnection(1, conn, 3)
	if err != nil {
		t.Fatalf("CreateMCPServerFromConnection: %v", err)
	}

	result, err := handleGatewayAgentTool("agents_update", map[string]any{
		"id":             agentID,
		"mcp_server_ids": strconv.FormatInt(mcpID, 10),
		"mcp_action":     "set",
	}, "", client, s.store, "/tmp/apteva-server")
	if err != nil {
		t.Fatalf("agents_update returned error: %v", err)
	}
	resultObj, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %T", result)
	}
	if resultObj["mcp_servers"] == nil {
		t.Fatalf("expected agents_update result to include mcp_servers update, got %#v", resultObj)
	}

	var cfg struct {
		MCPServers []map[string]any `json:"mcp_servers"`
	}
	if err := client.do(http.MethodGet, "/agents/"+strconv.FormatInt(agentID, 10)+"/config", nil, &cfg); err != nil {
		t.Fatalf("GET config: %v", err)
	}
	found := false
	for _, entry := range cfg.MCPServers {
		if entry["name"] == "github-tools" {
			found = true
			if entry["transport"] != "http" {
				t.Fatalf("expected http transport, got %#v", entry)
			}
			if url, _ := entry["url"].(string); !strings.Contains(url, "/mcp/"+strconv.FormatInt(mcpID, 10)) {
				t.Fatalf("expected per-row mcp URL, got %#v", entry)
			}
		}
	}
	if !found {
		t.Fatalf("agent config missing attached MCP row: %#v", cfg.MCPServers)
	}
}

func TestGatewayListMCPServersClassifiesAndFiltersKinds(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)

	operatorConn, err := s.store.CreateConnection(1, "github", "GitHub", "github", "api_key", "enc", "proj-a")
	if err != nil {
		t.Fatalf("CreateConnection operator: %v", err)
	}
	operatorMCPID, err := s.store.CreateMCPServerFromConnection(1, operatorConn, 3)
	if err != nil {
		t.Fatalf("CreateMCPServerFromConnection operator: %v", err)
	}
	globalOperatorConn, err := s.store.CreateConnection(1, "github", "GitHub", "github", "api_key", "enc", "")
	if err != nil {
		t.Fatalf("CreateConnection global operator: %v", err)
	}
	globalOperatorMCPID, err := s.store.CreateMCPServerFromConnection(1, globalOperatorConn, 3)
	if err != nil {
		t.Fatalf("CreateMCPServerFromConnection global operator: %v", err)
	}

	appConn, err := s.store.CreateConnection(1, "linear", "Linear", "linear-app-owned", "api_key", "enc", "proj-a")
	if err != nil {
		t.Fatalf("CreateConnection app-owned: %v", err)
	}
	if _, err := s.store.db.Exec(`UPDATE connections SET created_via='app_install', owner_app_install_id=77 WHERE id=?`, appConn.ID); err != nil {
		t.Fatalf("mark app-owned connection: %v", err)
	}
	appOwnedMCPID, err := s.store.CreateMCPServerFromConnection(1, appConn, 5)
	if err != nil {
		t.Fatalf("CreateMCPServerFromConnection app-owned: %v", err)
	}

	directApp, err := s.store.CreateMCPServerExt(MCPServerInput{
		UserID: 1, Name: "media-studio", Description: "Media Studio app bridge",
		Source: "app", Transport: "http", URL: "http://127.0.0.1:9901/mcp", ProjectID: "proj-a", ToolCount: 4,
	})
	if err != nil {
		t.Fatalf("CreateMCPServerExt app: %v", err)
	}
	remote, err := s.store.CreateMCPServerExt(MCPServerInput{
		UserID: 1, Name: "hosted-gmail", Description: "Hosted Gmail MCP",
		Source: "remote", Transport: "http", URL: "https://mcp.example.test/gmail", ProjectID: "proj-a", ToolCount: 9,
	})
	if err != nil {
		t.Fatalf("CreateMCPServerExt remote: %v", err)
	}
	custom, err := s.store.CreateMCPServer(1, "manual-server", "manual-mcp", `["--stdio"]`, "", "Manual server", "proj-a")
	if err != nil {
		t.Fatalf("CreateMCPServer custom: %v", err)
	}

	all, err := listGatewayMCPServers(s.store, 1, "proj-a", map[string]any{}, "5280", s.instanceSecret)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 6 {
		t.Fatalf("expected 5 MCP servers plus built-in capability, got %d: %#v", len(all), all)
	}
	byID := map[int64]gatewayMCPServer{}
	builtinCount := 0
	for _, row := range all {
		byID[row.ID] = row
		if row.Source == platformMCPSource {
			builtinCount++
			if row.Name != platformMCPName || row.Transport != "http" || row.Status != "running" {
				t.Fatalf("invalid built-in inventory: %#v", row)
			}
		}
	}
	if builtinCount != 1 {
		t.Fatalf("built-in rows=%d, want 1", builtinCount)
	}
	if _, ok := byID[globalOperatorMCPID]; ok {
		t.Fatalf("project-scoped MCP should shadow global MCP with same name, got global row %#v", byID[globalOperatorMCPID])
	}
	if got := byID[operatorMCPID].Kind; got != "integration" {
		t.Fatalf("operator local MCP kind = %q, want integration", got)
	}
	if got := byID[appOwnedMCPID].Kind; got != "app" {
		t.Fatalf("app-owned local MCP kind = %q, want app", got)
	}
	if got := byID[directApp.ID].Kind; got != "app" {
		t.Fatalf("direct app MCP kind = %q, want app", got)
	}
	if got := byID[remote.ID].Kind; got != "remote" {
		t.Fatalf("remote MCP kind = %q, want remote", got)
	}
	if got := byID[custom.ID].Kind; got != "custom" {
		t.Fatalf("custom MCP kind = %q, want custom", got)
	}
	if byID[custom.ID].MCPURL != "" || byID[custom.ID].ProxyConfig != nil {
		t.Fatalf("custom MCP runtime capability leaked: %#v", byID[custom.ID])
	}
	if byID[appOwnedMCPID].CreatedVia != "app_install" || byID[appOwnedMCPID].OwnerAppInstallID != 77 {
		t.Fatalf("expected app-owned metadata, got created_via=%q owner=%d", byID[appOwnedMCPID].CreatedVia, byID[appOwnedMCPID].OwnerAppInstallID)
	}
	if byID[operatorMCPID].MCPURL != "" || byID[directApp.ID].MCPURL != "" {
		t.Fatalf("MCP capability URL leaked in summaries: operator=%q app=%q", byID[operatorMCPID].MCPURL, byID[directApp.ID].MCPURL)
	}
	raw, _ := json.Marshal(all)
	for _, forbidden := range []string{"mcp_token", "127.0.0.1", "manual-mcp", "--stdio", "mcp_url", "proxy_config"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("MCP inventory leaked %q: %s", forbidden, raw)
		}
	}

	appOnly, err := listGatewayMCPServers(s.store, 1, "proj-a", map[string]any{"kind": "app"}, "5280", s.instanceSecret)
	if err != nil {
		t.Fatalf("list app only: %v", err)
	}
	if len(appOnly) != 2 {
		t.Fatalf("expected 2 app MCP servers, got %d: %#v", len(appOnly), appOnly)
	}
	for _, row := range appOnly {
		if row.Kind != "app" {
			t.Fatalf("kind=app returned non-app row: %#v", row)
		}
	}

	integrationOnly, err := listGatewayMCPServers(s.store, 1, "proj-a", map[string]any{"kind": "integration"}, "5280", s.instanceSecret)
	if err != nil {
		t.Fatalf("list integration only: %v", err)
	}
	if len(integrationOnly) != 1 || integrationOnly[0].ID != operatorMCPID {
		t.Fatalf("expected only operator integration MCP, got %#v", integrationOnly)
	}

	noApps, err := listGatewayMCPServers(s.store, 1, "proj-a", map[string]any{"include_app_owned": "false"}, "5280", s.instanceSecret)
	if err != nil {
		t.Fatalf("list without app-owned: %v", err)
	}
	for _, row := range noApps {
		if row.Kind == "app" {
			t.Fatalf("include_app_owned=false returned app row: %#v", row)
		}
	}

	if _, err := listGatewayMCPServers(s.store, 1, "proj-a", map[string]any{"kind": "bogus"}, "5280", s.instanceSecret); err == nil {
		t.Fatalf("expected invalid kind to return an error")
	}
}

func TestGatewayAppDiscoveryExplainsAttachmentAndPreservesDescription(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	install := seedAppWithTools(t, s, "processes", "", []string{"processes_get"})
	ts := newGatewayAppAPITestServer(s)
	defer ts.Close()
	client := gatewayAPIClient{baseURL: ts.URL + "/api", userID: 1, instanceSecret: s.instanceSecret}
	list, err := handleGatewayAppTool("apps_list", map[string]any{}, "", client, s.store)
	if err != nil {
		t.Fatal(err)
	}
	page := list.(map[string]any)
	if !strings.Contains(page["agent_usage"].(string), "bound_app_install_ids") {
		t.Fatalf("list missing attachment guidance: %#v", list)
	}
	detail, err := handleGatewayAppTool("apps_get", map[string]any{"install_id": install}, "", client, s.store)
	if err != nil {
		t.Fatal(err)
	}
	row := detail.(map[string]any)
	if row["description"] != "Test app for processes" || !strings.Contains(row["agent_usage"].(string), "coordination") {
		t.Fatalf("app discovery lost description or guidance: %#v", row)
	}
}
