package main

import (
	"encoding/json"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http"
	"slices"
	"strings"
	"time"
)

func simulationTools() []toolDef {
	var tools []toolDef
	for _, item := range []struct{ name, desc, required, optional string }{
		{"scenarios_list", "List test scenarios for this project and their revision.", "", "revision"},
		{"scenario_create", "Save a reviewed scenario. Use input and optional timeline for external stimuli (message, app_event, integration_event, webhook, schedule, activation, api, agent_message, approval or failure). Specify an agent or interface for each input. Use source and topic for subscribed events. Script is optional for model runs. Use one-based after_input on script steps and observed checks. Use the current revision as base.", "name document base", ""},
		{"simulate", "Run a project scenario in an isolated environment. Default scripted. Only set allow_models for simulated or sandbox with explicit spending approval.", "scenario", "mode agent revision allow_models document"},
		{"simulations_list", "List recent runs for this project.", "", ""},
		{"simulation_get", "Inspect test status, score, metrics, checks, trace and tool calls.", "id", ""},
		{"simulation_trace", "Inspect private simulation interactions and correlated telemetry.", "id", ""},
		{"simulation_cancel", "Stop a running simulation.", "id", ""},
		{"simulation_compare", "Compare a candidate run with a baseline run.", "id with", ""},
	} {
		p := map[string]toolParam{}
		for _, field := range strings.Fields(item.required + " " + item.optional) {
			kind := "string"
			if field == "base" || field == "revision" {
				kind = "integer"
			} else if field == "allow_models" {
				kind = "boolean"
			}
			p[field] = toolParam{Type: kind, Description: strings.ReplaceAll(field, "_", " ")}
		}
		tools = append(tools, toolDef{Name: "system_" + item.name, Description: item.desc, InputSchema: toolSchema{Type: "object", Properties: p, Required: strings.Fields(item.required)}})
	}
	return tools
}
func simulationToolResult(w http.ResponseWriter, rpc systemRPC, v any) {
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"content": []map[string]string{{"type": "text", "text": systemJSON(v)}}}})
}
func (s *Server) simulationCaller(a *Agent) *simulationRun {
	if a == nil || a.Kind != "environment_agent" {
		return nil
	}
	var result *simulationRun
	s.simulations.Range(func(_, v any) bool {
		run := v.(*simulationRun)
		if _, ok := run.callers.Load(a.ID); ok && run.env.ID == a.ProjectID {
			result = run
			return false
		}
		return true
	})
	return result
}
func (r *simulationRun) configure(a *Agent, alias string, cfg map[string]any) error {
	cfg["builtin_tools"] = []string{}
	cfg["mcp_servers"] = []any{}
	if alias == judgeAlias && (r.review == nil || r.review.Policy == nil) {
		return nil
	}
	var servers []any
	add := func(name, url string) {
		servers = append(servers, map[string]any{"name": name, "transport": "http", "url": url, "tool_loading": map[string]any{"default": "always"}})
	}
	r.callers.Store(a.ID, alias)
	add(systemMCPName, addQueryParam("http://127.0.0.1:"+r.s.port+systemMCPPath, "mcp_token", r.s.systemToken(a)))
	if alias == judgeAlias {
		cfg["mcp_servers"] = servers
		return nil
	}
	def := r.st.Doc.Resolve(alias)
	if def.Reasoning != nil {
		cfg["reasoning"] = def.Reasoning.Effort
	}
	grants := systemUpdate{Permissions: map[int64]spec.PermissionSet{}}
	for _, app := range r.allowed[alias] {
		inst, ok := r.env.Install(app)
		if !ok || app == systemMCPName {
			return deniedRoute()
		}
		add(app, r.s.environmentAgentAppMCPURL(r.env.ID, a.ID, app))
		for key, b := range systemAgentBindings(r.st.Doc, def) {
			if b.Name == app {
				if p, ok := def.Permissions[key]; ok {
					grants.Permissions[inst.InstallID] = p
				}
			}
		}
	}
	if len(grants.Permissions) > 0 {
		tx, e := r.s.store.dbBegin()
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if e = setSystemGrants(tx, a.ID, grants); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
	}
	cfg["mcp_servers"] = servers
	return nil
}
func (r *simulationRun) canMock(alias, name string) bool {
	m, ok := r.c.Mocks[name]
	if !ok || strings.HasPrefix(name, "system_") {
		return false
	}
	cap := m.Capability
	if cap == "" {
		cap, _, _ = strings.Cut(name, "_")
	}
	return slices.Contains(r.st.Doc.Agents[alias].Capabilities, cap)
}
func (r *simulationRun) tools(id int64) []toolDef {
	key, _ := r.callers.Load(id)
	out := []toolDef{{Name: "system_approval", Description: "Record a simulated request for approval before a tool. Never grants actual approval.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"tool": {Type: "string"}}, Required: []string{"tool"}}}}
	for name, m := range r.c.Mocks {
		if r.canMock(key.(string), name) {
			desc := m.Description
			if desc == "" {
				desc = "Simulated " + name
			}
			out = append(out, toolDef{Name: name, Description: desc, InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"input": {Type: "string", Description: "JSON arguments"}}}})
		}
	}
	return out
}
func (r *simulationRun) callMock(w http.ResponseWriter, b []byte, rpc systemRPC, id int64) bool {
	name := rpc.Params.Name
	approval := name == "system_approval"
	if !approval && strings.HasPrefix(name, "system_") {
		return false
	}
	if approval {
		var in struct{ Tool string }
		if json.Unmarshal(rpc.Params.Arguments, &in) != nil || in.Tool == "" {
			writePlatformGatewayToolError(w, b, deniedRoute())
			return true
		}
		name = in.Tool
	}
	var args map[string]any
	if !approval && len(rpc.Params.Arguments) > 0 {
		var params struct{ Input string }
		if json.Unmarshal(rpc.Params.Arguments, &params) != nil || params.Input != "" && json.Unmarshal([]byte(params.Input), &args) != nil {
			writePlatformGatewayToolError(w, b, invalidRoute("invalid JSON input"))
			return true
		}
	}
	result, e := r.mock(r.st.alias(id), name, "", approval, args)
	if e != nil {
		writePlatformGatewayToolError(w, b, e)
	} else {
		simulationToolResult(w, rpc, result)
	}
	return true
}
func (r *simulationRun) mock(alias, name, execution string, approval bool, args map[string]any) (any, error) {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	m := r.c.Mocks[name]
	if !approval && !r.canMock(alias, name) {
		return nil, invalidRoute("missing or unauthorized tool fixture: " + name)
	}
	if !approval && len(m.Match) > 0 && !assertionMatches(args, m.Match, false) {
		return nil, invalidRoute("tool arguments do not match the scenario")
	}
	value := m.Returns
	if s, ok := value.(string); ok && strings.HasPrefix(s, "$fixtures.") {
		var found bool
		value, found = r.c.Fixtures[strings.TrimPrefix(s, "$fixtures.")]
		if !found {
			return nil, invalidRoute("missing fixture")
		}
	}
	if approval {
		if r.approvals == nil {
			r.approvals = map[string]int{}
		}
		r.approvals[alias+"\x00"+name]++
		name = "approval:" + name
		value = "Approval requested in simulation"
		m.Fail = ""
	}
	// Core emits its own tool events. Synthetic participants use the same
	// telemetry table and execution IDs, never the live app/tool gateway.
	if r.mode == "scripted" || approval {
		var events []TelemetryEvent
		for _, kind := range []string{"tool.call", "tool.result"} {
			events = append(events, TelemetryEvent{ID: generateID(), AgentID: r.st.Rows[alias].ID, ThreadID: "main", Time: time.Now().UTC(), Type: kind, Data: json.RawMessage(systemJSON(map[string]any{"name": name, "execution_id": execution, "success": m.Fail == "", "is_error": m.Fail != ""}))})
		}
		if err := r.s.store.InsertTelemetry(events); err != nil {
			return nil, err
		}
	}
	if m.Fail != "" {
		if r.mode == "scripted" {
			return nil, nil
		}
		return nil, invalidRoute(m.Fail)
	}
	if !approval && len(m.Set) > 0 {
		if r.c.Fixtures == nil {
			r.c.Fixtures = map[string]any{}
		}
		for k, v := range m.Set {
			r.c.Fixtures[k] = v
		}
	}
	return value, nil
}
