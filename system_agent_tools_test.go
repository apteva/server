package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func managedToolCall(t *testing.T, s *Server, a *Agent, name string, args map[string]any, wantErr string) map[string]any {
	t.Helper()
	method := "tools/call"
	if name == "" {
		method = "tools/list"
	}
	body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 9, "method": method, "params": map[string]any{"name": name, "arguments": args}})
	r := httptest.NewRequest("POST", addQueryParam(platformMCPPath, "mcp_token", platformMCPToken(s.instanceSecret, a)), strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Apteva-Caller-Agent", itoa64(a.ID))
	w := httptest.NewRecorder()
	s.handlePlatformMCP(w, r)
	raw := w.Body.String()
	if w.Code != 200 {
		t.Fatal(w.Code, raw)
	}
	if wantErr != "" {
		if !strings.Contains(raw, "isError") || !strings.Contains(raw, wantErr) {
			t.Fatal(wantErr, raw)
		}
		return nil
	}
	if method == "tools/list" {
		if !strings.Contains(raw, "agents_create") || !strings.Contains(raw, "agents_update") || strings.Contains(raw, "agents_delete") {
			t.Fatal(raw)
		}
		return nil
	}
	var reply struct{ Result json.RawMessage }
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	value, e := unwrapMCPToolResult(reply.Result)
	result, ok := value.(map[string]any)
	if e != nil || !ok || result["proposal_id"] == nil || result["id"] != nil {
		t.Fatal(e, raw)
	}
	return result
}
func managedToolFixture(t *testing.T, policy *spec.Evolution) (*Server, string, spec.Client, *Agent) {
	t.Helper()
	s, pid, c, _ := simFixture(t)
	s.instanceSecret = "test"
	st, _ := s.store.routingState(pid)
	a := st.Doc.Agents["manager"]
	a.Creation = nil
	st.Doc.Agents["manager"] = a
	st.Doc.Evolution = policy
	applyOffice(t, c, pid, systemJSON(st.Doc))
	id := st.Rows["manager"].ID
	if _, e := s.store.db.Exec(`UPDATE agents SET config=json_set(config,'$.include_apteva_server',json('true')) WHERE id=?`, id); e != nil {
		t.Fatal(e)
	}
	actor, e := s.store.GetAgentByID(id)
	if e != nil {
		t.Fatal(e)
	}
	s.platformGatewayExec = func(_ context.Context, _ int64, _ string, b []byte) ([]byte, error) {
		if !strings.Contains(string(b), "tools/list") {
			t.Fatalf("unexpected immediate execution: %s", b)
		}
		return []byte(`{"jsonrpc":"2.0","id":9,"result":{"tools":[{"name":"agents_create"},{"name":"agents_update"},{"name":"agents_delete"}]}}`), nil
	}
	return s, pid, c, actor
}

func TestManagedAgentCreationApprovalAndReplay(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, &spec.Evolution{Mode: "approval", AllowedChanges: []string{"create_agent", "instructions", "metadata", "proactivity"}})
	useTeamCore(t, s, pid) // A provider added after the draft would change its plan.
	managedToolCall(t, s, m, "", nil, "")
	before, _ := c.Export(t.Context(), pid)
	args := map[string]any{"name": "Reviewer", "directive": "Review costs.", "idempotency_key": "one", "project_id": "forged", "global": true, "start": false}
	first := managedToolCall(t, s, m, "agents_create", args, "")
	again := managedToolCall(t, s, m, "agents_create", args, "")
	if first["status"] != "draft" || first["project_id"] != pid || first["proposal_id"] != again["proposal_id"] || again["idempotent_replay"] != true {
		t.Fatal(first, again)
	}
	list, _ := c.Proposals(t.Context(), pid)
	if len(list) != 1 {
		t.Fatal(len(list))
	}
	q, e := c.Proposal(t.Context(), pid, list[0].ID)
	if e != nil || q.ActorID != m.ID || q.ParentID != m.ID || q.Child != "reviewer" || !q.Candidate.CanInitiate("manager", "delegate", "reviewer") {
		t.Fatal(e, q)
	}
	live, _ := c.Export(t.Context(), pid)
	if live.Revision != before.Revision || len(live.Definition.Agents) != 2 {
		t.Fatal("draft became live")
	}
	if _, err := c.ApplyProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version}); err == nil {
		t.Fatal("applied without verification")
	}
	q = testDraft(t, s, c, pid, q)
	if _, err := c.ApplyProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version}); err != nil {
		t.Fatal(err)
	}
	live, _ = c.Export(t.Context(), pid)
	if live.Definition.Agents["reviewer"].Instructions != "Review costs." || live.Revision != before.Revision+1 {
		t.Fatal(live)
	}
	if got := managedToolCall(t, s, m, "agents_create", args, ""); got["status"] != "deployed" || got["proposal_id"] != first["proposal_id"] {
		t.Fatal(got)
	}
	update := managedToolCall(t, s, m, "agents_update", map[string]any{"id": m.ID, "name": "Lead", "directive": "Manage reviews.", "proactivity": 13}, "")
	q, e = c.Proposal(t.Context(), pid, update["proposal_id"].(string))
	if e != nil || q.Candidate.Agents["manager"].Name != "Lead" || *q.Candidate.Agents["manager"].Proactivity != 13 {
		t.Fatal(e, q)
	}
	if row, _ := s.store.GetAgentByID(m.ID); row.Name != "Manager" {
		t.Fatal("name changed before approval")
	}
	q = testDraft(t, s, c, pid, q)
	if _, err := c.ApplyProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version}); err != nil {
		t.Fatal(err)
	}
	if row, _ := s.store.GetAgentByID(m.ID); row.Name != "Lead" || row.Directive != "Manage reviews." {
		t.Fatal("edit missing")
	}
}

func TestManagedAgentPolicyNoPartialWrite(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, &spec.Evolution{Mode: "manual"})
	managedToolCall(t, s, m, "agents_create", map[string]any{"name": "A", "directive": "Work."}, "operator")
	managedToolCall(t, s, m, "agents_update", map[string]any{"id": m.ID, "name": "New"}, "operator")
	st, _ := s.store.routingState(pid)
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"create_agent"}}
	a := st.Doc.Agents["manager"]
	a.Creation = &spec.Creation{MaxChildren: 1, Templates: []string{"assistant"}}
	st.Doc.Agents["manager"] = a
	applyOffice(t, c, pid, systemJSON(st.Doc))
	managedToolCall(t, s, m, "agents_update", map[string]any{"id": m.ID, "name": "New", "config": map[string]any{"x": "secret"}}, "config")
	managedToolCall(t, s, m, "agents_update", map[string]any{"id": m.ID, "directive": "Changed"}, "allowed_changes")
	managedToolCall(t, s, m, "agents_create", map[string]any{"name": "A", "directive": "Work."}, "permission")
	managedToolCall(t, s, m, "agents_create", map[string]any{"name": "A", "template_id": "assistant", "start": true}, "start")
	if row, _ := s.store.GetAgentByID(m.ID); row.Name != "Manager" {
		t.Fatal(row.Name)
	}
	if list, _ := c.Proposals(t.Context(), pid); len(list) != 0 {
		t.Fatal("invalid draft persisted")
	}
	managedToolCall(t, s, m, "agents_create", map[string]any{"name": "A", "template_id": "assistant"}, "")
	if _, e := s.store.db.Exec(`UPDATE agents SET config=json_set(config,'$.platform_mcp_tools',json('["agents_list"]')) WHERE id=?`, m.ID); e != nil {
		t.Fatal(e)
	}
	managedToolCall(t, s, m, "agents_create", map[string]any{"name": "B", "template_id": "assistant"}, "not granted")
}
func TestManagedAgentHelperAndAutomatic(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, &spec.Evolution{Mode: "approval"})
	helper, e := s.store.GetOrCreatePlatformHelper(1, platformHelperSystemPrompt)
	if e != nil {
		t.Fatal(e)
	}
	proposal := managedToolCall(t, s, helper, "agents_create", map[string]any{"name": "Editor", "directive": "Edit.", "project_id": pid}, "")
	q, e := c.Proposal(t.Context(), pid, proposal["proposal_id"].(string))
	if e != nil || q.ActorID != helper.ID || q.ParentID != 0 || q.Candidate.Agents["editor"].Instructions != "Edit." {
		t.Fatal(e, q)
	}
	managedToolCall(t, s, helper, "agents_update", map[string]any{"id": m.ID, "directive": "Changed"}, "")
	st, _ := s.store.routingState(pid)
	st.Doc.Evolution = &spec.Evolution{Mode: "automatic", AllowedChanges: []string{"metadata"}}
	applyOffice(t, c, pid, systemJSON(st.Doc))
	result := managedToolCall(t, s, m, "agents_update", map[string]any{"id": m.ID, "name": "Lead"}, "")
	q = awaitProposal(t, s, c, pid, result["proposal_id"].(string))
	if !q.Automatic || q.Status != "deployed" {
		t.Fatal(q.Status, q.Error)
	}
}

func TestManagedAgentAttachmentsAreCandidateOnly(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, &spec.Evolution{Mode: "approval"})
	useTeamCore(t, s, pid) // A provider added after the draft would change its plan.
	helper, err := s.store.GetOrCreatePlatformHelper(1, platformHelperSystemPrompt)
	if err != nil {
		t.Fatal(err)
	}
	install := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	if err := s.registerAppMCP(install); err != nil {
		t.Fatal(err)
	}
	conn := seedProjectConnection(t, s, pid, "calendar")
	if _, e := s.connectionMCPServer(1, conn.ID, pid, true); e != nil {
		t.Fatal(e)
	}
	before, _ := c.Export(t.Context(), pid)
	ids := []int64{install}
	managedToolCall(t, s, m, "agents_create", map[string]any{"name": "Files", "directive": "Review costs.", "bound_app_install_ids": ids}, "not permitted")
	result := managedToolCall(t, s, helper, "agents_update", map[string]any{"id": m.ID, "bound_app_install_ids": ids, "bound_connection_ids": []int64{conn.ID}}, "")
	q, err := c.Proposal(t.Context(), pid, result["proposal_id"].(string))
	if err != nil || q.Automatic || len(q.Candidate.Agents["manager"].Capabilities) != 2 {
		t.Fatal(q, err)
	}
	if live, e := c.Export(t.Context(), pid); e != nil || live.YAML != before.YAML {
		t.Fatal("draft altered live bindings", e)
	}
	q = testDraft(t, s, c, pid, q)
	if _, err = c.ApplyProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version}); err != nil {
		t.Fatal(err)
	}
	result = managedToolCall(t, s, m, "agents_create", map[string]any{"name": "Specialist", "directive": "Review costs.", "bound_app_install_ids": ids}, "")
	q, err = c.Proposal(t.Context(), pid, result["proposal_id"].(string))
	if err != nil || q.Automatic || len(q.Candidate.Agents["specialist"].Capabilities) != 1 {
		t.Fatal(err, q)
	}
	result = managedToolCall(t, s, helper, "agents_update", map[string]any{"id": m.ID, "bound_app_install_ids": ids, "mcp_action": "remove"}, "")
	q, err = c.Proposal(t.Context(), pid, result["proposal_id"].(string))
	if err != nil || len(q.Candidate.Agents["manager"].Capabilities) != 1 {
		t.Fatal(err, q)
	}
}

func TestManagedAgentLegacyAndCrossProject(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, &spec.Evolution{Mode: "approval"})
	other, e := s.store.CreateProject(1, "Other", "", "")
	if e != nil {
		t.Fatal(e)
	}
	target, e := s.store.CreateAgent(1, "Other agent", "Test.", "learn", "{}", other.ID)
	if e != nil {
		t.Fatal(e)
	}
	managedToolCall(t, s, m, "agents_update", map[string]any{"id": target.ID, "name": "Bad", "project_id": other.ID}, "trusted project")
	st, _ := s.store.routingState(pid)
	st.Doc.Policies = nil
	st.Doc.Evolution = nil
	applyOffice(t, c, pid, systemJSON(st.Doc))
	for _, name := range []string{"agents_create", "agents_update"} {
		body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": name, "arguments": map[string]any{"id": m.ID, "name": "Legacy", "directive": "Manage."}}})
		if s.interceptRuntimeMCP(httptest.NewRecorder(), httptest.NewRequest("POST", platformMCPPath, nil), m, pid, []byte(body)) {
			t.Fatal("legacy operation intercepted", name)
		}
	}
	if list, _ := c.Proposals(t.Context(), pid); len(list) != 0 {
		t.Fatal(list)
	}
}
