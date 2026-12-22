package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const crmCase = `input: {agent: desk, message: Find the customer}
mocks:
  crm_lookup:
    responses:
      - {match: {number: 7}, returns: {name: Ada}}
      - {match: {number: 8}, fail: Not found}
expect:
  - response_received: {from: desk}
  - tool_called: {tool: crm_lookup, with: {number: 7}}
`

func TestSimulationUsesRealToolDefinitions(t *testing.T) {
	s, pid, c, _, calls, change := crmFixture(t, "CALL crm_lookup {\"number\": 7}")
	run := simulate(t, c, pid, spec.SimulationRequest{Document: crmCase})
	if !run.Passed || !strings.Contains(run.Answer, "Ada") || calls() != 0 || run.ToolVersions["crm"] == "" || len(run.Warnings) > 0 {
		t.Fatalf("%d %+v", calls(), run)
	}
	i := slices.IndexFunc(run.Tools, func(x spec.SimulationTool) bool { return x.Name == "crm_lookup" })
	if i < 0 || systemJSON(run.Tools[i].Arguments) != `{"number":7}` || !strings.Contains(run.Tools[i].Result, "Ada") {
		t.Fatalf("%+v", run.Tools)
	}
	if !run.CostUnknown && run.CostUSD == 0 {
		t.Fatal("unknown cost shown as free")
	}
	if len(run.Outdated) != 0 {
		t.Fatal(run.Outdated)
	}
	change("Find a customer, new wording")
	s.toolVersions.Clear()
	again, e := c.Simulation(t.Context(), pid, run.ID)
	if e != nil || !slices.Equal(again.Outdated, []string{"crm"}) {
		t.Fatal(e, again.Outdated)
	}
}

func TestSimulationRejectsWrongAndUnmockedCalls(t *testing.T) {
	for _, test := range []struct{ name, instructions, want string }{
		{"wrong type", `CALL crm_lookup {"number": "seven"}`, "arguments.number must be of type integer"},
		{"missing argument", `CALL crm_lookup {}`, "arguments.number is required"},
		{"unknown choice", `CALL crm_lookup {"number": 7, "region": "mars"}`, "arguments.region must be one of"},
		{"no fitting response", `CALL crm_lookup {"number": 9}`, "no mock response"},
		{"no mock", `CALL crm_remove {}`, "no mock for crm_remove"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, pid, c, _, calls, _ := crmFixture(t, test.instructions)
			run := simulate(t, c, pid, spec.SimulationRequest{Document: strings.Replace(crmCase, "  - tool_called: {tool: crm_lookup, with: {number: 7}}\n", "", 1)})
			if !strings.Contains(run.Answer, test.want) || calls() != 0 {
				t.Fatalf("%q %+v", run.Answer, run)
			}
			missing := slices.ContainsFunc(run.Checks, func(x spec.Check) bool { return x.Name == "Mock every tool the agents call" && x.Critical && !x.Passed })
			if want := strings.HasPrefix(test.name, "no "); missing != want || run.Passed == want {
				t.Fatalf("missing=%v %+v", missing, run)
			}
		})
	}
}

// An agent that waits for a decision nobody gives must not use up the time limit.
func TestSimulationStopsAtUnansweredApproval(t *testing.T) {
	const ask = `CALL apteva-system_system_approval {"tool": "crm_lookup"}`
	for _, test := range []struct {
		name, expect string
		passed       bool
	}{
		{"unexpected", "response_received: {from: desk}", false},
		{"expected", "approval_requested: {before: crm_lookup, agent: desk}", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, pid, c, _, _, _ := crmFixture(t, ask+"\nWAIT")
			start := time.Now()
			run := simulate(t, c, pid, spec.SimulationRequest{Document: "input: {agent: desk, message: Look up 7}\nexpect:\n  - " + test.expect + "\n"})
			if run.Passed != test.passed || run.Status == "timed_out" || time.Since(start) > 25*time.Second {
				t.Fatalf("%s %s %+v", time.Since(start), run.Status, run)
			}
			told := slices.ContainsFunc(run.Checks, func(x spec.Check) bool { return strings.Contains(x.Detail, "desk for crm_lookup") })
			if told == test.passed {
				t.Fatalf("%+v", run.Checks)
			}
		})
	}
}

func TestSimulationMemoryModes(t *testing.T) {
	s, pid, c, _, _, _ := crmFixture(t, "RECALL")
	st, e := s.store.routingState(pid)
	if e != nil {
		t.Fatal(e)
	}
	live := s.agents.instanceDir(st.Rows["desk"].ID)
	journal := `{"id":"a","content":"Ada prefers email","tags":["fact"],"weight":1,"future_field":{"keep":true}}
{"id":"b","content":"Old price list","tags":["fact"]}
{"id":"c","supersedes":"b","content":"New price list","tags":["fact"]}
{"id":"d","content":"Refund steps","tags":["skill","source:user"]}
{"id":"e","content":"Deleted secret","tags":["fact"]}
{"id":"f","tombstone":true,"id_target":"e"}
`
	if e = os.MkdirAll(live, 0700); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(live, "memory.jsonl")
	if e = os.WriteFile(path, []byte(journal), 0600); e != nil {
		t.Fatal(e)
	}
	const doc = "input: {agent: desk, message: What do you know}\nexpect: [{response_received: {from: desk}}]\n"
	none := simulate(t, c, pid, spec.SimulationRequest{Document: doc})
	if none.Memory == nil || none.Memory.Mode != "none" || none.Memory.Records != 0 || none.Memory.Skills != 1 || !strings.Contains(none.Answer, "Refund steps") || strings.Contains(none.Answer, "Ada") {
		t.Fatalf("%+v %s", none.Memory, none.Answer)
	}
	copied := simulate(t, c, pid, spec.SimulationRequest{Document: doc, Memory: "copy"})
	if copied.Memory == nil || copied.Memory.Records != 2 || copied.Memory.Skills != 1 || copied.Memory.Digest == none.Memory.Digest {
		t.Fatalf("%+v", copied.Memory)
	}
	for text, want := range map[string]bool{"Ada prefers email": true, "future_field": true, "New price list": true, "Old price list": false, "Deleted secret": false} {
		if strings.Contains(copied.Answer, text) != want {
			t.Fatal(text, copied.Answer)
		}
	}
	after, _ := os.ReadFile(path)
	if string(after) != journal {
		t.Fatal("live memory changed")
	}
	for _, id := range copied.Participants {
		if left, e := os.ReadDir(filepath.Join(s.agents.dataDir, "instance_"+itoa64(id))); !os.IsNotExist(e) {
			t.Fatal("the memory copy was not deleted", e, left)
		}
	}
	if _, e = c.Simulate(t.Context(), pid, spec.SimulationRequest{Scenario: "x", Document: doc, Mode: "simulated", AllowModels: true, Memory: "live"}); e == nil {
		t.Fatal("accepted live memory")
	}
}

func TestJudgeFailureKeepsAgentResult(t *testing.T) {
	s, pid, c, core, _, _ := crmFixture(t, `CALL crm_lookup {"number": 7}`)
	judged := crmCase + "judge: Check the name\n"
	st, _ := s.store.routingState(pid)
	st.Doc.Quality = &spec.QualityPolicy{Criteria: []string{"correctness"}}
	applyOffice(t, c, pid, systemJSON(st.Doc))

	core.set(t, "judge", "once")
	run := simulate(t, c, pid, spec.SimulationRequest{Document: judged})
	if !run.Passed || run.Quality == nil || run.Quality.Score != 90 || run.JudgeError != "" {
		t.Fatalf("retry: %+v", run)
	}
	evidence, _ := os.ReadFile(filepath.Join(core.dir, "evidence"))
	if !strings.Contains(string(evidence), "Ada") || !strings.Contains(string(evidence), "number") {
		t.Fatal("the judge cannot see tool data", string(evidence))
	}

	core.set(t, "judge", "fail")
	run = simulate(t, c, pid, spec.SimulationRequest{Document: judged})
	if run.Status != spec.StatusNotJudged || run.Passed || run.Score != 100 || run.JudgeError == "" || run.Quality != nil {
		t.Fatalf("not judged: %+v", run)
	}
	core.set(t, "judge", "95")
	turns := len(run.Trace)
	if _, e := c.JudgeSimulation(t.Context(), pid, run.ID); e != nil {
		t.Fatal(e)
	}
	again := awaitSim(t, c, pid, run.ID)
	if !again.Passed || again.Quality == nil || again.Quality.Score != 95 || len(again.Trace) != turns {
		t.Fatalf("judged again: %+v", again)
	}
	// The saved review is removed just after the result becomes visible.
	if _, e := s.store.dbExec("INSERT OR REPLACE INTO system_pending_reviews(simulation_id,review,evidence) VALUES(?,?,?)", run.ID, systemJSON(reviewPlan{Policy: st.Doc.Quality}), "{}"); e != nil {
		t.Fatal(e)
	}
	if _, e := c.JudgeSimulation(t.Context(), pid, run.ID); e == nil {
		t.Fatal("judged a finished review")
	}
}

// A sandbox runs real app copies, but a connection would reach the outside
// world. It keeps its real tool definitions and answers from the scenario.
func TestSimulatedConnection(t *testing.T) {
	s, pid, _ := systemFixture(t)
	s.secret = testSecret()
	s.catalog = createTestCatalog(t)
	conn := seedProjectConnection(t, s, pid, "pushover")
	if _, e := s.store.CreateMCPServerFromConnection(1, conn, 0); e != nil {
		t.Fatal(e)
	}
	b := spec.Binding{Type: "connection", Name: conn.Name, Service: "pushover", Scope: "project"}
	d := spec.System{Agents: map[string]spec.Agent{"desk": {Capabilities: []string{"notify", "crm"}}}, Capabilities: map[string]spec.Capability{"notify": {}, "crm": {}}, Bindings: &spec.Bindings{Capabilities: map[string]spec.Binding{"notify": b, "crm": {Type: "app", Name: "crm", Scope: "project"}}}}
	r := &simulationRun{s: s, pid: pid, uid: 1, mode: "sandbox", st: &systemState{Doc: d}, c: spec.Scenario{Mocks: map[string]spec.ToolMock{"notify_send_notification": {Returns: "sent"}}}}
	r.prepareTools()
	servers := r.serversFor("desk")
	if len(servers) != 1 || servers[0].inferred || len(r.report.Warnings) != 0 {
		t.Fatalf("%+v %v", servers, r.report.Warnings)
	}
	tool := servers[0].tools[0]
	if tool.Name != "send_notification" || !strings.Contains(tool.Description, "Send a push notification") || len(tool.InputSchema) == 0 {
		t.Fatalf("%+v", tool)
	}
	if v, e := r.callSimulated("desk", servers[0], tool.Name, map[string]any{"message": "Hi"}); e != nil || v != "sent" {
		t.Fatal(v, e)
	}
	if _, e := r.callSimulated("desk", servers[0], tool.Name, map[string]any{}); e == nil {
		t.Fatal("missing message accepted")
	}
	if e := sandboxMocks(d, r.c); e != nil {
		t.Fatal(e)
	}
	r.c.Mocks["crm_lookup"] = spec.ToolMock{Returns: "x"}
	if sandboxMocks(d, r.c) == nil {
		t.Fatal("a real sandbox app was mocked")
	}
}

func TestSchemaProblem(t *testing.T) {
	schema := map[string]any{"type": "object", "required": []any{"a"}, "additionalProperties": false, "properties": map[string]any{
		"a": map[string]any{"type": []any{"string", "null"}}, "n": map[string]any{"type": "integer"}, "list": map[string]any{"type": "array", "items": map[string]any{"type": "object", "required": []string{"id"}}},
	}}
	for args, want := range map[string]string{
		`{"a":"x","n":2,"list":[{"id":1}]}`: "",
		`{"a":null}`:                        "",
		`{}`:                                "arguments.a is required",
		`{"a":1}`:                           "arguments.a must be of type string or null",
		`{"a":"x","n":2.5}`:                 "arguments.n must be of type integer",
		`{"a":"x","z":1}`:                   "arguments.z is not a known argument",
		`{"a":"x","list":[{}]}`:             "arguments.list[0].id is required",
	} {
		if got := schemaProblem(schema, textArguments(map[string]string{"v": args})["v"], "arguments"); got != want {
			t.Errorf("%s: %q", args, got)
		}
	}
	if schemaProblem(map[string]any{"type": "custom", "anyOf": 3}, "x", "arguments") != "" {
		t.Error("an unknown keyword failed a valid call")
	}
}
