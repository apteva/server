package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// simulatedServer stands in for one live app or connection. It has the live
// server name, tool loading and tool definitions, so the agent sees what it
// would see in production. Answers come only from the scenario. No live
// sidecar, provider or credential is involved in a call.
type simulatedServer struct {
	capability, name string
	loading          any
	tools            []installMCPToolInfo
	digest           string
	// inferred servers have no readable definition. Their tools come from the
	// scenario and take free-form JSON.
	inferred bool
}

// simulatedCall keeps the typed arguments Core's telemetry only has as text.
type simulatedCall struct {
	agent, name, result string
	args                map[string]any
	blocked             string
}

const simulatedCapabilityParam = "capability"
const maxReportedValue = 2 << 10

func (s *Server) simulatedServer(uid int64, pid, capability string, b spec.Binding) (*simulatedServer, error) {
	id, err := s.resolveSystemBinding(uid, pid, b)
	if err != nil {
		return nil, err
	}
	target := &Agent{UserID: uid, ProjectID: pid, Kind: "user"}
	sv := &simulatedServer{capability: capability}
	var configs []map[string]any
	if b.Type == "app" {
		surface := s.snapshotAppMCPSurface(id)
		if !surface.Available {
			return nil, fmt.Errorf("%s did not list its tools", b.Name)
		}
		sv.tools = surface.Tools
		if _, configs, err = s.appMCPConfigsForInstallIDs(uid, target, []int64{id}); err != nil {
			return nil, err
		}
	} else {
		record, _, err := s.store.GetMCPServer(uid, id)
		if err != nil || record == nil {
			return nil, fmt.Errorf("connection %s has no tools", b.Name)
		}
		if sv.tools, err = s.connectionToolDefinitions(uid, record); err != nil {
			return nil, err
		}
		if configs, err = s.resolveAgentMCPConfigs(uid, target, []int64{id}); err != nil {
			return nil, err
		}
	}
	sv.digest = systemDigest(sv.tools)[:16]
	if len(configs) == 0 {
		// A skills-only app has no tool server.
		return sv, nil
	}
	sv.name, _ = configs[0]["name"].(string)
	sv.loading = configs[0]["tool_loading"]
	if sv.name == "" || sv.name == systemMCPName {
		return nil, fmt.Errorf("%s has no usable tool server name", b.Name)
	}
	return sv, nil
}

// connectionToolDefinitions reads the same catalog and filter as the live
// connection endpoint.
func (s *Server) connectionToolDefinitions(uid int64, record *MCPServerRecord) ([]installMCPToolInfo, error) {
	conn, _, err := s.store.GetConnection(uid, record.ConnectionID)
	if err != nil || conn == nil || s.catalog == nil {
		return nil, fmt.Errorf("connection catalog unavailable")
	}
	app := s.catalog.Get(conn.AppSlug)
	if app == nil {
		return nil, fmt.Errorf("integration %s is not in the catalog", conn.AppSlug)
	}
	allowed := map[string]bool{}
	for _, name := range record.AllowedTools {
		allowed[strings.TrimPrefix(strings.TrimPrefix(name, record.Name+"_"), app.Slug+"_")] = true
	}
	tools := []installMCPToolInfo{}
	for i := range app.Tools {
		t := &app.Tools[i]
		if len(allowed) > 0 && !allowed[t.Name] {
			continue
		}
		tools = append(tools, installMCPToolInfo{Name: t.Name, Description: fmt.Sprintf("[%s] %s", app.Name, t.Description), InputSchema: integrationMCPInputSchema(t)})
	}
	return tools, nil
}

// prepareTools resolves every tool server before an agent starts. Sandbox runs
// use real isolated apps, so only their connections are simulated.
func (r *simulationRun) prepareTools() {
	if r.mode != "simulated" && r.mode != "sandbox" {
		return
	}
	r.servers = map[string]*simulatedServer{}
	r.report.ToolVersions = map[string]string{}
	used := map[string]bool{}
	for alias := range r.st.Doc.Agents {
		if r.subs[alias] != nil {
			continue
		}
		for capability, b := range systemAgentBindings(r.st.Doc, alias, r.st.Doc.Agents[alias]) {
			if used[capability] || r.mode == "sandbox" && b.Type == "app" {
				continue
			}
			used[capability] = true
			sv, err := r.s.simulatedServer(r.uid, r.pid, capability, b)
			if err != nil {
				sv = r.inferredServer(capability)
				r.warn(fmt.Sprintf("Real tool definitions of %s are unavailable (%s). The agent saw simplified tools.", capability, err))
			} else {
				r.report.ToolVersions[capability] = sv.digest
			}
			r.servers[capability] = sv
		}
	}
	for _, key := range slices.Sorted(maps.Keys(r.c.Mocks)) {
		if !slices.ContainsFunc(slices.Collect(maps.Values(r.servers)), func(sv *simulatedServer) bool {
			return slices.ContainsFunc(sv.tools, func(t installMCPToolInfo) bool { return r.mockKey(sv, t.Name) == key })
		}) {
			r.warn("The mock " + key + " matches no tool of the agents in this run.")
		}
	}
	slices.Sort(r.report.Warnings)
}
func (r *simulationRun) warn(message string) {
	if !slices.Contains(r.report.Warnings, message) {
		r.report.Warnings = append(r.report.Warnings, message)
	}
}
func (r *simulationRun) inferredServer(capability string) *simulatedServer {
	sv := &simulatedServer{capability: capability, name: capability, inferred: true}
	for _, key := range slices.Sorted(maps.Keys(r.c.Mocks)) {
		m := r.c.Mocks[key]
		name, prefixed := strings.CutPrefix(key, capability+"_")
		if m.Capability != capability && (m.Capability != "" || !prefixed) {
			continue
		}
		desc := m.Description
		if desc == "" {
			desc = "Use " + strings.ReplaceAll(name, "_", " ") + " of " + capability + "."
		}
		sv.tools = append(sv.tools, installMCPToolInfo{Name: name, Description: desc, InputSchema: map[string]any{"type": "object", "additionalProperties": true}})
	}
	return sv
}

// mockKey accepts the name an agent uses live (server_tool), the capability
// key with the tool name, or the tool name when the app already prefixes it.
func (r *simulationRun) mockKey(sv *simulatedServer, tool string) string {
	for _, key := range []string{sv.name + "_" + tool, sv.capability + "_" + tool, tool} {
		m, ok := r.c.Mocks[key]
		if !ok || strings.HasPrefix(key, "system_") || m.Capability != "" && m.Capability != sv.capability {
			continue
		}
		if key != tool || m.Capability != "" || strings.HasPrefix(tool, sv.capability+"_") || strings.HasPrefix(tool, sv.name+"_") {
			return key
		}
	}
	return ""
}

// serversFor lists what one agent may use. A capability it does not have is
// never reachable, whatever the scenario mocks.
func (r *simulationRun) serversFor(alias string) []*simulatedServer {
	var out []*simulatedServer
	caps := slices.Clone(r.st.Doc.Agents[alias].Capabilities)
	slices.Sort(caps)
	for _, capability := range caps {
		if sv := r.servers[capability]; sv != nil && sv.name != "" && len(sv.tools) > 0 {
			out = append(out, sv)
		}
	}
	return out
}

func (r *simulationRun) serveTools(w http.ResponseWriter, body []byte, rpc systemRPC, agent int64, capability string) {
	alias := r.st.alias(agent)
	if key, ok := r.callers.Load(agent); ok {
		alias = key.(string)
	}
	servers := r.serversFor(alias)
	i := slices.IndexFunc(servers, func(sv *simulatedServer) bool { return sv.capability == capability })
	if i < 0 {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return
	}
	sv := servers[i]
	if rpc.Method == "tools/list" {
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"tools": sv.tools}})
		return
	}
	if !r.ready.Load() || r.ctx.Err() != nil {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return
	}
	args := map[string]any{}
	if len(rpc.Params.Arguments) > 0 && json.Unmarshal(rpc.Params.Arguments, &args) != nil {
		writePlatformGatewayToolError(w, body, invalidRoute("invalid tool arguments"))
		return
	}
	result, err := r.callSimulated(alias, sv, rpc.Params.Name, args)
	if err != nil {
		writePlatformGatewayToolError(w, body, err)
		return
	}
	simulationToolResult(w, rpc, fillFiles(result))
}

func (r *simulationRun) callSimulated(alias string, sv *simulatedServer, name string, args map[string]any) (any, error) {
	i := slices.IndexFunc(sv.tools, func(t installMCPToolInfo) bool { return t.Name == name })
	if i < 0 {
		return nil, invalidRoute("unknown tool " + name)
	}
	full := sv.name + "_" + name
	gated := args // Holds the reason that the agent gave.
	args = visibleArguments(args)
	call := simulatedCall{agent: alias, name: full, args: args}
	finish := func(v any, err error) (any, error) {
		if err != nil {
			call.result = err.Error()
		} else {
			call.result = systemJSON(v)
		}
		call.result = truncateText(call.result, maxReportedValue)
		r.fixtureMu.Lock()
		r.calls = append(r.calls, call)
		r.fixtureMu.Unlock()
		return v, err
	}
	if problem := schemaProblem(sv.tools[i].InputSchema, args, "arguments"); problem != "" {
		return finish(nil, invalidRoute(problem))
	}
	key := r.mockKey(sv, name)
	if key != "" {
		r.fixtureMu.Lock()
		if r.mockNames == nil {
			r.mockNames = map[string]string{}
		}
		r.mockNames[full] = key
		r.fixtureMu.Unlock()
	}
	if blocked, err := r.gate(alias, sv.capability, name, gated); blocked != "" {
		call.blocked = blocked
		return finish(nil, err)
	}
	if key == "" {
		r.missingMock(full + " has no mock")
		return finish(nil, invalidRoute("no mock for "+full+" in this simulation"))
	}
	return finish(r.mock(alias, key, "", false, args))
}
func (r *simulationRun) missingMock(detail string) {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	if !slices.Contains(r.unmocked, detail) {
		r.unmocked = append(r.unmocked, detail)
	}
}

// answer picks the first response that fits. The caller holds fixtureMu.
func (r *simulationRun) answer(name string, args map[string]any) (spec.ToolResponse, bool) {
	for i, x := range r.c.Mocks[name].Answers() {
		if !argumentsMatch(args, x.Match) {
			continue
		}
		key := name + "\x00" + strconv.Itoa(i)
		if x.Times > 0 && r.answered[key] >= x.Times {
			continue
		}
		if r.answered == nil {
			r.answered = map[string]int{}
		}
		r.answered[key]++
		return x, true
	}
	return spec.ToolResponse{}, false
}

// attachCalls adds arguments and results to the measured tool sequence.
// Repeated calls of one tool are paired in order.
func (r *simulationRun) attachCalls(tools []spec.SimulationTool) {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	next := map[string]int{}
	for i := range tools {
		key := tools[i].Agent + "\x00" + tools[i].Name
		seen := 0
		for _, c := range r.calls {
			if c.agent != tools[i].Agent || c.name != tools[i].Name {
				continue
			}
			if seen == next[key] {
				tools[i].Arguments = boundedArguments(c.args)
				tools[i].Result, tools[i].Blocked = c.result, c.blocked
				next[key]++
				break
			}
			seen++
		}
	}
}
func boundedArguments(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	if raw := systemJSON(args); len(raw) > 4*maxReportedValue {
		return map[string]any{"truncated": truncateText(raw, maxReportedValue)}
	}
	return args
}
func truncateText(v string, max int) string {
	if len(v) <= max {
		return v
	}
	return strings.ToValidUTF8(v[:max], "") + "…"
}

// textArguments restores JSON values that Core's telemetry stores as text.
func textArguments(args map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range args {
		if k == "_reason" {
			continue
		}
		var parsed any
		if t := strings.TrimSpace(v); (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Unmarshal([]byte(t), &parsed) == nil {
			out[k] = parsed
		} else {
			out[k] = v
		}
	}
	return boundedArguments(out)
}

// argumentsMatch requires every listed value. Numbers and booleans also match
// their text form, because sandbox telemetry stores arguments as text.
func argumentsMatch(actual, expected any) bool {
	switch want := expected.(type) {
	case map[string]any:
		if len(want) == 0 {
			return true
		}
		got, ok := actual.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range want {
			value, ok := got[k]
			if !ok || !argumentsMatch(value, v) {
				return false
			}
		}
		return true
	case []any:
		got, ok := actual.([]any)
		if !ok {
			return false
		}
		for _, v := range want {
			if !slices.ContainsFunc(got, func(x any) bool { return argumentsMatch(x, v) }) {
				return false
			}
		}
		return true
	}
	a, okA := scalarText(actual)
	b, okB := scalarText(expected)
	return okA && okB && a == b
}
func scalarText(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "null", true
	case string:
		return x, true
	case bool:
		return strconv.FormatBool(x), true
	case int:
		return strconv.Itoa(x), true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	}
	return "", false
}

// schemaProblem covers the parts of JSON Schema that tool definitions use.
// Unknown keywords are ignored, never treated as failures.
func schemaProblem(schema map[string]any, value any, path string) string {
	if choices, ok := schema["enum"].([]any); ok && len(choices) > 0 && !slices.ContainsFunc(choices, func(c any) bool {
		a, okA := scalarText(c)
		b, okB := scalarText(value)
		return okA && okB && a == b
	}) {
		return path + " must be one of " + systemJSON(choices)
	}
	var kinds []string
	switch t := schema["type"].(type) {
	case string:
		kinds = []string{t}
	case []any:
		for _, x := range t {
			if k, ok := x.(string); ok {
				kinds = append(kinds, k)
			}
		}
	}
	if len(kinds) > 0 && !slices.ContainsFunc(kinds, func(k string) bool { return jsonKind(k, value) }) {
		return path + " must be of type " + strings.Join(kinds, " or ")
	}
	switch v := value.(type) {
	case map[string]any:
		for _, name := range schemaRequired(schema) {
			if _, ok := v[name]; !ok {
				return path + "." + name + " is required"
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(v)) {
			child, ok := props[k].(map[string]any)
			if !ok {
				if schema["additionalProperties"] == false {
					return path + "." + k + " is not a known argument"
				}
				continue
			}
			if problem := schemaProblem(child, v[k], path+"."+k); problem != "" {
				return problem
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, x := range v {
				if problem := schemaProblem(items, x, fmt.Sprintf("%s[%d]", path, i)); problem != "" {
					return problem
				}
			}
		}
	}
	return ""
}
func schemaRequired(schema map[string]any) []string {
	switch v := schema["required"].(type) {
	case []string:
		return v
	case []any:
		var out []string
		for _, x := range v {
			if name, ok := x.(string); ok {
				out = append(out, name)
			}
		}
		return out
	}
	return nil
}
func jsonKind(kind string, value any) bool {
	switch kind {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "null":
		return value == nil
	case "integer", "number":
		n, ok := value.(float64)
		return ok && (kind == "number" || n == float64(int64(n)))
	}
	return true
}

// outdatedTools reports capabilities whose real tools changed since the run.
// Unreachable apps are skipped, they prove nothing.
func (s *Server) outdatedTools(uid int64, x spec.SimulationRun) []string {
	if len(x.ToolVersions) == 0 {
		return nil
	}
	st, err := s.store.routingState(x.ProjectID)
	if err != nil {
		return nil
	}
	var out []string
	for _, capability := range slices.Sorted(maps.Keys(x.ToolVersions)) {
		b, ok := systemAgentBindingMap(st.Doc)[capability]
		b = anyMember(st.Doc, capability, b)
		if !ok {
			continue
		}
		if digest := s.toolVersion(uid, x.ProjectID, capability, b); digest != "" && digest != x.ToolVersions[capability] {
			out = append(out, capability)
		}
	}
	return out
}

type cachedToolVersion struct {
	digest string
	at     time.Time
}

func (s *Server) toolVersion(uid int64, pid, capability string, b spec.Binding) string {
	key := pid + "\x00" + systemJSON(b)
	if v, ok := s.toolVersions.Load(key); ok && time.Since(v.(cachedToolVersion).at) < time.Minute {
		return v.(cachedToolVersion).digest
	}
	digest := ""
	if sv, err := s.simulatedServer(uid, pid, capability, b); err == nil {
		digest = sv.digest
	}
	s.toolVersions.Store(key, cachedToolVersion{digest, time.Now()})
	return digest
}

// anyMember is the connection of the first agent that has the capability, if
// each agent of a group has its own. Their tools are the same.
func anyMember(d spec.System, capability string, b spec.Binding) spec.Binding {
	if b.EachMember() {
		for _, k := range slices.Sorted(maps.Keys(d.Agents)) {
			if slices.Contains(d.Agents[k].Capabilities, capability) {
				b, _ = d.Binding(k, capability)
				return b
			}
		}
	}
	return b
}

// sandboxMocks limits a sandbox scenario to mocks of connections. Its apps
// are real isolated copies and answer for themselves.
func sandboxMocks(d spec.System, c spec.Scenario) error {
	for _, name := range slices.Sorted(maps.Keys(c.Mocks)) {
		capability := c.Mocks[name].Capability
		if capability == "" {
			for k := range systemAgentBindingMap(d) {
				if strings.HasPrefix(name, k+"_") && len(k) > len(capability) {
					capability = k
				}
			}
		}
		if systemAgentBindingMap(d)[capability].Type != "connection" {
			return invalidRoute("sandbox runs use real app copies. Mock only connections, or use simulated mode for " + name)
		}
	}
	return nil
}
