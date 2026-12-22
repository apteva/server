package main

import (
	"encoding/json"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func awaitEvaluation(t *testing.T, c spec.Client, pid, id string) spec.EvaluationRun {
	t.Helper()
	for range 1200 {
		v, e := c.Evaluation(t.Context(), pid, id)
		if e != nil {
			t.Fatal(e)
		}
		if v.Status != "running" {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("evaluation timed out")
	return spec.EvaluationRun{}
}
func TestEvaluationHealth(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	s.appBus = NewAppEventBus()
	lane, _, cancel := s.appBus.Subscribe("apteva-server", pid, 0)
	defer cancel()
	h, e := c.Health(ctx, pid)
	if e != nil || h.Latest != nil || h.Revision != list.Revision || h.Policy.Schedule != "manual" {
		t.Fatal(e, h)
	}
	if _, e = c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: h.Revision - 1}); e == nil {
		t.Fatal("stale")
	}
	input := spec.EvaluationRequest{Base: h.Revision}
	job, e := c.Evaluate(ctx, pid, input)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Evaluate(ctx, pid, input); e == nil {
		t.Fatal("concurrent evaluation")
	}
	if _, e = s.store.evaluation("another-project", job.ID); e == nil {
		t.Fatal("wrong project")
	}
	job = awaitEvaluation(t, c, pid, job.ID)
	if job.Passed != 1 || job.Reliability != 100 || job.Status != "passed" || len(job.Results) != 1 {
		t.Fatal(job)
	}
	run, e := c.Simulation(ctx, pid, job.Results[0].Run.ID)
	if e != nil || run.EvaluationID != job.ID || len(run.Trace) != 4 || run.ProposalID != "" {
		t.Fatal(e, run)
	}
	select {
	case ev := <-lane:
		if ev.Topic != spec.EvaluationTopic || strings.Contains(string(ev.Data), "Verified") {
			t.Fatal(ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing event")
	}
	h, e = c.Health(ctx, pid)
	if e != nil || h.Latest == nil || h.Latest.ID != job.ID || len(h.History) != 1 || len(h.Latest.Results) > 0 {
		t.Fatal(e, h)
	}
	st, _ := s.store.routingState(pid)
	// Use the same stored trial as a baseline for a degraded repeat.
	degraded := run
	degraded.Score = 0
	degraded.Status = "failed"
	degraded.Passed = false
	degraded.Checks = append([]spec.Check(nil), run.Checks...)
	degraded.Checks[0].Passed = false
	regression := spec.EvaluationRun{ProjectID: pid, Policy: job.Policy}
	verdict, e := s.evaluationResult(&regression, degraded)
	regression.Results = append(regression.Results, verdict)
	tallyEvaluation(&regression)
	if e != nil || verdict.Passed || regression.Regressions != 1 || verdict.Comparison == nil || verdict.Comparison.ScoreDelta >= 0 {
		t.Fatal(e, verdict)
	}
	st.Doc.Description = "New revision"
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	h, e = c.Health(ctx, pid)
	if e != nil || h.Latest != nil {
		t.Fatal("stale reliability", e)
	}
	second, e := c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: v.Revision})
	if e != nil {
		t.Fatal(e)
	}
	next := awaitEvaluation(t, c, pid, second.ID)
	if next.Status != "passed" || next.Results[0].PreviousRevision != job.Revision || next.Results[0].Previous.ID != run.ID || next.Regressions != 0 {
		t.Fatal(next)
	}
	changed, e := c.SaveScenario(ctx, pid, spec.ScenarioChange{Base: v.TestsVersion, Name: "review", Document: strings.Replace(simulationCase, "contains: Verified", "contains: Missing", 1)})
	if e != nil {
		t.Fatal(e)
	}
	last, e := c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: changed.Revision})
	if e != nil {
		t.Fatal(e)
	}
	last = awaitEvaluation(t, c, pid, last.ID)
	if last.Status != "failed" || last.Reliability != 0 || last.Results[0].Previous != nil {
		t.Fatal(last)
	}
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: changed.Revision, EvaluationID: last.ID, Agent: "manager", Reason: "Improve failed review", Instructions: "Include missing details."})
	if e != nil || q.EvaluationID != last.ID {
		t.Fatal(e, q)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "failed" {
		t.Fatal("incorrect repair accepted", q)
	}
	h, e = c.Health(ctx, pid)
	if e != nil || h.PendingProposals != 1 {
		t.Fatal(h, e)
	}
}
func TestEvaluationSchedule(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	st.Doc.Evaluations = map[string]spec.Evaluation{"default": {Name: "Default", Schedule: "daily", Repetitions: 2}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	h, e := c.Health(ctx, pid)
	if e != nil || h.NextRun == "" || h.ApprovalRequired {
		t.Fatal(h, e)
	}
	due := func() {
		if _, e := s.store.db.Exec("UPDATE system_evaluation_schedules SET next_at=1 WHERE project_id=?", pid); e != nil {
			t.Fatal(e)
		}
		s.dispatchEvaluations(ctx, time.Now())
		s.dispatchEvaluations(ctx, time.Now())
	}
	due()
	h, e = c.Health(ctx, pid)
	if e != nil || len(h.History) != 1 {
		t.Fatal(h, e)
	}
	job := awaitEvaluation(t, c, pid, h.History[0].ID)
	if job.Origin != "schedule" || job.Revision != v.Revision || job.Passed != 2 || job.Results[0].Run.ID == job.Results[1].Run.ID {
		t.Fatal(job)
	}
	st.Doc.Evaluations["default"] = spec.Evaluation{Name: "Default", Schedule: "daily", Repetitions: 2, Mode: "simulated"}
	v = applyOffice(t, c, pid, systemJSON(st.Doc))
	due()
	h, e = c.Health(ctx, pid)
	if e != nil || len(h.History) != 1 || !h.ApprovalRequired {
		t.Fatal(h, e)
	}
	if _, e = c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: v.Revision}); e == nil {
		t.Fatal("missing consent")
	}
	h, e = c.SetEvaluationConsent(ctx, pid, spec.EvaluationRequest{Base: v.Revision, AllowModels: true})
	if e != nil || h.ApprovalRequired {
		t.Fatal(e, h)
	}
	st.Doc.Description = "Consent expires"
	applyOffice(t, c, pid, systemJSON(st.Doc))
	due()
	h, e = c.Health(ctx, pid)
	if e != nil || len(h.History) != 1 || !h.ApprovalRequired {
		t.Fatal(h, e)
	}
	st.Doc.Evaluations = nil
	applyOffice(t, c, pid, systemJSON(st.Doc))
	h, e = c.Health(ctx, pid)
	if e != nil || h.NextRun != "" {
		t.Fatal(e, h)
	}
}
func TestEvaluationLimitsAndCancel(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	job, e := c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: list.Revision})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.CancelEvaluation(ctx, pid, job.ID); e != nil {
		t.Fatal(e)
	}
	job = awaitEvaluation(t, c, pid, job.ID)
	if job.Status != "cancelled" {
		t.Fatal(job)
	}
	if _, e = c.CancelEvaluation(ctx, pid, job.ID); e == nil {
		t.Fatal("cancelled twice")
	}
	if _, e = s.store.db.Exec("UPDATE system_evaluations SET status='running' WHERE id=?", job.ID); e != nil {
		t.Fatal(e)
	}
	// A helper process opening the same database is not a server restart.
	if e = s.store.migrateProjectSystems(); e != nil {
		t.Fatal(e)
	}
	var status string
	if e = s.store.db.QueryRow("SELECT status FROM system_evaluations WHERE id=?", job.ID).Scan(&status); e != nil || status != "running" {
		t.Fatal(e, status)
	}
	if e = s.store.recoverSystemRuns(); e != nil {
		t.Fatal(e)
	}
	job, e = c.Evaluation(ctx, pid, job.ID)
	if e != nil || job.Status != "interrupted" {
		t.Fatal(e, job)
	}
	minScore := 90
	cost := 0.5
	policy := spec.Evaluation{Thresholds: &spec.Thresholds{MinimumScore: &minScore, MaximumCostUSD: &cost, MaximumDuration: "1s"}}
	r := spec.SimulationRun{Score: 90, Status: "failed", CostUSD: 0.51, StartedAt: "2026-01-01T10:00:00Z", UpdatedAt: "2026-01-01T10:00:02Z", Checks: []spec.Check{{Critical: true}}}
	if bad := evaluationProblems(policy, r); len(bad) != 3 {
		t.Fatal(bad)
	}
	r.CostUSD = .5
	r.UpdatedAt = "2026-01-01T10:00:01Z"
	r.Checks[0].Critical = false
	if bad := evaluationProblems(policy, r); len(bad) != 0 {
		t.Fatal(bad)
	}
}
func TestCaptureSystemExecution(t *testing.T) {
	s, pid, c, m, f, _ := runtimeFixture(t)
	ctx := t.Context()
	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	x, e := c.Receive(ctx, pid, "input", "inbox", "Check file alice@example.com with token=PRIVATE")
	if e != nil {
		t.Fatal(e)
	}
	work := oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "delegate", To: "files", Parent: x.ID, Message: "Check files", Key: "work"})
	oneInteraction(t, s, pid, interactionActor{agent: f}, spec.Input{Action: "reply", Parent: work.ID, Message: "Done", Key: "response"})
	oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "reply", Parent: x.ID, Message: "Verified", Key: "final"})
	draft, e := c.CaptureScenario(ctx, pid, spec.CaptureRequest{TraceID: x.TraceID, Expected: "Verified"})
	if e != nil || len(draft.Scenario.Script) != 3 || strings.Contains(systemJSON(draft), "PRIVATE") || strings.Contains(systemJSON(draft), "example.com") {
		t.Fatal(e, draft)
	}
	if _, e = c.CaptureScenario(ctx, pid, spec.CaptureRequest{TraceID: "other"}); e == nil {
		t.Fatal("unknown trace")
	}
	byID, e := c.CaptureScenario(ctx, pid, spec.CaptureRequest{AgentID: f.ID, ExecutionID: work.ExecutionID, Expected: "Verified"})
	if e != nil || systemJSON(byID) != systemJSON(draft) {
		t.Fatal(e, byID)
	}
	scenarios, e := c.Scenarios(ctx, pid, 0)
	if e != nil || len(scenarios.Scenarios) != 0 {
		t.Fatal("capture changed the project", e)
	}
	run, e := c.Simulate(ctx, pid, spec.SimulationRequest{Scenario: "replay", Document: systemJSON(draft.Scenario)})
	if e != nil {
		t.Fatal(e)
	}
	run = awaitSim(t, c, pid, run.ID)
	if !run.Passed {
		t.Fatal(run)
	}
	if _, e = c.CaptureScenario(ctx, pid, spec.CaptureRequest{TraceID: run.Trace[0].TraceID}); e == nil {
		t.Fatal("captured a simulation")
	}
	if _, e = s.store.db.Exec(insertActivity, "chat", pid, m.ID, 0, "conversation.inbound", systemNow(), systemJSON(sdk.ActivityMetadata{Source: "app", ActivityContract: sdk.ActivityContract{Contract: "conversation", Version: 1}, TraceID: x.TraceID})); e != nil {
		t.Fatal(e)
	}
	meta, e := c.CaptureScenario(ctx, pid, spec.CaptureRequest{ActivityID: "chat"})
	if e != nil || meta.Scenario.Input.Message != "" || len(meta.Scenario.Script) != 0 {
		t.Fatal("metadata must not infer private content", e, meta)
	}
}
func TestEvaluationMCPAndArchitect(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.systemCheckpoint(pid, 1, "Review")
	a := st.Rows["manager"]
	if s.architect(a, pid) {
		t.Fatal("implicit architect")
	}
	st.Doc.EvaluationAccess = &spec.EvaluationAccess{Architects: []string{"manager"}}
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"instructions"}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	if !s.architect(a, pid) || s.architect(st.Rows["files"], pid) {
		t.Fatal("architect role")
	}
	for _, tool := range evaluationTools(true) {
		rpc := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool.Name, "arguments": map[string]any{}}}
		b, e := s.scopeProjectGatewayRequest([]byte(systemJSON(rpc)), pid)
		if e != nil {
			t.Fatal(e)
		}
		if tool.Name == "system_health" {
			w := httptest.NewRecorder()
			if !s.interceptRuntimeMCP(w, httptest.NewRequest("POST", "/", nil), &Agent{Kind: "platform_helper", UserID: 1}, pid, b) || !strings.Contains(w.Body.String(), "pending_proposals") {
				t.Fatal(w.Body.String())
			}
		}
	}
	var rpc systemRPC
	if e := json.Unmarshal([]byte(`{"method":"tools/call","params":{"name":"system_health","arguments":{}}}`), &rpc); e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	s.evaluationRPC(w, httptest.NewRequest("POST", "/", nil), nil, rpc, pid, st.Rows["files"])
	if !strings.Contains(w.Body.String(), "isError") {
		t.Fatal(w.Body.String())
	}
	if _, e := s.propose(t.Context(), pid, 1, a, spec.ProposalInput{Base: v.Revision, Agent: "files", Instructions: "test", Reason: "other"}); e == nil {
		t.Fatal("unlinked cross-agent edit")
	}
}

func TestEvaluationAppCaptureAndTrigger(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	ctx := t.Context()
	id := seedInstallWithBindings(t, s, "storage", sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "storage", Version: "0.1.0", Requires: sdk.Requires{Permissions: []sdk.Permission{sdk.PermInstancesWrite}}, Provides: sdk.Provides{MCPTools: []sdk.MCPToolSpec{{Name: "list", Description: "List files"}}}}, nil)
	if _, err := s.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", pid, id); err != nil {
		t.Fatal(err)
	}
	if err := s.registerAppMCP(id); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.store.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}

	st, _ := s.store.routingState(pid)
	doc := strings.Replace(officeTest, "proactivity: 0", "capabilities: [files]", 1) + `capabilities: {files: {}}
bindings:
  capabilities:
    files: {type: app, name: storage}
evaluation_access: {app_triggers: [files]}
scenarios: ` + systemJSON(st.Doc.Scenarios)
	v := applyOffice(t, c, pid, doc)
	agent := st.Rows["files"].ID
	exec("INSERT OR REPLACE INTO app_agent_bindings(install_id,agent_id,enabled) VALUES(?,?,1)", id, agent)
	call := func(want int, field string, in any) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/apps/callback/system", strings.NewReader(systemJSON(map[string]any{"project_id": pid, field: in})))
		req.Header.Set("X-Apteva-App-Install-ID", itoa64(id))
		req.Header.Set("X-User-ID", "1")
		w := httptest.NewRecorder()
		s.handleAppCallback(w, req)
		if w.Code != want {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	call(403, "evaluation", spec.EvaluationRequest{Base: v.Revision - 1})
	call(403, "evaluation", spec.EvaluationRequest{AllowModels: true})
	var job spec.EvaluationReceipt
	raw := call(200, "evaluation", spec.EvaluationRequest{})
	if json.Unmarshal([]byte(raw), &job) != nil || job.Revision != v.Revision || strings.Contains(raw, "policy") {
		t.Fatal(raw)
	}
	if r := awaitEvaluation(t, c, pid, job.ID); r.Status != "passed" || r.InstallID != id {
		t.Fatal(r)
	}
	input := spec.CaptureRequest{AgentID: agent, ExecutionID: "ex", Message: "List files", Reply: "Listed", Expected: "Listed"}
	call(403, "capture", input)
	exec("INSERT INTO agent_event_executions(agent_id,project_id,source_app,source_install_id,source_event_id,core_event_id,core_execution_id,payload_hash,created_at) VALUES(?,?,'storage',?,'event','core','ex','hash',?)", agent, pid, id, systemNow())
	exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES('call',?,'main','tool.call',?,?)", agent, systemNow(), `{"name":"storage_list","execution_id":"ex","args":"PRIVATE"}`)
	exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES('result',?,'main','tool.result',?,?)", agent, systemNow(), `{"name":"storage_list","execution_id":"ex","result":"PRIVATE","success":true}`)
	raw = call(200, "capture", input)
	var draft spec.CapturedScenario
	if json.Unmarshal([]byte(raw), &draft) != nil || strings.Contains(raw, "PRIVATE") || draft.Scenario.Mocks["storage_list"].Capability != "files" {
		t.Fatal(raw)
	}
	test, e := c.Simulate(ctx, pid, spec.SimulationRequest{Scenario: "check", Document: systemJSON(draft.Scenario)})
	if e != nil {
		t.Fatal(e)
	}
	if r := awaitSim(t, c, pid, test.ID); !r.Passed || len(r.Tools) != 1 {
		t.Fatal(r)
	}
	if _, e = c.SaveScenario(ctx, pid, spec.ScenarioChange{CreateOnly: true, Name: "review", Base: v.TestsVersion, Document: systemJSON(draft.Scenario)}); e == nil {
		t.Fatal("overwrote a scenario")
	}
	exec("UPDATE agent_event_executions SET source_install_id=999 WHERE core_execution_id='ex'")
	call(403, "capture", input)
	exec("UPDATE app_agent_bindings SET enabled=0 WHERE install_id=?", id)
	call(403, "evaluation", spec.EvaluationRequest{})
}

func TestEvaluationRepairBlockedDelegation(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	check := func(revision int) spec.EvaluationRun {
		t.Helper()
		v, e := c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: revision})
		if e != nil {
			t.Fatal(e)
		}
		return awaitEvaluation(t, c, pid, v.ID)
	}
	if check(list.Revision).Status != "passed" {
		t.Fatal("initial baseline")
	}
	st, _ := s.store.routingState(pid)
	st.Doc.EvaluationAccess = &spec.EvaluationAccess{Architects: []string{"manager"}}
	st.Doc.Evaluations = map[string]spec.Evaluation{"default": {Name: "Default", Repetitions: 2}}
	st.Doc.Evolution = &spec.Evolution{Mode: "approval", AllowedChanges: []string{"communication", "instructions"}}
	fixed := systemJSON(st.Doc)
	m := st.Doc.Agents["manager"]
	m.Communication = nil
	st.Doc.Agents["manager"] = m
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	job := check(v.Revision)
	if job.Status != "failed" || job.Regressions != 1 || job.Completed != 2 || job.Results[0].Run.Status != "failed" {
		t.Fatal(job)
	}
	state, _ := s.store.systemCheckpoint(pid, 1, "review")
	actor := state.Rows["manager"]
	other, e := s.propose(ctx, pid, 1, actor, spec.ProposalInput{Base: v.Revision, Agent: "files", Instructions: "Check files again.", Reason: "Proposed fix", EvaluationID: job.ID})
	if e != nil {
		t.Fatal(e)
	}
	action := func(q spec.Proposal, allow bool) string {
		t.Helper()
		b := []byte(systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "system_proposal_test", "arguments": map[string]any{"id": q.ID, "version": q.Version, "allow_models": allow}}}))
		var rpc systemRPC
		if e := json.Unmarshal(b, &rpc); e != nil {
			t.Fatal(e)
		}
		w := httptest.NewRecorder()
		if !s.proposalRPC(w, httptest.NewRequest("POST", "/", nil), b, rpc, pid, actor) {
			t.Fatal("missing architect action")
		}
		return w.Body.String()
	}
	// New instructions need the real model, and only a person may pay for that.
	if !strings.Contains(action(other, true), "isError") || !strings.Contains(action(other, false), "isError") {
		t.Fatal("architect requested model charges")
	}
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: v.Revision, Reason: "Restore manager delegation", Document: fixed, EvaluationID: job.ID})
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(action(q, false), "isError") {
		t.Fatal("tested someone else's draft")
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" || q.Automatic || len(q.Comparisons) != 2 || q.Comparisons[0].Comparison.ScoreDelta <= 0 {
		t.Fatal(q)
	}
	if h, e := c.Health(ctx, pid); e != nil || h.Revision != v.Revision {
		t.Fatal("premature deployment", e)
	}
	q, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version})
	if e != nil || q.Deployed != v.Revision+1 {
		t.Fatal(e, q)
	}
	if r := check(q.Deployed); r.Status != "passed" || r.Reliability != 100 || r.Regressions != 0 {
		t.Fatal(r)
	}
}
