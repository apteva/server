package main

import (
	"context"
	"encoding/json"
	"fmt"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureScenario = `input: {kind: driver, one_way: true, agent: manager, topic: thread, speed: 10}
scope: {agents: [manager]}
expect:
 - probe: {kind: completion, id: completed}
 - probe: {kind: http, id: check-1, status: 201}
 - probe: {kind: iterations, id: calls, at_most: 2}
 - probe: {kind: duration, id: elapsed, within: 3s}
 - tool_called: {tool: "find|search", suffix: true}
 - no_tool_called: {tool: delete, suffix: true}
limits: {duration: 10s, tokens: 100}
`

func TestSimulationFixture(t *testing.T) {
	s, p, c, list := simFixture(t)
	ctx := t.Context()
	in := spec.SimulationRequest{Scenario: "tier3", Revision: list.Revision, Document: fixtureScenario, Mode: "fixture", AllowModels: true}
	noConsent := in
	noConsent.AllowModels = false
	stale := in
	stale.Revision--
	wrongMode := in
	wrongMode.Mode = "simulated"
	for _, bad := range []spec.SimulationRequest{noConsent, stale, wrongMode} {
		if _, err := c.Simulate(ctx, p, bad); err == nil {
			t.Fatal("invalid fixture accepted")
		}
	}
	if _, err := c.SaveScenario(ctx, p, spec.ScenarioChange{Name: "cannot-save", Base: list.TestsVersion, Document: fixtureScenario}); err == nil {
		t.Fatal("driver saved as replayable scenario")
	}
	st, err := s.store.routingState(p)
	if err != nil {
		t.Fatal(err)
	}
	manager := st.Rows["manager"].ID
	for _, test := range []struct {
		name        string
		tool, probe bool
		tokens      int
		want        string
	}{
		{"success", true, true, 5, "passed"},
		{"bad HTTP status", true, true, 5, "failed"},
		{"slow", true, true, 5, "failed"},
		{"too many turns", true, true, 5, "failed"},
		{"failed probe", true, false, 5, "failed"}, {"missing tool", false, true, 5, "failed"}, {"budget", true, true, 101, "error"}, {"cancel", false, false, 0, "cancelled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			x, err := c.Simulate(ctx, p, in)
			if err != nil {
				t.Fatal(err)
			}
			proof := spec.FixtureEvidence{Probes: map[string]bool{"completed": true, "check-1": test.probe, "calls": true, "elapsed": true}, Status: map[string]int{"check-1": 201}, Tokens: test.tokens}
			switch test.name {
			case "bad HTTP status":
				proof.Status["check-1"] = 500
			case "slow":
				proof.ElapsedMS = 3100
			case "too many turns":
				proof.Turns = 3
			}
			if _, err := s.acceptFixtureEvidence(p, 2, x.ID, proof); err == nil {
				t.Fatal("wrong owner")
			}
			if _, err := s.acceptFixtureEvidence("other", 1, x.ID, proof); err == nil {
				t.Fatal("wrong project")
			}
			if _, err := c.SubmitFixtureEvidence(ctx, p, x.ID, spec.FixtureEvidence{Probes: map[string]bool{"completed": true, "unknown": true}}); err == nil {
				t.Fatal("incorrect evidence accepted")
			}
			if test.want == "cancelled" {
				_, err = c.CancelSimulation(ctx, p, x.ID)
			} else {
				now := time.Now().UTC()
				events := []TelemetryEvent{
					{ID: x.ID + "outside", AgentID: st.Rows["files"].ID, Time: now, Type: "tool.call", Data: []byte(`{"name":"delete"}`)},
					{ID: x.ID + "usage", AgentID: manager, Time: now, Type: "llm.done", Data: []byte(`{"tokens_in":20,"tokens_out":1}`)},
				}
				if test.tool {
					events = append(events, TelemetryEvent{ID: x.ID + "tool", AgentID: manager, Time: now, Type: "tool.call", Data: []byte(`{"name":"mcp_storage_search","arguments":{"secret":true}}`)})
				}
				if test.name == "success" {
					for i := range 1001 {
						events = append(events, TelemetryEvent{ID: fmt.Sprintf("noise-%d", i), AgentID: manager, Time: now.Add(time.Microsecond), Type: "stream.chunk", Data: []byte("{}")})
					}
				}
				if err = s.store.InsertTelemetry(events); err != nil {
					t.Fatal(err)
				}
				_, err = c.SubmitFixtureEvidence(ctx, p, x.ID, proof)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.SubmitFixtureEvidence(ctx, p, x.ID, proof); err == nil {
				t.Fatal("duplicate evidence accepted")
			}
			got := awaitSim(t, c, p, x.ID)
			if got.Status != test.want || got.Passed != (test.want == "passed") {
				t.Fatalf("%+v", got)
			}
			if test.want == "passed" && (got.Participants["manager"] != manager || len(got.Participants) != 1 || got.Score != 100 || got.Tokens != 21 || got.Clock == "" || len(got.Inputs) != 1 || len(got.Tools) != 1) {
				t.Fatalf("bad report %+v", got)
			}
			if _, err := s.store.GetAgentByID(manager); err != nil {
				t.Fatal("driver participant removed", err)
			}
		})
	}
}

// Exercise the positional CLI, real project snapshot, authenticated simulation
// endpoints, environment and persisted telemetry without installing any app
// or contacting a model. Only the app and Core-facing endpoints are stubs.
func TestProjectSystemTier3CLI(t *testing.T) {
	cli := os.Getenv("APTEVA_SYSTEM_TEST_CLI")
	if cli == "" {
		t.Skip("set APTEVA_SYSTEM_TEST_CLI to the built apteva executable")
	}
	if !filepath.IsAbs(cli) {
		t.Fatal("expected absolute CLI path")
	}
	s, p, _, _ := simFixture(t)
	key := testPrivateAPIKey(t, s)
	st, err := s.store.routingState(p)
	if err != nil {
		t.Fatal(err)
	}
	id := st.Rows["manager"].ID
	instance := fmt.Sprintf("/instances/%d", id)
	mux := http.NewServeMux()
	mux.HandleFunc("/projects/", s.authMiddleware(s.handleProject))
	mux.HandleFunc("/projects", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `[{"id":%q}]`, p) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apps":
			fmt.Fprintf(w, `[{"name":"demo","project_id":%q,"install_id":5,"status":"running"}]`, p)
		case "/providers":
			fmt.Fprint(w, `[{"name":"test","type":"llm"}]`)
		case "/instances":
			if r.Method == "POST" {
				fmt.Fprintf(w, `{"id":%d}`, id)
			} else {
				fmt.Fprintf(w, `[{"id":%d,"status":"running"}]`, id)
			}
		case instance, instance + "/config", instance + "/stop":
			fmt.Fprint(w, "{}")
		case instance + "/start":
			now := time.Now().UTC()
			events := []TelemetryEvent{
				{ID: "start", AgentID: id, Time: now, Type: "llm.start", Data: []byte(`{"provider":"test"}`)},
				{ID: "turn", AgentID: id, Time: now, Type: "llm.done", Data: []byte(`{"tokens_in":42}`)},
				{ID: "call", AgentID: id, Time: now, Type: "tool.call", Data: []byte(`{"name":"mcp_demo_lookup"}`)},
				{ID: "end", AgentID: id, Time: now, Type: "tool.result", Data: []byte(`{"name":"mcp_demo_lookup","ok":true}`)},
			}
			if e := s.store.InsertTelemetry(events); e != nil {
				t.Error(e)
			}
			fmt.Fprint(w, "{}")
		case instance + "/events":
			w.Header().Set("Content-Type", "text/event-stream")
		case "/telemetry":
			events, e := s.store.QueryTelemetry(id, "", time.Time{}, 100)
			if e != nil {
				t.Error(e)
			}
			writeJSON(w, events)
		case "/check":
			w.WriteHeader(201)
			fmt.Fprint(w, `{"rows":[1]}`)
		default:
			t.Errorf("unexpected CLI request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	host := httptest.NewServer(http.StripPrefix("/api", mux))
	defer host.Close()
	home := t.TempDir()
	for file, body := range map[string]string{"apteva.yaml": "name: demo\n", "case.yaml": `name: demo
directive: Look up a record
timeout: 4h35m
simulation: {mode: accelerated, speed: 2, horizon: 1s}
setup:
  app: {reuse_existing: true}
assert:
  - tool_called: lookup
  - {http: "GET /api/check", expect_status: 201, expect_count_at: rows, expect_count: 1}
`} {
		if err := os.WriteFile(filepath.Join(home, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "test", "--tier", "3", "--server", strings.TrimPrefix(host.URL, "http://"), "--project-id", p, "--json", "case.yaml")
	cmd.Env = append(os.Environ(), "APTEVA_HOME="+home, "APTEVA_TEST_SERVER_API_KEY="+key)
	cmd.Dir = home
	var diagnostic strings.Builder
	cmd.Stderr = &diagnostic
	raw, err := cmd.Output()
	var got struct {
		OK      bool
		Results []struct {
			ID    string `json:"simulation_id"`
			Score int    `json:"simulation_score"`
		}
	}
	if err != nil || json.Unmarshal(raw, &got) != nil || !got.OK || len(got.Results) != 1 || got.Results[0].Score != 100 {
		t.Fatalf("Tier 3: %v %s %s", err, raw, diagnostic.String())
	}
	run, err := s.store.simulation(p, got.Results[0].ID)
	if err != nil || !run.Passed || run.Mode != "fixture" || run.Tokens != 42 || run.Participants["manager"] != id || len(run.Checks) != 4 || len(run.Tools) != 1 {
		t.Fatalf("report: %+v %v", run, err)
	}
}
