package main

// platform_mcp.go exposes the existing apteva-server management gateway over
// the same Streamable HTTP MCP shape used by normal apps. Helper always has
// this capability; other agents opt in through the normal attachment API.
// Credentials, attachment grants, and project scope are validated on each call.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type platformGatewayExecuteFunc func(context.Context, int64, string, []byte) ([]byte, error)

var projectConversationGatewayTools = map[string]bool{
	"pages_list": true, "page_get": true, "widgets_list": true, "widget_add": true, "widget_configure": true, "widget_move": true, "widget_remove": true, "page_create": true, "page_update": true,
	"setup_presets_list": true, "setup_preview": true, "setup_apply": true,
	"agents_list": true, "agents_get": true, "agents_create": true, "agents_models": true,
	"agents_update": true, "agents_start": true, "agents_stop": true, "agents_pause": true, "agents_resume": true,
	"agents_send_event": true, "agents_delete": true, "agent_list_activity": true,
	"agents_health": true, "agents_threads": true, "agents_usage": true, "agents_tool_usage": true, "agents_errors": true,
	"apps_list": true, "apps_get": true, "apps_marketplace": true, "apps_install": true,
	"apps_upgrade": true, "apps_uninstall": true,
	"list_connections": true, "list_mcp_servers": true, "list_server_tools": true,
}

// Project-safe tools to name when a model calls a tool that project
// conversations block.
var projectConversationToolAlternatives = map[string]string{
	"list_providers": "agents_models",
}

const projectConversationBlockedNote = "Not available in project conversations."

// labelProjectConversationTools marks the tools a project conversation
// refuses. The Helper lists its tools once for every conversation, so the
// list cannot be filtered per project; the label is how a model knows.
func labelProjectConversationTools(list []any) {
	for _, raw := range list {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if tool == nil || projectToolAllowed(name) {
			continue
		}
		description, _ := tool["description"].(string)
		if strings.Contains(description, projectConversationBlockedNote) {
			continue
		}
		note := projectConversationBlockedNote
		if alternative := projectConversationToolAlternatives[name]; alternative != "" {
			note += " Use " + alternative + " there."
		}
		tool["description"] = strings.TrimSpace(description + " " + note)
	}
}

func (s *Server) handlePlatformMCP(w http.ResponseWriter, r *http.Request) {
	if !requestFromLoopback(r) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	// Core adds the agent header only for the trusted local app-MCP URL and
	// injects the opaque thread id as a hidden tool argument. Promote that
	// hidden value to a server-owned header before inspecting the request.
	if err := extractCallerThreadFromMCPRequest(r); err != nil {
		http.Error(w, "invalid MCP caller context", http.StatusBadRequest)
		return
	}
	agentID, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("X-Apteva-Caller-Agent")), 10, 64)
	if err != nil || agentID <= 0 {
		http.Error(w, "trusted caller agent required", http.StatusUnauthorized)
		return
	}
	agent, err := s.store.GetAgentByIDContext(r.Context(), agentID)
	if databaseHTTPFailure(w, err) {
		return
	}
	if err != nil || !platformMCPAttached(agent) {
		http.Error(w, "Apteva Server capability is not attached", http.StatusForbidden)
		return
	}

	expected := platformMCPToken(s.instanceSecret, agent)
	if expected == "" || !hmac.Equal([]byte(r.URL.Query().Get("mcp_token")), []byte(expected)) {
		http.Error(w, "invalid agent capability", http.StatusUnauthorized)
		return
	}
	if err := s.authorizePlatformMCPAgent(agent); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	threadID := strings.TrimSpace(r.Header.Get("X-Apteva-Caller-Thread"))
	projectID, err := s.store.AgentThreadProjectForUser(agent.UserID, agent.ID, threadID)
	if err != nil {
		http.Error(w, "resolve trusted project context", http.StatusInternalServerError)
		return
	}
	if agent.Kind != "platform_helper" {
		if projectID != "" && projectID != agent.ProjectID {
			http.Error(w, "thread belongs to a different project", http.StatusForbidden)
			return
		}
		projectID = agent.ProjectID
	}
	if projectID != "" && s.store.GetPlatformRole(agent.UserID) != PlatformAdmin {
		role, roleErr := s.store.GetProjectRole(projectID, agent.UserID)
		if roleErr != nil || role.Rank() < ProjectViewer.Rank() {
			http.Error(w, "project access required", http.StatusForbidden)
			return
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(w, "read MCP request", http.StatusBadRequest)
		return
	}
	var reviewID string
	if agent.Kind == "platform_helper" && isTalkThread(threadID) {
		var call systemRPC
		if json.Unmarshal(body, &call) == nil && call.Method == "tools/call" {
			if s.nativeHelperScope(agent, projectID, threadID) != nil {
				writePlatformGatewayToolError(w, body, deniedRoute())
				return
			}
			if call.Params.Name == "agents_create" {
				var scoped []byte
				scoped, reviewID, err = s.reviewedAgentCall(projectID, threadID, agent, call)
				if err != nil {
					writePlatformGatewayToolError(w, body, err)
					return
				}
				body = scoped
			}
		}
	}
	if agent.Kind == "platform_helper" && s.handleHelperAppTool(w, r, agent, threadID, projectID, body) {
		return
	}
	if agent.Kind != "platform_helper" && projectID != "" {
		// Only an agent granted the Apteva Server tools elsewhere may name
		// another project; for everyone else project_id is still overwritten.
		target, grantErr := s.platformGrantProject(agent, body)
		if grantErr != nil {
			writePlatformGatewayToolError(w, body, grantErr)
			return
		}
		if target != "" {
			projectID = target
		}
	}
	if projectID != "" {
		body, err = s.scopeProjectGatewayRequest(body, projectID)
		if err != nil {
			writePlatformGatewayToolError(w, body, err)
			return
		}
	}

	if agent.Kind != "platform_helper" {
		var rpc systemRPC
		if json.Unmarshal(body, &rpc) == nil && rpc.Method == "tools/call" && helperOperation(rpc.Params.Name).family != 0 {
			writePlatformGatewayToolError(w, body, deniedRoute())
			return
		}
	}
	// A staged action requires the same tool grant as an immediate action.
	if err := s.checkPlatformToolGrant(agent, body); err != nil {
		writePlatformGatewayToolError(w, body, err)
		return
	}
	if reviewID != "" {
		if err = s.claimReview(projectID, reviewID); err != nil {
			writePlatformGatewayToolError(w, body, err)
			return
		}
	}
	if s.interceptRuntimeMCP(w, r, agent, projectID, body) {
		return
	}

	execute := s.platformGatewayExec
	if execute == nil {
		execute = s.executePlatformGatewaySubprocess
	}
	timeout := 2 * time.Minute
	var call struct {
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &call) == nil && call.Params.Name == "setup_apply" {
		// Applying a preset may install several source-built dependencies.
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(withGatewayCallerAgent(r.Context(), agent.ID), timeout)
	defer cancel()
	installWait := s.inspectPlatformInstallWait(agent, threadID, projectID, body)
	response, err := execute(ctx, agent.UserID, projectID, body)
	if err != nil {
		http.Error(w, "platform gateway unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	s.gatewayActivity(projectID, agent, body, response)
	response, err = s.augmentPlatformInstallWait(installWait, response)
	if err != nil {
		http.Error(w, "install notification response unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var rpc struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &rpc) == nil && rpc.Method == "tools/list" {
		var reply map[string]any
		if json.Unmarshal(response, &reply) == nil {
			if result, ok := reply["result"].(map[string]any); ok {
				list, _ := result["tools"].([]any)
				var state *systemState
				if projectID != "" {
					var err error
					state, err = s.store.routingState(projectID)
					if err != nil {
						http.Error(w, "project tools unavailable", http.StatusServiceUnavailable)
						return
					}
				}
				_, restricted := platformToolPolicy(agent)
				if projectID != "" || restricted || agent.Kind != "platform_helper" {
					filtered := make([]any, 0, len(list))
					enabled := projectID != "" || agent.ProjectID != ""
					for _, raw := range list {
						tool, _ := raw.(map[string]any)
						name, _ := tool["name"].(string)
						if op := helperOperation(name); op.family != 0 {
							if agent.Kind != "platform_helper" || op.hidden || op.family != definitionOps || projectID != "" && s.effectiveRoleOnProject(agent.UserID, projectID).Rank() < ProjectEditor.Rank() {
								continue
							}
						}
						if (name == "agents_send_event" && enabled) || (state != nil && state.hideDirectTool(name, agent.ID)) {
							continue
						}
						if (projectID == "" || projectToolAllowed(name)) && platformToolAllowed(agent, name) {
							filtered = append(filtered, raw)
						}
					}
					list = filtered
				}
				if agent.Kind == "platform_helper" {
					if projectID == "" {
						labelProjectConversationTools(list)
					}
					list = append(list, helperAppToolDefinitions()...)
					// Core lists tools before opening a conversation. Only tools/call
					// carries a trusted thread, so authorize there as well.
					if projectID == "" || s.effectiveRoleOnProject(agent.UserID, projectID).Rank() >= ProjectEditor.Rank() {
						for _, t := range systemCatalogs[helperTools].list {
							if helperOperation(t.Name).family == definitionOps || (state != nil && state.hideDirectTool(t.Name, agent.ID)) {
								continue
							}
							list = append(list, t)
						}
					}
				}
				result["tools"] = list
				if agent.Kind != "platform_helper" {
					s.platformGrantToolList(agent, result)
				}
				response, _ = json.Marshal(reply)
			}
		}
	}
	_, _ = w.Write(response)
}

func (s *Server) scopeProjectGatewayRequest(body []byte, projectID string) ([]byte, error) {
	var rpc map[string]any
	if err := json.Unmarshal(body, &rpc); err != nil {
		return nil, fmt.Errorf("invalid JSON-RPC")
	}
	if method, _ := rpc["method"].(string); method != "tools/call" {
		return body, nil
	}
	params, _ := rpc["params"].(map[string]any)
	name, _ := params["name"].(string)
	if !projectToolAllowed(name) {
		if alternative := projectConversationToolAlternatives[name]; alternative != "" {
			return body, fmt.Errorf("tool %q is not available in a project conversation; use %s instead", name, alternative)
		}
		return body, fmt.Errorf("tool %q is not available in a project conversation", name)
	}
	args, _ := params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
		params["arguments"] = args
	}
	if workspacePageToolNames[name] {
		if scope, exists := args["scope"]; exists && scope != "project" {
			return body, fmt.Errorf("project conversations can only access project pages")
		}
		args["scope"] = "project"
		delete(args, "_project_id")
	}
	// The server-owned thread binding always wins over model arguments.
	args["project_id"] = projectID
	delete(args, "registry_url")
	if name == "apps_install" || name == "agents_create" {
		args["global"] = false
	}

	switch name {
	case "agents_start", "agents_stop", "agents_pause", "agents_resume":
		// A label selector reads agents from project_id, which is the
		// trusted project set above; only an id needs its own check.
		if label, _ := args["label"].(string); strings.TrimSpace(label) != "" && args["id"] == nil {
			break
		}
		id, parseErr := parseIntArg(args["id"])
		if parseErr != nil || id <= 0 {
			return body, fmt.Errorf("id must be a positive integer")
		}
		target, getErr := s.store.GetAgentByID(id)
		if getErr != nil || target == nil || target.ProjectID != projectID {
			return body, fmt.Errorf("target agent is not in the trusted project")
		}
	case "agents_get", "agents_update", "agents_send_event", "agents_delete":
		id, parseErr := parseIntArg(args["id"])
		if parseErr != nil || id <= 0 {
			return body, fmt.Errorf("id must be a positive integer")
		}
		target, getErr := s.store.GetAgentByID(id)
		if getErr != nil || target == nil || target.ProjectID != projectID {
			return body, fmt.Errorf("target agent is not in the trusted project")
		}
	case "list_server_tools":
		id, parseErr := parseIntArg(args["id"])
		if parseErr != nil || id <= 0 {
			return body, fmt.Errorf("id must be a positive integer")
		}
		row, lookupErr := s.store.GetMCPServerByIDUnscoped(id)
		if lookupErr != nil || row == nil || (row.ProjectID != "" && row.ProjectID != projectID) {
			return body, fmt.Errorf("MCP server is not available in the trusted project")
		}
	case "agent_list_activity", "agents_health", "agents_threads", "agents_usage", "agents_tool_usage", "agents_errors":
		if rawID, exists := args["agent_id"]; exists {
			id, parseErr := parseIntArg(rawID)
			target, lookupErr := s.store.GetAgentByID(id)
			if parseErr != nil || lookupErr != nil || target == nil || target.ProjectID != projectID {
				return body, fmt.Errorf("target agent is not in the trusted project")
			}
		}
	case "apps_get":
		installID, parseErr := parseInstallIDArg(args)
		if parseErr != nil {
			return body, parseErr
		}
		var installProject string
		if scanErr := s.store.dbQueryRow(`SELECT COALESCE(project_id,'') FROM app_installs WHERE id=?`, installID).Scan(&installProject); scanErr != nil || (installProject != "" && installProject != projectID) {
			return body, fmt.Errorf("target app installation is not available in the trusted project")
		}
	case "apps_upgrade", "apps_uninstall":
		installID, parseErr := parseInstallIDArg(args)
		if parseErr != nil {
			return body, parseErr
		}
		var installProject string
		if scanErr := s.store.dbQueryRow(`SELECT COALESCE(project_id,'') FROM app_installs WHERE id=?`, installID).Scan(&installProject); scanErr != nil || installProject != projectID {
			return body, fmt.Errorf("target app installation is not in the trusted project")
		}
	}
	return json.Marshal(rpc)
}

func writePlatformGatewayToolError(w http.ResponseWriter, request []byte, callErr error) {
	var rpc map[string]any
	_ = json.Unmarshal(request, &rpc)
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      rpc["id"],
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": "error: " + callErr.Error()}},
			"isError": true,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) executePlatformGatewaySubprocess(ctx context.Context, userID int64, projectID string, request []byte) ([]byte, error) {
	selfPath, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if s.agents != nil && s.agents.serverCmd != "" {
		selfPath = s.agents.serverCmd
	}
	cmd := exec.CommandContext(ctx, selfPath, "--mcp-gateway", "--user-id="+strconv.FormatInt(userID, 10))
	cmd.Env = append(os.Environ(),
		"DB_PATH="+s.dbPath,
		"DATA_DIR="+s.dataDir,
		"APPS_DIR="+s.appsDir,
		"PORT="+s.port,
		"PROJECT_ID="+projectID,
		// The agent this request acts for. The gateway passes it back on its
		// own API calls so a created agent records who created it.
		"APTEVA_CALLER_AGENT_ID="+strconv.FormatInt(gatewayCallerAgent(ctx), 10),
		"INSTANCE_SECRET="+s.instanceSecret,
		"AGENT_SECRET="+s.instanceSecret,
		"APTEVA_INTERNAL_SERVER_URL=http://127.0.0.1:"+s.port,
	)
	cmd.Stdin = bytes.NewReader(append(append([]byte(nil), request...), '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 500 {
			detail = detail[:500]
		}
		return nil, fmt.Errorf("%w: %s", err, detail)
	}
	response := bytes.TrimSpace(stdout.Bytes())
	if len(response) == 0 {
		return nil, fmt.Errorf("empty gateway response")
	}
	return append([]byte(nil), response...), nil
}
