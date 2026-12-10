package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlatformMCPUsesTrustedConversationProject(t *testing.T) {
	s := newTestServer(t)
	s.instanceSecret = "platform-mcp-fixture-secret"
	user, err := s.store.CreateUser("platform-mcp@test.local", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetPlatformRole(user.ID, PlatformAdmin); err != nil {
		t.Fatal(err)
	}
	helper, err := s.store.GetOrCreatePlatformHelper(user.ID, platformHelperSystemPrompt)
	if err != nil {
		t.Fatal(err)
	}
	const projectID = "project-trusted"
	const threadID = "chat-conv-trusted"
	if _, err := s.store.BindAgentThreadScope(helper.ID, threadID, projectID, 91); err != nil {
		t.Fatal(err)
	}

	var gotProject string
	var gotRequest map[string]any
	s.platformGatewayExec = func(_ context.Context, userID int64, project string, request []byte) ([]byte, error) {
		if userID != user.ID {
			t.Fatalf("user_id=%d, want %d", userID, user.ID)
		}
		gotProject = project
		if err := json.Unmarshal(request, &gotRequest); err != nil {
			t.Fatal(err)
		}
		return []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`), nil
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agents_create","arguments":{"name":"Worker","project_id":"project-forged","global":true,"_apteva_caller_thread":"` + threadID + `"}}}`
	req := httptest.NewRequest("POST", addQueryParam(platformMCPPath, "mcp_token", platformMCPToken(s.instanceSecret, helper)), strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Set("X-Apteva-Caller-Agent", itoa64(helper.ID))
	rec := httptest.NewRecorder()
	s.handlePlatformMCP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotProject != projectID {
		t.Fatalf("project=%q, want %q", gotProject, projectID)
	}
	params := gotRequest["params"].(map[string]any)
	args := params["arguments"].(map[string]any)
	if args["project_id"] != projectID {
		t.Fatalf("forwarded project_id=%v, want %q", args["project_id"], projectID)
	}
	// A project conversation cannot create an agent outside its project.
	if args["global"] != false {
		t.Fatalf("forwarded global=%v, want false", args["global"])
	}
	if _, leaked := args["_apteva_caller_thread"]; leaked {
		t.Fatal("hidden caller thread leaked to the gateway")
	}
}

func TestPlatformMCPRejectsCrossProjectAgentTarget(t *testing.T) {
	s := newTestServer(t)
	s.instanceSecret = "platform-mcp-fixture-secret"
	user, err := s.store.CreateUser("platform-mcp-cross@test.local", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetPlatformRole(user.ID, PlatformAdmin); err != nil {
		t.Fatal(err)
	}
	helper, err := s.store.GetOrCreatePlatformHelper(user.ID, platformHelperSystemPrompt)
	if err != nil {
		t.Fatal(err)
	}
	target, err := s.store.CreateAgent(user.ID, "Other project", "test", "autonomous", "{}", "project-b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.BindAgentThreadScope(helper.ID, "chat-project-a", "project-a", 91); err != nil {
		t.Fatal(err)
	}
	called := false
	s.platformGatewayExec = func(context.Context, int64, string, []byte) ([]byte, error) {
		called = true
		return nil, nil
	}
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"agents_update","arguments":{"id":"` + itoa64(target.ID) + `","name":"Wrong","_apteva_caller_thread":"chat-project-a"}}}`
	req := httptest.NewRequest("POST", addQueryParam(platformMCPPath, "mcp_token", platformMCPToken(s.instanceSecret, helper)), strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:43211"
	req.Header.Set("X-Apteva-Caller-Agent", itoa64(helper.ID))
	rec := httptest.NewRecorder()
	s.handlePlatformMCP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "not in the trusted project") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("gateway executed a rejected cross-project mutation")
	}
}

func TestManagementGatewayConfigUsesSharedHTTPTransport(t *testing.T) {
	helper := managementGatewayConfig(&Agent{ID: 1, UserID: 7, Kind: "platform_helper"}, "/server", "5280")
	if helper["transport"] != "http" || helper["no_spawn"] == true || !strings.Contains(helper["url"].(string), "/api/apps/apteva-server/mcp") {
		t.Fatalf("helper gateway=%#v", helper)
	}
	ordinary := managementGatewayConfig(&Agent{ID: 2, UserID: 7, Kind: "user"}, "/server", "5280")
	if ordinary["transport"] != "http" || ordinary["command"] != nil || ordinary["url"] != helper["url"] {
		t.Fatalf("ordinary gateway=%#v", ordinary)
	}
	// The Helper keeps its two app tools loaded; every other server tool, and
	// every tool for other agents, stays deferred.
	helperLoading := helper["tool_loading"].(map[string]any)
	pinned, _ := helperLoading["tools"].(map[string]any)
	if helperLoading["default"] != "deferred" || len(pinned) != 2 || pinned["app_tool_search"] != "always" || pinned["app_tool_call"] != "always" {
		t.Fatalf("helper tool_loading=%#v", helperLoading)
	}
	for _, definition := range helperAppToolDefinitions() {
		name, _ := definition.(map[string]any)["name"].(string)
		if pinned[name] != "always" {
			t.Fatalf("Helper app tool %q is not kept loaded", name)
		}
	}
	// With no agent (registry listings) nothing is kept loaded.
	if loading := managementGatewayConfig(nil, "/server", "5280")["tool_loading"].(map[string]any); loading["default"] != "deferred" || loading["tools"] != nil {
		t.Fatalf("agentless tool_loading=%#v", loading)
	}
}

func TestManagementGatewayKeepsListToolsLoadedForAgents(t *testing.T) {
	loaded := func(agent *Agent) map[string]any {
		loading := managementGatewayConfig(agent, "/server", "5280")["tool_loading"].(map[string]any)
		if loading["default"] != "deferred" {
			t.Fatalf("default=%v, want deferred", loading["default"])
		}
		tools, _ := loading["tools"].(map[string]any)
		return tools
	}
	// An ordinary agent keeps exactly the two read-only lists loaded.
	all := loaded(&Agent{ID: 2, UserID: 7, Kind: "user", Config: `{"include_apteva_server":true}`})
	if len(all) != 2 || all["apps_list"] != "always" || all["agents_list"] != "always" {
		t.Fatalf("unrestricted agent tools=%#v", all)
	}
	// A limit is respected: only a tool the agent may call is loaded.
	one := loaded(&Agent{ID: 3, UserID: 7, Kind: "user", Config: `{"include_apteva_server":true,"platform_mcp_tools":["agents_list","agents_get"]}`})
	if len(one) != 1 || one["agents_list"] != "always" {
		t.Fatalf("agent limited to agent tools: tools=%#v", one)
	}
	none := loaded(&Agent{ID: 4, UserID: 7, Kind: "user", Config: `{"include_apteva_server":true,"platform_mcp_tools":["pages_list"]}`})
	if none != nil {
		t.Fatalf("agent limited to other tools: tools=%#v", none)
	}
	// Both names are real tools an agent can be given.
	for _, name := range managementGatewayLoadedTools {
		if !projectConversationGatewayTools[name] {
			t.Fatalf("%q is not an Apteva Server tool", name)
		}
	}
}

func TestPlatformMCPAppDetailsAreAvailableAndProjectScoped(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	for _, project := range []string{"details-project", "details-other"} {
		if _, err := s.store.db.Exec(`INSERT INTO projects(id,user_id,name,description) VALUES(?,1,?,'')`, project, project); err != nil {
			t.Fatal(err)
		}
	}
	own := seedAppWithTools(t, s, "own-app", "details-project", []string{"own_get"})
	global := seedAppWithTools(t, s, "global-app", "", []string{"global_get"})
	other := seedAppWithTools(t, s, "other-app", "details-other", []string{"other_get"})
	if !projectConversationGatewayTools["apps_get"] {
		t.Fatal("apps_get absent from project tools")
	}
	for _, tc := range []struct {
		id      int64
		allowed bool
	}{{own, true}, {global, true}, {other, false}, {999999, false}} {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "apps_get", "arguments": map[string]any{"install_id": tc.id, "project_id": "details-other"}}})
		scoped, err := s.scopeProjectGatewayRequest(body, "details-project")
		if (err == nil) != tc.allowed {
			t.Fatalf("installation %d allowed=%v error=%v", tc.id, tc.allowed, err)
		}
		if tc.allowed {
			var rpc map[string]any
			_ = json.Unmarshal(scoped, &rpc)
			args := rpc["params"].(map[string]any)["arguments"].(map[string]any)
			if args["project_id"] != "details-project" {
				t.Fatalf("forged project scope survived: %#v", args)
			}
		}
	}
}
