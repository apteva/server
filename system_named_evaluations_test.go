package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNamedEvaluationsLifecycle(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	d := st.Doc
	d.Scenarios["second"] = d.Scenarios["review"]
	d.Scenarios["skip"] = d.Scenarios["review"]
	d.Evaluations = map[string]spec.Evaluation{
		"review":  {Name: "Review", Scenarios: spec.ScenarioSelector{"review", "second"}, Schedule: "daily"},
		"cost":    {Name: "Cost", Scenarios: spec.ScenarioSelector{"review"}, Schedule: "daily", Mode: "simulated"},
		"quality": {Name: "Quality", Schedule: "hourly", Mode: "simulated"},
		"old":     {Name: "Old", Archived: true, Schedule: "daily"},
	}
	v := applyOffice(t, c, pid, systemJSON(d))
	h, e := c.Health(ctx, pid)
	if e != nil || len(h.Schedules) != 3 || len(h.Evaluations) != 4 || !h.Schedules["quality"].ApprovalRequired {
		t.Fatal(e, h)
	}
	h, e = c.SetEvaluationConsent(ctx, pid, spec.EvaluationRequest{Key: "cost", Base: v.Revision, AllowModels: true})
	if e != nil || h.Schedules["cost"].ApprovalRequired || !h.Schedules["quality"].ApprovalRequired {
		t.Fatal(e, h)
	}
	for _, key := range []string{"", "old", "missing", "cost"} {
		if _, err := c.Evaluate(ctx, pid, spec.EvaluationRequest{Key: key, Base: v.Revision}); err == nil {
			t.Fatalf("allowed %q", key)
		}
	}
	job, e := c.Evaluate(ctx, pid, spec.EvaluationRequest{Key: "review", Base: v.Revision})
	if e != nil {
		t.Fatal(e)
	}
	r := awaitEvaluation(t, c, pid, job.ID)
	if r.Key != "review" || r.Passed != 2 || r.Total != 2 || r.Results[0].Scenario != "review" || r.Results[1].Scenario != "second" {
		t.Fatal(r)
	}
	due := h.Schedules["review"].NextRun
	firstID := r.ID
	d.Evaluations["copy"] = spec.Evaluation{Name: "Copy", Scenarios: spec.ScenarioSelector{"review"}}
	v = applyOffice(t, c, pid, systemJSON(d))
	h, e = c.Health(ctx, pid)
	if e != nil || h.Schedules["review"].NextRun != due || !h.Schedules["cost"].ApprovalRequired {
		t.Fatal(e, h)
	}
	job, e = c.Evaluate(ctx, pid, spec.EvaluationRequest{Key: "copy", Base: v.Revision})
	if e != nil {
		t.Fatal(e)
	}

	duplicate := awaitEvaluation(t, c, pid, job.ID)
	if duplicate.Passed != 1 || duplicate.Results[0].Previous != nil {
		t.Fatal("cross-suite comparison", duplicate)
	}
	d.Description = "A later version of the team"
	v = applyOffice(t, c, pid, systemJSON(d))
	job, e = c.Evaluate(ctx, pid, spec.EvaluationRequest{Key: "review", Base: v.Revision})
	if e != nil {
		t.Fatal(e)
	}
	r = awaitEvaluation(t, c, pid, job.ID)
	if r.Baseline == nil || r.Baseline.ID != firstID {
		t.Fatal("missing comparison", r)
	}
	d.Evaluations["review"] = spec.Evaluation{Name: "Retired", Archived: true}
	applyOffice(t, c, pid, systemJSON(d))
	h, e = c.Health(ctx, pid)
	if e != nil || len(h.Schedules) != 2 || len(h.History) != 3 || h.History[2].Policy.Name != "Review" {
		t.Fatal(e, h)
	}
}
func TestNamedEvaluationGate(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.routingState(pid)
	d := st.Doc
	zero := 0.0
	d.Evaluations = map[string]spec.Evaluation{
		"a": {Name: "One", Repetitions: 2},
		"b": {Name: "Two", Thresholds: &spec.Thresholds{MaximumCostUSD: &zero}},
	}
	d.Evolution = &spec.Evolution{Mode: "approval", Verification: &spec.Verification{Evaluations: []string{"a", "b"}}}
	v := applyOffice(t, c, pid, systemJSON(d))
	d.Description = "Handles routine requests"
	q, err := c.Propose(t.Context(), pid, spec.ProposalInput{Base: v.Revision, Document: systemJSON(d), Reason: "Test overlap"})
	if err != nil {
		t.Fatal(err)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" || len(q.Comparisons) != 2 || !slices.Equal(q.Comparisons[0].Evaluations, []string{"a", "b"}) {
		t.Fatal(q)
	}
	d.Evaluations["a"] = spec.Evaluation{Name: "One", Archived: true}
	if d.Validate() == nil {
		t.Fatal("archived gate accepted")
	}
}
func TestLegacyEvaluationScheduleMigration(t *testing.T) {
	s, pid, _, _ := simFixture(t)
	db := s.store.db
	_, err := db.Exec(`DROP TABLE system_evaluation_schedules;CREATE TABLE system_evaluation_schedules(project_id TEXT PRIMARY KEY,owner INTEGER,next_at INTEGER,consent_revision INTEGER);`)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Unix()
	if _, err = db.Exec("INSERT INTO system_evaluation_schedules VALUES(?,?,?,?)", pid, 1, at, 4); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.store.migrateEvaluationSchedules(); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM system_evaluation_schedules WHERE evaluation_key='default' AND project_id=? AND next_at=? AND owner=1 AND consent_revision=4", pid, at).Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
}
func TestHelperProposesNamedEvaluations(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.routingState(pid)
	d := st.Doc
	d.Evaluations = map[string]spec.Evaluation{"daily": {Name: "Daily", Schedule: "daily"}}
	actor := &Agent{Kind: "platform_helper", UserID: 1, ID: 42}
	propose := func() (spec.Proposal, error) {
		return s.propose(t.Context(), pid, 1, actor, spec.ProposalInput{Base: st.Revision, Document: systemJSON(d), Reason: "Add daily tests"})
	}
	q, err := propose()
	if err != nil || q.Automatic || q.Status != "draft" {
		t.Fatal(err, q)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" {
		t.Fatal(q)
	}
	d.EvaluationAccess = &spec.EvaluationAccess{Architects: []string{"manager"}}
	if _, err = propose(); err == nil {
		t.Fatal("Helper changed architect permissions")
	}
}

func TestNamedScheduledDispatchAndGateConsent(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	d := st.Doc
	d.Evaluations = map[string]spec.Evaluation{
		"smoke": {Name: "Smoke", Schedule: "hourly"},
		"model": {Name: "Real manager", Mode: "simulated", Schedule: "daily"},
	}
	d.Evolution = &spec.Evolution{Mode: "approval", Verification: &spec.Verification{Evaluations: []string{"smoke", "model"}}}
	v := applyOffice(t, c, pid, systemJSON(d))
	if _, err := s.store.db.Exec("UPDATE system_evaluation_schedules SET next_at=1 WHERE project_id=?", pid); err != nil {
		t.Fatal(err)
	}
	s.dispatchEvaluations(ctx, time.Now())
	h, e := c.Health(ctx, pid)
	if e != nil || len(h.History) != 1 || h.History[0].Key != "smoke" {
		t.Fatal(e, h)
	}
	r := awaitEvaluation(t, c, pid, h.History[0].ID)
	if r.Status != "passed" || r.Origin != "schedule" {
		t.Fatal(r)
	}
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: v.Revision, Agent: "manager", Reason: "Review purchases", Instructions: "Classify requests."})
	if e != nil || !q.RequiresModels || !q.NamedOnly {
		t.Fatal(q, e)
	}
	if err := s.verifyProposal(&q, 1, false); err == nil {
		t.Fatal("model verification needs consent")
	}
	if h, e = c.Health(ctx, pid); e != nil || len(h.History) != 1 || !h.Schedules["model"].ApprovalRequired {
		t.Fatal(e, h)
	}
}

func TestNamedEvaluationHelperGateway(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.routingState(pid)
	st.Doc.Evaluations = map[string]spec.Evaluation{"spot": {Name: "Spot check", Scenarios: spec.ScenarioSelector{"review"}}}
	v := applyOffice(t, c, pid, systemJSON(st.Doc))
	call := func(tool string, args map[string]any) string {
		t.Helper()
		rpc := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}
		body, err := s.scopeProjectGatewayRequest([]byte(systemJSON(rpc)), pid)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		if !s.interceptRuntimeMCP(w, httptest.NewRequest("POST", "/", nil), &Agent{Kind: "platform_helper", UserID: 1}, pid, body) {
			t.Fatal("unhandled", tool)
		}
		return w.Body.String()
	}
	if text := call("system_health", map[string]any{}); !strings.Contains(text, "Spot check") {
		t.Fatal(text)
	}
	if text := call("system_evaluate", map[string]any{"base": v.Revision, "key": "spot"}); !strings.Contains(text, "running") {
		t.Fatal(text)
	}
	h, e := c.Health(t.Context(), pid)
	if e != nil || len(h.History) != 1 {
		t.Fatal(e, h)
	}
	r := awaitEvaluation(t, c, pid, h.History[0].ID)
	if r.Origin != "helper" || r.Key != "spot" || r.Status != "passed" {
		t.Fatal(r)
	}
	if text := call("system_evaluation_get", map[string]any{"id": r.ID}); !strings.Contains(text, "Spot check") {
		t.Fatal(text)
	}
}
