package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Opt in with an absolute path to the sibling CLI build. All requests use
// a throwaway API key, temporary database and an ephemeral loopback listener.
func TestProjectSystemCLI(t *testing.T) {
	cli := os.Getenv("APTEVA_SYSTEM_TEST_CLI")
	if cli == "" {
		t.Skip("set APTEVA_SYSTEM_TEST_CLI to the built apteva executable")
	}
	if !filepath.IsAbs(cli) {
		t.Fatal("expected absolute CLI path")
	}
	s := newTestServer(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /projects", s.authMiddleware(s.handleCreateProject))
	mux.HandleFunc("/projects/", s.authMiddleware(s.handleProject))
	api := httptest.NewServer(http.StripPrefix("/api", mux))
	defer api.Close()
	home := t.TempDir()
	cfg, e := json.Marshal(map[string]any{"remote": true, "server_url": api.URL, "api_key": testPrivateAPIKey(t, s)})
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(home, "apteva.json"), cfg, 0600); e != nil {
		t.Fatal(e)
	}
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), cli, append([]string{"system"}, args...)...)
		cmd.Env = append(os.Environ(), "APTEVA_HOME="+home)
		cmd.Dir = home
		cmd.Stdin = strings.NewReader(input)
		var diagnostic strings.Builder
		cmd.Stderr = &diagnostic
		b, e := cmd.Output()
		if e != nil {
			t.Fatalf("%v: %v %s %s", args, e, b, diagnostic.String())
		}
		return string(b)
	}
	run(officeTest, "apply", "-", "--new", "Office copy", "--yes")
	projects, e := s.store.ListProjectsForUser(1)
	if e != nil {
		t.Fatal(e)
	}
	var pid string
	for _, p := range projects {
		if p.Name == "Office copy" {
			pid = p.ID
		}
	}
	if pid == "" || s.store.CountProjectAgents(pid, false) != 2 {
		t.Fatal("new project did not contain both agents")
	}
	raw := run("", "export", "--project", pid)
	if _, e = spec.Parse([]byte(raw)); e != nil {
		t.Fatal(e, raw)
	}
	edited := strings.Replace(raw, "Delegate work.", "Assign work.", 1)
	run(edited, "validate", "-", "--project", pid)
	run(edited, "apply", "-", "--project", pid)
	if now := run("", "export", "--project", pid); now != raw {
		t.Fatal("preview mutated project")
	}
	run(edited, "apply", "-", "--yes", "--project", pid)
	if now := run("", "export", "--json", "--project", pid); !strings.Contains(now, "Assign work.") || !json.Valid([]byte(now)) {
		t.Fatal(now)
	}
	run("", "restore", "2", "--yes", "--project", pid)
	if now := run("", "export", "--project", pid); now != raw {
		t.Fatal(now)
	}
	var versions []spec.VersionInfo
	if json.Unmarshal([]byte(run("", "versions", "--project", pid)), &versions) != nil || len(versions) != 4 {
		t.Fatal(versions)
	}

	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	source := filepath.Join(home, "review.yaml")
	if e = os.WriteFile(source, []byte(simulationCase), 0600); e != nil {
		t.Fatal(e)
	}
	cmd := exec.CommandContext(t.Context(), cli, "test", "--project", pid, "--scenario-file", source, "--compare", "2", "--repeat", "2", "--json")
	cmd.Env = append(os.Environ(), "APTEVA_HOME="+home)
	cmd.Dir = home
	b, e := cmd.CombinedOutput()
	var report struct {
		Results []struct {
			Run        spec.SimulationRun
			Comparison spec.Comparison
		}
	}
	if e != nil || json.Unmarshal(b, &report) != nil || len(report.Results) != 2 || !report.Results[1].Run.Passed || !report.Results[0].Comparison.SameScenario {
		t.Fatalf("CLI simulation: %v %s", e, b)
	}
	st, e := s.store.routingState(pid)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.simulationAction(pid, 1, "system_scenario_create", simulationArgs{Name: "review", Base: st.Tests, SimulationRequest: spec.SimulationRequest{Document: simulationCase}}); e != nil {
		t.Fatal(e)
	}
	var q spec.Proposal
	read := func(out string, status string) {
		t.Helper()
		if json.Unmarshal([]byte(out), &q) != nil || q.Status != status {
			t.Fatal(out)
		}
	}
	read(run("", "proposals", "create", "--project", pid, "--base", "4", "--reason", "Improve delegation", "--agent", "manager", "--instructions", "Assign work."), "draft")
	// New instructions need the real model, so this takes explicit consent.
	useTeamCore(t, s, pid)
	read(run("", "proposals", "test", q.ID, "--project", pid, "--version", strconv.Itoa(q.Version), "--wait", "--allow-models"), "verified")
	read(run("", "proposals", "apply", q.ID, "--project", pid, "--version", strconv.Itoa(q.Version), "--yes"), "deployed")
	if q.Deployed != 5 {
		t.Fatal(q.Deployed)
	}
	var evaluation spec.EvaluationRun
	if out := run("", "evaluate", "--project", pid, "--base", "5", "--wait"); json.Unmarshal([]byte(out), &evaluation) != nil || evaluation.Status != "passed" {
		t.Fatal(out)
	}
	if out := run("", "health", "--project", pid); !strings.Contains(out, evaluation.ID) {
		t.Fatal(out)
	}
}
