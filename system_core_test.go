package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// This opt-in test also works for separate Server and Core repositories.
// The overlay borrows Core's existing provider fixture without modifying it.
func TestInteractionCoreRoundTrip(t *testing.T) { testCorePeer(t, false, "") }
func TestSimulationCoreRoundTrip(t *testing.T)  { testCorePeer(t, true, "") }
func TestSystemAppCoreRoundTrip(t *testing.T)   { testCorePeer(t, false, "existing-chat") }
func testCorePeer(t *testing.T, simulated bool, appThread string) {
	core := os.Getenv("APTEVA_SYSTEM_TEST_CORE")
	if core == "" {
		t.Skip("set APTEVA_SYSTEM_TEST_CORE to a local Core checkout")
	}
	if !filepath.IsAbs(core) {
		t.Fatal("expected absolute Core path")
	}
	s, pid, c, m, f, _ := runtimeFixture(t)
	app := systemAppFixture{Server: s, pid: pid, manager: m, files: f}
	s.interactionDelivery = nil
	gateway := httptest.NewServer(http.HandlerFunc(s.handleSystemMCP))
	defer gateway.Close()
	s.port = fmt.Sprint(testHTTPServerPort(t, gateway.URL))
	var sim *simulationRun
	cfg := map[string]any{}
	if simulated {
		s.environments = NewEnvironmentManager(t.TempDir())
		s.environments.server = s
		st, err := s.store.systemCheckpoint(pid, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		sim = &simulationRun{s: s, pid: pid, uid: 1, ctx: t.Context(), start: time.Now(), st: st, id: "roundtrip", mode: "scripted", report: spec.SimulationRun{Participants: map[string]int64{}}, c: spec.Scenario{Input: spec.ScenarioInput{Agent: "manager"}, Expect: []spec.Expectation{{ResponseReceived: &spec.Pair{From: "manager", Contains: "Three files"}}}}}
		if err = sim.scope("manager"); err != nil {
			t.Fatal(err)
		}
		if err = sim.createEnvironment(); err != nil {
			t.Fatal(err)
		}
		defer s.environments.Destroy(sim.env.ID)
		if err = sim.spawn("manager"); err != nil {
			t.Fatal(err)
		}
		m = sim.st.Rows["manager"]
		sim.mode = "simulated"
		s.simulations.Store(sim.id, sim)
		defer s.simulations.Delete(sim.id)
		if err = sim.configure(m, "manager", cfg); err != nil {
			t.Fatal(err)
		}
		sim.ready.Store(true)
	}
	if e := s.authorizeRuntimeMCPs(m, cfg); e != nil {
		t.Fatal(e)
	}
	endpoint := mcpMaps(cfg["mcp_servers"])[0]["url"].(string)
	dir := t.TempDir()
	overlay := filepath.Join(dir, "overlay.json")
	fixture, e := filepath.Abs("testdata/system_core_test.go")
	if e != nil {
		t.Fatal(e)
	}
	files := map[string]string{filepath.Join(core, "system_roundtrip_test.go"): fixture}
	if e = os.WriteFile(overlay, []byte(systemJSON(map[string]any{"Replace": files})), 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-timeout=40s", "-overlay="+overlay, "-run", "^TestSystemCorePeer$", ".")
	cmd.Dir = core
	cmd.Env = append(os.Environ(), "GOWORK=off", "AGENT_ID="+itoa64(m.ID), "TEST_SYSTEM_MCP="+endpoint, "TEST_SYSTEM_DIR="+dir, "TEST_APP_THREAD="+appThread)
	done := make(chan error, 1)
	go func() {
		output, err := cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, output)
		}
		done <- err
	}()
	var addr string
	for addr == "" {
		select {
		case e := <-done:
			t.Fatal("Core stopped before startup", e)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
			b, _ := os.ReadFile(filepath.Join(dir, "ready"))
			addr = string(b)
		}
	}
	if !strings.HasPrefix(addr, "http://127.0.0.1:") {
		t.Fatal("expected loopback")
	}
	attachTestCore(t, s, m, &httptest.Server{URL: addr})
	var input spec.Interaction
	if simulated {
		sim.c.Input.Kind = "message"
		sim.c.Input.Message = "List project files"
		input, e = sim.deliverInput(1, sim.c.Input)
	} else if appThread != "" {
		app.install = app.attach(t, "bridge", sdk.PermThreadsWrite, sdk.PermEventsSubscribe)
		if _, err := s.store.BindAgentThreadScope(m.ID, appThread, pid, app.install); err != nil {
			t.Fatal(err)
		}
		input = app.send(t, systemBody{"agent": "manager", "key": "chat:1", "thread_id": appThread, "notify": true, "message": "List project files"})
	} else {
		input, e = c.ReceiveTarget(ctx, pid, "live-test", spec.SystemTarget{Agent: "manager"}, "List project files")
	}
	if e != nil || input.Status != "pending" || input.ExecutionID == "" {
		t.Fatal(e, input)
	}
	if e = os.WriteFile(filepath.Join(dir, "sent"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	relay := NewAgentEventLifecycleService(s)
	for {
		select {
		case e := <-done:
			if e != nil {
				t.Fatal(e)
			}
			h, e := c.Interactions(ctx, pid, input.TraceID, "")
			if simulated {
				if e != nil || len(h.Interactions) != 0 {
					t.Fatal("simulation appeared in project history", e)
				}
				if e = sim.collect(); e != nil {
					t.Fatal(e)
				}
				if e = sim.score(); e != nil || !sim.report.Passed || len(sim.report.Inputs) != 1 || sim.report.Inputs[0].Interaction != input.ID || len(sim.report.Trace) != 2 || sim.report.Trace[0].Lifecycle != sdk.AgentEventSettled {
					t.Fatal(e, sim.report)
				}
				return
			}
			if appThread != "" {
				result := app.call(t, app.install, systemBody{"id": input.ID}, 200)
				if !strings.Contains(result, "Three files") {
					t.Fatal(result)
				}
				var count int
				if err := s.store.db.QueryRow("SELECT count(*) FROM app_event_target_outbox WHERE install_id=?", app.install).Scan(&count); err != nil || count != 1 {
					t.Fatal(err, count)
				}
			}
			if e != nil || len(h.Interactions) != 2 || h.Interactions[0].Message != "Three files" || h.Interactions[1].Status != "completed" || h.Interactions[1].Lifecycle != sdk.AgentEventSettled {
				t.Fatal(e, h)
			}
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
			if _, err := os.Stat(filepath.Join(dir, "settled")); os.IsNotExist(err) {
				continue
			}
			if _, e = relay.relayAgentTransitions(ctx, m); e != nil && !strings.Contains(e.Error(), "connection refused") {
				t.Fatal(e)
			}
		}
	}
}
