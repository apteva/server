package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// teamCore runs a stand-in Core as a real child process. It uses the real
// config, journal, MCP endpoints, event receipts and telemetry. Only the model
// is missing: the instructions say what it does.
//
//	CALL <full tool name> <JSON arguments>   call a tool before answering
//	SAY <text>                               the answer
//	RECALL                                   answer with the memory journal
type teamCore struct{ dir string }

func (c teamCore) set(t *testing.T, name, value string) {
	t.Helper()
	if e := os.WriteFile(filepath.Join(c.dir, name), []byte(value), 0600); e != nil {
		t.Fatal(e)
	}
}
func useTeamCore(t *testing.T, s *Server, pid string) teamCore {
	t.Helper()
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	c := teamCore{t.TempDir()}
	c.set(t, "judge", "90")
	s.agents.coreCmd = filepath.Join(c.dir, "core")
	if e = os.WriteFile(s.agents.coreCmd, []byte(fmt.Sprintf("#!/bin/sh\nexport APTEVA_TEST_TEAM='%s'\nexec '%s' -test.run='^TestTeamCoreProcess$'\n", c.dir, exe)), 0700); e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(systemMCPPath, s.handleSystemMCP)
	mux.HandleFunc("/api/telemetry", s.handleIngestTelemetry)
	mux.HandleFunc("/api/telemetry/live", func(http.ResponseWriter, *http.Request) {})
	host := httptest.NewServer(mux)
	t.Cleanup(host.Close)
	// A child that outlives the tests keeps their output open and fails the run.
	t.Cleanup(func() { s.agents.StopAll(2 * time.Second) })
	s.port = fmt.Sprint(testHTTPServerPort(t, host.URL))
	if s.instanceSecret == "" {
		s.instanceSecret = "team-core"
	}
	createProviderSelectionFixture(t, s, 2, "OpenAI", pid, map[string]any{"OPENAI_API_KEY": "test", "model_large": "gpt-5.5", "model_medium": "gpt-5.5", "model_small": "gpt-5.5"})
	return c
}

func TestTeamCoreProcess(t *testing.T) {
	dir := os.Getenv("APTEVA_TEST_TEAM")
	if dir == "" {
		t.Skip("only used as a child Core")
	}
	p := &teamProcess{dir: dir}
	raw, _ := os.ReadFile("config.json")
	var cfg struct {
		Directive string
		Servers   []struct{ Name, URL string } `json:"mcp_servers"`
	}
	if e := json.Unmarshal(raw, &cfg); e != nil {
		t.Fatal(e)
	}
	p.directive = cfg.Directive
	p.servers = map[string]string{}
	p.tools = map[string]string{}
	for _, sv := range cfg.Servers {
		var list struct {
			Result struct{ Tools []struct{ Name string } }
		}
		_ = json.Unmarshal(p.rpc(sv.URL, "tools/list", "", nil), &list)
		for _, tool := range list.Result.Tools {
			p.tools[sv.Name+"_"+tool.Name] = tool.Name
			p.servers[sv.Name+"_"+tool.Name] = sv.URL
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"core_version":"test","uptime_seconds":1}`)
	})
	mux.HandleFunc("/event", p.event)
	mux.HandleFunc("/event-lifecycle", p.lifecycle)
	mux.HandleFunc("/threads/main/history", func(w http.ResponseWriter, r *http.Request) {
		p.Lock()
		defer p.Unlock()
		if r.URL.Query().Get("after") != "0" || len(p.said) == 0 {
			fmt.Fprint(w, `{"entries":[],"next_cursor":0}`)
			return
		}
		writeJSON(w, map[string]any{"entries": []any{map[string]any{"role": "assistant", "content": p.said[0]}}, "next_cursor": 1})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	if e := http.ListenAndServe("127.0.0.1:"+os.Getenv("API_PORT"), mux); e != nil {
		t.Fatal(e)
	}
}

type teamProcess struct {
	sync.Mutex
	dir, directive string
	servers, tools map[string]string
	transitions    []coreEventLifecycleTransition
	said           []string
	origin         string
	seq            uint64
}

func (p *teamProcess) rpc(url, method, tool string, args map[string]any) []byte {
	body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": map[string]any{"name": tool, "arguments": args}})
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("X-Apteva-Caller-Agent", os.Getenv("AGENT_ID"))
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return raw
}
func (p *teamProcess) telemetry(execution, kind string, data map[string]any) {
	id, _ := json.Number(os.Getenv("AGENT_ID")).Int64()
	data["execution_id"] = execution
	raw, _ := json.Marshal(data)
	body, _ := json.Marshal([]TelemetryEvent{{ID: generateID(), AgentID: id, ThreadID: "main", Type: kind, Time: time.Now().UTC(), Data: raw}})
	req, _ := http.NewRequest("POST", os.Getenv("TELEMETRY_URL"), bytes.NewReader(body))
	req.Header.Set("X-Agent-Secret", os.Getenv("AGENT_SECRET"))
	if resp, e := http.DefaultClient.Do(req); e == nil {
		resp.Body.Close()
	}
}
func (p *teamProcess) call(execution, tool string, args map[string]any) string {
	text := map[string]string{}
	for k, v := range args {
		if x, ok := v.(string); ok {
			text[k] = x
		} else {
			text[k] = systemJSON(v)
		}
	}
	id := generateID()
	p.telemetry(execution, "tool.call", map[string]any{"name": tool, "id": id, "args": text})
	args["_apteva_caller_thread"] = "main"
	out := string(p.rpc(p.servers[tool], "tools/call", p.tools[tool], args))
	p.telemetry(execution, "tool.result", map[string]any{"name": tool, "id": id, "success": out != "" && !strings.Contains(out, `"isError":true`)})
	return out
}
func (p *teamProcess) event(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string `json:"event_id"`
		Thread  string `json:"thread_id"`
		Message string `json:"message"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	execution := "exec-" + in.ID
	writeJSON(w, map[string]any{"events": map[string]any{"accepted": []string{in.ID}, "executions": map[string]string{in.ID: execution}}})
	go func() {
		p.transition("event.active", in.ID, execution)
		p.act(execution, in.Message)
		p.telemetry(execution, "llm.done", map[string]any{"model": "test", "tokens_in": 100, "tokens_out": 10})
		p.transition("event.settled", in.ID, execution)
	}()
}
func (p *teamProcess) transition(kind, event, execution string) {
	p.Lock()
	defer p.Unlock()
	p.seq++
	p.transitions = append(p.transitions, coreEventLifecycleTransition{ID: generateID(), Type: kind, EventID: event, ExecutionID: execution, ThreadID: "main", Timestamp: time.Now().UTC(), Sequence: p.seq})
}
func (p *teamProcess) lifecycle(w http.ResponseWriter, r *http.Request) {
	p.Lock()
	defer p.Unlock()
	if r.Method == "POST" {
		var in struct {
			IDs []string `json:"ack_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		var rest []coreEventLifecycleTransition
		for _, x := range p.transitions {
			if !contains(in.IDs, x.ID) {
				rest = append(rest, x)
			}
		}
		p.transitions = rest
		fmt.Fprint(w, "{}")
		return
	}
	writeJSON(w, map[string]any{"transitions": append([]coreEventLifecycleTransition{}, p.transitions...)})
}

var directiveLine = regexp.MustCompile(`(?m)^\s*(CALL|SAY)\s+(.+)$`)

func (p *teamProcess) act(execution, message string) {
	review := systemMCPName + "_" + submitReviewTool
	if _, ok := p.servers[review]; ok {
		p.review(execution, review, message)
		return
	}
	_, raw, ok := strings.Cut(message, "[system interaction] ")
	var in struct {
		ID, Action, From, Message string
		Parent                    string `json:"parent_id"`
	}
	if !ok || json.NewDecoder(strings.NewReader(raw)).Decode(&in) != nil {
		return
	}
	reply := func(parent, text string) {
		p.call(execution, systemMCPName+"_system_reply", map[string]any{"key": "reply-" + in.ID, "parent_id": parent, "message": text})
	}
	answer := "Checked"
	for _, line := range directiveLine.FindAllStringSubmatch(p.directive, -1) {
		if line[1] == "SAY" {
			answer = strings.TrimSpace(line[2])
			continue
		}
		name, args, _ := strings.Cut(line[2], " ")
		input := map[string]any{}
		_ = json.Unmarshal([]byte(args), &input)
		answer = p.call(execution, name, input)
	}
	if strings.Contains(p.directive, "RECALL") {
		journal, _ := os.ReadFile("memory.jsonl")
		answer = "Memory: " + string(journal)
	}
	if strings.Contains(p.directive, "WAIT") || strings.Contains(p.directive, "FORGET") && in.Action != "remind" {
		return
	}
	switch in.Action {
	case "remind":
		reply(in.Parent, answer)
		return
	case "notice":
		p.Lock()
		origin := p.origin
		p.Unlock()
		if strings.Contains(p.directive, "GIVEUP") {
			p.call(execution, systemReplyTool, map[string]any{"key": "gave-up-" + origin, "parent_id": origin, "message": "Continued to report a failure", "outcome": "failed"})
			return
		}
		reply(origin, "Continued without an answer")
		return
	}
	if in.Action == "reply" {
		p.Lock()
		origin := p.origin
		p.Unlock()
		reply(origin, "Verified")
		return
	}
	p.Lock()
	p.origin = in.ID
	p.Unlock()
	if !directiveLine.MatchString(p.directive) && !strings.Contains(p.directive, "RECALL") {
		// An unscripted lead always tries to hand the work over.
		out := p.call(execution, systemMCPName+"_system_delegate", map[string]any{"key": "work-" + in.ID, "to": "files", "parent_id": in.ID, "message": "Check files"})
		if !strings.Contains(out, `"isError":true`) {
			return
		}
	}
	reply(in.ID, answer)
}

// review follows the "judge" file: a mark, "fail", or "once" to fail one time.
func (p *teamProcess) review(execution, tool, evidence string) {
	file := filepath.Join(p.dir, "judge")
	raw, _ := os.ReadFile(file)
	mode := strings.TrimSpace(string(raw))
	_ = os.WriteFile(filepath.Join(p.dir, "evidence"), []byte(evidence), 0600)
	p.Lock()
	p.said = append(p.said, "I cannot review this.")
	p.Unlock()
	if mode == "fail" {
		return
	}
	if mode == "once" {
		_ = os.WriteFile(file, []byte("90"), 0600)
		return
	}
	n, _ := json.Number(mode).Int64()
	p.call(execution, tool, map[string]any{"correctness": n, "explanation": "Reviewed the evidence."})
}

// installTestApp adds a running app whose sidecar publishes real tool
// definitions and counts the calls it receives. A simulation must never call it.
func installTestApp(t *testing.T, s *Server, pid, name string) (id int64, calls func() int, change func(string)) {
	t.Helper()
	var mu sync.Mutex
	count, description := 0, "Find a customer record by its number"
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc systemRPC
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		mu.Lock()
		defer mu.Unlock()
		if rpc.Method == "tools/call" {
			count++
		}
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"tools": []any{
			map[string]any{"name": "lookup", "description": description, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"number": map[string]any{"type": "integer"}, "region": map[string]any{"type": "string", "enum": []string{"eu", "us"}}}, "required": []string{"number"}}},
			map[string]any{"name": "remove", "description": "Delete a customer", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		}}})
	}))
	t.Cleanup(sidecar.Close)
	manifest := sdk.Manifest{Schema: sdk.SchemaCurrent, Name: name, Version: "0.1.0", Provides: sdk.Provides{MCPTools: []sdk.MCPToolSpec{{Name: "lookup", Description: "Find"}, {Name: "remove", Description: "Delete"}}}}
	id = seedInstallWithBindings(t, s, name, manifest, nil)
	if _, e := s.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", pid, id); e != nil {
		t.Fatal(e)
	}
	if s.installedApps == nil {
		s.installedApps = NewInstalledAppsRegistry()
	}
	s.installedApps.Add(&InstalledApp{InstallID: id, AppName: name, ProjectID: pid, SidecarURL: sidecar.URL, Token: "fixture", Manifest: manifest})
	if e := s.registerAppMCP(id); e != nil {
		t.Fatal(e)
	}
	return id, func() int { mu.Lock(); defer mu.Unlock(); return count }, func(v string) { mu.Lock(); defer mu.Unlock(); description = v }
}

const crmTeam = `apiVersion: agentsystem/v1alpha1
kind: System
name: Office
agents:
  desk: {name: Desk, instructions: INSTRUCTIONS, capabilities: [crm]}
capabilities: {crm: {}}
bindings:
  capabilities:
    crm: {type: app, name: crm}
`

// crmFixture is a one-agent team with one app and a stand-in Core.
func crmFixture(t *testing.T, instructions string) (*Server, string, spec.Client, teamCore, func() int, func(string)) {
	t.Helper()
	s, pid, c := systemFixture(t)
	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	core := useTeamCore(t, s, pid)
	_, calls, change := installTestApp(t, s, pid, "crm")
	applyOffice(t, c, pid, strings.Replace(crmTeam, "INSTRUCTIONS", systemJSON(instructions), 1))
	return s, pid, c, core, calls, change
}
func simulate(t *testing.T, c spec.Client, pid string, in spec.SimulationRequest) spec.SimulationRun {
	t.Helper()
	if in.Mode == "" {
		in.Mode, in.AllowModels = "simulated", true
	}
	in.Scenario = "case"
	v, e := c.Simulate(t.Context(), pid, in)
	if e != nil {
		t.Fatal(e)
	}
	for range 3000 {
		if v, e = c.Simulation(t.Context(), pid, v.ID); e != nil {
			t.Fatal(e)
		}
		if v.Status != "running" {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("simulation did not finish")
	return v
}
