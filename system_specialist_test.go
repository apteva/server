package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestProposalGeneratedSpecialistLifecycle(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	useTeamCore(t, s, pid)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	a := st.Doc.Agents["manager"]
	a.Creation = &spec.Creation{MaxChildren: 1, AllowGenerated: true}
	a.Mode = "learn"
	st.Doc.Agents["manager"] = a
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"create_agent", "instructions"}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	in := spec.ProposalInput{Base: v.Revision, Reason: "Add a reviewer", Create: &spec.CreateSpecialist{Parent: "manager", Key: "reviewer", Instructions: "Review purchases.", DelegationInstructions: "Ask reviewer before a large purchase."}}
	q, err := c.Propose(ctx, pid, in)
	if err != nil {
		t.Fatal(err)
	}
	if q.Child != "reviewer" || q.Automatic || q.ParentID != st.Rows["manager"].ID || q.Candidate.Agents["reviewer"].Mode != "learn" || q.Candidate.Agents["reviewer"].Creation != nil || !q.Candidate.CanInitiate("manager", "delegate", "reviewer") || q.Candidate.CanInitiate("reviewer", "send", "manager") {
		t.Fatal(q)
	}
	if got := q.Candidate.Agents["manager"].Instructions; got != a.Instructions+"\n\n"+in.Create.DelegationInstructions {
		t.Fatal(got)
	}
	if _, err = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); err == nil {
		t.Fatal("unverified deployment")
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" {
		t.Fatal(q)
	}
	if _, err = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); err != nil {
		t.Fatal(err)
	}
	live, err := s.store.systemCheckpoint(pid, 1, "review")
	if err != nil || live.Rows["reviewer"] == nil || live.Rows["reviewer"].Status != "stopped" || live.Doc.Agents["manager"].Instructions != q.Candidate.Agents["manager"].Instructions {
		t.Fatal(err, live)
	}
	in.Base = live.Revision
	in.Create.Key = "second"
	if _, err = s.propose(ctx, pid, 1, live.Rows["manager"], in); err == nil || !strings.Contains(err.Error(), "max_children") {
		t.Fatal(err)
	}
}

func TestProposalGeneratedSpecialistPolicy(t *testing.T) {
	s, pid, c, list := simFixture(t)
	st, _ := s.store.routingState(pid)
	child := spec.CreateSpecialist{Parent: "manager", Key: "reviewer", Instructions: "Review purchases."}
	in := spec.ProposalInput{Base: list.Revision, Reason: "Independent review", Create: &child}
	deny := func(want string) {
		t.Helper()
		if _, e := s.propose(t.Context(), pid, 1, st.Rows["manager"], in); e == nil || !strings.Contains(e.Error(), want) {
			t.Fatalf("want %q got %v", want, e)
		}
	}
	deny("permission")
	child.Template = "assistant"
	deny("either")
	child.Template = ""
	st.Doc.Agents["manager"].Creation.AllowGenerated = true
	st.Doc.Evolution = &spec.Evolution{Mode: "automatic", AllowedChanges: []string{"create_agent"}, Verification: &spec.Verification{Mode: "simulated"}}
	in.Base = applyOffice(t, c, pid, systemJSON(st.Doc)).Revision
	child.DelegationInstructions = "Ask reviewer."
	deny("instructions")
	child.DelegationInstructions = ""
	child.ExpectedReply = "OK"
	deny("handoff_message")
	child.ExpectedReply = ""
	child.Capabilities = []string{"storage"}
	deny("")
	child.Capabilities = nil
	q, err := s.propose(t.Context(), pid, 1, st.Rows["manager"], in)
	if err != nil || q.Automatic {
		t.Fatal(q, err)
	}
	child.Parent = "files"
	deny("")
}

func TestProposalSpecialistMCPTeamPlan(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	s.instanceSecret = "mcp-test"
	st, _ := s.store.routingState(pid)
	parent := st.Doc.Agents["manager"]
	parent.Creation = nil
	parent.Mode = "learn"
	st.Doc.Agents["manager"] = parent
	st.Doc.Evaluations = map[string]spec.Evaluation{"main_eval": {Name: "Main Eval", Mode: "simulated", Scenarios: spec.ScenarioSelector{"all"}, Quality: &spec.QualityPolicy{}}}
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"create_agent", "instructions"}, Verification: &spec.Verification{Mode: "simulated", Evaluations: []string{"main_eval"}}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	manager, err := s.store.GetAgentByID(st.Rows["manager"].ID)
	if err != nil || manager.Mode != "learn" {
		t.Fatal("expected a Learn-mode manager", err)
	}
	if _, err := s.store.db.Exec("UPDATE agents SET status='running' WHERE id=?", manager.ID); err != nil {
		t.Fatal(err)
	}
	call := func(actor *Agent, name string, args map[string]any) string {
		t.Helper()
		body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		req := httptest.NewRequest("POST", systemMCPPath, strings.NewReader(body))
		w := httptest.NewRecorder()
		if actor.Kind == "platform_helper" {
			if !s.interceptRuntimeMCP(w, req, actor, pid, []byte(body)) {
				t.Fatal("missing Helper tool")
			}
		} else {
			req.URL.RawQuery = "mcp_token=" + s.systemToken(actor)
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("X-Apteva-Caller-Agent", itoa64(actor.ID))
			s.handleSystemMCP(w, req)
		}
		if w.Code != 200 || strings.Contains(w.Body.String(), "isError") {
			t.Fatal(w.Body.String())
		}
		return w.Body.String()
	}
	if got := call(manager, "system_relationships", map[string]any{}); !strings.Contains(got, "Record decisions.") || !strings.Contains(got, "allow_generated") {
		t.Fatal(got)
	}
	args := map[string]any{"base": v.Revision, "reason": "Independent review", "parent": "manager", "key": "reviewer", "instructions": "Review escalations.", "delegation_instructions": "Ask reviewer for purchases above $100.", "handoff_message": "Buy a $1500 laptop for engineering?", "expected_reply": "REVIEW_REQUIRED"}
	for _, actor := range []*Agent{manager, {Kind: "platform_helper", UserID: 1, ID: 500}} {
		call(actor, "system_propose", args)
		list, e := c.Proposals(t.Context(), pid)
		if e != nil || len(list) == 0 {
			t.Fatal(e)
		}
		q, e := c.Proposal(t.Context(), pid, list[0].ID)
		if e != nil || q.Status != "draft" || q.ActorID != actor.ID || q.Automatic || !q.TeamPlan || !q.RequiresModels || len(q.NewScenarios) != 1 || q.NewScenarios[0] != "reviewer_handoff" {
			t.Fatal(q, e)
		}
		live, err := s.store.routingState(pid)
		if err != nil || live.Revision != v.Revision || live.Doc.Agents["manager"].Mode != "learn" || live.Rows["reviewer"] != nil || len(q.Comparisons) != 0 || q.Deployed != 0 {
			t.Fatal("draft changed live agents or started verification", err)
		}
		h := q.Candidate.Scenarios["reviewer_handoff"]
		if len(h.Script) != 0 || h.Input.Agent != "manager" || len(h.Expect) != 3 || h.Expect[0].AgentDelegated.To != "reviewer" || h.Expect[1].ResponseReceived.From != "reviewer" || h.Expect[2].ResponseReceived.Contains != "REVIEW_REQUIRED" {
			t.Fatal(h)
		}
		suite, err := verificationSuite(v.Definition, &q)
		if err != nil || len(suite) != 2 {
			t.Fatal(suite, err)
		}
		for _, test := range suite {
			if test.review == nil || test.mode != "simulated" || len(test.evaluations) != 1 {
				t.Fatal(test)
			}
		}
		if err = s.verifyProposal(&q, 1, false); err == nil {
			t.Fatal("implicit model charges")
		}
	}
	live, e := c.Export(t.Context(), pid)
	if e != nil || live.Revision != v.Revision || len(live.Definition.Scenarios) != 1 || len(live.Definition.Agents) != 2 || live.Definition.Agents["manager"].Creation != nil {
		t.Fatal(live, e)
	}
}

func TestProposalHandoffPreservesScenarios(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.routingState(pid)
	st.Doc.Agents["manager"].Creation.AllowGenerated = true
	st.Doc.Scenarios["reviewer_handoff"] = st.Doc.Scenarios["review"]
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"create_agent"}, Verification: &spec.Verification{Mode: "simulated"}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	in := spec.ProposalInput{Base: v.Revision, Reason: "Verify review", Create: &spec.CreateSpecialist{Key: "reviewer", Parent: "manager", Instructions: "Review.", HandoffMessage: "Review this request"}}
	q, e := c.Propose(t.Context(), pid, in)
	if e != nil || len(q.NewScenarios) != 1 || q.NewScenarios[0] != "reviewer_handoff-2" || systemJSON(q.Candidate.Scenarios["reviewer_handoff"]) != systemJSON(st.Doc.Scenarios["review"]) {
		t.Fatal(e, q)
	}
	st.Doc.Evolution.Protected = []string{"scenarios"}
	in.Base = applyOffice(t, c, pid, systemJSON(st.Doc)).Revision
	if _, e = c.Propose(t.Context(), pid, in); e == nil {
		t.Fatal("protected scenarios modified")
	}
	st.Doc.Evolution.Protected = nil
	st.Doc.Evolution.Verification.Mode = "scripted"
	in.Base = applyOffice(t, c, pid, systemJSON(st.Doc)).Revision
	if q, e = c.Propose(t.Context(), pid, in); e != nil || !q.RequiresModels {
		t.Fatal("a handoff needs the real model", q, e)
	}
}

func TestProposalProjectSpecialistInheritance(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	useTeamCore(t, s, pid)
	st, _ := s.store.routingState(pid)
	m := st.Rows["manager"]
	a := st.Doc.Agents["manager"]
	in := spec.ProposalInput{Reason: "Test project policy", Create: &spec.CreateSpecialist{Parent: "manager", Key: "reviewer", Instructions: "Review purchases."}}
	save := func(rule *spec.Creation, policy *spec.Evolution) {
		t.Helper()
		a.Creation = rule
		st.Doc.Agents["manager"] = a
		st.Doc.Evolution = policy
		in.Base = applyOffice(t, c, pid, systemJSON(st.Doc)).Revision
	}
	deny := func(actor *Agent, reason string) {
		t.Helper()
		if _, err := s.propose(t.Context(), pid, 1, actor, in); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q, got %v", reason, err)
		}
	}
	if _, err := s.store.db.Exec("UPDATE agents SET status='running' WHERE id=?", m.ID); err != nil {
		t.Fatal(err)
	}
	approval := &spec.Evolution{Mode: "approval"}
	save(&spec.Creation{}, approval)
	deny(m, "disabled")
	save(nil, &spec.Evolution{Mode: "manual"})
	deny(m, "operator")
	deny(&Agent{Kind: "platform_helper", ID: 500, UserID: 1}, "operator")
	if q, e := c.Propose(t.Context(), pid, in); e != nil || q.Automatic {
		t.Fatal(e)
	}
	save(nil, &spec.Evolution{Mode: "approval", AllowedChanges: []string{"instructions"}})
	deny(m, "allowed_changes")
	save(nil, &spec.Evolution{Mode: "approval", Protected: []string{"create_agent"}})
	deny(m, "protected")
	save(nil, approval)
	in.Create.Template = "assistant"
	in.Create.Instructions = ""
	if q, e := s.propose(t.Context(), pid, 1, m, in); e != nil || q.Automatic || q.Child != "reviewer" {
		t.Fatal(e)
	}
	in.Create.Template = ""
	in.Create.Instructions = "Review purchases."
	q, e := s.propose(t.Context(), pid, 1, m, in)
	if e != nil || q.Automatic || q.Child != "reviewer" {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" {
		t.Fatal(q.Status)
	}
	if live, e := c.Export(t.Context(), pid); e != nil || live.Revision != in.Base || len(live.Definition.Agents) != 2 {
		t.Fatal(e)
	}
	if _, e = c.ApplyProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version}); e != nil {
		t.Fatal(e)
	}
}
