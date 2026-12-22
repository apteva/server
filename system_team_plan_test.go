package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTeamPlanHelperFirstDeployment(t *testing.T) {
	s, pid, c := systemFixture(t)
	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	useTeamCore(t, s, pid)
	ctx := t.Context()
	base, err := c.Export(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	helper := &Agent{Kind: "platform_helper", UserID: 1, ID: 500}
	call := func(name string, args any, fail bool) {
		t.Helper()
		b, err := s.scopeProjectGatewayRequest([]byte(systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})), pid)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		if !s.interceptRuntimeMCP(w, httptest.NewRequest("POST", "/", nil), helper, pid, b) || strings.Contains(w.Body.String(), "isError") != fail {
			t.Fatal(name, w.Body.String())
		}
	}
	doc := strings.Replace(strings.Replace(officeTest, "creation: {templates: [assistant], max_children: 2}", "", 1), "policies: {max_agents: 4, communication: deny}", "", 1) + "scenarios:\n  review:\n    " + strings.ReplaceAll(strings.TrimSpace(simulationCase), "\n", "\n    ") + "\n"
	input := spec.ProposalInput{Base: base.Revision, Reason: "Verify the office team before launch", Document: doc, PlanMode: "scripted"}
	call("system_propose", input, false)
	list, e := c.Proposals(ctx, pid)
	if e != nil || len(list) != 1 {
		t.Fatal(e, list)
	}
	q := list[0]
	if !q.TeamPlan || q.Automatic || len(q.NewScenarios) != 1 {
		t.Fatal(q)
	}
	action := func() map[string]any { return map[string]any{"id": q.ID, "version": q.Version} }
	paid := action()
	paid["allow_models"] = true
	call("system_proposal_apply", action(), true)
	call("system_proposal_test", action(), true)
	call("system_proposal_test", paid, false)
	q = awaitProposal(t, s, c, pid, q.ID)
	if q.Status != "verified" || len(q.Comparisons) != 3 || !q.Comparisons[0].CandidateOnly || q.Comparisons[0].Baseline.ID != "" || q.Comparisons[0].Candidate.Score != 100 {
		t.Fatal(q)
	}
	call("system_proposal_apply", action(), false)
	q, e = c.Proposal(ctx, pid, q.ID)
	if e != nil {
		t.Fatal(e)
	}
	old, e := c.Export(ctx, pid)
	if e != nil || old.Revision != base.Revision || len(old.Definition.Agents) != 0 || len(old.Definition.Scenarios) != 0 {
		t.Fatal(e, old)
	}
	q, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version})
	if e != nil || q.Status != "deployed" {
		t.Fatal(e, q)
	}
	live, e := c.Export(ctx, pid)
	if e != nil || len(live.Definition.Agents) != 2 || len(live.Definition.Scenarios) != 1 {
		t.Fatal(e, live)
	}
	call("system_propose", input, true)
}
func TestTeamPlanCannotWeakenExistingSuite(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	d := st.Doc
	d.Description = "Revised team"
	in := spec.ProposalInput{Base: list.Revision, Reason: "More coverage", PlanMode: "scripted"}
	existing := d.Scenarios["review"]
	delete(d.Scenarios, "review")
	d.Scenarios["extra"] = existing
	in.Document = systemJSON(d)
	if _, e := c.Propose(ctx, pid, in); e == nil {
		t.Fatal("removed an existing check")
	}
	d.Scenarios["review"] = existing
	bad := existing
	bad.Expect = []spec.Expectation{{ResponseReceived: &spec.Pair{From: "manager", To: "@operator", Contains: "missing"}}}
	d.Scenarios["extra"] = bad
	in.Document = systemJSON(d)
	q, e := c.Propose(ctx, pid, in)
	if e != nil {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "failed" || len(q.Comparisons) != 2 || q.Comparisons[0].Baseline.ID == "" || q.Comparisons[1].Passed || !q.Comparisons[1].CandidateOnly {
		t.Fatal(q)
	}
	if _, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("failed team deployed")
	}
	// A plan may ask for stronger tests than the project, never for weaker ones.
	in.PlanMode = "simulated"
	if q, e = c.Propose(ctx, pid, in); e != nil || !q.RequiresModels {
		t.Fatal(q, e)
	}
	d.Evolution = &spec.Evolution{Mode: "approval", Verification: &spec.Verification{Mode: "simulated"}}
	delete(d.Scenarios, "extra")
	in.Base = applyOffice(t, c, pid, systemJSON(d)).Revision
	d.Description = "Third version"
	in.PlanMode, in.Document = "scripted", systemJSON(d)
	if _, e = c.Propose(ctx, pid, in); e == nil {
		t.Fatal("weaker mode accepted")
	}
}
func TestTeamPlanHelperInstructions(t *testing.T) {
	for _, term := range []string{"system_get", "system_diff", "plan_mode", "system_proposal_test", "allow_models", "system_proposal_request_review", "system_health"} {
		if !strings.Contains(platformHelperBasePrompt, term) {
			t.Fatal(term)
		}
	}
}
