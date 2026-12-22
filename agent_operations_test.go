package main

import (
	"encoding/json"
	"reflect"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestUnifiedAgentLifecycle(t *testing.T) {
	s, pid, c := systemFixture(t)
	a := templateTestMustCreateAgent(t, s, map[string]any{"name": "Normal", "directive": "Check readiness.", "project_id": pid, "mode": "cautious", "proactivity": 0})
	v, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	d := v.Definition
	if len(d.Agents) != 1 {
		t.Fatal("ordinary agent missing from project")
	}
	level := 0
	d.Agents["team"] = spec.Agent{Name: "Team", Instructions: "Check readiness.", Mode: "cautious", Proactivity: &level}
	after := applyOffice(t, c, pid, systemJSON(d))
	st, e := s.store.routingState(pid)
	if e != nil {
		t.Fatal(e)
	}
	if st.Rows["team"] == nil {
		t.Fatal("missing agent reference")
	}
	b := templateTestAgent(t, s, st.Rows["team"].ID)
	a = templateTestAgent(t, s, a.ID)
	if b == nil || b.ID == a.ID || b.Status != "stopped" || b.Directive != a.Directive || b.Mode != a.Mode || b.Proactivity != a.Proactivity || after.Revision != v.Revision+1 {
		t.Fatalf("agent parity failed status=%s modes=%s/%s proactivity=%d/%d revisions=%d/%d", b.Status, a.Mode, b.Mode, a.Proactivity, b.Proactivity, v.Revision, after.Revision)
	}
	var first, second map[string]any
	if json.Unmarshal([]byte(a.Config), &first) != nil || json.Unmarshal([]byte(b.Config), &second) != nil {
		t.Fatal("invalid agent config")
	}
	for _, key := range []string{"memory", "model", "reasoning", "builtin_tools", "channels", "unconscious"} {
		if !reflect.DeepEqual(first[key], second[key]) {
			t.Errorf("different %s defaults: %v vs %v", key, first[key], second[key])
		}
	}
	before, e := s.store.agentBehaviorState(b.ID)
	if e != nil {
		t.Fatal(e)
	}
	change := after.Definition.Agents["team"]
	change.Instructions = "Check twice."
	after.Definition.Agents["team"] = change
	edited := applyOffice(t, c, pid, systemJSON(after.Definition))
	now, e := s.store.agentBehaviorState(b.ID)
	if e != nil || now.Revision != before.Revision+1 || edited.Revision != after.Revision+1 || templateTestAgent(t, s, b.ID).Directive != change.Instructions {
		t.Fatalf("revision before=%+v after=%+v err=%v", before, now, e)
	}
	for _, kind := range []string{"agent.created", "agent.updated"} {
		var n int
		if e = s.store.dbQueryRow("SELECT count(*) FROM project_activity WHERE agent_id=? AND project_id=? AND type=?", b.ID, pid, kind).Scan(&n); e != nil || n != 1 {
			t.Errorf("%s count=%d err=%v", kind, n, e)
		}
	}
}
func TestUnifiedAgentBatchRollback(t *testing.T) {
	s, pid, c := systemFixture(t)
	before, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.store.dbExec("CREATE TRIGGER fail_second BEFORE INSERT ON system_refs WHEN (SELECT count(*) FROM system_refs WHERE project_id=NEW.project_id)>0 BEGIN SELECT RAISE(ABORT,'second agent failed'); END;"); e != nil {
		t.Fatal(e)
	}
	r := spec.Request{Document: officeTest}
	plan, e := c.Diff(t.Context(), pid, r)
	if e != nil || len(plan.Problems) > 0 {
		t.Fatal(plan.Problems, e)
	}
	r.Base, r.Plan = plan.Base, plan.Plan
	if _, e = c.Apply(t.Context(), pid, r); e == nil {
		t.Fatal("expected second insert failure")
	}
	after, e := c.Export(t.Context(), pid)
	if e != nil || before.Revision != after.Revision || len(after.Definition.Agents) != 0 || before.Definition.Name != after.Definition.Name {
		t.Fatalf("partial apply %+v %v", after, e)
	}
	var n int
	if e = s.store.dbQueryRow("SELECT COUNT(*) FROM project_activity WHERE project_id=? AND type='agent.created'", pid).Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}
func TestSystemOperationBoundaries(t *testing.T) {
	for role, c := range systemCatalogs {
		seen := map[string]bool{}
		for _, tool := range c.list {
			op, ok := c.byName[tool.Name]
			if !ok || seen[tool.Name] || op.hidden || op.tool.Name != tool.Name || projectConversationGatewayTools[tool.Name] {
				t.Errorf("role %d unexpected tool %s", role, tool.Name)
			}
			seen[tool.Name] = true
			if systemAudience(role) == sandboxTools && op.family != interactionOps {
				t.Fatal(tool.Name)
			}
			if systemAudience(role) != helperTools && (op.family == definitionOps || op.family == simulationOps) {
				t.Fatal(tool.Name)
			}
		}
	}
	for _, alias := range []string{"system_validate", "system_simulation_trace", "system_proposal_compare", "system_proposal_apply"} {
		op := helperOperation(alias)
		if !op.hidden || op.family == 0 || !projectToolAllowed(alias) {
			t.Errorf("missing compatibility alias %s", alias)
		}
		if alias == "system_proposal_apply" && op.tool.Name != "system_proposal_request_review" {
			t.Fatal("legacy tool must only request review")
		}
	}
	for _, path := range []string{"system/apply", "system/evaluation-consent", "system/proposals/1/apply", "system/proposals/1/reject"} {
		if r, ok := systemHTTPRoute("POST", path); !ok || !r.owner {
			t.Fatal(path)
		}
		if _, ok := systemHTTPRoute("GET", path); ok {
			t.Fatal(path)
		}
	}
}

func TestUnifiedManagedProjectActions(t *testing.T) {
	var st systemState
	for _, tool := range []string{"agents_create", "agents_update", "agents_delete", "system_scenario_create"} {
		if st.requiresProposal(tool, 1) {
			t.Fatal(tool)
		}
	}
	if err := json.Unmarshal([]byte(`{"evolution":{}}`), &st.Doc); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"agents_create", "agents_update", "agents_delete", "system_scenario_create"} {
		if !st.requiresProposal(tool, 1) {
			t.Fatal(tool)
		}
	}
	for _, tool := range []string{"agents_get", "agents_start", "system_propose", "system_simulate"} {
		if st.requiresProposal(tool, 1) {
			t.Fatal(tool)
		}
	}
}
