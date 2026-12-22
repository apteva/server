package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
	"strings"
	"testing"
)

func TestQualityPolicyDefaultsAndLimits(t *testing.T) {
	off := false
	d := spec.System{Quality: &spec.QualityPolicy{Model: "review", Criteria: []string{"correctness", "relevance"}, Rubric: "Respect the limit"}, Bindings: &spec.Bindings{Models: map[string]spec.Model{"review": {Provider: "local", Model: "reviewer"}}}, Evaluations: map[string]spec.Evaluation{"old": {Mode: "simulated"}, "new": {Mode: "simulated"}, "off": {Mode: "sandbox", Quality: &spec.QualityPolicy{Enabled: &off}}, "script": {Mode: "scripted"}}}
	defaultNewReviews(spec.System{Evaluations: map[string]spec.Evaluation{"old": {}}}, &d)
	q := evaluationReview(d, d.Evaluations["new"], spec.Scenario{})
	if q.Model.Model != "reviewer" || *q.Policy.MinimumScore != 80 || q.Policy.Rubric != "Respect the limit" || evaluationReview(d, d.Evaluations["old"], spec.Scenario{}) != nil || evaluationReview(d, d.Evaluations["script"], spec.Scenario{}) != nil || evaluationReview(d, d.Evaluations["off"], spec.Scenario{}).Policy != nil {
		t.Fatal(q, d.Evaluations)
	}
	if q.digest("case") == (*reviewPlan)(nil).digest("case") {
		t.Fatal("mixed judge and legacy baselines")
	}
	r := simulationRun{st: &systemState{Doc: d}, review: q, c: spec.Scenario{Judge: "Check the price"}, report: spec.SimulationRun{Trace: []spec.Interaction{{Action: "delegate", To: "finance", ExecutionID: "secretID"}}, Tools: []spec.SimulationTool{{Name: "lookup", ExecutionID: "secretID"}}}}
	evidence, err := r.reviewEvidence()
	if err != nil || !strings.Contains(evidence, "Check the price") || !strings.Contains(evidence, "Respect the limit") || !strings.Contains(evidence, "delegate") || !strings.Contains(evidence, "lookup") || strings.Contains(evidence, "secretID") {
		t.Fatal(evidence, err)
	}
	for _, bad := range []string{"PASS", "null", `{"scores":{"correctness":100},"explanation":"ok"}`, `{"scores":{"correctness":100,"relevance":null},"explanation":"ok"}`, `{"scores":{"correctness":100,"relevance":101},"explanation":"ok"}`, `{"scores":{"correctness":100,"relevance":100},"explanation":" "}`, `{"scores":{"correctness":100,"relevance":100},"explanation":"yes","passed":true}`} {
		if _, err := parseReview(bad, q.Policy); err == nil {
			t.Fatal(bad)
		}
	}
	good, err := parseReview(`{"scores":{"correctness":90,"relevance":70},"explanation":"Good decision"}`, q.Policy)
	if err != nil || !good.Passed || good.Score != 80 {
		t.Fatal(good, err)
	}
	weak, err := parseReview(`{"scores":{"correctness":90,"relevance":69},"explanation":"Missed a detail"}`, q.Policy)
	if err != nil || weak.Passed || weak.Score != 79.5 {
		t.Fatal(weak, err)
	}
	x := spec.SimulationRun{Status: "passed", Scenario: "mouse", Score: 100, Checks: []spec.Check{{Passed: true}}, Quality: good, Tokens: 70}
	if len(trialProblems(x, 100)) != 0 || trialResult(x).Quality != good {
		t.Fatal(x)
	}
	var report spec.EvaluationRun
	y := x
	y.Quality = weak
	for _, run := range []spec.SimulationRun{x, y} {
		report.Results = append(report.Results, spec.EvaluationResult{Scenario: run.Scenario, Run: trialResult(run)})
	}
	tallyEvaluation(&report)
	if len(trialProblems(y, 0)) == 0 || *report.MeanQuality != 79.75 || *report.MeanScore != 100 || report.Judged != 2 {
		t.Fatal(report)
	}
	delta := compareTrials(x, y)
	if len(delta.Regressions) != 0 || *delta.QualityDelta != -0.5 {
		t.Fatal("noise reported as a regression", delta)
	}
	poor := *weak
	poor.Score = 60
	y.Quality = &poor
	if len(compareTrials(x, y).Regressions) != 1 {
		t.Fatal("missed a real drop")
	}
	x.Checks = []spec.Check{{Critical: true}}
	if len(trialProblems(x, 0)) == 0 {
		t.Fatal("judge overrode critical failure")
	}
}

func TestQualityEvaluationPlanAndVerification(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, _ := s.store.routingState(pid)
	d := st.Doc
	minimum := 90
	d.Evaluations = map[string]spec.Evaluation{"one": {Name: "One", Mode: "simulated"}, "two": {Name: "Two", Mode: "simulated", Quality: &spec.QualityPolicy{MinimumScore: &minimum}}}
	applyOffice(t, c, pid, systemJSON(d))
	st, _ = s.store.routingState(pid)
	d = st.Doc
	if d.Evaluations["one"].Quality == nil {
		t.Fatal("missing saved review defaults")
	}
	q := &spec.Proposal{NamedOnly: true}
	q.Policy.Verification = &spec.Verification{Evaluations: []string{"one", "two"}, Repetitions: 1}
	suite, err := verificationSuite(d, q)
	if err != nil || len(suite) != 1 || *suite[0].review.Policy.MinimumScore != 90 {
		t.Fatal(suite, err)
	}
	candidate := d
	candidate.Scenarios = map[string]spec.Scenario{"review": d.Scenarios["review"], "added": d.Scenarios["review"]}
	q.TeamPlan = true
	q.Candidate = &candidate
	q.NewScenarios = []string{"added"}
	q.Policy.Verification.Mode = "simulated"
	suite, err = verificationSuite(d, q)
	if err != nil || len(suite) != 2 || suite[0].review == nil || suite[1].review == nil {
		t.Fatal("missing all-scenario gate", suite, err)
	}
	d.Evaluations["two"].Quality.Rubric = "Different rules"
	if _, err = verificationSuite(d, q); err == nil {
		t.Fatal("ignored conflicting rubrics")
	}
}

// Exercise the real environment, tracked event receipt, wait loop and score
// path with a stand-in Core, without any provider requests.
func TestQualityCoreProcess(t *testing.T) {
	if os.Getenv("APTEVA_TEST_JUDGE") != "1" {
		t.Skip("only used as a child Core")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"core_version":"test","uptime_seconds":1}`)
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID      string `json:"event_id"`
			Message string `json:"message"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || !strings.Contains(body.Message, "Check the price") || !strings.Contains(body.Message, "APPROVED") {
			http.Error(w, "missing evidence", 400)
			return
		}
		fmt.Fprintf(w, `{"events":{"accepted":[%q],"executions":{%q:"test-review"}}}`, body.ID, body.ID)
	})
	mux.HandleFunc("/threads/main/history", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") != "0" {
			fmt.Fprint(w, `{"entries":[],"next_cursor":1}`)
			return
		}
		fmt.Fprint(w, `{"entries":[{"role":"assistant","content":"{\"scores\":{\"correctness\":75},\"explanation\":\"The reason is incomplete.\"}"}],"next_cursor":1}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	if err := http.ListenAndServe("127.0.0.1:"+os.Getenv("API_PORT"), mux); err != nil {
		t.Fatal(err)
	}
}

func TestQualityEnvironmentReview(t *testing.T) {
	s, pid, _, _ := simFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s.agents.coreCmd = filepath.Join(t.TempDir(), "fake-core")
	if err := os.WriteFile(s.agents.coreCmd, []byte(fmt.Sprintf("#!/bin/sh\nexport APTEVA_TEST_JUDGE=1\nexec '%s' -test.run='^TestQualityCoreProcess$'\n", exe)), 0700); err != nil {
		t.Fatal(err)
	}
	createProviderSelectionFixture(t, s, 2, "OpenAI", pid, map[string]any{"OPENAI_API_KEY": "test", "model_large": "gpt-5.5", "model_medium": "gpt-5.5", "model_small": "gpt-5.5"})
	st, err := s.store.routingState(pid)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	p := spec.Evaluation{Mode: "simulated", Quality: &spec.QualityPolicy{Criteria: []string{"correctness"}}}
	c := st.Doc.Scenarios["review"]
	c.Judge = "Check the price"
	c.Expect = c.Expect[3:4] // deterministic no-delete check passes
	r := &simulationRun{s: s, pid: pid, uid: 1, id: "review", st: st, mode: "simulated", ctx: ctx, start: time.Now(), review: evaluationReview(st.Doc, p, c), c: c, report: spec.SimulationRun{Inputs: []spec.InputReceipt{{Number: 1}}, Answer: "APPROVED"}}
	if err := r.createEnvironment(); err != nil {
		t.Fatal(err)
	}
	defer s.environments.Destroy(r.env.ID)
	if err := r.score(); err != nil {
		t.Fatal(err)
	}
	if r.report.Passed || r.report.Score != 100 || r.report.Quality == nil || r.report.Quality.Score != 75 || r.report.Quality.Provider == "" || len(evaluationProblems(p.WithDefaults(), r.report)) != 1 {
		t.Fatal(r.report)
	}
}

func TestQualityReviewTool(t *testing.T) {
	s, pid, _, _ := simFixture(t)
	s.port = "5280"
	s.instanceSecret = "review-fixture"
	st, err := s.store.routingState(pid)
	if err != nil {
		t.Fatal(err)
	}
	criteria := []string{"correctness", "relevance"}
	p := spec.Evaluation{Mode: "simulated", Quality: &spec.QualityPolicy{Criteria: criteria}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &simulationRun{s: s, pid: pid, uid: 1, id: "review-only", st: st, ctx: ctx, mode: "simulated", start: time.Now(), review: evaluationReview(st.Doc, p, spec.Scenario{})}
	if err := r.createEnvironment(); err != nil {
		t.Fatal(err)
	}
	defer s.environments.Destroy(r.env.ID)
	s.simulations.Store(r.id, r)
	defer s.simulations.Delete(r.id)
	identity := func(alias string) *Agent {
		t.Helper()
		clone, err := s.SpawnAgentInEnvironment(r.env, EnvironmentAgentSpec{UserID: 1, Source: &Agent{ProjectID: pid, Name: alias, Config: "{}"}, Alias: alias, scripted: true, simulation: r})
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.store.GetAgentByID(clone.AgentID)
		if err != nil {
			t.Fatal(err)
		}
		cfg := map[string]any{}
		if err := r.configure(a, alias, cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.authorizeRuntimeMCPs(a, cfg); err != nil {
			t.Fatal(err)
		}
		if entries := mcpMaps(cfg["mcp_servers"]); len(entries) != 1 || entries[0]["name"] != systemMCPName {
			t.Fatal("missing private system MCP")
		}
		return a
	}
	judge := identity(judgeAlias)
	participant := identity("manager")
	call := func(a *Agent, name, thread string, args map[string]any) string {
		t.Helper()
		if args != nil {
			args["_apteva_caller_thread"] = thread
		}
		method := "tools/call"
		if name == "" {
			method = "tools/list"
		}
		body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": map[string]any{"name": name, "arguments": args}})
		req := httptest.NewRequest("POST", systemMCPPath+"?mcp_token="+s.systemToken(a), strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Apteva-Caller-Agent", itoa64(a.ID))

		w := httptest.NewRecorder()
		s.handleSystemMCP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	var catalog struct{ Result struct{ Tools []toolDef } }
	if err := json.Unmarshal([]byte(call(judge, "", "main", nil)), &catalog); err != nil {
		t.Fatal(err)
	}
	tools := catalog.Result.Tools
	if len(tools) != 1 || tools[0].Name != submitReviewTool || len(tools[0].InputSchema.Properties) != 3 || len(tools[0].InputSchema.Required) != 3 {
		t.Fatal(tools)
	}
	directive := reviewDirective(criteria)
	for _, key := range criteria {
		field := tools[0].InputSchema.Properties[key]
		if field.Type != "integer" || criterionGuidance[key] == "" || !strings.Contains(field.Description, criterionGuidance[key]) || !strings.Contains(directive, criterionGuidance[key]) {
			t.Fatal(field, directive)
		}
	}
	if strings.Contains(directive, "completeness") || strings.Contains(call(participant, "", "main", nil), submitReviewTool) {
		t.Fatal("unexpected criterion or reviewer tool exposure")
	}
	args := map[string]any{"correctness": 80, "relevance": 70, "explanation": "Partially off topic.", "_reason": "Score the response"}
	deny := func(a *Agent, name, thread string) {
		t.Helper()
		if out := call(a, name, thread, args); !strings.Contains(out, `"isError":true`) {
			t.Fatal(out)
		}
	}
	deny(judge, submitReviewTool, "main")
	r.ready.Store(true)
	deny(participant, submitReviewTool, "main")
	r.ready.Store(false)
	r.reviewing.Store(true)
	deny(judge, "system_send", "main")
	deny(judge, submitReviewTool, "other")
	args["correctness"] = 101
	deny(judge, submitReviewTool, "main")
	args["correctness"] = 80
	if out := call(judge, submitReviewTool, "main", args); !strings.Contains(out, "recorded") {
		t.Fatal(out)
	}
	args["relevance"] = 100
	deny(judge, submitReviewTool, "main")
	if q := r.submittedReview.Load(); q == nil || q.Score != 75 || q.Passed || q.Explanation != "Partially off topic." {
		t.Fatal(q)
	}
}
