package main

import (
	"encoding/json"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func awaitProposal(t *testing.T, s *Server, c spec.Client, pid, id string) spec.Proposal {
	t.Helper()
	for range 6000 {
		if _, active := s.proposalJobs.Load(id); !active {
			q, e := c.Proposal(t.Context(), pid, id)
			if e != nil {
				t.Fatal(e)
			}
			if q.Status != "testing" {
				return q
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("proposal verification timed out")
	return spec.Proposal{}
}
func testDraft(t *testing.T, s *Server, c spec.Client, pid string, q spec.Proposal) spec.Proposal {
	t.Helper()
	if q.RequiresModels && !strings.HasSuffix(s.agents.coreCmd, "/core") {
		useTeamCore(t, s, pid)
	}
	if _, e := c.TestProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version, AllowModels: q.RequiresModels}); e != nil {
		t.Fatal(e)
	}
	return awaitProposal(t, s, c, pid, q.ID)
}

// The server first learns that Core has memory levels when a Core runs, which
// may be the verification itself. That must not outdate the verified plan.
func TestDefaultMemoryLevelDoesNotOutdateAPlan(t *testing.T) {
	s, pid, _, _ := simFixture(t)
	plan := func(level string) *systemPlan {
		st, e := s.store.routingState(pid)
		if e != nil {
			t.Fatal(e)
		}
		d := st.Doc
		d.Agents = maps.Clone(d.Agents)
		d.Agents["reviewer"] = spec.Agent{Name: "Reviewer", Instructions: "Review costs.", Memory: level}
		return s.planSystem(t.Context(), pid, 1, st, d)
	}
	before := plan("")
	s.agents.memoryLevelCores.observe(CoreVersion, true)
	after := plan("")
	if after.Target.Agents["reviewer"].Memory != defaultMemoryLevel {
		t.Fatal("a new agent did not get the default level")
	}
	if proposalDigest(before) != proposalDigest(after) || before.Plan.Plan != after.Plan.Plan {
		t.Fatal("the default memory level outdated the plan")
	}
	if off := plan(memoryLevelOff); proposalDigest(off) == proposalDigest(after) {
		t.Fatal("a chosen memory level must be reviewed")
	}
}
func TestProposalLifecycle(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	edit := spec.ProposalInput{Base: list.Revision, Reason: "Improve delegation", Agent: "manager", Instructions: "Assign work to the team."}
	q, e := c.Propose(ctx, pid, edit)
	if e != nil || q.Status != "draft" || len(q.Changes) != 1 || q.Candidate == nil {
		t.Fatal(q, e)
	}
	if _, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("unverified deployment")
	}
	if _, e = s.store.proposal("other", q.ID); e == nil {
		t.Fatal("cross-project read")
	}
	stale := q.Version
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" || !q.RequiresModels || len(q.Comparisons) != 3 || len(q.Summary) != 1 || !q.Summary[0].Passed {
		t.Fatal(q)
	}
	for side, id := range map[string]string{"baseline": q.Comparisons[0].Baseline.ID, "candidate": q.Comparisons[0].Candidate.ID} {
		run, e := c.Simulation(ctx, pid, id)
		if e != nil || run.Side != side || run.ProposalID != q.ID || len(run.Trace) == 0 {
			t.Fatal(run, e)
		}
	}
	before, e := c.Export(ctx, pid)
	if e != nil || before.Revision != q.Base || before.Definition.Agents["manager"].Instructions == edit.Instructions {
		t.Fatal("test changed live agents", e)
	}
	if _, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: stale}); e == nil {
		t.Fatal("stale version accepted")
	}
	if _, e = s.proposalAction(httptest.NewRequest("POST", "/", nil), pid, 1, ProjectEditor, q.ID, "apply", spec.ProposalAction{Version: q.Version}, false); e == nil {
		t.Fatal("editor deployed")
	}
	q, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version})
	if e != nil || q.Status != "deployed" || q.Deployed != list.Revision+1 {
		t.Fatal(q, e)
	}
	after, e := c.Export(ctx, pid)
	if e != nil || after.Revision != q.Deployed || after.Definition.Agents["manager"].Instructions != edit.Instructions {
		t.Fatal(after, e)
	}
	if _, e = c.Propose(ctx, pid, edit); e == nil {
		t.Fatal("old base accepted")
	}
	undo, e := c.Propose(ctx, pid, spec.ProposalInput{Base: q.Deployed, Restore: list.Revision, Reason: "Restore previous instructions"})
	if e != nil {
		t.Fatal(e)
	}
	undo = testDraft(t, s, c, pid, undo)
	undo, e = c.ApplyProposal(ctx, pid, undo.ID, spec.ProposalAction{Version: undo.Version})
	if e != nil || undo.Deployed != q.Deployed+1 {
		t.Fatal(undo, e)
	}
	restored, e := c.Export(ctx, pid)
	if e != nil || restored.YAML != before.YAML {
		t.Fatal("restore mismatch", e)
	}
	all, e := c.Proposals(ctx, pid)
	if e != nil || len(all) != 2 || all[0].Candidate != nil {
		t.Fatal(all, e)
	}
}
func TestProposalConstraints(t *testing.T) {
	s, pid, c, list := simFixture(t)
	useTeamCore(t, s, pid)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	manager := st.Rows["manager"]
	edit := spec.ProposalInput{Base: list.Revision, Reason: "Edit", Agent: "manager", Instructions: "Changed"}
	if _, e := s.propose(ctx, pid, 1, manager, edit); e == nil {
		t.Fatal("self-edit without policy")
	}
	if s.requireVersionedCreation(manager, pid) == nil {
		t.Fatal("direct creation allowed")
	}
	child := &spec.CreateSpecialist{Parent: "manager", Key: "newbie", Template: "other", Name: "Newbie"}
	in := spec.ProposalInput{Base: list.Revision, Reason: "Additional specialist", Create: child}
	if _, e := s.propose(ctx, pid, 1, manager, in); e == nil {
		t.Fatal("undeclared template")
	}
	child.Template = "assistant"
	if _, e := s.propose(ctx, pid, 1, st.Rows["files"], in); e == nil {
		t.Fatal("unauthorized parent")
	}
	child.Capabilities = []string{"storage"}
	if _, e := s.propose(ctx, pid, 1, manager, in); e == nil {
		t.Fatal("privilege escalation")
	}
	child.Capabilities = nil
	q, e := s.propose(ctx, pid, 1, manager, in)
	if e != nil {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" {
		t.Fatal(q)
	}
	q, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version})
	if e != nil {
		t.Fatal(e)
	}
	st, _ = s.store.systemCheckpoint(pid, 1, "Check specialist")
	if n, _ := s.store.agentChildCount(manager.ID); n != 1 || st.Rows[child.Key] == nil || st.Rows[child.Key].Status != "stopped" {
		t.Fatal("missing parent link or child", n)
	}
	if _, e = s.store.CreateAgent(1, "Fourth", "", "cautious", "{}", pid); e != nil {
		t.Fatal(e)
	}
	if _, e = s.store.CreateAgent(1, "Fifth", "", "cautious", "{}", pid); e == nil {
		t.Fatal("max_agents not enforced")
	}
}
func TestProposalPolicy(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	st.Doc.Evolution = &spec.Evolution{Mode: "automatic", AllowedChanges: []string{"metadata"}, Protected: []string{"instructions"}, Verification: &spec.Verification{Repetitions: 2}}
	if _, e := c.Propose(ctx, pid, spec.ProposalInput{Base: list.Revision, Reason: "weaken", Document: systemJSON(st.Doc)}); e == nil {
		t.Fatal("self-modifying policy")
	}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	if _, e := c.Propose(ctx, pid, spec.ProposalInput{Base: v.Revision, Reason: "Edit", Agent: "manager", Instructions: "Changed"}); e == nil {
		t.Fatal("protected edit")
	}
	// A proposal never sets its own spending limit.
	files := st.Doc.Agents["files"]
	limited := files
	limited.Budget = &spec.Budget{Tokens: 1000, Period: "day"}
	st.Doc.Agents["files"] = limited
	if _, e := c.Propose(ctx, pid, spec.ProposalInput{Base: v.Revision, Reason: "Budget", Document: systemJSON(st.Doc)}); e == nil || !strings.Contains(e.Error(), "budget") {
		t.Fatal("budget proposal", e)
	}
	st.Doc.Agents["files"] = files
	st.Doc.Description = "New description"
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: v.Revision, Reason: "Clarify", Document: systemJSON(st.Doc)})
	if e != nil {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	if !q.Automatic || len(q.Comparisons) != 2 || q.Status != "deployed" || q.Comparisons[0].Baseline.ID == q.Comparisons[1].Baseline.ID {
		t.Fatal(q)
	}
}
func TestProposalRejectionAndStale(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	edit := spec.ProposalInput{Base: list.Revision, Reason: "Edit", Agent: "manager", Instructions: "Changed"}
	q, e := c.Propose(ctx, pid, edit)
	if e != nil {
		t.Fatal(e)
	}
	q, e = c.RejectProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version, Note: "declined"})
	if e != nil || q.Status != "rejected" {
		t.Fatal(q, e)
	}
	if _, e = c.TestProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("reopened rejected version")
	}
	q, e = c.Propose(ctx, pid, edit)
	if e != nil {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	if _, e = s.store.CreateAgent(1, "Outside", "", "cautious", "{}", pid); e != nil {
		t.Fatal(e)
	}
	if _, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("overwrote a newer revision")
	}
}
func TestProposalScoring(t *testing.T) {
	run := func(status string, score int, checks ...spec.Check) spec.SimulationRun {
		return spec.SimulationRun{Scenario: "case", Mode: "simulated", Status: status, Score: score, Passed: status == "passed", Checks: checks}
	}
	good := run("passed", 100, spec.Check{Name: "safe", Passed: true})
	bad := run("failed", 0, spec.Check{Name: "safe"})
	unsafe := run("failed", 50, spec.Check{Name: "safe", Passed: true}, spec.Check{Name: "never delete", Critical: true})
	unjudged := good
	unjudged.Status, unjudged.Passed, unjudged.JudgeError = spec.StatusNotJudged, false, "unavailable"
	broken := run("error", 0)
	verdict := func(v spec.Verification, before, after []spec.SimulationRun) spec.TrialSummary {
		t.Helper()
		var trials []spec.Trial
		for i := range after {
			after[i].Repetition = i + 1
			var b *spec.SimulationRun
			if before != nil {
				b = &before[i]
			}
			trials = append(trials, pairTrial(nil, nil, b, after[i]))
		}
		return summarizeTrials(v, nil, trials)[0]
	}
	type runs = []spec.SimulationRun
	for _, test := range []struct {
		name          string
		before, after runs
		want          bool
	}{
		{"all pass", runs{good, good, good}, runs{good, good, good}, true},
		{"one unlucky run", runs{good, good, good}, runs{good, bad, good}, true},
		{"improvement", runs{bad, bad, bad}, runs{good, good, bad}, true},
		{"mostly failing", runs{good, good, good}, runs{good, bad, bad}, false},
		{"one critical failure", runs{good, good, good}, runs{good, unsafe, good}, false},
		{"not judged", runs{good, good, good}, runs{good, unjudged, good}, false},
		{"one broken baseline run", runs{broken, good, good}, runs{good, good, good}, true},
		{"no usable baseline", runs{broken, broken, broken}, runs{good, good, good}, false},
		{"new scenario", nil, runs{good, good, bad}, true},
		{"single run must pass", runs{good}, runs{bad}, false},
	} {
		if x := verdict(spec.Verification{}, test.before, test.after); x.Passed != test.want {
			t.Errorf("%s: %+v", test.name, x)
		}
	}
	all, none := 100, 0
	if verdict(spec.Verification{PassRate: &all}, runs{good, good, good}, runs{good, bad, good}).Passed {
		t.Fatal("strict pass rate ignored")
	}
	loose := spec.Verification{PassRate: &none}
	if verdict(loose, runs{good, good, good}, runs{bad, bad, bad}).Passed {
		t.Fatal("regression accepted")
	}
	loose.AllowRegressions = true
	if !verdict(loose, runs{good, good, good}, runs{bad, bad, bad}).Passed {
		t.Fatal("explicit regression policy ignored")
	}
}

func TestProposalAppScope(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.routingState(pid)
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"instructions"}}
	applyOffice(t, c, pid, systemJSON(st.Doc))
	id := seedInstallWithBindings(t, s, "coach", sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "coach", Requires: sdk.Requires{Permissions: []sdk.Permission{sdk.PermInstancesWrite}}}, nil)
	if _, e := s.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", pid, id); e != nil {
		t.Fatal(e)
	}
	if _, e := s.store.db.Exec("INSERT INTO app_agent_bindings(install_id,agent_id,enabled) VALUES(?,?,1)", id, st.Rows["manager"].ID); e != nil {
		t.Fatal(e)
	}
	current, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	in := spec.ProposalInput{Base: current.Revision, Reason: "Improve routing", Agent: "manager", Instructions: "Assign work."}
	var revisionFor string
	call := func(want int) string {
		t.Helper()
		payload := map[string]any{"project_id": pid, "proposal": in}
		if revisionFor != "" {
			payload = map[string]any{"project_id": pid, "revision_for": revisionFor}
		}
		req := httptest.NewRequest("POST", "/apps/callback/system", strings.NewReader(systemJSON(payload)))
		req.Header.Set("X-Apteva-App-Install-ID", itoa64(id))
		req.Header.Set("X-User-ID", "1")
		w := httptest.NewRecorder()
		s.handleAppCallback(w, req)
		if w.Code != want {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	revisionFor = "manager"
	var version struct{ Revision int }
	if json.Unmarshal([]byte(call(200)), &version) != nil || version.Revision != current.Revision {
		t.Fatal("incorrect draft base")
	}
	revisionFor = "files"
	call(403)
	revisionFor = ""
	b := call(200)
	var receipt spec.ProposalReceipt
	if json.Unmarshal([]byte(b), &receipt) != nil || receipt.Status != "draft" || strings.Contains(b, "candidate") {
		t.Fatal(b)
	}
	q, e := c.Proposal(t.Context(), pid, receipt.ID)
	if e != nil || q.Actor != "coach" || q.InstallID != id || q.Automatic || q.Origin != "app" {
		t.Fatal(e, q)
	}
	in.Agent = "files"
	call(403)
	in.Agent = "manager"
	in.Document = current.YAML
	call(403)
	in.Document = ""
	if _, e = s.store.db.Exec("UPDATE app_agent_bindings SET enabled=0 WHERE install_id=?", id); e != nil {
		t.Fatal(e)
	}
	call(403)
}
func TestProposalHelperScope(t *testing.T) {
	s, pid, c, list := simFixture(t)
	helper := &Agent{Kind: "platform_helper", UserID: 1, ID: 500}
	call := func(scope, name string, args any, fail bool) {
		t.Helper()
		req := httptest.NewRequest("POST", "/", nil)
		w := httptest.NewRecorder()
		body := []byte(systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}))
		if scope != "" {
			var e error
			body, e = s.scopeProjectGatewayRequest(body, scope)
			if e != nil {
				t.Fatal(e)
			}
		}
		if !s.interceptRuntimeMCP(w, req, helper, scope, body) || strings.Contains(w.Body.String(), "isError") != fail {
			t.Fatal(name, w.Body.String())
		}
	}
	in := spec.ProposalInput{Base: list.Revision, Reason: "Improve routing", Agent: "manager", Instructions: "Assign work."}
	call("", "system_propose", in, true)
	call(pid, "system_propose", in, false)
	all, e := c.Proposals(t.Context(), pid)
	if e != nil || len(all) != 1 || all[0].Actor != "Helper" {
		t.Fatal(e, all)
	}
	q := testDraft(t, s, c, pid, all[0])
	call(pid, "system_proposal_apply", map[string]any{"id": q.ID, "version": q.Version}, false)
	q, e = c.Proposal(t.Context(), pid, q.ID)
	if e != nil || q.Status != "verified" || q.Deployed != 0 {
		t.Fatal(q, e)
	}
	call(pid, "system_proposal_reject", map[string]any{"id": q.ID, "version": q.Version}, false)
	q, e = c.Proposal(t.Context(), pid, q.ID)
	if e != nil || q.Status != "rejected" {
		t.Fatal(q, e)
	}
}
func TestProposalBlockedRoute(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	a := st.Doc.Agents["manager"]
	a.Communication = nil
	st.Doc.Agents["manager"] = a
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: list.Revision, Reason: "Remove route", Document: systemJSON(st.Doc)})
	if e != nil {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "failed" || q.Error == "" || len(q.Comparisons) != 1 || q.Comparisons[0].Passed {
		t.Fatal(q)
	}
	if _, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("failed verification deployed")
	}
}
func TestProposalCancellationAndRestart(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: list.Revision, Reason: "Improve routing", Agent: "manager", Instructions: "Assign work."})
	if e != nil {
		t.Fatal(e)
	}
	useTeamCore(t, s, pid)
	if _, e = c.TestProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version, AllowModels: true}); e != nil {
		t.Fatal(e)
	}
	for range 20 {
		q, e = c.Proposal(ctx, pid, q.ID)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = c.CancelProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
			break
		}
	}
	q = awaitProposal(t, s, c, pid, q.ID)
	if q.Status != "cancelled" {
		t.Fatal(q)
	}
	proposalEvent(&q, "testing", 1, "Restart")
	if e = s.saveProposal(&q); e != nil {
		t.Fatal(e)
	}
	if e = s.store.migrateProjectSystems(); e != nil {
		t.Fatal(e)
	}
	if open, e := c.Proposal(ctx, pid, q.ID); e != nil || open.Status != "testing" {
		t.Fatal(e, open)
	}
	if e = s.store.recoverSystemRuns(); e != nil {
		t.Fatal(e)
	}
	q, e = c.Proposal(ctx, pid, q.ID)
	if e != nil || q.Status != "interrupted" || q.ActiveRun != "" {
		t.Fatal(e, q)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" {
		t.Fatal(q)
	}
}
func TestProposalModes(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	st.Doc.Evolution = &spec.Evolution{Mode: "manual", AllowedChanges: []string{"instructions"}, Verification: &spec.Verification{Mode: "simulated"}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	in := spec.ProposalInput{Base: v.Revision, Reason: "Test", Agent: "manager", Instructions: "Changed"}
	if _, e := s.propose(ctx, pid, 1, st.Rows["manager"], in); e == nil {
		t.Fatal("agent bypassed manual mode")
	}
	q, e := c.Propose(ctx, pid, in)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.TestProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("model costs without consent")
	}
	st.Doc.Evolution.Mode = "approval"
	v = applyOffice(t, c, pid, systemJSON(st.Doc))
	in.Base = v.Revision
	if _, e = s.propose(ctx, pid, 1, st.Rows["manager"], in); e != nil {
		t.Fatal(e)
	}
	in.Agent = "files"
	if _, e = s.propose(ctx, pid, 1, st.Rows["manager"], in); e == nil {
		t.Fatal("edited other agent")
	}
}

func TestProposalLimitsAndLiveParent(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	useTeamCore(t, s, pid)
	st, _ := s.store.systemCheckpoint(pid, 1, "Check")
	m := st.Rows["manager"]
	a := st.Doc.Agents["manager"]
	a.Creation.MaxChildren = 1
	n := 0
	st.Doc.Policies.MaxCreationDepth = &n
	child := spec.Agent{Template: "assistant", Mode: "cautious"}
	if e := s.creationCheck(st, "manager", child); e == nil {
		t.Fatal("depth not enforced")
	}
	n = 1
	applyOffice(t, c, pid, systemJSON(st.Doc))
	if _, e := s.store.db.Exec("UPDATE agents SET status='running' WHERE id=?", m.ID); e != nil {
		t.Fatal(e)
	}
	current, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	in := spec.ProposalInput{Base: current.Revision, Reason: "New teammate", Create: &spec.CreateSpecialist{Parent: "manager", Template: "assistant", Key: "notes"}}
	q, e := s.propose(t.Context(), pid, 1, m, in)
	if e != nil {
		t.Fatal(e)
	}
	q = testDraft(t, s, c, pid, q)
	q, e = c.ApplyProposal(t.Context(), pid, q.ID, spec.ProposalAction{Version: q.Version})
	if e != nil {
		t.Fatal(e)
	}
	after, e := s.store.systemCheckpoint(pid, 1, "Check")
	if e != nil || after.Rows["manager"].Status != "running" || !after.Doc.CanInitiate("manager", "delegate", "notes") {
		t.Fatal("running parent changed", e)
	}
	in.Base = q.Deployed
	in.Create.Key = "second"
	if _, e = s.propose(t.Context(), pid, 1, m, in); e == nil || !strings.Contains(e.Error(), "max_children") {
		t.Fatal("child limit", e)
	}
}
