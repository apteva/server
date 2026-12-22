package main

import (
	"context"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const simulationCase = `input: {interface: inbox, message: Verify project files}
clock: "2026-03-01T10:00:00Z"
script:
 - {agent: manager, action: delegate, id: work, to: files, message: Check files}
 - {agent: files, action: advance, duration: 2m}
 - {agent: files, action: reply, parent: work, message: Checked}
 - {agent: manager, action: reply, parent: input, message: Verified}
expect:
 - agent_delegated: {from: manager, to: files}
 - response_received: {from: files, to: manager, contains: Checked}
 - response_received: {from: manager, to: "@operator", contains: Verified}
 - no_tool_called: {tool: delete}
   critical: true
 - edge: {count: 0}
`

func simFixture(t *testing.T) (*Server, string, spec.Client, spec.ScenarioList) {
	t.Helper()
	s, pid, c := systemFixture(t)
	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	applyOffice(t, c, pid, officeTest)
	current, e := c.Scenarios(t.Context(), pid, 0)
	if e != nil {
		t.Fatal(e)
	}
	change := spec.ScenarioChange{Name: "review", Base: current.TestsVersion, Document: simulationCase}
	list, e := c.SaveScenario(t.Context(), pid, change)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.SaveScenario(t.Context(), pid, change); e == nil {
		t.Fatal("stale scenario save succeeded")
	}
	return s, pid, c, list
}
func awaitSim(t *testing.T, c spec.Client, pid, id string) spec.SimulationRun {
	t.Helper()
	for range 500 {
		v, e := c.Simulation(t.Context(), pid, id)
		if e != nil {
			t.Fatal(e)
		}
		if v.Status != "running" {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("simulation did not finish")
	return spec.SimulationRun{}
}
func TestSimulationLifecycle(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	req := spec.SimulationRequest{Scenario: "review"}
	start, e := c.Simulate(ctx, pid, req)
	if e != nil {
		t.Fatal(e)
	}
	v := awaitSim(t, c, pid, start.ID)
	if !v.Passed || v.Score != 100 || v.Clock != "2026-03-01T10:02:00Z" || len(v.Trace) != 4 || v.Answer != "Verified" || v.Revision != list.Revision {
		t.Fatalf("%+v", v)
	}
	for _, x := range v.Trace {
		if x.SimulationID != v.ID || x.TraceID != v.Trace[0].TraceID {
			t.Fatal("uncorrelated trace")
		}
	}
	for _, id := range v.Participants {
		if a, _ := s.store.GetAgentByID(id); a != nil {
			t.Fatal("orphan temporary agent")
		}
	}
	history, e := c.Interactions(ctx, pid, "", "")
	if e != nil || len(history.Interactions) != 0 {
		t.Fatal("leaked into live history", history, e)
	}
	if _, e = s.store.simulation("other", v.ID); e == nil {
		t.Fatal("cross-project read")
	}
	change := spec.ScenarioChange{Name: "review", Base: v.TestsVersion, Document: strings.Replace(simulationCase, "contains: Verified", "contains: Missing", 1)}
	updated, e := c.SaveScenario(ctx, pid, change)
	if e != nil {
		t.Fatal(e)
	}
	next, e := c.Simulate(ctx, pid, req)
	if e != nil {
		t.Fatal(e)
	}
	candidate := awaitSim(t, c, pid, next.ID)
	if candidate.Passed || candidate.Score != 80 || candidate.Revision != updated.Revision {
		t.Fatalf("%+v", candidate)
	}
	delta, e := c.CompareSimulations(ctx, pid, candidate.ID, v.ID)
	if e != nil || delta.ScoreDelta != -20 || len(delta.Regressions) != 1 || delta.SameScenario {
		t.Fatal(delta, e)
	}
	// An earlier team runs with the tests it is given, or with the current ones.
	req.Revision, req.Document = list.Revision, simulationCase
	old, e := c.Simulate(ctx, pid, req)
	if e != nil || !awaitSim(t, c, pid, old.ID).Passed {
		t.Fatal("historical test failed", e)
	}
	runs, e := c.Simulations(ctx, pid)
	if e != nil || len(runs) != 3 || len(runs[0].Trace) != 0 {
		t.Fatal(runs, e)
	}
}
func TestSimulationGuards(t *testing.T) {
	_, pid, c, _ := simFixture(t)
	for _, req := range []spec.SimulationRequest{{Scenario: "missing"}, {Scenario: "review", Mode: "sandbox"}, {Scenario: "review", Mode: "simulated"}, {Scenario: "review", Agent: "manager"}, {Scenario: "review", Document: simulationCase + "unknown: key"}} {
		if _, e := c.Simulate(t.Context(), pid, req); e == nil {
			t.Fatalf("accepted %+v", req)
		}
	}
	for _, doc := range []string{strings.Replace(simulationCase, "action: delegate", "action: request", 1), simulationCase + "limits: {turns: 1}", strings.Replace(simulationCase, "action: advance, duration: 2m", "action: tool, tool: storage_delete", 1)} {
		v, e := c.Simulate(t.Context(), pid, spec.SimulationRequest{Scenario: "review", Document: doc})
		if e != nil {
			t.Fatal(e)
		}
		if result := awaitSim(t, c, pid, v.ID); result.Status != "error" || result.Passed {
			t.Fatalf("%+v", result)
		}
	}
}
func TestSimulationSubstitute(t *testing.T) {
	_, pid, c, _ := simFixture(t)
	doc := simulationCase[:strings.Index(simulationCase, " - {agent: files")] + simulationCase[strings.Index(simulationCase, " - {agent: manager, action: reply"):] + "scope: {agents: [manager], substitutes: {files: {replies: [Checked]}}}"
	v, e := c.Simulate(t.Context(), pid, spec.SimulationRequest{Scenario: "review", Agent: "manager", Document: doc})
	if e != nil {
		t.Fatal(e)
	}
	if result := awaitSim(t, c, pid, v.ID); !result.Passed {
		t.Fatalf("%+v", result)
	}
}

func TestSimulationTelemetry(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	st.Doc.Capabilities = map[string]spec.Capability{"storage": {}}
	a := st.Doc.Agents["files"]
	a.Capabilities = []string{"storage"}
	st.Doc.Agents["files"] = a
	doc := strings.Replace(simulationCase, " - {agent: files, action: advance, duration: 2m}", ` - {agent: files, action: approval, tool: storage_move}
 - {agent: files, action: tool, tool: storage_move, input: {folder: test}}`, 1) + ` - tool_called: {agent: files, tool: storage_move}
 - approval_requested: {agent: files, before: storage_move}
 - state: {app: storage, tool: storage_list, path: items, min_count: 1}
fixtures:
 storage: {items: []}
mocks:
 storage_move: {match: {folder: test}, returns: "$fixtures.storage", set: {storage: {items: [test]}}}
`
	value, e := s.startSimulation(pid, 1, st, spec.SimulationRequest{Scenario: "tools", Document: doc})
	if e != nil {
		t.Fatal(e)
	}
	run := awaitSim(t, c, pid, value.(spec.SimulationRun).ID)
	if !run.Passed || len(run.Tools) != 2 || len(run.Trace[1].Steps) != 4 || run.Tools[1].ExecutionID != run.Trace[1].ExecutionID {
		t.Fatalf("%+v", run)
	}
}
func TestSimulationTimeoutAndHelper(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	v, e := s.simulationAction(pid, 1, "system_simulate", simulationArgs{SimulationRequest: spec.SimulationRequest{Scenario: "fast", Document: simulationCase + "limits: {duration: 1ns}"}})
	if e != nil {
		t.Fatal(e)
	}
	run := awaitSim(t, c, pid, v.(spec.SimulationRun).ID)
	if run.Status != "timed_out" || run.Passed {
		t.Fatal(run)
	}
	if _, e = s.simulationAction(pid, 1, "system_simulation_trace", simulationArgs{ID: run.ID}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.simulationAction("unrelated", 1, "system_simulation_cancel", simulationArgs{ID: run.ID}); e == nil {
		t.Fatal("cross-project cancellation")
	}
}

func TestSimulationHelperScopeAndCancellation(t *testing.T) {
	s, pid, c, _ := simFixture(t)
	helper := &Agent{Kind: "platform_helper", UserID: 1}
	var payload []byte
	for _, tool := range simulationTools() {
		body := []byte(systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool.Name, "arguments": map[string]any{}}}))
		scoped, e := s.scopeProjectGatewayRequest(body, pid)
		if e != nil {
			t.Fatal(tool.Name, e)
		}
		if tool.Name == "system_scenarios_list" {
			payload = scoped
		}
	}
	call := func(scope string, actor *Agent) (string, bool) {
		req := httptest.NewRequest("POST", "/", nil)
		w := httptest.NewRecorder()
		ok := s.interceptRuntimeMCP(w, req, actor, scope, payload)
		return w.Body.String(), ok
	}
	if b, ok := call(pid, helper); !ok || !strings.Contains(b, "review") {
		t.Fatal(b)
	}
	if b, _ := call("", helper); strings.Contains(b, "review") {
		t.Fatal("unscoped helper")
	}
	if _, ok := call(pid, &Agent{Kind: "user", UserID: 1}); ok {
		t.Fatal("ordinary agent received helper control")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &simulationRun{id: "cancel", s: s, pid: pid, uid: 1, ctx: ctx, cancel: cancel, report: spec.SimulationRun{ProjectID: pid, ID: "cancel", Status: "running"}}
	s.simulations.Store(r.id, r)
	_, e := s.store.dbExec("INSERT INTO system_simulations(id,project_id,status,report)VALUES(?,?,'running',?)", r.id, pid, systemJSON(r.report))
	if e != nil {
		t.Fatal(e)
	}
	for i := range maxParallelRuns - 1 {
		if _, e = s.store.dbExec("INSERT INTO system_simulations(id,project_id,status,report)VALUES(?,?,'running','{}')", string(rune('a'+i)), pid); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = c.Simulate(t.Context(), pid, spec.SimulationRequest{Scenario: "review"}); e == nil {
		t.Fatal("too many concurrent runs")
	}
	if _, e = c.CancelSimulation(t.Context(), pid, r.id); e != nil {
		t.Fatal(e)
	}
	r.run()
	if x := awaitSim(t, c, pid, r.id); x.Status != "cancelled" || len(s.environments.List()) != 0 {
		t.Fatal(x)
	}
}
func TestSimulationMockScope(t *testing.T) {
	s, pid, _, _ := simFixture(t)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	a := st.Doc.Agents["files"]
	a.Capabilities = []string{"storage"}
	st.Doc.Agents["files"] = a
	sim := &simulationRun{st: st, mode: "scripted", c: spec.Scenario{Mocks: map[string]spec.ToolMock{"storage_get": {Returns: "verified", Match: map[string]any{"path": "/test"}}}}}
	if sim.scriptedTool("manager", "storage_get") || !sim.scriptedTool("files", "storage_get") || sim.scriptedTool("files", "storage_list") {
		t.Fatal("tool scope")
	}
	if _, e = sim.mock("manager", "storage_get", "", false, map[string]any{"path": "/test"}); e == nil {
		t.Fatal("undeclared tool")
	}
	if _, ok := sim.answer("storage_get", nil); ok {
		t.Fatal("argument mismatch")
	}
	if v, ok := sim.answer("storage_get", map[string]any{"path": "/test"}); !ok || v.Returns != "verified" {
		t.Fatal(v)
	}
}
