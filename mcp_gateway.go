package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type toolParam struct {
	Type        string     `json:"type"`
	Description string     `json:"description,omitempty"`
	Items       *toolParam `json:"items,omitempty"`
	// Properties and Required describe an object.
	Properties map[string]any `json:"properties,omitempty"`
	Required   []any          `json:"required,omitempty"`
}
type toolSchema struct {
	Type       string               `json:"type"`
	Properties map[string]toolParam `json:"properties,omitempty"`
	Required   []string             `json:"required,omitempty"`
}
type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema toolSchema     `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

func gatewayToolDefinitions() []toolDef {
	readOnly := map[string]any{"readOnlyHint": true}
	monitorParams := func(extra map[string]toolParam) map[string]toolParam {
		params := map[string]toolParam{
			"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."},
			"agent_id":   {Type: "integer", Description: "Optional agent ID; omit for every agent in the project."},
			"label":      {Type: "string", Description: "Optional label filter, key or key=value: only agents carrying it."},
			"period":     {Type: "string", Description: "1h, 24h, 7d, 30d or 90d ending now."},
			"from":       {Type: "string", Description: "Start date YYYY-MM-DD, inclusive, in tz. Replaces period."},
			"to":         {Type: "string", Description: "End date YYYY-MM-DD, inclusive, in tz. Defaults to from."},
			"tz":         {Type: "string", Description: "IANA timezone for from/to, default UTC."},
			"limit":      {Type: "integer", Description: "Page size, default 20 and maximum 100"},
			"offset":     {Type: "integer", Description: "Zero-based page offset"},
		}
		for key, param := range extra {
			params[key] = param
		}
		return params
	}

	tools := []toolDef{
		{Name: "setup_presets_list", Description: "Explore available workspace presets, including their agents, apps, purpose and recommended interface.", InputSchema: toolSchema{Type: "object"}},
		{Name: "setup_preview", Description: "Preview a workspace setup without creating anything. Inspect existing agents/apps first and show the proposed setup and missing connections to the user.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Workspace project ID from the conversation context"}, "preset_id": {Type: "string", Description: "Selected preset ID, or omit to recommend one"}, "category": {Type: "string", Description: "personal, business, work or development"}, "interface_level": {Type: "string", Description: "Optional interface recommendation override: personal (focused), business (workspace), developer (advanced). Presentation only."}, "description": {Type: "string", Description: "What the user wants this setup to do"}}, Required: []string{"project_id", "description"}}},
		{Name: "setup_apply", Description: "Apply the workspace preset the user agreed to after preview. Uses the same provisioning as the dashboard, reuses existing agents and reports partial failures. Check warnings and agent status; do not claim success when work remains.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Workspace project ID"}, "preset_id": {Type: "string", Description: "Agreed preset ID"}, "interface_level": {Type: "string", Description: "Agreed interface override: personal, business or developer. Saved for onboarding review; does not change existing preferences."}, "description": {Type: "string", Description: "Agreed setup purpose"}}, Required: []string{"project_id", "preset_id", "description"}}},
		// Agents
		{Name: "agents_list", Description: "List compact Apteva agent summaries visible to this user, each with its labels, whether it is paused, and its origin (who created it). Results are searchable and paginated and default to the current project.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."}, "query": {Type: "string", Description: "Optional name/status search"}, "label": {Type: "string", Description: "Optional label filter, key or key=value: only agents carrying it"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "agents_get", Description: "Get one Apteva agent with its provider, model, actual attached apps and MCP identities, and which Apteva Server tools it may use (capabilities.apteva_server_tools), without exposing runtime credentials. Long directives are returned in chunks.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Agent ID"}, "directive_offset": {Type: "integer", Description: "Byte offset for the directive chunk"}, "directive_limit": {Type: "integer", Description: "Directive bytes to return, maximum 8000"}}, Required: []string{"id"}}},
		{Name: "agents_create", Description: "Create an agent. Managed projects return a proposal_id for verification and approval. A proposal is not a live agent. Do not retry or start it. Use system_propose for coordinated team changes. List agents first and reuse a stable idempotency_key. Set its LLM with provider and model from agents_models. Pass template_id to create it from a saved agent template: omitted directive and mode come from the template, and the agent receives the template's later versions.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"labels": {Type: "object", Description: "Optional free-form tags as an object of up to 8 key/value pairs, for example {\"group\":\"launch\"}. Monitoring, pause and stop tools can target agents by label."}, "name": {Type: "string", Description: "Agent name"}, "directive": {Type: "string", Description: "Structured agent instructions; required unless template_id is given"}, "template_id": {Type: "string", Description: "Agent template to create from (agent_templates_list)"}, "template_version": {Type: "integer", Description: "Pin the agent to this template version instead of following the latest"}, "follow_template": {Type: "boolean", Description: "Receive later template versions; defaults to true for your own templates and false for built-in ones"}, "idempotency_key": {Type: "string", Description: "Stable key for this logical agent"}, "mode": {Type: "string", Description: "autonomous, cautious, or learn"}, "proactivity": {Type: "integer", Description: "Agent-wide initiative from 0 to 100: how much work the agent starts on its own beyond what it is asked. Defaults to 25. Never grants permissions or skips approvals"}, "project_id": {Type: "string", Description: "Project to create the agent in; defaults to the current project. Required when there is no current project, unless global is true"}, "global": {Type: "boolean", Description: "Create the agent outside every project. Only when explicitly true and intended; it will not appear in any project"}, "provider": {Type: "string", Description: "Exact provider value from agents_models; defaults to the project's provider for new agents"}, "reasoning": {Type: "string", Description: "Optional reasoning effort. Omit to keep the current setting (new agents use auto). Use auto to let the agent decide, or an effort from agents_models capabilities.supported_reasoning_levels."}, "model": {Type: "string", Description: "Model id from agents_models for provider; omit or leave empty for the provider's default model. Requires provider"}, "start": {Type: "boolean", Description: "Start immediately; defaults true"}, "include_channels": {Type: "boolean", Description: "Attach legacy channel MCPs"}, "unconscious": {Type: "boolean", Description: "Older switch for the background learner; prefer memory_level"}, "memory_level": {Type: "string", Description: "How the agent remembers: off, notes (saves and searches its own notes), notes+flush (also saves lasting facts when context is compacted; the usual choice), retrieval (also stores conversation passages; needs embeddings), learning (also runs a background learner thread)"}, "config": {Type: "object", Description: "Optional advanced agent settings. Provider, model, reasoning, mode and proactivity belong at the top level"}, "use_default_apps": {Type: "boolean", Description: "Attach default project apps; defaults true"}, "bound_app_install_ids": {Type: "array", Description: "Exact installed-app selection", Items: &toolParam{Type: "integer"}}, "bound_connection_ids": {Type: "array", Description: "Integration connection IDs to attach", Items: &toolParam{Type: "integer"}}}, Required: []string{"name"}}},
		{Name: "agents_update", Description: "Update an agent. For project app and integration access, use access with id. Project access edits and managed changes return a proposal_id for review. Check the receipt before claiming success. Use system_propose for coordinated team changes. Use top-level bound_app_install_ids from apps_list to attach app tools, including coordination apps plus domain apps, and bound_connection_ids to attach integration connections; never place attachment IDs in config. Set the LLM with top-level provider and model from agents_models; the receipt says whether a running agent was restarted. Set apteva_server_tools to change which Apteva Server tools the agent may use; agents_get shows the current set under capabilities. Returns verified current capabilities. Does not start a stopped agent.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"access": {Type: "object", Description: "Helper only. Propose agent access for owner review. Use alone with id. Choose install_id from apps_list or connection_id from list_connections. remove detaches. Optional rules change only the named permission and resource. For every call use permission tool, resource *, effect ask. Never claim access before deployment.", Properties: map[string]any{
			"install_id": toolParam{Type: "integer"}, "connection_id": toolParam{Type: "integer"}, "remove": toolParam{Type: "boolean"},
			"rules": toolParam{Type: "array", Items: &toolParam{Type: "object", Properties: map[string]any{"permission": toolParam{Type: "string", Description: "tool or declared app permission"}, "resource": toolParam{Type: "string", Description: "Tool name, * or app resource"}, "effect": toolParam{Type: "string", Description: "ask or deny"}}, Required: []any{"permission", "resource", "effect"}}},
		}}, "labels": {Type: "object", Description: "Replace the agent's labels with this object of up to 8 key/value pairs; {} clears them."}, "id": {Type: "integer", Description: "Agent ID"}, "name": {Type: "string", Description: "New display name"}, "apteva_server_tools": {Type: "array", Description: `Apteva Server tools the agent may use: tool names such as agents_update or agents_start, or ["all"] to remove the limit. Replaces the current set; include the tools it already has to keep them. Only for an agent with Apteva Server tools attached.`, Items: &toolParam{Type: "string"}}, "directive": {Type: "string", Description: "Replacement directive"}, "directive_edit_mode": {Type: "string", Description: "section_append, section_replace, section_replace_line, or section_remove_line"}, "directive_section": {Type: "string", Description: "Markdown section name"}, "directive_match": {Type: "string", Description: "Line substring for line edits"}, "directive_content": {Type: "string", Description: "Section or replacement content"}, "directive_edits": {Type: "array", Description: "Ordered directive section edits", Items: &toolParam{Type: "object"}}, "mode": {Type: "string", Description: "autonomous, cautious, or learn"}, "proactivity": {Type: "integer", Description: "Agent-wide initiative from 0 to 100: how much work the agent starts on its own beyond what it is asked. Never grants permissions or skips approvals"}, "provider": {Type: "string", Description: "Exact provider value from agents_models. Becomes the agent's default provider."}, "reasoning": {Type: "string", Description: "Optional reasoning effort. Omit to keep the current setting (new agents use auto). Use auto to let the agent decide, or an effort from agents_models capabilities.supported_reasoning_levels."}, "model": {Type: "string", Description: "Model id from agents_models for the provider (the agent's current provider when provider is omitted). Must be one of that provider's listed ids. Empty string returns to the provider's default model."}, "memory_level": {Type: "string", Description: "How the agent remembers: off, notes, notes+flush (the usual choice), retrieval (needs embeddings) or learning (adds a background learner thread). Stored memories are kept. Moving to or from learning on a running agent needs a restart and is refused here"}, "config": {Type: "object", Description: "Advanced runtime settings, merged into the saved settings. Attachment selectors, provider, model, reasoning, mode, proactivity and memory_level belong at the top level"}, "bound_app_install_ids": {Type: "array", Description: "App installation IDs from apps_list. Resolves to real MCP attachments. Defaults to additive add when only app IDs are supplied.", Items: &toolParam{Type: "integer"}}, "bound_connection_ids": {Type: "array", Description: "Integration connection IDs to attach or remove; each resolves to the connection's MCP server, created on first attach. Defaults to additive add when supplied without mcp_server_ids.", Items: &toolParam{Type: "integer"}}, "mcp_server_ids": {Type: "array", Description: "MCP server IDs from list_mcp_servers", Items: &toolParam{Type: "integer"}}, "mcp_action": {Type: "string", Description: "add, remove, or set for the combined app/connection/MCP selection. Defaults to add for app or connection selection; legacy mcp_server_ids defaults to set. Use add to preserve other capabilities"}}, Required: []string{"id"}}},
		{Name: "agents_models", Annotations: readOnly, Description: "List the LLM providers agents in this project can use, with each provider's exact name and its model ids and display names. Lists stop at 100 models per provider; use query to search the rest. Use these values for agents_create and agents_update provider and model.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."}, "provider": {Type: "string", Description: "Optional provider name to list only that provider"}, "query": {Type: "string", Description: "Optional model id or name search"}}}},
		{Name: "agents_start", Description: "Start a stopped agent, or every agent carrying a label, and return a compact status receipt. A paused agent stays paused.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Agent ID. Pass id or label."}, "label": {Type: "string", Description: "Label selector, key or key=value: every agent in the project carrying it. Pass id or label."}, "project_id": {Type: "string", Description: "Optional Apteva project ID for a label selector. Defaults to the current project."}}}},
		{Name: "agents_stop", Description: "Stop a running agent, or every agent carrying a label, and return a compact status receipt.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Agent ID. Pass id or label."}, "label": {Type: "string", Description: "Label selector, key or key=value: every agent in the project carrying it. Pass id or label."}, "project_id": {Type: "string", Description: "Optional Apteva project ID for a label selector. Defaults to the current project."}}}},
		{Name: "agents_pause", Description: "Pause an agent, or every agent carrying a label. A paused agent finishes what it is doing and then waits; it stays paused across restarts until agents_resume. Events sent to it are kept, though one may briefly wake it before the pause is applied again. Safe to repeat.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Agent ID. Pass id or label."}, "label": {Type: "string", Description: "Label selector, key or key=value: every agent in the project carrying it. Pass id or label."}, "project_id": {Type: "string", Description: "Optional Apteva project ID for a label selector. Defaults to the current project."}}}},
		{Name: "agents_resume", Description: "Resume a paused agent, or every paused agent carrying a label. Safe to repeat.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Agent ID. Pass id or label."}, "label": {Type: "string", Description: "Label selector, key or key=value: every agent in the project carrying it. Pass id or label."}, "project_id": {Type: "string", Description: "Optional Apteva project ID for a label selector. Defaults to the current project."}}}},
		{Name: "agents_send_event", Description: "Send a work instruction to a running Apteva agent through the server's normal Core event delivery. The target must belong to the trusted current project, or project_id must be supplied explicitly when this gateway has no project context. Pass a stable event_id to opt into idempotent delivery and a lifecycle-tracked execution receipt; tracked and untracked events both default to main when thread_id is omitted.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Target agent ID"}, "message": {Type: "string", Description: "Work instruction to deliver"}, "project_id": {Type: "string", Description: "Target project ID. Required when the gateway has no trusted project context."}, "thread_id": {Type: "string", Description: "Optional target thread ID. Defaults to main."}, "event_id": {Type: "string", Description: "Optional stable idempotency key. Reusing it with the same message returns duplicate=true and the same execution_id without waking another turn."}}, Required: []string{"id", "message"}}},
		{Name: "agents_delete", Description: "Delete an agent and return an authoritative receipt.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Agent ID"}}, Required: []string{"id"}}},
		{Name: "agent_templates_list", Annotations: readOnly, Description: "List agent templates (saved agent definitions) with their latest version. Agents created from a template with agents_create can receive its later versions.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"query": {Type: "string", Description: "Optional name search"}}}},
		{Name: "agent_templates_save", Description: "Create an agent template, or save a new version of one of your own. A new version updates following agents whose instructions and mode are unchanged since their last template version; agents with local changes are left as they are. Updates require expected_version, the version you read.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Template to update; omit to create one"}, "expected_version": {Type: "integer", Description: "Required with id: the template's latest version as you read it"}, "name": {Type: "string", Description: "Template name (required to create)"}, "directive": {Type: "string", Description: "Agent instructions (required to create)"}, "mode": {Type: "string", Description: "autonomous, cautious, or learn"}, "description": {Type: "string", Description: "Short description"}}}},
		{Name: "agent_list_activity", Description: "List recent agent activity. Defaults to 25 compact rows; payloads are opt-in and raw debugging is capped at 10 rows.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."}, "agent_id": {Type: "integer", Description: "Optional agent ID. Omit to list activity for all agents in the project."}, "thread_id": {Type: "string", Description: "Optional thread ID filter, e.g. main."}, "kind": {Type: "string", Description: "Optional filter: all, thought, tool, thread, event, or error."}, "status": {Type: "string", Description: "Optional filter: all, running, success, error, or info."}, "period": {Type: "string", Description: "Lookback window such as 1h, 24h, 7d, 30d, or a Go duration like 15m. Defaults to 24h."}, "since": {Type: "string", Description: "Optional RFC3339 timestamp; overrides period."}, "limit": {Type: "integer", Description: "Maximum action rows, default 25 and maximum 100."}, "query": {Type: "string", Description: "Optional text search across agent, thread, title and detail."}, "include_payloads": {Type: "boolean", Description: "Include bounded thought text and tool arguments/results."}, "include_raw": {Type: "boolean", Description: "Include raw telemetry for debugging; limits results to 10 rows."}}}},
		{Name: "agents_health", Annotations: readOnly, Description: "Current agent health: a state (stopped, unknown, failing, working, waiting, idle) with reasons, Core's live inference health, last call and failure times, window error counts and unsettled tracked executions. Up to 25 agents per page. Threads are listed when agent_id is set or include_threads=true.", InputSchema: toolSchema{Type: "object", Properties: monitorParams(map[string]toolParam{
			"period":          {Type: "string", Description: "Window for the error counts: 1h (default), 24h, 7d, 30d or 90d."},
			"include_threads": {Type: "boolean", Description: "List live threads with their inference health; defaults to true when agent_id is set."},
			"limit":           {Type: "integer", Description: "Page size, default 20 and maximum 25"},
		})}},
		{Name: "agents_threads", Annotations: readOnly, Description: "Threads across the project's agents in one list: live threads with Core's inference health, saved threads of stopped agents, and threads active in the window that have ended, each with window calls, errors and tool use plus last activity and last error times.", InputSchema: toolSchema{Type: "object", Properties: monitorParams(map[string]toolParam{
			"state": {Type: "string", Description: "Optional filter: failing, live, stopped, ended or unknown"},
			"query": {Type: "string", Description: "Optional thread id, thread name or agent name search"},
			"sort":  {Type: "string", Description: "activity (default), errors or calls"},
		})}},
		{Name: "agents_usage", Annotations: readOnly, Description: "Model usage for a window: calls, tokens, cache rate, estimated cost with its pricing status, and errors, grouped by agent, thread, model, provider or project, plus totals for the previous window. Coverage says whether retention removed part of the window.", InputSchema: toolSchema{Type: "object", Properties: monitorParams(map[string]toolParam{
			"group_by":         {Type: "string", Description: "agent (default), thread, model, provider or project"},
			"include_timeline": {Type: "boolean", Description: "Add hourly, daily or weekly buckets."},
		})}},
		{Name: "agents_tool_usage", Annotations: readOnly, Description: "Tool calls, failures, failure rate and duration per tool, or per agent and tool, for a window, with event ids of the latest failures.", InputSchema: toolSchema{Type: "object", Properties: monitorParams(map[string]toolParam{
			"tool":     {Type: "string", Description: "Optional tool name search"},
			"group_by": {Type: "string", Description: "tool (default) or agent"},
			"sort":     {Type: "string", Description: "calls (default), failures or duration"},
		})}},
		{Name: "agents_errors", Annotations: readOnly, Description: "Failures for a window grouped by signature: category, count, first and last seen, affected agents and threads, and evidence event ids. Provider attempt failures and failed executions are listed but not counted as errors. Raw messages only with include_details=true.", InputSchema: toolSchema{Type: "object", Properties: monitorParams(map[string]toolParam{
			"category":        {Type: "string", Description: "all (default), model, provider, tool, realtime or runtime"},
			"include_details": {Type: "boolean", Description: "Add up to 3 raw messages per group."},
		})}},
		// Apps
		{Name: "apps_list", Description: "List installed apps and which agents have each one attached (attached_agents; an empty list means no agent has it). Compact summaries with short descriptions. Searchable and paginated; defaults to the current project and includes global installs. Use apps_get only when full metadata for one install is needed.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."}, "query": {Type: "string", Description: "Optional app name or description search"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset; use next_offset from the previous result"}}}},
		{Name: "apps_get", Description: "Inspect an installed app, including every agent it is attached to (attached_agents). Use view=readiness for compact progress, errors and published widgets; watch=true resumes this conversation on completion without polling.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"view": {Type: "string", Description: "readiness for compact status; details for metadata (default)."}, "watch": {Type: "boolean", Description: "Optional. Subscribe this conversation to the current operation instead of polling."}, "install_id": {Type: "integer", Description: "Installed app ID"}, "project_id": {Type: "string", Description: "Optional project scope; defaults to the current project"}}, Required: []string{"install_id"}}},
		{Name: "apps_marketplace", Description: "Find apps for missing capabilities. Search by app name or short English terms in descriptions or tags. Check installed status and confirm the match before using the manifest URL.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."}, "registry_url": {Type: "string", Description: "Optional registry URL override."}, "query": {Type: "string", Description: "Optional app name, description or tag search"}, "category": {Type: "string", Description: "Optional marketplace category"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based result offset"}}}},
		{Name: "apps_install", Description: "Install or reuse an authorized app from its Marketplace manifest URL. Check readiness and continue the original task once ready. When _apteva_async.will_notify is true, completion resumes this conversation; do not poll or sleep.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"manifest_url": {Type: "string", Description: "Manifest URL to install"}, "manifest_yaml": {Type: "string", Description: "Inline manifest YAML"}, "repo": {Type: "string", Description: "Optional source repository"}, "ref": {Type: "string", Description: "Optional source ref"}, "project_id": {Type: "string", Description: "Optional project; defaults to current"}, "global": {Type: "boolean", Description: "Install globally when explicitly true"}, "config": {Type: "object", Description: "Optional app configuration"}, "upgrade_policy": {Type: "string", Description: "manual, auto-patch, or auto-minor"}, "bindings": {Type: "object", Description: "Required role to connection/install ID map"}}}},
		{Name: "apps_upgrade", Description: "Upgrade an installed app and return a compact receipt.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"install_id": {Type: "integer", Description: "App install ID"}, "approve_new_permissions": {Type: "boolean", Description: "Approve newly requested permissions"}}, Required: []string{"install_id"}}},
		{Name: "apps_uninstall", Description: "Uninstall an app from the explicitly named project and return an authoritative receipt.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"install_id": {Type: "integer", Description: "App install ID"}, "project_id": {Type: "string", Description: "Project that owns this install"}, "force": {Type: "boolean", Description: "Override dependency blockers"}}, Required: []string{"install_id", "project_id"}}},
		// Integrations
		{Name: "list_integrations", Description: "Search compact integration summaries. Omitting query returns the first page, not the entire catalog.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"query": {Type: "string", Description: "Search query"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "get_integration", Description: "Get integration authentication details and a paginated page of compact tool summaries. Internal HTTP execution templates are omitted.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"slug": {Type: "string", Description: "Integration slug"}, "query": {Type: "string", Description: "Optional tool-name or description search"}, "limit": {Type: "integer", Description: "Tool page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based tool offset"}}, Required: []string{"slug"}}},
		{Name: "get_integration_tool", Description: "Get the input schema for one integration tool without exposing its internal HTTP execution template.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"slug": {Type: "string", Description: "Integration slug"}, "tool": {Type: "string", Description: "Exact tool name"}}, Required: []string{"slug", "tool"}}},
		{Name: "list_connections", Description: "List compact active integration connections without credentials or runtime capability URLs.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"query": {Type: "string", Description: "Optional integration or connection-name search"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "create_connection", Description: "Create an encrypted integration connection and MCP row. Returns identifiers, never credentials or runtime URLs.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"slug": {Type: "string", Description: "Integration slug"}, "name": {Type: "string", Description: "Connection name"}, "credentials": {Type: "object", Description: "Credential fields from get_integration"}, "allowed_tools": {Type: "array", Description: "Optional least-privilege tool names", Items: &toolParam{Type: "string"}}}, Required: []string{"slug", "credentials"}}},
		{Name: "delete_connection", Description: "Delete an integration connection.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Connection ID"}}, Required: []string{"id"}}},
		{Name: "create_mcp_server_from_connection", Description: "Create a least-privilege MCP view over an existing connection.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"connection_id": {Type: "integer", Description: "Connection ID"}, "name": {Type: "string", Description: "Friendly scoped-server name"}, "allowed_tools": {Type: "array", Description: "Exact tool names exposed by this view", Items: &toolParam{Type: "string"}}}, Required: []string{"connection_id", "allowed_tools"}}},
		{Name: "update_mcp_server_tools", Description: "Replace the allowed-tool filter on an MCP server. An empty array enables all tools.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "MCP server ID"}, "allowed_tools": {Type: "array", Description: "Allowed tool names; empty means all", Items: &toolParam{Type: "string"}}}, Required: []string{"id", "allowed_tools"}}},
		// MCP Servers
		{Name: "list_mcp_servers", Description: "List registered MCP server summaries for selection and attachment. Runtime URLs, tokens, commands and process details are never returned.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"project_id": {Type: "string", Description: "Optional Apteva project ID. Defaults to the current project."}, "kind": {Type: "string", Description: "Optional filter: app, integration, custom, remote, or all."}, "include_app_owned": {Type: "boolean", Description: "When false, hides app-owned MCP rows from unfiltered results. Defaults to true."}, "query": {Type: "string", Description: "Optional name or description search"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "create_mcp_server", Description: "Register a custom MCP subprocess and return a compact receipt.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"name": {Type: "string"}, "command": {Type: "string"}, "args": {Type: "array", Description: "Command arguments", Items: &toolParam{Type: "string"}}, "description": {Type: "string"}}, Required: []string{"name", "command"}}},
		{Name: "start_mcp_server", Description: "Start a registered MCP server.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Server ID"}}, Required: []string{"id"}}},
		{Name: "stop_mcp_server", Description: "Stop a running MCP server.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Server ID"}}, Required: []string{"id"}}},
		{Name: "delete_mcp_server", Description: "Delete an MCP server.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Server ID"}}, Required: []string{"id"}}},
		{Name: "list_server_tools", Description: "Search compact tool summaries from a running MCP server.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "integer", Description: "Server ID"}, "query": {Type: "string", Description: "Optional tool-name or description search"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}, Required: []string{"id"}}},
		// Subscriptions
		{Name: "list_subscribable", Description: "List connected integrations and compact event summaries that can be subscribed to.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "create_subscription", Description: "Subscribe to exact events from list_subscribable. Optional filters, expiry and once limit which events wake you. Registration and delivery capabilities remain server-side.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"connection_id": {Type: "integer", Description: "Connection ID"}, "name": {Type: "string", Description: "Subscription name"}, "events": {Type: "array", Description: "Exact event names from list_subscribable", Items: &toolParam{Type: "string"}}, "thread_id": {Type: "string", Description: "Existing target thread; defaults to main"}, "interval_seconds": {Type: "integer", Description: "Optional poll interval"}, "poll_input": {Type: "object", Description: "Optional input merged into a poll tool call"}, "filters": {Type: "object", Description: "Deliver only events whose fields all match. Keys are field names or dotted paths in the event as delivered (polled records are under item, e.g. item.from). A value matches exactly; an array field matches if any element does. Or use one operator: {\"suffix\":\"@acme.com\"}, {\"prefix\":...} or {\"contains\":...} (text, ignoring case), or {\"in\":[...]}"}, "expires_in_seconds": {Type: "integer", Description: "Remove the subscription after this many seconds (at most a year)"}, "expires_at": {Type: "string", Description: "Remove the subscription at this RFC3339 time; instead of expires_in_seconds"}, "once": {Type: "boolean", Description: "Remove the subscription after it delivers its first matching event"}}, Required: []string{"connection_id"}}},
		{Name: "list_subscriptions", Description: "List compact active subscription summaries without webhook capability paths.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "delete_subscription", Description: "Remove a webhook subscription.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Subscription ID"}}, Required: []string{"id"}}},
		// Providers
		{Name: "list_providers", Description: "List compact active provider summaries.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "activate_provider", Description: "Activate a provider.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"type": {Type: "string"}, "name": {Type: "string"}, "credentials": {Type: "string", Description: "JSON object of credentials (optional)"}}, Required: []string{"type", "name"}}},
		{Name: "deactivate_provider", Description: "Deactivate a provider.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"id": {Type: "string", Description: "Provider ID"}}, Required: []string{"id"}}},
		// Credential-group suites (OmniKit, SocialCast, ...)
		{Name: "list_credential_groups", Description: "List paginated integration suites that share credentials.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}}},
		{Name: "add_account_credential", Description: "Store an account-wide suite credential, discover projects and return a compact receipt.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"group_id": {Type: "string", Description: "Suite id"}, "credentials": {Type: "object", Description: "Account-scope credential fields"}}, Required: []string{"group_id", "credentials"}}},
		{Name: "list_group_projects", Description: "Search paginated projects discovered for a suite account credential. Returns cached values.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"group_id": {Type: "string", Description: "Suite id"}, "query": {Type: "string", Description: "Optional project id or label search"}, "limit": {Type: "integer", Description: "Page size, default 20 and maximum 100"}, "offset": {Type: "integer", Description: "Zero-based page offset"}}, Required: []string{"group_id"}}},
		{Name: "refresh_group_projects", Description: "Re-run discovery for a suite's account credential, picking up any new projects on the remote side.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"group_id": {Type: "string"}}, Required: []string{"group_id"}}},
		{Name: "enable_apps_for_projects", Description: "Create idempotent project-scoped suite connections from selected apps and external projects.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"group_id": {Type: "string"}, "selections": {Type: "array", Description: "Objects containing app_slug, external_project_id and label", Items: &toolParam{Type: "object"}}, "replace": {Type: "boolean", Description: "Remove child connections absent from this selection"}}, Required: []string{"group_id", "selections"}}},
		{Name: "delete_group_credential", Description: "Remove a suite's account credential and every child connection fanned out from it. Use with care — equivalent to the dashboard's 'Disconnect all'.", InputSchema: toolSchema{Type: "object", Properties: map[string]toolParam{"group_id": {Type: "string"}}, Required: []string{"group_id"}}},
	}
	for _, t := range systemCatalogs[helperTools].list {
		if helperOperation(t.Name).family == definitionOps {
			tools = append(tools, t)
		}
	}
	return append(tools, workspacePageToolDefinitions()...)
}

// runMCPGateway runs the server as a stdio MCP server exposing management tools.
func runMCPGateway(dbPath string, userID int64, secret []byte) error {
	store, err := NewStore(dbPath)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer store.Close()
	instanceSecret := loadOrMintInstanceSecret(store)

	// Load the catalog only for requests that need it.
	catalog := newDeferredCatalog(loadCatalogForSubprocess)

	// Project scoping — instance's project_id is passed via env
	projectID := os.Getenv("PROJECT_ID")

	serverAPI := newGatewayAPIClient(userID)

	// The server binary path (for stdio server configs)
	selfPath, _ := os.Executable()
	_ = selfPath // used for stdio MCP servers

	tools := gatewayToolDefinitions()

	// Handler dispatch
	handle := func(name string, args map[string]any) (any, error) {
		if workspacePageToolNames[name] {
			return handleGatewayPageTool(name, args, projectID, serverAPI)
		}
		if gatewayMonitoringTools[name] {
			return handleGatewayMonitoringTool(name, args, projectID, serverAPI, store)
		}
		if isGatewayAgentTool(name) {
			return handleGatewayAgentTool(name, args, projectID, serverAPI, store, selfPath)
		}
		if strings.HasPrefix(name, "apps_") {
			return handleGatewayAppTool(name, args, projectID, serverAPI, store)
		}
		if helperOperation(name).family == definitionOps {
			return gatewaySystemTool(name, args, projectID, serverAPI)
		}
		switch name {
		case "setup_presets_list", "setup_preview", "setup_apply":
			return handleGatewaySetupTool(name, args, projectID, serverAPI)
		// --- Integrations ---
		case "list_integrations":
			q, _ := args["query"].(string)
			var summaries []AppSummary
			if strings.TrimSpace(q) != "" {
				summaries = catalog.Search(q)
			} else {
				summaries = catalog.List()
			}
			items := make([]any, 0, len(summaries))
			for _, summary := range summaries {
				items = append(items, compactGatewayIntegration(summary, false))
			}
			return gatewayPage(items, args, "integrations")

		case "get_integration":
			slug, _ := args["slug"].(string)
			app := catalog.Get(slug)
			if app == nil {
				return nil, fmt.Errorf("integration %q not found", slug)
			}
			detail := compactGatewayIntegration(app, true)
			query, _ := args["query"].(string)
			tools := []any{}
			for _, tool := range gatewayArray(detail["tools"]) {
				row := gatewayObject(tool)
				if gatewayQueryMatch(query, row["name"], row["description"]) {
					tools = append(tools, row)
				}
			}
			page, err := gatewayPage(tools, args, "tools")
			if err != nil {
				return nil, err
			}
			detail["tools"] = page["tools"]
			detail["tools_total"] = page["total"]
			detail["tools_offset"] = page["offset"]
			detail["tools_limit"] = page["limit"]
			detail["tools_has_more"] = page["has_more"]
			return detail, nil

		case "get_integration_tool":
			slug, _ := args["slug"].(string)
			toolName, _ := args["tool"].(string)
			app := catalog.Get(slug)
			if app == nil {
				return nil, fmt.Errorf("integration %q not found", slug)
			}
			for _, tool := range app.Tools {
				if tool.Name == toolName {
					return map[string]any{
						"integration": slug, "name": tool.Name,
						"description":  gatewayCompactText(tool.Description, gatewayDescriptionSize),
						"input_schema": tool.InputSchema,
					}, nil
				}
			}
			return nil, fmt.Errorf("tool %q not found in integration %q", toolName, slug)

		case "list_connections":
			conns, err := store.ListConnections(userID, projectID)
			if err != nil {
				return nil, err
			}
			// Return selection metadata only. Runtime connection capabilities
			// stay inside the server and agent configuration paths.
			var result []any
			query, _ := args["query"].(string)
			for _, c := range conns {
				tc := 0
				if app := catalog.Get(c.AppSlug); app != nil {
					tc = len(app.Tools)
				}
				// One entry per connection (not per scoped MCP view), routed
				// through its canonical persisted mcp_servers row. Never put a
				// connection id in the numeric MCP-row namespace: ids from the
				// two tables can collide and resolve to another integration.
				serverName := c.AppSlug
				serverID := int64(0)
				canonical, lookupErr := store.FindCanonicalMCPServerByConnection(c.ID)
				if lookupErr != nil {
					return nil, fmt.Errorf("resolve MCP server for connection %d: %w", c.ID, lookupErr)
				}
				if canonical != nil {
					serverName = canonical.Name
					serverID = canonical.ID
				}
				if !gatewayQueryMatch(query, c.AppSlug, c.AppName, c.Name, c.Status) {
					continue
				}
				result = append(result, map[string]any{
					"id": c.ID, "app_slug": c.AppSlug, "app_name": c.AppName,
					"name": c.Name, "status": c.Status, "source": c.Source,
					"project_id": c.ProjectID, "tool_count": tc,
					"mcp_server_id": serverID, "mcp_server_name": serverName,
				})
			}
			return gatewayPage(result, args, "connections")

		case "create_connection":
			slug, _ := args["slug"].(string)
			connName, _ := args["name"].(string)

			app := catalog.Get(slug)
			if app == nil {
				return nil, fmt.Errorf("integration %q not found", slug)
			}
			if connName == "" {
				connName = app.Name
			}

			// Handle credentials as either JSON string or native object
			var creds map[string]string
			switch v := args["credentials"].(type) {
			case string:
				json.Unmarshal([]byte(v), &creds)
			case map[string]any:
				creds = make(map[string]string)
				for k, val := range v {
					creds[k] = fmt.Sprintf("%v", val)
				}
			}
			if creds == nil {
				// Build hint showing expected fields
				fields := []string{}
				for _, f := range app.Auth.CredentialFields {
					fields = append(fields, fmt.Sprintf("%q", f.Name))
				}
				return nil, fmt.Errorf("credentials must be a JSON object, e.g. {%s: \"value\"}", strings.Join(fields, ", "))
			}

			authType := "api_key"
			if len(app.Auth.Types) > 0 {
				authType = app.Auth.Types[0]
			}

			credsJSON, _ := json.Marshal(creds)
			encrypted, err := Encrypt(secret, string(credsJSON))
			if err != nil {
				return nil, fmt.Errorf("encryption failed: %w", err)
			}

			conn, err := store.CreateConnection(userID, slug, app.Name, connName, authType, encrypted, projectID)
			if err != nil {
				return nil, fmt.Errorf("create connection: %w", err)
			}

			// Optional allowed_tools filter — scopes the resulting MCP server
			// row to a subset of the integration's tools. Agents should
			// prefer this over "all tools" to stay least-privilege.
			allowedTools := parseCSV(args["allowed_tools"])
			// Validate requested tools against the app's actual tool set —
			// otherwise a typo silently drops to "no tools exposed" and the
			// agent gets a confusing 0-tool MCP.
			if len(allowedTools) > 0 {
				valid := map[string]bool{}
				for _, t := range app.Tools {
					valid[t.Name] = true
					valid[slug+"_"+t.Name] = true
				}
				var bad []string
				for _, name := range allowedTools {
					if !valid[name] {
						bad = append(bad, name)
					}
				}
				if len(bad) > 0 {
					return nil, fmt.Errorf("unknown tool name(s) for %s: %s — call get_integration(slug=%q) to see the full list", slug, strings.Join(bad, ", "), slug)
				}
			}
			toolCount := len(app.Tools)
			if len(allowedTools) > 0 {
				toolCount = len(allowedTools)
			}
			srvID, _ := store.CreateMCPServerFromConnection(userID, conn, toolCount, allowedTools)

			// Return stable identifiers. Capability-bearing runtime URLs are
			// resolved internally when an agent is attached to the MCP row.
			return map[string]any{
				"connection_id": conn.ID,
				"mcp_server_id": srvID,
				"name":          conn.Name,
				"app_slug":      conn.AppSlug,
				"status":        "connected",
				"tools_count":   toolCount,
				"allowed_tools": allowedTools,
				"next_step":     "Attach mcp_server_id to an agent with agents_update.",
			}, nil

		case "create_mcp_server_from_connection":
			connID, _ := parseIntArg(args["connection_id"])
			scopedName, _ := args["name"].(string)
			allowedTools := parseCSV(args["allowed_tools"])
			if len(allowedTools) == 0 {
				return nil, fmt.Errorf("allowed_tools is required — this tool exists to make a narrower view of an existing connection. Use list_mcp_servers if you want the default full-tool view.")
			}
			conn, _, err := store.GetConnection(userID, connID)
			if err != nil {
				return nil, fmt.Errorf("connection %d not found", connID)
			}
			app := catalog.Get(conn.AppSlug)
			if app == nil {
				return nil, fmt.Errorf("app %q not found in catalog", conn.AppSlug)
			}
			// Validate tool names against the app catalog. Accept bare,
			// canonical-MCP-prefixed, and legacy app-slug-prefixed forms.
			canonPrefix := store.CanonicalMCPNameForConnection(conn.ID)
			valid := map[string]bool{}
			for _, t := range app.Tools {
				valid[t.Name] = true
				valid[canonPrefix+"_"+t.Name] = true
				valid[conn.AppSlug+"_"+t.Name] = true
			}
			var bad []string
			for _, name := range allowedTools {
				if !valid[name] {
					bad = append(bad, name)
				}
			}
			if len(bad) > 0 {
				return nil, fmt.Errorf("unknown tool name(s): %s", strings.Join(bad, ", "))
			}
			if scopedName == "" {
				scopedName = fmt.Sprintf("%s-scoped-%d", conn.AppSlug, len(allowedTools))
			}
			row, err := store.CreateMCPServerExt(MCPServerInput{
				UserID:       userID,
				Name:         scopedName,
				Description:  fmt.Sprintf("Scoped view of %s — %d tools", conn.AppName, len(allowedTools)),
				Source:       "local",
				Transport:    "http",
				ConnectionID: conn.ID,
				ProjectID:    conn.ProjectID,
				AllowedTools: allowedTools,
			})
			if err != nil {
				return nil, fmt.Errorf("create scoped mcp_server: %w", err)
			}
			return map[string]any{
				"id":            row.ID,
				"name":          row.Name,
				"connection_id": conn.ID,
				"allowed_tools": allowedTools,
				"status":        "created",
			}, nil

		case "update_mcp_server_tools":
			serverID, _ := parseIntArg(args["id"])
			allowedTools := parseCSV(args["allowed_tools"])
			if err := store.UpdateMCPServerAllowedTools(userID, serverID, allowedTools); err != nil {
				return nil, err
			}
			return map[string]any{
				"id":            serverID,
				"allowed_tools": allowedTools,
				"note":          "The gateway applies the tool filter immediately.",
			}, nil

		case "delete_connection":
			id, _ := parseIntArg(args["id"])
			store.DeleteMCPServerByConnection(id)
			store.DeleteConnection(userID, id)
			return map[string]string{"status": "deleted"}, nil

		// --- MCP Servers ---
		case "list_mcp_servers":
			serverPort := os.Getenv("PORT")
			if serverPort == "" {
				serverPort = "8080"
			}
			servers, err := listGatewayMCPServers(store, userID, projectID, args, serverPort, instanceSecret)
			if err != nil {
				return nil, err
			}
			query, _ := args["query"].(string)
			items := make([]any, 0, len(servers))
			for _, server := range servers {
				if gatewayQueryMatch(query, server.Name, server.Description, server.Kind, server.Status) {
					items = append(items, server)
				}
			}
			return gatewayPage(items, args, "servers")

		case "create_mcp_server":
			name, _ := args["name"].(string)
			command, _ := args["command"].(string)
			desc, _ := args["description"].(string)

			mcpArgs := parseCSV(args["args"])
			argsJSON, _ := json.Marshal(mcpArgs)

			record, err := store.CreateMCPServer(userID, name, command, string(argsJSON), "", desc)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"id": record.ID, "name": record.Name, "description": gatewayCompactText(record.Description, gatewayDescriptionSize),
				"status": record.Status, "source": record.Source, "transport": record.Transport,
			}, nil

		case "start_mcp_server":
			id, _ := parseIntArg(args["id"])
			record, encEnv, err := store.GetMCPServer(userID, id)
			if err != nil {
				return nil, fmt.Errorf("server not found")
			}
			if record.Source == platformMCPSource {
				return nil, fmt.Errorf("built-in capability is always available")
			}
			env := map[string]string{}
			if encEnv != "" {
				if plain, err := Decrypt(secret, encEnv); err == nil {
					json.Unmarshal([]byte(plain), &env)
				}
			}
			mcpMgr := NewMCPManager()
			proc, err := mcpMgr.Start(record, env)
			if err != nil {
				return nil, err
			}
			store.UpdateMCPServerStatus(id, "running", len(proc.Tools), proc.cmd.Process.Pid)
			return map[string]any{"status": "running", "tool_count": len(proc.Tools)}, nil

		case "stop_mcp_server":
			id, _ := parseIntArg(args["id"])
			record, _, err := store.GetMCPServer(userID, id)
			if err != nil {
				return nil, fmt.Errorf("server not found")
			}
			if record.Source == platformMCPSource {
				return nil, fmt.Errorf("detach the built-in capability from an agent instead")
			}
			store.UpdateMCPServerStatus(id, "stopped", 0, 0)
			return map[string]string{"status": "stopped"}, nil

		case "delete_mcp_server":
			id, _ := parseIntArg(args["id"])
			if err := store.DeleteMCPServer(userID, id); err != nil {
				return nil, err
			}
			return map[string]string{"status": "deleted"}, nil

		case "list_server_tools":
			id, _ := parseIntArg(args["id"])
			if record, _, err := store.GetMCPServer(userID, id); err == nil && record.Source == platformMCPSource {
				list := []any{}
				query, _ := args["query"].(string)
				for _, tool := range tools {
					if projectID != "" && !projectConversationGatewayTools[tool.Name] {
						continue
					}
					if gatewayQueryMatch(query, tool.Name, tool.Description) {
						list = append(list, map[string]string{"name": tool.Name, "description": gatewayCompactText(tool.Description, gatewayDescriptionSize)})
					}
				}
				return gatewayPage(list, args, "tools")
			}
			// For local integrations, get tools from catalog
			var connID int64
			store.dbQueryRow("SELECT connection_id FROM mcp_servers WHERE id = ? AND user_id = ?", id, userID).Scan(&connID)
			if connID > 0 {
				conn, _, err := store.GetConnection(userID, connID)
				if err == nil {
					if app := catalog.Get(conn.AppSlug); app != nil {
						prefix := store.CanonicalMCPNameForConnection(conn.ID)
						var toolList []any
						query, _ := args["query"].(string)
						for _, t := range app.Tools {
							name := prefix + "_" + t.Name
							if !gatewayQueryMatch(query, name, t.Description) {
								continue
							}
							toolList = append(toolList, map[string]string{
								"name":        name,
								"description": gatewayCompactText(t.Description, gatewayDescriptionSize),
								"method":      t.Method,
							})
						}
						return gatewayPage(toolList, args, "tools")
					}
				}
			}
			return gatewayPage([]any{}, args, "tools")

		// --- Subscriptions ---
		case "list_subscribable":
			conns, err := store.ListConnections(userID, projectID)
			if err != nil {
				return nil, err
			}
			var result []any
			for _, c := range conns {
				if app := catalog.Get(c.AppSlug); app != nil {
					if app.Webhooks != nil && len(app.Webhooks.Events) > 0 {
						events := make([]map[string]any, 0, len(app.Webhooks.Events))
						for _, event := range app.Webhooks.Events {
							events = append(events, map[string]any{
								"name": event.Name, "description": gatewayCompactText(event.Description, gatewayDescriptionSize),
								"delivery": event.Delivery,
							})
						}
						result = append(result, map[string]any{"connection_id": c.ID, "app_slug": c.AppSlug, "app_name": c.AppName, "events": events})
					}
				}
			}
			return gatewayPage(result, args, "connections")

		case "create_subscription":
			connIDRaw, _ := parseIntArg(args["connection_id"])
			subName, _ := args["name"].(string)
			threadID, _ := args["thread_id"].(string)
			intervalSeconds, _ := parseIntArg(args["interval_seconds"])
			pollInput := map[string]any{}
			switch v := args["poll_input"].(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					if err := json.Unmarshal([]byte(v), &pollInput); err != nil {
						return nil, fmt.Errorf("poll_input must be a JSON object")
					}
				}
			case map[string]any:
				pollInput = v
			}
			eventsList := parseCSV(args["events"])
			deliveryOpts, err := parseSubscriptionDeliveryOptions(args, time.Now().UTC())
			if err != nil {
				return nil, err
			}

			conn, encCreds, err := store.GetConnection(userID, connIDRaw)
			if err != nil {
				return nil, fmt.Errorf("connection not found")
			}

			app := catalog.Get(conn.AppSlug)
			if app == nil {
				return nil, fmt.Errorf("app %q not found", conn.AppSlug)
			}

			// Validate event names against the app's webhook events
			if len(eventsList) > 0 && app.Webhooks != nil {
				validEvents := map[string]bool{}
				for _, e := range app.Webhooks.Events {
					validEvents[e.Name] = true
				}
				var invalid []string
				for _, e := range eventsList {
					if !validEvents[e] {
						invalid = append(invalid, e)
					}
				}
				if len(invalid) > 0 {
					var validNames []string
					for _, e := range app.Webhooks.Events {
						validNames = append(validNames, e.Name)
					}
					return nil, fmt.Errorf("invalid event names: %v. Valid events: %v", invalid, validNames)
				}
			}

			if subName == "" {
				subName = conn.AppName + " webhooks"
			}

			// Get instance ID from env (this gateway runs for a specific instance)
			instanceID := int64(0)
			if id := os.Getenv("INSTANCE_ID"); id != "" {
				fmt.Sscanf(id, "%d", &instanceID)
			}

			if cfg, event, err := buildStoredPollConfig(app, eventsList, int(intervalSeconds), pollInput); err != nil {
				return nil, err
			} else if cfg != nil && event != nil {
				if len(eventsList) == 0 {
					eventsList = []string{event.Name}
				}
				cfgJSON, _ := json.Marshal(cfg)
				sub, err := store.CreatePollSubscriptionWithOptions(userID, instanceID, conn.ID, subName, conn.AppSlug, event.Description, threadID, conn.ProjectID, eventsList, string(cfgJSON), time.Now().UTC(), false, deliveryOpts)
				if err != nil {
					return nil, fmt.Errorf("create poll subscription: %w", err)
				}
				out := map[string]any{
					"id":               sub.ID,
					"delivery":         "poll",
					"events":           eventsList,
					"auto_registered":  false,
					"interval_seconds": cfg.IntervalSeconds,
				}
				for key, value := range subscriptionDeliveryOptionsSummary(sub) {
					out[key] = value
				}
				return out, nil
			}

			webhookPath := generateToken(16)
			// Resolve public base URL the same way the parent server does:
			// server_settings.public_url > PUBLIC_URL env > localhost. The
			// mcp-gateway runs as a subprocess with its own DB handle so we
			// query the settings table directly here.
			publicURL := store.GetSetting("public_url")
			if publicURL == "" {
				publicURL = os.Getenv("PUBLIC_URL")
			}
			var webhookURL string
			if publicURL != "" {
				webhookURL = strings.TrimSuffix(publicURL, "/") + "/webhooks/" + webhookPath
			} else {
				serverPort := os.Getenv("PORT")
				if serverPort == "" {
					serverPort = "8080"
				}
				webhookURL = fmt.Sprintf("http://127.0.0.1:%s/webhooks/%s", serverPort, webhookPath)
			}

			sub, err := store.CreateSubscriptionWithOptions(userID, instanceID, conn.ID, subName, conn.AppSlug, "", webhookPath, "", threadID, conn.ProjectID, eventsList, false, deliveryOpts)
			if err != nil {
				return nil, fmt.Errorf("create subscription: %w", err)
			}

			// Auto-register webhook with external service using webhooks.registration config
			autoRegistered := false
			if app.Webhooks != nil && app.Webhooks.Registration != nil && app.Webhooks.Registration.ManualSetup == "" {
				plain, err := Decrypt(secret, encCreds)
				if err != nil {
					log.Printf("[WEBHOOK-REG] decrypt error: %v", err)
				} else {
					reg := app.Webhooks.Registration
					headers := map[string]string{"Content-Type": "application/json"}
					for k, v := range app.Auth.Headers {
						headers[k] = resolveCredTemplate(v, plain)
					}

					reqBody := map[string]any{}
					if reg.Extra != nil {
						for k, v := range reg.Extra {
							reqBody[k] = v
						}
					}
					setField(reqBody, reg.URLField, webhookURL)
					if reg.EventsField != "" && len(eventsList) > 0 {
						setField(reqBody, reg.EventsField, eventsList)
					}

					regURL := strings.TrimSuffix(app.BaseURL, "/") + reg.Path
					regBodyJSON, _ := json.Marshal(reqBody)
					req, err := http.NewRequest(reg.Method, regURL, strings.NewReader(string(regBodyJSON)))
					if err == nil {
						for k, v := range headers {
							req.Header.Set(k, v)
						}
						resp, err := webhookHTTPClient.Do(req)
						if err != nil {
							log.Printf("[WEBHOOK-REG] error: %v", err)
						} else {
							respBody, _ := io.ReadAll(io.LimitReader(resp.Body, webhookResponseLimit))
							resp.Body.Close()
							if resp.StatusCode >= 200 && resp.StatusCode < 300 {
								autoRegistered = true
								if reg.IDField != "" {
									var respData map[string]any
									if json.Unmarshal(respBody, &respData) == nil {
										extID := extractJSONPath(respData, reg.IDField)
										if extID != "" {
											store.SetSubscriptionExternalID(sub.ID, extID)
										}
									}
								}
							} else {
								log.Printf("[WEBHOOK-REG] failed %d: %s", resp.StatusCode, string(respBody))
							}
						}
					}
				}
			} else {
			}

			out := map[string]any{
				"id":                    sub.ID,
				"events":                eventsList,
				"auto_registered":       autoRegistered,
				"status":                "created",
				"manual_setup_required": !autoRegistered,
				"next_step": func() string {
					if autoRegistered {
						return "Webhook registration completed."
					}
					return "Complete any provider-specific manual webhook setup in the dashboard."
				}(),
			}
			for key, value := range subscriptionDeliveryOptionsSummary(sub) {
				out[key] = value
			}
			return out, nil

		case "list_subscriptions":
			// Scope to the instance's project so agents only see what's
			// relevant to their workspace. ListSubscriptions already
			// includes legacy unscoped rows (project_id = '') in its
			// OR clause so older subs still surface.
			subs, err := store.ListSubscriptions(userID, projectID)
			if err != nil {
				return nil, err
			}
			items := make([]any, 0, len(subs))
			for _, sub := range subs {
				item := map[string]any{
					"id": sub.ID, "connection_id": sub.ConnectionID, "name": sub.Name,
					"integration": sub.Slug, "description": gatewayCompactText(sub.Description, gatewayDescriptionSize),
					"enabled": sub.Enabled, "thread_id": sub.ThreadID, "project_id": sub.ProjectID,
					"events": sub.Events, "delivery": sub.Delivery, "last_run_at": sub.LastRunAt,
					"next_run_at": sub.NextRunAt, "failure_count": sub.FailureCount,
					"last_error": gatewayCompactText(sub.LastError, gatewayDescriptionSize),
				}
				for key, value := range subscriptionDeliveryOptionsSummary(&sub) {
					item[key] = value
				}
				items = append(items, item)
			}
			return gatewayPage(items, args, "subscriptions")

		case "delete_subscription":
			id, _ := args["id"].(string)
			store.DeleteSubscription(userID, id)
			return map[string]string{"status": "deleted"}, nil

		// --- Providers ---
		case "list_providers":
			providers, err := store.ListProviders(userID, projectID)
			if err != nil {
				return nil, err
			}
			items := make([]any, 0, len(providers))
			for _, provider := range providers {
				items = append(items, map[string]any{
					"id": provider.ID, "type": provider.Type, "name": provider.Name,
					"status": provider.Status, "project_id": provider.ProjectID,
				})
			}
			return gatewayPage(items, args, "providers")

		case "activate_provider":
			ptype, _ := args["type"].(string)
			pname, _ := args["name"].(string)

			data := map[string]string{}
			switch v := args["credentials"].(type) {
			case string:
				if v != "" {
					json.Unmarshal([]byte(v), &data)
				}
			case map[string]any:
				for k, val := range v {
					data[k] = fmt.Sprintf("%v", val)
				}
			}
			if len(data) == 0 {
				data = map[string]string{"_enabled": "true"}
			}

			dataJSON, _ := json.Marshal(data)
			encrypted, _ := Encrypt(secret, string(dataJSON))
			provider, err := store.CreateProvider(userID, 0, ptype, pname, encrypted)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"id": provider.ID, "type": provider.Type, "name": provider.Name,
				"status": provider.Status, "project_id": provider.ProjectID,
			}, nil

		case "deactivate_provider":
			id, _ := parseIntArg(args["id"])
			store.DeleteProvider(userID, id)
			return map[string]string{"status": "deleted"}, nil

		// --- Credential-group (suite) management ---
		case "list_credential_groups":
			groups := catalog.ListGroups()
			items := make([]any, 0, len(groups))
			for _, group := range groups {
				items = append(items, group)
			}
			return gatewayPage(items, args, "credential_groups")

		case "add_account_credential":
			groupID, _ := args["group_id"].(string)
			if groupID == "" {
				return nil, fmt.Errorf("group_id required")
			}
			g := catalog.GetGroup(groupID)
			if g == nil {
				return nil, fmt.Errorf("group %q not found", groupID)
			}
			app := catalog.Get(g.Members[0])
			if app == nil {
				return nil, fmt.Errorf("group %q has no resolvable members", groupID)
			}
			creds, ok, err := optionalStringMapArg(args["credentials"])
			if err != nil || !ok {
				return nil, fmt.Errorf("credentials must be a JSON object")
			}
			projects, err := discoverProjects(app, &g.Meta, creds)
			if err != nil {
				return nil, err
			}
			blob := map[string]string{credKeyType: "master", credKeyGroup: groupID, credKeyScope: "account"}
			for k, v := range creds {
				blob[k] = v
			}
			cacheBytes, _ := json.Marshal(projects)
			blob[credKeyProjectsCache] = string(cacheBytes)
			encoded, _ := json.Marshal(blob)
			enc, err := Encrypt(secret, string(encoded))
			if err != nil {
				return nil, err
			}
			// Upsert
			existingID := int64(0)
			all, _ := store.ListConnections(userID, projectID)
			for _, c := range all {
				if c.AppSlug == MasterSlug(groupID) {
					existingID = c.ID
					break
				}
			}
			if existingID != 0 {
				if err := store.UpdateConnectionCredentials(existingID, enc); err != nil {
					return nil, err
				}
				return map[string]any{"master_id": existingID, "project_count": len(projects), "updated": true, "next_step": "Call list_group_projects to review discovered projects."}, nil
			}
			conn, err := store.CreateConnectionExt(ConnectionInput{
				UserID: userID, AppSlug: MasterSlug(groupID), AppName: g.Meta.Name,
				Name: g.Meta.Name + " master", AuthType: "api_key",
				EncryptedCreds: enc, Status: "active", Source: "local", ProjectID: projectID,
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{"master_id": conn.ID, "project_count": len(projects), "created": true, "next_step": "Call list_group_projects to review discovered projects."}, nil

		case "list_group_projects":
			groupID, _ := args["group_id"].(string)
			all, _ := store.ListConnections(userID, projectID)
			for _, c := range all {
				if c.AppSlug != MasterSlug(groupID) {
					continue
				}
				_, enc, err := store.GetConnection(userID, c.ID)
				if err != nil {
					return nil, err
				}
				plain, err := Decrypt(secret, enc)
				if err != nil {
					return nil, err
				}
				var blob map[string]string
				json.Unmarshal([]byte(plain), &blob)
				var projects []CachedProject
				json.Unmarshal([]byte(blob[credKeyProjectsCache]), &projects)
				query, _ := args["query"].(string)
				items := make([]any, 0, len(projects))
				for _, project := range projects {
					if gatewayQueryMatch(query, project.ID, project.Label) {
						items = append(items, project)
					}
				}
				page, err := gatewayPage(items, args, "projects")
				if err != nil {
					return nil, err
				}
				page["master_id"] = c.ID
				return page, nil
			}
			return nil, fmt.Errorf("no master credential for group %q — call add_account_credential first", groupID)

		case "refresh_group_projects":
			groupID, _ := args["group_id"].(string)
			g := catalog.GetGroup(groupID)
			app := catalog.Get(g.Members[0])
			if g == nil || app == nil {
				return nil, fmt.Errorf("group %q not found", groupID)
			}
			all, _ := store.ListConnections(userID, projectID)
			for _, c := range all {
				if c.AppSlug != MasterSlug(groupID) {
					continue
				}
				_, enc, _ := store.GetConnection(userID, c.ID)
				plain, _ := Decrypt(secret, enc)
				var blob map[string]string
				json.Unmarshal([]byte(plain), &blob)
				real := stripReservedCreds(blob)
				projects, err := discoverProjects(app, &g.Meta, real)
				if err != nil {
					return nil, err
				}
				cacheBytes, _ := json.Marshal(projects)
				blob[credKeyProjectsCache] = string(cacheBytes)
				encoded, _ := json.Marshal(blob)
				enc2, _ := Encrypt(secret, string(encoded))
				store.UpdateConnectionCredentials(c.ID, enc2)
				return map[string]any{"project_count": len(projects), "refreshed": true, "next_step": "Call list_group_projects to review the refreshed cache."}, nil
			}
			return nil, fmt.Errorf("no master for group %q", groupID)

		case "enable_apps_for_projects":
			groupID, _ := args["group_id"].(string)
			g := catalog.GetGroup(groupID)
			if g == nil {
				return nil, fmt.Errorf("group %q not found", groupID)
			}
			var selections []struct {
				AppSlug           string `json:"app_slug"`
				ExternalProjectID string `json:"external_project_id"`
				Label             string `json:"label"`
			}
			rawSelections, err := json.Marshal(args["selections"])
			if legacy, ok := args["selections"].(string); ok {
				rawSelections = []byte(legacy)
			}
			if err != nil || json.Unmarshal(rawSelections, &selections) != nil {
				return nil, fmt.Errorf("selections must be an array of objects")
			}
			members := map[string]bool{}
			for _, m := range g.Members {
				members[m] = true
			}
			var masterID int64
			all, _ := store.ListConnections(userID, projectID)
			existing := map[string]int64{}
			for _, c := range all {
				if c.AppSlug == MasterSlug(groupID) {
					masterID = c.ID
					continue
				}
				if !members[c.AppSlug] {
					continue
				}
				_, enc, err := store.GetConnection(userID, c.ID)
				if err != nil {
					continue
				}
				plain, err := Decrypt(secret, enc)
				if err != nil {
					continue
				}
				var cb map[string]string
				json.Unmarshal([]byte(plain), &cb)
				if cb[credKeyType] != "child" {
					continue
				}
				existing[c.AppSlug+"|"+cb[credKeyProjectID]] = c.ID
			}
			if masterID == 0 {
				return nil, fmt.Errorf("no master for group %q — add_account_credential first", groupID)
			}
			created := []map[string]any{}
			for _, sel := range selections {
				if !members[sel.AppSlug] {
					continue
				}
				key := sel.AppSlug + "|" + sel.ExternalProjectID
				if _, ok := existing[key]; ok {
					continue
				}
				app := catalog.Get(sel.AppSlug)
				if app == nil {
					continue
				}
				blob := map[string]string{
					credKeyType: "child", credKeyMasterID: strconv.FormatInt(masterID, 10),
					credKeyProjectID: sel.ExternalProjectID,
				}
				encoded, _ := json.Marshal(blob)
				enc, err := Encrypt(secret, string(encoded))
				if err != nil {
					continue
				}
				connName := sel.Label
				if connName == "" {
					connName = sel.ExternalProjectID
				}
				conn, err := store.CreateConnectionExt(ConnectionInput{
					UserID: userID, AppSlug: sel.AppSlug, AppName: app.Name,
					Name: connName, AuthType: "api_key",
					EncryptedCreds: enc, Status: "active", Source: "local", ProjectID: projectID,
				})
				if err != nil {
					continue
				}
				// Register the MCP row so the connection is callable.
				// Slug base encodes both the service and project so
				// tool prefixes stay distinct across fan-outs.
				store.CreateMCPServerFromConnectionWithSlug(userID, conn, len(app.Tools), sel.AppSlug+"-"+connName)
				created = append(created, map[string]any{"id": conn.ID, "app_slug": conn.AppSlug, "project_id": sel.ExternalProjectID})
			}
			createdIDs := make([]any, 0, len(created))
			for _, row := range created {
				createdIDs = append(createdIDs, row["id"])
			}
			return map[string]any{"created_count": len(created), "created_connection_ids": createdIDs, "already_exists": len(existing)}, nil

		case "delete_group_credential":
			groupID, _ := args["group_id"].(string)
			g := catalog.GetGroup(groupID)
			members := map[string]bool{}
			if g != nil {
				for _, m := range g.Members {
					members[m] = true
				}
			}
			all, _ := store.ListConnections(userID, projectID)
			var masterID int64
			masterSlug := MasterSlug(groupID)
			for _, c := range all {
				if c.AppSlug == masterSlug {
					masterID = c.ID
					break
				}
			}
			if masterID == 0 {
				return map[string]any{"removed": 0}, nil
			}
			masterIDStr := strconv.FormatInt(masterID, 10)
			removed := 0
			for _, c := range all {
				if !members[c.AppSlug] {
					continue
				}
				_, enc, err := store.GetConnection(userID, c.ID)
				if err != nil {
					continue
				}
				plain, err := Decrypt(secret, enc)
				if err != nil {
					continue
				}
				var cb map[string]string
				json.Unmarshal([]byte(plain), &cb)
				if cb[credKeyType] != "child" || cb[credKeyMasterID] != masterIDStr {
					continue
				}
				if err := store.DeleteConnection(userID, c.ID); err == nil {
					removed++
				}
			}
			store.DeleteConnection(userID, masterID)
			return map[string]any{"removed": removed + 1}, nil

		default:
			return nil, fmt.Errorf("unknown tool %q", name)
		}
	}

	// Stdio JSON-RPC server loop
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      *int64          `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}

		if req.ID == nil {
			continue // notification
		}

		var result any
		var rpcErr *jsonRPCError

		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "apteva-gateway", "version": "1.0.0"},
			}

		case "tools/list":
			result = map[string]any{"tools": tools}

		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			json.Unmarshal(req.Params, &params)

			res, err := handle(params.Name, params.Arguments)
			if err != nil {
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("error: %v", err)}},
					"isError": true,
				}
			} else {
				text, marshalErr := gatewayMarshalToolResult(res)
				if marshalErr != nil {
					result = map[string]any{
						"content": []map[string]any{{"type": "text", "text": "error: " + marshalErr.Error()}},
						"isError": true,
					}
				} else {
					result = map[string]any{
						"content": []map[string]any{{"type": "text", "text": string(text)}},
						"isError": false,
					}
				}
			}

		default:
			rpcErr = &jsonRPCError{Code: -32601, Message: "method not found"}
		}

		resp := map[string]any{"jsonrpc": "2.0", "id": *req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		data, _ := json.Marshal(resp)
		fmt.Fprintf(os.Stdout, "%s\n", data)
	}

	return nil
}

type gatewayMCPServer struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	Description       string `json:"description,omitempty"`
	Status            string `json:"status"`
	ToolCount         int    `json:"tool_count"`
	Source            string `json:"source"`
	Transport         string `json:"transport"`
	ConnectionID      int64  `json:"connection_id,omitempty"`
	ProjectID         string `json:"project_id,omitempty"`
	Restricted        bool   `json:"restricted"`
	AllowedToolCount  int    `json:"allowed_tool_count,omitempty"`
	Kind              string `json:"kind"`
	CreatedVia        string `json:"created_via,omitempty"`
	OwnerAppInstallID int64  `json:"owner_app_install_id,omitempty"`
	// Deprecated compatibility fields are intentionally never populated or
	// serialized. Runtime capabilities must not cross the agent result boundary.
	MCPURL      string         `json:"-"`
	ProxyConfig map[string]any `json:"-"`
}

func listGatewayMCPServers(store *Store, userID int64, defaultProjectID string, args map[string]any, serverPort, instanceSecret string) ([]gatewayMCPServer, error) {
	if err := store.ensurePlatformMCPInventory(userID); err != nil {
		return nil, err
	}
	_ = serverPort
	_ = instanceSecret
	projectID, _ := args["project_id"].(string)
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		projectID = defaultProjectID
	}

	kindFilter, err := normalizeGatewayMCPKind(args["kind"])
	if err != nil {
		return nil, err
	}

	includeAppOwned := true
	if v, ok, err := optionalBoolArg(args["include_app_owned"]); err != nil {
		return nil, fmt.Errorf("include_app_owned must be true or false")
	} else if ok {
		includeAppOwned = v
	}

	servers, err := store.ListMCPServers(userID, projectID)
	if err != nil {
		return nil, err
	}
	if projectID != "" {
		canViewManaged := store.GetPlatformRole(userID) == PlatformAdmin
		if !canViewManaged {
			if role, roleErr := store.GetProjectRole(projectID, userID); roleErr == nil && role.Rank() >= ProjectViewer.Rank() {
				canViewManaged = true
			}
		}
		if canViewManaged {
			if managedRows, managedErr := store.ListManagedMCPsInProject(projectID); managedErr == nil {
				seen := make(map[int64]bool, len(servers))
				for _, row := range servers {
					seen[row.ID] = true
				}
				for _, row := range managedRows {
					if !seen[row.ID] {
						servers = append(servers, row)
					}
				}
			}
		}
	}

	result := make([]gatewayMCPServer, 0, len(servers))
	for _, srv := range servers {
		createdVia, ownerID := gatewayMCPConnectionMeta(store, srv.ConnectionID)
		kind := classifyGatewayMCPServer(srv, createdVia, ownerID)
		if kindFilter != "" && kind != kindFilter {
			continue
		}
		if kindFilter == "" && !includeAppOwned && kind == "app" {
			continue
		}

		row := gatewayMCPServer{
			ID: srv.ID, Name: srv.Name, Description: gatewayCompactText(srv.Description, gatewayDescriptionSize),
			Status: srv.Status, ToolCount: srv.ToolCount, Source: srv.Source, Transport: srv.Transport,
			ConnectionID: srv.ConnectionID, ProjectID: srv.ProjectID,
			Restricted: len(srv.AllowedTools) > 0, AllowedToolCount: len(srv.AllowedTools),
			Kind:              kind,
			CreatedVia:        createdVia,
			OwnerAppInstallID: ownerID,
		}
		if (srv.Source == "local" && srv.ConnectionID > 0) || srv.Source == "app" {
			row.Status = "running"
		} else if srv.Source == "remote" && row.Status == "" {
			row.Status = "unprobed"
		}

		result = append(result, row)
	}
	return result, nil
}

func gatewayMCPConnectionMeta(store *Store, connID int64) (string, int64) {
	if connID <= 0 {
		return "", 0
	}
	var createdVia string
	var ownerID int64
	_ = store.dbQueryRow(
		`SELECT COALESCE(created_via, ''), COALESCE(owner_app_install_id, 0) FROM connections WHERE id=?`,
		connID,
	).Scan(&createdVia, &ownerID)
	return createdVia, ownerID
}

func classifyGatewayMCPServer(srv MCPServerRecord, createdVia string, ownerID int64) string {
	if srv.Source == "app" || ownerID > 0 || createdVia == "app_install" {
		return "app"
	}
	if srv.Source == "remote" {
		return "remote"
	}
	if srv.Source == "local" && srv.ConnectionID > 0 {
		return "integration"
	}
	return "custom"
}

func normalizeGatewayMCPKind(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	raw, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("kind must be app, integration, custom, remote, or all")
	}
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "", "all", "any":
		return "", nil
	case "app", "apps", "app_mcp", "app-mcp", "app_owned", "app-owned":
		return "app", nil
	case "integration", "integrations", "integration_mcp", "integration-mcp", "local":
		return "integration", nil
	case "custom", "manual", "stdio":
		return "custom", nil
	case "remote", "hosted":
		return "remote", nil
	default:
		return "", fmt.Errorf("kind must be app, integration, custom, remote, or all")
	}
}

func parseIntArg(v any) (int64, error) {
	switch val := v.(type) {
	case string:
		return strconv.ParseInt(val, 10, 64)
	case int:
		return int64(val), nil
	case int64:
		return val, nil
	case float64:
		return int64(val), nil
	default:
		return 0, fmt.Errorf("invalid ID")
	}
}

type gatewayAPIClient struct {
	baseURL        string
	userID         int64
	instanceSecret string
	// callerAgentID is the agent this gateway process acts for, or 0.
	callerAgentID int64
}

type gatewayAPIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *gatewayAPIError) Error() string {
	return fmt.Sprintf("%s %s failed: status=%d body=%s", e.Method, e.Path, e.StatusCode, e.Body)
}

func newGatewayAPIClient(userID int64) gatewayAPIClient {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	baseURL := strings.TrimRight(os.Getenv("APTEVA_INTERNAL_SERVER_URL"), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:" + port
	}
	baseURL = strings.TrimRight(baseURL, "/") + "/api"
	secret := os.Getenv("INSTANCE_SECRET")
	if secret == "" {
		secret = os.Getenv("AGENT_SECRET")
	}
	callerAgentID, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("APTEVA_CALLER_AGENT_ID")), 10, 64)
	return gatewayAPIClient{baseURL: baseURL, userID: userID, instanceSecret: secret, callerAgentID: callerAgentID}
}

func (c gatewayAPIClient) do(method, path string, body any, out any) error {
	timeout := 30 * time.Second
	if strings.HasSuffix(path, "/setup/apply") {
		timeout = 10 * time.Minute
	}
	return c.doWithTimeout(method, path, body, out, timeout)
}

func (c gatewayAPIClient) doWithTimeout(method, path string, body any, out any, timeout time.Duration) error {
	if c.instanceSecret == "" {
		return fmt.Errorf("internal server API auth unavailable: INSTANCE_SECRET is not set")
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("X-Agent-Secret", c.instanceSecret)
	req.Header.Set("X-Apteva-MCP-User-ID", strconv.FormatInt(c.userID, 10))
	if c.callerAgentID > 0 {
		req.Header.Set(internalCallerAgentHeader, strconv.FormatInt(c.callerAgentID, 10))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &gatewayAPIError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(respBody))}
	}
	if out == nil || len(respBody) == 0 {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func handleGatewayAppTool(name string, args map[string]any, defaultProjectID string, serverAPI gatewayAPIClient, store *Store) (any, error) {
	switch name {
	case "apps_list":
		pid := gatewayProjectIDArg(args, defaultProjectID)
		path := "/apps"
		if pid != "" {
			path += "?project_id=" + url.QueryEscape(pid)
		}
		var out any
		if err := serverAPI.do(http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		query, _ := args["query"].(string)
		items := []any{}
		for _, value := range gatewayArray(out) {
			row := compactGatewayApp(value, false)
			if row != nil && gatewayQueryMatch(query, row["name"], row["display_name"], row["description"], row["status"]) {
				items = append(items, row)
			}
		}
		page, err := gatewayPage(items, args, "apps")
		if err != nil {
			return nil, err
		}
		// Only the returned page is looked up, in one query.
		var shown []map[string]any
		for _, value := range gatewayArray(page["apps"]) {
			if row, ok := value.(map[string]any); ok {
				shown = append(shown, row)
			}
		}
		if err := gatewayAttachAppAgents(shown, pid, serverAPI, store, gatewayAppListAgentCap); err != nil {
			return nil, err
		}
		page["agent_usage"] = gatewayAppAttachmentGuidance
		return page, nil

	case "apps_get":
		if raw, ok := args["view"]; ok {
			view, valid := raw.(string)
			if !valid || (view != "" && view != "readiness" && view != "details") {
				return nil, fmt.Errorf("view must be readiness or details")
			}
		}
		if _, _, err := optionalBoolArg(args["watch"]); err != nil {
			return nil, fmt.Errorf("watch must be true or false")
		}
		installID, err := parseInstallIDArg(args)
		if err != nil {
			return nil, err
		}
		if view, _ := args["view"].(string); platformInstallIsReadiness(args) {
			var out any
			if err := serverAPI.do(http.MethodGet, fmt.Sprintf("/apps/readiness?install_id=%d", installID), nil, &out); err != nil {
				return nil, err
			}
			return out, nil
		} else if view != "" && view != "details" {
			return nil, fmt.Errorf("view must be readiness or details")
		}
		pid := gatewayProjectIDArg(args, defaultProjectID)
		path := "/apps"
		if pid != "" {
			path += "?project_id=" + url.QueryEscape(pid)
		}
		var out any
		if err := serverAPI.do(http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		for _, value := range gatewayArray(out) {
			row := gatewayObject(value)
			id, _ := parseIntArg(row["install_id"])
			if id == installID {
				app := compactGatewayApp(row, true)
				if err := gatewayAttachAppAgents([]map[string]any{app}, pid, serverAPI, store, 0); err != nil {
					return nil, err
				}
				return app, nil
			}
		}
		return nil, fmt.Errorf("installed app %d not found in the current project", installID)

	case "apps_marketplace":
		pid := gatewayProjectIDArg(args, defaultProjectID)
		params := []string{}
		if pid != "" {
			params = append(params, "project_id="+url.QueryEscape(pid))
		}
		if registryURL, _ := args["registry_url"].(string); strings.TrimSpace(registryURL) != "" {
			params = append(params, "registry_url="+url.QueryEscape(strings.TrimSpace(registryURL)))
		}
		if query, _ := args["query"].(string); strings.TrimSpace(query) != "" {
			params = append(params, "q="+url.QueryEscape(strings.TrimSpace(query)))
		}
		if category, _ := args["category"].(string); strings.TrimSpace(category) != "" {
			params = append(params, "category="+url.QueryEscape(strings.TrimSpace(category)))
		}
		offset, limit, err := gatewayPageArgs(args, int(^uint(0)>>1))
		if err != nil {
			return nil, err
		}
		page := offset/limit + 1
		params = append(params, "page="+strconv.Itoa(page), "page_size="+strconv.Itoa(limit))
		path := "/apps/marketplace"
		if len(params) > 0 {
			path += "?" + strings.Join(params, "&")
		}
		var out any
		if err := serverAPI.do(http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		root := gatewayObject(out)
		apps := gatewayArray(root["apps"])
		compact := make([]any, 0, len(apps))
		for _, app := range apps {
			if row := compactGatewayMarketplaceApp(app); row != nil {
				compact = append(compact, row)
			}
		}
		root["apps"] = compact
		if suggestions := gatewayArray(root["suggestions"]); len(suggestions) > 0 {
			items := []any{}
			for _, suggestion := range suggestions {
				if row := compactGatewayMarketplaceApp(suggestion); row != nil {
					items = append(items, row)
				}
			}
			root["suggestions"] = items
		}
		root["offset"] = offset
		root["limit"] = limit
		root["has_more"] = offset+len(compact) < gatewayIntFromAny(root["total"])
		delete(root, "registry_url")
		delete(root, "page")
		delete(root, "page_size")
		return root, nil

	case "apps_install":
		manifestURL, _ := args["manifest_url"].(string)
		manifestYAML, _ := args["manifest_yaml"].(string)
		manifestURL = strings.TrimSpace(manifestURL)
		manifestYAML = strings.TrimSpace(manifestYAML)
		if manifestURL == "" && manifestYAML == "" {
			return nil, fmt.Errorf("manifest_url or manifest_yaml is required")
		}

		global, globalSet, err := optionalBoolArg(args["global"])
		if err != nil {
			return nil, fmt.Errorf("global must be true or false")
		}
		pid := gatewayProjectIDArg(args, defaultProjectID)
		if pid == "" && (!globalSet || !global) {
			return nil, fmt.Errorf("project_id is required because this gateway has no current project; pass global=true only when intentionally installing globally")
		}
		if global {
			pid = ""
		}

		body := map[string]any{
			"manifest_url":   manifestURL,
			"manifest_yaml":  manifestYAML,
			"project_id":     pid,
			"reuse_existing": true,
		}
		if repo, _ := args["repo"].(string); strings.TrimSpace(repo) != "" {
			body["repo"] = strings.TrimSpace(repo)
		}
		if ref, _ := args["ref"].(string); strings.TrimSpace(ref) != "" {
			body["ref"] = strings.TrimSpace(ref)
		}
		if policy, _ := args["upgrade_policy"].(string); strings.TrimSpace(policy) != "" {
			body["upgrade_policy"] = strings.TrimSpace(policy)
		}
		if cfg, ok, err := optionalStringMapArg(args["config"]); err != nil {
			return nil, fmt.Errorf("config must be a JSON object")
		} else if ok {
			body["config"] = cfg
		}
		if bindings, ok, err := optionalObjectArg(args["bindings"]); err != nil {
			return nil, fmt.Errorf("bindings must be a JSON object")
		} else if ok {
			body["bindings"] = bindings
		}

		var out any
		if err := serverAPI.do(http.MethodPost, "/apps/install", body, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "apps_upgrade":
		installID, err := parseInstallIDArg(args)
		if err != nil {
			return nil, err
		}
		body := map[string]any{}
		if approved, ok, err := optionalBoolArg(args["approve_new_permissions"]); err != nil {
			return nil, fmt.Errorf("approve_new_permissions must be true or false")
		} else if ok {
			body["approve_new_permissions"] = approved
		}
		var out any
		if err := serverAPI.do(http.MethodPost, fmt.Sprintf("/apps/installs/%d/upgrade", installID), body, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "apps_uninstall":
		installID, err := parseInstallIDArg(args)
		if err != nil {
			return nil, err
		}
		projectID := gatewayProjectIDArg(args, defaultProjectID)
		if projectID == "" {
			return nil, fmt.Errorf("project_id is required to uninstall an app")
		}
		params := url.Values{"project_id": []string{projectID}}
		if force, ok, err := optionalBoolArg(args["force"]); err != nil {
			return nil, fmt.Errorf("force must be true or false")
		} else if ok && force {
			params.Set("force", "1")
		}
		path := fmt.Sprintf("/apps/installs/%d?%s", installID, params.Encode())
		var out any
		if err := serverAPI.do(http.MethodDelete, path, nil, &out); err != nil {
			return nil, err
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

func gatewayProjectIDArg(args map[string]any, defaultProjectID string) string {
	pid, _ := args["project_id"].(string)
	pid = strings.TrimSpace(pid)
	if pid == "" {
		pid = strings.TrimSpace(defaultProjectID)
	}
	return pid
}

func parseInstallIDArg(args map[string]any) (int64, error) {
	if v, ok := args["install_id"]; ok {
		id, err := parseIntArg(v)
		if err != nil || id <= 0 {
			return 0, fmt.Errorf("install_id must be a positive integer")
		}
		return id, nil
	}
	id, err := parseIntArg(args["id"])
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("install_id is required")
	}
	return id, nil
}

// isGatewayAgentTool routes every agents_* and agent_* tool to
// handleGatewayAgentTool.
func isGatewayAgentTool(name string) bool {
	return strings.HasPrefix(name, "agents_") || strings.HasPrefix(name, "agent_")
}

func handleGatewayAgentTool(name string, args map[string]any, projectID string, serverAPI gatewayAPIClient, store *Store, selfPath string) (any, error) {
	switch name {
	case "agents_models":
		return gatewayAgentModels(args, projectID, serverAPI)

	case "agents_list":
		pid, _ := args["project_id"].(string)
		if pid == "" {
			pid = projectID
		}
		path := "/agents"
		if pid != "" {
			path += "?project_id=" + url.QueryEscape(pid)
		}
		var out any
		if err := serverAPI.do(http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		query, _ := args["query"].(string)
		rawLabel, _ := args["label"].(string)
		selector, err := parseAgentLabelSelector(rawLabel)
		if err != nil {
			return nil, err
		}
		items := []any{}
		for _, value := range gatewayArray(out) {
			row := compactGatewayAgent(value, false, nil)
			if row != nil && !selector.matches(gatewayAgentLabels(row)) {
				continue
			}
			if row != nil && gatewayQueryMatch(query, row["name"], row["status"], row["mode"], row["project_id"]) {
				items = append(items, row)
			}
		}
		return gatewayPage(items, args, "agents")

	case "agent_list_activity":
		if store == nil {
			return nil, fmt.Errorf("store unavailable")
		}
		opts, err := gatewayAgentActivityOptions(args, projectID)
		if err != nil {
			return nil, err
		}
		return BuildAgentActivity(store, serverAPI.userID, opts)

	case "agents_get":
		id, _ := parseIntArg(args["id"])
		var out any
		if err := serverAPI.do(http.MethodGet, fmt.Sprintf("/agents/%d", id), nil, &out); err != nil {
			return nil, err
		}
		result := compactGatewayAgent(out, true, args)
		capabilities, err := gatewayAgentCapabilities(id, serverAPI, store)
		if err != nil {
			return nil, err
		}
		result["capabilities"] = capabilities
		return result, nil

	case "agents_create":
		agentName, _ := args["name"].(string)
		directive, _ := args["directive"].(string)
		agentName = strings.TrimSpace(agentName)
		directive = strings.TrimSpace(directive)
		templateID, _ := args["template_id"].(string)
		templateID = strings.TrimSpace(templateID)
		if agentName == "" {
			return nil, fmt.Errorf("name is required")
		}
		if directive == "" && templateID == "" {
			return nil, fmt.Errorf("directive is required unless template_id is given")
		}
		// An agent outside every project is easy to create by accident from
		// a conversation without a project, and is then invisible in the
		// project the operator is looking at. Make that choice explicit.
		global, globalSet, err := optionalBoolArg(args["global"])
		if err != nil {
			return nil, fmt.Errorf("global must be true or false")
		}
		pid := gatewayProjectIDArg(args, projectID)
		if pid == "" && (!globalSet || !global) {
			return nil, fmt.Errorf("project_id is required because this conversation has no current project; pass the project's id, or global=true only when the agent should belong to no project")
		}
		if global {
			pid = ""
		}
		rawConfig, hasConfig, err := optionalConfigArg(args["config"])
		if err != nil {
			return nil, err
		}
		var cfg map[string]any
		if hasConfig {
			decoder := json.NewDecoder(strings.NewReader(rawConfig))
			decoder.UseNumber()
			if err := decoder.Decode(&cfg); err != nil || cfg == nil {
				return nil, fmt.Errorf("config must be a JSON object")
			}
			if err := gatewayRejectConfigBehaviorKeys(cfg); err != nil {
				return nil, err
			}
			if err := gatewayRejectConfigModelKeys(cfg); err != nil {
				return nil, err
			}
		}
		// Check the provider and model before anything is created.
		effort, err := gatewayReasoningArg(args)
		if err != nil {
			return nil, err
		}
		selection, err := gatewayCreateModelSelection(args, pid, serverAPI)
		if err != nil {
			return nil, err
		}
		if selection != nil || effort != "" {
			if cfg == nil {
				cfg = map[string]any{}
			}
			if selection != nil {
				gatewayApplyCreateModelSelection(cfg, selection)
			}
			if effort != "" {
				cfg["reasoning"] = effort
			}
			encoded, err := json.Marshal(cfg)
			if err != nil {
				return nil, fmt.Errorf("encode config: %w", err)
			}
			rawConfig, hasConfig = string(encoded), true
		}
		body := map[string]any{
			"name":       agentName,
			"directive":  directive,
			"project_id": pid,
			// Legacy system MCPs are opt-in now — the conversations
			// app owns the conversation surface.
			"include_channels": false,
		}
		if templateID != "" {
			body["template_id"] = templateID
			if raw, ok := args["template_version"]; ok && raw != nil {
				version, err := parseIntArg(raw)
				if err != nil || version <= 0 {
					return nil, fmt.Errorf("template_version must be a positive integer")
				}
				body["template_version"] = version
			}
			if v, ok, err := optionalBoolArg(args["follow_template"]); err != nil {
				return nil, fmt.Errorf("follow_template must be true or false")
			} else if ok {
				body["follow_template"] = v
			}
		}
		if key, _ := args["idempotency_key"].(string); strings.TrimSpace(key) != "" {
			body["idempotency_key"] = strings.TrimSpace(key)
		}
		if mode, _ := args["mode"].(string); mode != "" {
			body["mode"] = mode
		}
		if labels, ok, err := gatewayLabelsArg(args); err != nil {
			return nil, err
		} else if ok {
			body["labels"] = labels
		}
		if level, ok, err := gatewayProactivityArg(args); err != nil {
			return nil, err
		} else if ok {
			body["proactivity"] = level
		}
		if v, ok, err := optionalBoolArg(args["start"]); err != nil {
			return nil, fmt.Errorf("start must be true or false")
		} else if ok {
			body["start"] = v
		}
		if v, ok, err := optionalBoolArg(args["include_channels"]); err != nil {
			return nil, fmt.Errorf("include_channels must be true or false")
		} else if ok {
			body["include_channels"] = v
		}
		if v, ok, err := optionalBoolArg(args["unconscious"]); err != nil {
			return nil, fmt.Errorf("unconscious must be true or false")
		} else if ok {
			body["unconscious"] = v
		}
		if level, ok := args["memory_level"]; ok && level != nil {
			text, isText := level.(string)
			if !isText || !validMemoryLevel(text) {
				return nil, fmt.Errorf("memory_level must be one of %s", strings.Join(memoryLevels, ", "))
			}
			body["memory_level"] = text
		}
		if hasConfig {
			body["config"] = rawConfig
		}
		useDefaultApps := true
		if v, ok, err := optionalBoolArg(args["use_default_apps"]); err != nil {
			return nil, fmt.Errorf("use_default_apps must be true or false")
		} else if ok {
			useDefaultApps = v
		}
		if ids, err := parseIntListArg(args["bound_app_install_ids"]); err != nil {
			return nil, fmt.Errorf("bound_app_install_ids must be comma-separated IDs")
		} else if len(ids) > 0 {
			body["bound_app_install_ids"] = ids
		} else if !useDefaultApps {
			body["bound_app_install_ids"] = []int64{}
		}
		if ids, err := parseIntListArg(args["bound_connection_ids"]); err != nil {
			return nil, fmt.Errorf("bound_connection_ids must be comma-separated IDs")
		} else if len(ids) > 0 {
			body["bound_connection_ids"] = ids
		}
		var out any
		if err := serverAPI.do(http.MethodPost, "/agents", body, &out); err != nil {
			return nil, err
		}
		result := compactGatewayAgent(out, false, nil)
		if result == nil {
			result = map[string]any{}
		}
		// The create route omits an empty project_id; say where the agent is.
		if replayed, _ := result["idempotent_replay"].(bool); !replayed {
			result["project_id"] = pid
			if effort != "" {
				result["reasoning"] = effort
			}
		}
		if project, _ := result["project_id"].(string); project != "" {
			result["scope"] = "project"
		} else {
			result["project_id"] = ""
			result["scope"] = "global"
		}
		if selection != nil {
			if replayed, _ := result["idempotent_replay"].(bool); replayed {
				result["warning"] = "an agent with this idempotency_key already exists and was returned unchanged; its provider and model were not changed. Use agents_update to change them"
			} else {
				result["provider"] = selection.Provider
				if selection.Model != "" {
					result["model"] = selection.Model
					result["model_checked"] = selection.ModelChecked
				}
				if selection.Warning != "" {
					result["warning"] = selection.Warning
				}
			}
		}
		return result, nil

	case "agent_templates_list":
		var templates []AgentTemplate
		if err := serverAPI.do(http.MethodGet, "/agent-templates", nil, &templates); err != nil {
			return nil, err
		}
		query, _ := args["query"].(string)
		query = strings.ToLower(strings.TrimSpace(query))
		out := []map[string]any{}
		for _, t := range templates {
			if t.ID == "empty" || (query != "" && !strings.Contains(strings.ToLower(t.Name), query)) {
				continue
			}
			out = append(out, map[string]any{
				"id": t.ID, "name": t.Name, "source": t.Source, "version": t.Version,
				"mode": t.Mode, "description": t.Description,
			})
		}
		return map[string]any{"templates": out}, nil

	case "agent_templates_save":
		return gatewaySaveAgentTemplate(serverAPI, args)

	case "agents_update":
		if _, ok := args["access"]; ok {
			return nil, fmt.Errorf("access changes require the project proposal service")
		}
		id, _ := parseIntArg(args["id"])
		// Validate attachment shape before any metadata/config side effect.
		cfg, hasConfig, err := optionalConfigArg(args["config"])
		if err != nil {
			return nil, err
		}
		if hasConfig {
			if err := validateAgentAttachmentSettings(cfg); err != nil {
				return nil, err
			}
			if err := validateAgentToolLoadingConfig(cfg); err != nil {
				return nil, err
			}
			patch, err := gatewayConfigObject(cfg)
			if err != nil {
				return nil, err
			}
			if err := gatewayRejectConfigModelKeys(patch); err != nil {
				return nil, err
			}
			if err := gatewayRejectConfigBehaviorKeys(patch); err != nil {
				return nil, err
			}
			if err := gatewayRejectConfigMemoryKeys(patch); err != nil {
				return nil, err
			}
		}
		memoryLevel := ""
		if level, ok := args["memory_level"]; ok && level != nil {
			text, isText := level.(string)
			if !isText || !validMemoryLevel(text) {
				return nil, fmt.Errorf("memory_level must be one of %s", strings.Join(memoryLevels, ", "))
			}
			memoryLevel = text
		}
		proactivity, hasProactivity, err := gatewayProactivityArg(args)
		if err != nil {
			return nil, err
		}
		rawServerTools, hasServerTools := args["apteva_server_tools"]
		if hasServerTools {
			if _, err := parseServerTools(rawServerTools); err != nil {
				return nil, err
			}
		}
		// Check the provider and model before any write, like attachments.
		effort, err := gatewayReasoningArg(args)
		if err != nil {
			return nil, err
		}
		selection, err := gatewayAgentModelSelection(id, args, projectID, serverAPI, store)
		if err != nil {
			return nil, err
		}
		_, hasMCPIDs := args["mcp_server_ids"]
		_, hasAppIDs := args["bound_app_install_ids"]
		_, hasConnectionIDs := args["bound_connection_ids"]
		serverIDs, err := positiveAttachmentIDs(args["mcp_server_ids"])
		if err != nil {
			return nil, fmt.Errorf("mcp_server_ids must contain positive integers: %w", err)
		}
		appIDs, err := positiveAttachmentIDs(args["bound_app_install_ids"])
		if err != nil {
			return nil, fmt.Errorf("bound_app_install_ids must contain positive integers: %w", err)
		}
		connectionIDs, err := positiveAttachmentIDs(args["bound_connection_ids"])
		if err != nil {
			return nil, fmt.Errorf("bound_connection_ids must contain positive integers: %w", err)
		}
		action, _ := args["mcp_action"].(string)
		action = strings.ToLower(strings.TrimSpace(action))
		if action == "" {
			if hasMCPIDs {
				action = "set"
			} else {
				action = "add"
			}
		}
		if action != "set" && action != "add" && action != "remove" {
			return nil, fmt.Errorf("mcp_action must be set, add, or remove")
		}
		result := map[string]any{"id": id, "status": "updated"}
		changed := []string{}
		if newName, _ := args["name"].(string); strings.TrimSpace(newName) != "" {
			var out any
			if err := serverAPI.do(http.MethodPut, fmt.Sprintf("/agents/%d", id), map[string]any{"name": strings.TrimSpace(newName)}, &out); err != nil {
				return nil, err
			}
			result["name"] = strings.TrimSpace(newName)
			changed = append(changed, "name")
		}
		if labels, ok, err := gatewayLabelsArg(args); err != nil {
			return nil, err
		} else if ok {
			var out any
			if err := serverAPI.do(http.MethodPut, fmt.Sprintf("/agents/%d", id), map[string]any{"labels": labels}, &out); err != nil {
				return nil, err
			}
			result["labels"] = labels
			changed = append(changed, "labels")
		}
		if memoryLevel != "" {
			// The same route the dashboard uses. A change that turns the
			// background learner on or off on a running agent is refused there
			// with a restart notice, which is returned to the caller as is.
			var out map[string]any
			if err := serverAPI.do(http.MethodPut, fmt.Sprintf("/agents/%d/memory-settings", id), map[string]any{"memory": map[string]any{"level": memoryLevel}}, &out); err != nil {
				return nil, fmt.Errorf("memory_level: %w", err)
			}
			result["memory_level"] = memoryLevel
			changed = append(changed, "memory_level")
		}
		configBody := map[string]any{}
		if directive, _ := args["directive"].(string); strings.TrimSpace(directive) != "" {
			configBody["directive"] = strings.TrimSpace(directive)
		} else if nextDirective, changed, err := directiveEditsForGatewayAgent(id, args, serverAPI); err != nil {
			return nil, err
		} else if changed {
			configBody["directive"] = nextDirective
		}
		if mode, _ := args["mode"].(string); strings.TrimSpace(mode) != "" {
			configBody["mode"] = strings.TrimSpace(mode)
		}
		if hasProactivity {
			configBody["proactivity"] = proactivity
		}
		if hasConfig {
			configBody["config"] = cfg
		}
		if effort != "" {
			configBody["reasoning"] = effort
		}
		if selection != nil {
			// The dashboard's route: the provider list selects the default and
			// model_override is checked against that provider's models.
			configBody["providers"] = []map[string]any{{"name": selection.Provider, "default": true}}
			if selection.ModelSet {
				configBody["model_override"] = selection.Model
			}
		}
		if len(configBody) > 0 {
			var out any
			if err := serverAPI.do(http.MethodPut, fmt.Sprintf("/agents/%d/config", id), configBody, &out); err != nil {
				return nil, err
			}
			if effort != "" {
				result["reasoning"] = effort
			}
			for _, key := range []string{"directive", "mode", "proactivity", "config", "reasoning"} {
				if _, ok := configBody[key]; ok {
					changed = append(changed, key)
				}
			}
			if hasProactivity {
				// Report the saved value, so a dropped write cannot read as done.
				saved := proactivity
				if store != nil {
					agent, err := store.GetAgentByID(id)
					if err != nil {
						return nil, fmt.Errorf("read back proactivity: %w", err)
					}
					saved = agent.Proactivity
				}
				if saved != proactivity {
					return nil, fmt.Errorf("proactivity was not saved: the agent still has %d", saved)
				}
				result["proactivity"] = saved
			}
			if selection != nil {
				changed = append(changed, "provider")
				result["provider"] = selection.Provider
				if selection.ModelSet {
					changed = append(changed, "model")
					result["model"] = selection.Model
					result["model_checked"] = selection.ModelChecked
				}
				if selection.Warning != "" {
					result["warning"] = selection.Warning
				}
				reply := gatewayObject(out)
				if restarted, ok := reply["restarted"].(bool); ok {
					result["restarted"] = restarted
					if reason, _ := reply["restart_error"].(string); reason != "" {
						result["restart_error"] = reason
					}
				} else if selection.AgentStopped {
					result["applies"] = "on next start"
				} else {
					result["applies"] = "now, without a restart"
				}
			}
		}
		if hasMCPIDs || hasAppIDs || hasConnectionIDs {
			if store == nil {
				return nil, fmt.Errorf("store unavailable")
			}
			out, err := updateAgentCapabilitiesFromGateway(id, serverIDs, appIDs, connectionIDs, action, serverAPI, store)
			if err != nil {
				return nil, err
			}
			result["capabilities"] = out
			result["mcp_servers"] = out
			changed = append(changed, "mcp_servers")
		}
		if hasServerTools {
			var out map[string]any
			if err := serverAPI.do(http.MethodPut, fmt.Sprintf("/agents/%d/server-tools", id), map[string]any{"tools": rawServerTools}, &out); err != nil {
				return nil, err
			}
			result["apteva_server_tools"] = out["tools"]
			result["apteva_server_tools_apply"] = out["applies"]
			if capabilities, ok := result["capabilities"].(map[string]any); ok {
				capabilities["apteva_server_tools"] = out["tools"]
			}
			changed = append(changed, "apteva_server_tools")
		}

		if len(changed) == 0 {
			return nil, fmt.Errorf("nothing to update; pass name, directive, directive edit fields, mode, proactivity, provider, model, config, bound_app_install_ids, bound_connection_ids, mcp_server_ids, or apteva_server_tools")
		}
		result["changed"] = changed
		return result, nil

	case "agents_start", "agents_stop", "agents_pause", "agents_resume":
		return gatewayAgentRunControl(name, args, projectID, serverAPI)

	case "agents_send_event":
		if store == nil {
			return nil, fmt.Errorf("store unavailable")
		}
		id, err := parseIntArg(args["id"])
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("id must be a positive integer")
		}
		message, _ := args["message"].(string)
		message = strings.TrimSpace(message)
		if message == "" {
			return nil, fmt.Errorf("message is required")
		}
		if len(message) > 1<<20 {
			return nil, fmt.Errorf("message must be no larger than 1048576 bytes")
		}
		target, err := store.GetAgentByID(id)
		if err != nil {
			return nil, fmt.Errorf("target agent not found")
		}
		requestedProjectID := gatewayProjectIDArg(args, projectID)
		if target.ProjectID != "" {
			if requestedProjectID == "" {
				return nil, fmt.Errorf("project_id is required when the gateway has no trusted project context")
			}
			if requestedProjectID != target.ProjectID {
				return nil, fmt.Errorf("target agent does not belong to project %q", requestedProjectID)
			}
			if store.GetPlatformRole(serverAPI.userID) != PlatformAdmin {
				role, roleErr := store.GetProjectRole(target.ProjectID, serverAPI.userID)
				if roleErr != nil || role.Rank() < ProjectEditor.Rank() {
					return nil, fmt.Errorf("editor access to project %q is required", target.ProjectID)
				}
			}
		} else {
			if requestedProjectID != "" {
				return nil, fmt.Errorf("target agent is not project-scoped")
			}
			if target.UserID != serverAPI.userID && store.GetPlatformRole(serverAPI.userID) != PlatformAdmin {
				return nil, fmt.Errorf("target agent not found")
			}
		}
		threadID, _ := args["thread_id"].(string)
		threadID = strings.TrimSpace(threadID)
		eventID, _ := args["event_id"].(string)
		eventID = strings.TrimSpace(eventID)
		if eventID != "" {
			if len(eventID) > 256 || strings.ContainsAny(eventID, "\r\n\x00") {
				return nil, fmt.Errorf("event_id must be at most 256 bytes and contain no control separators")
			}
			if threadID == "" {
				threadID = "main"
			}
			// Namespace the caller's key with the authenticated MCP user. Core
			// never receives an untrusted globally-routable event identifier.
			coreEventID := fmt.Sprintf("mcp:%d:%s", serverAPI.userID, eventID)
			body := map[string]any{
				"message": message, "thread_id": threadID,
				"event_id": coreEventID, "track_lifecycle": true,
			}
			var eventOut map[string]any
			if err := serverAPI.do(http.MethodPost, fmt.Sprintf("/agents/%d/event", id), body, &eventOut); err != nil {
				return nil, err
			}
			accepted, duplicate := gatewayThreadEventReceipt(eventOut, coreEventID)
			executionID := gatewayEventExecutionID(eventOut, coreEventID)
			return map[string]any{
				"accepted": accepted, "duplicate": duplicate, "agent_id": id,
				"project_id": target.ProjectID, "thread_id": threadID,
				"event_id": eventID, "execution_id": executionID,
			}, nil
		}
		body := map[string]any{"message": message}
		if threadID != "" {
			body["thread_id"] = threadID
		}
		var out map[string]any
		if err := serverAPI.do(http.MethodPost, fmt.Sprintf("/agents/%d/event", id), body, &out); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]any{}
		}
		out["accepted"] = true
		out["agent_id"] = id
		out["project_id"] = target.ProjectID
		if _, ok := out["thread_id"]; !ok {
			if threadID == "" {
				threadID = "main"
			}
			out["thread_id"] = threadID
		}
		return out, nil

	case "agents_delete":
		id, _ := parseIntArg(args["id"])
		if err := serverAPI.do(http.MethodDelete, fmt.Sprintf("/agents/%d", id), nil, nil); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "id": id}, nil

	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

func gatewayThreadEventReceipt(out map[string]any, eventID string) (accepted, duplicate bool) {
	events, _ := out["events"].(map[string]any)
	for _, item := range []struct {
		key  string
		dest *bool
	}{{"accepted", &accepted}, {"duplicates", &duplicate}} {
		values, _ := events[item.key].([]any)
		for _, value := range values {
			if id, _ := value.(string); id == eventID {
				*item.dest = true
				break
			}
		}
	}
	return accepted, duplicate
}

func gatewayEventExecutionID(out map[string]any, eventID string) string {
	events, _ := out["events"].(map[string]any)
	executions, _ := events["executions"].(map[string]any)
	executionID, _ := executions[eventID].(string)
	return executionID
}

func directiveEditsForGatewayAgent(agentID int64, args map[string]any, serverAPI gatewayAPIClient) (string, bool, error) {
	if !hasGatewayDirectiveEditArgs(args) {
		return "", false, nil
	}

	var current struct {
		Directive string `json:"directive"`
	}
	if err := serverAPI.do(http.MethodGet, fmt.Sprintf("/agents/%d", agentID), nil, &current); err != nil {
		return "", false, fmt.Errorf("load current directive for section edit: %w", err)
	}
	next, changed, err := applyServerDirectiveEdits(current.Directive, args)
	if err != nil {
		return "", false, err
	}
	return next, changed, nil
}

func gatewayAgentActivityOptions(args map[string]any, defaultProjectID string) (AgentActivityOptions, error) {
	opts := AgentActivityOptions{Limit: 25}
	if projectID, _ := args["project_id"].(string); strings.TrimSpace(projectID) != "" {
		opts.ProjectID = strings.TrimSpace(projectID)
	} else {
		opts.ProjectID = defaultProjectID
	}
	if _, ok := args["agent_id"]; ok {
		id, err := parseIntArg(args["agent_id"])
		if err != nil {
			return opts, fmt.Errorf("agent_id must be an integer")
		}
		opts.AgentID = id
	}
	if threadID, _ := args["thread_id"].(string); strings.TrimSpace(threadID) != "" {
		opts.ThreadID = strings.TrimSpace(threadID)
	}
	if kind, _ := args["kind"].(string); strings.TrimSpace(kind) != "" {
		opts.Kind = strings.ToLower(strings.TrimSpace(kind))
	}
	if opts.Kind != "" && opts.Kind != "all" && opts.Kind != "thought" && opts.Kind != "tool" && opts.Kind != "thread" && opts.Kind != "event" && opts.Kind != "error" {
		return opts, fmt.Errorf("kind must be all, thought, tool, thread, event, or error")
	}
	if status, _ := args["status"].(string); strings.TrimSpace(status) != "" {
		opts.Status = strings.ToLower(strings.TrimSpace(status))
	}
	if opts.Status != "" && opts.Status != "all" && opts.Status != "running" && opts.Status != "success" && opts.Status != "error" && opts.Status != "info" {
		return opts, fmt.Errorf("status must be all, running, success, error, or info")
	}
	if period, _ := args["period"].(string); strings.TrimSpace(period) != "" {
		opts.Period = strings.TrimSpace(period)
	}
	if since, _ := args["since"].(string); strings.TrimSpace(since) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(since))
		if err != nil {
			return opts, fmt.Errorf("since must be RFC3339")
		}
		opts.Since = t
	}
	if _, ok := args["limit"]; ok {
		limit, err := parseIntArg(args["limit"])
		if err != nil {
			return opts, fmt.Errorf("limit must be an integer")
		}
		opts.Limit = int(limit)
	}
	if query, _ := args["query"].(string); strings.TrimSpace(query) != "" {
		opts.Query = strings.TrimSpace(query)
	}
	if v, ok, err := optionalBoolArg(args["include_payloads"]); err != nil {
		return opts, fmt.Errorf("include_payloads must be true or false")
	} else if ok {
		opts.IncludePayloads = v
	}
	if v, ok, err := optionalBoolArg(args["include_raw"]); err != nil {
		return opts, fmt.Errorf("include_raw must be true or false")
	} else if ok {
		opts.IncludeRaw = v
	}
	if opts.Limit > 100 {
		opts.Limit = 100
	}
	if opts.IncludeRaw && opts.Limit > 10 {
		opts.Limit = 10
	}
	return opts, nil
}

func hasGatewayDirectiveEditArgs(args map[string]any) bool {
	for _, key := range []string{"directive_edits", "directive_edit_mode", "directive_section", "directive_match", "directive_content"} {
		if _, ok := args[key]; ok {
			return true
		}
	}
	return false
}

func updateAgentMCPServersFromGateway(agentID int64, serverIDs []int64, action, defaultProjectID string, serverAPI gatewayAPIClient, store *Store, selfPath string) (any, error) {
	return updateAgentCapabilitiesFromGateway(agentID, serverIDs, nil, nil, action, serverAPI, store)
}

func updateAgentCapabilitiesFromGateway(agentID int64, serverIDs, appIDs, connectionIDs []int64, action string, api gatewayAPIClient, store *Store) (any, error) {
	body := map[string]any{"action": action, "mcp_server_ids": serverIDs, "bound_app_install_ids": appIDs, "bound_connection_ids": connectionIDs}
	var mutation any
	if err := api.do(http.MethodPost, fmt.Sprintf("/agents/%d/mcp-servers", agentID), body, &mutation); err != nil {
		return nil, err
	}
	// The server resolved each connection to its MCP server (creating it on
	// first attach); verify those servers like explicitly selected ones.
	for _, connectionID := range connectionIDs {
		record, err := store.FindCanonicalMCPServerByConnection(connectionID)
		if err != nil {
			return nil, fmt.Errorf("attachment mutation succeeded but connection %d could not be verified: %w", connectionID, err)
		}
		if record != nil {
			serverIDs = append(serverIDs, record.ID)
		} else if action != "remove" {
			return nil, fmt.Errorf("attachment mutation accepted but connection %d has no MCP server; inspect agents_get before retrying", connectionID)
		}
	}
	current, err := gatewayAgentCapabilities(agentID, api, store)
	if err != nil {
		return nil, fmt.Errorf("attachment mutation succeeded but verification failed: %w", err)
	}
	actualMCP := map[int64]bool{}
	for _, id := range current["mcp_server_ids"].([]int64) {
		actualMCP[id] = true
	}
	actualApps := map[int64]bool{}
	for _, app := range current["apps"].([]map[string]any) {
		actualApps[app["install_id"].(int64)] = true
	}
	for _, selection := range []struct {
		kind   string
		ids    []int64
		actual map[int64]bool
	}{
		{"MCP server", serverIDs, actualMCP}, {"app installation", appIDs, actualApps},
	} {
		for _, id := range selection.ids {
			if selection.actual[id] != (action != "remove") {
				return nil, fmt.Errorf("attachment mutation accepted but current configuration does not verify %s %d for action %s; inspect agents_get before retrying", selection.kind, id, action)
			}
		}
	}
	current["id"], current["action"] = agentID, action
	return current, nil
}

func gatewayMCPConfigFromRecord(record MCPServerRecord, projectID, serverPort, instanceSecret string) (map[string]any, error) {
	switch {
	case record.Source == platformMCPSource && record.Name == platformMCPName:
		return managementGatewayConfig(nil, "", serverPort), nil
	case record.Source == "local" && record.ConnectionID > 0:
		return map[string]any{
			"name":      record.Name,
			"transport": "http",
			"url":       authorizeMCPURL(fmt.Sprintf("http://127.0.0.1:%s/mcp/%d", serverPort, record.ID), instanceSecret),
		}, nil
	case record.Source == "app" && record.URL != "":
		u := record.URL
		if projectID != "" {
			u = addQueryParam(u, "project_id", projectID)
		}
		entry := map[string]any{
			"name":      record.Name,
			"transport": "http",
			"url":       u,
		}
		// The app's manifest may keep a few tools loaded (load: always) so
		// agents need no search before calling them.
		if loading := mcpToolLoadingConfig(record); loading != nil {
			entry["tool_loading"] = loading
		}
		return entry, nil
	case record.Source == deviceMCPSource && record.UpstreamID != "":
		return map[string]any{"name": record.Name, "transport": "http", "url": fmt.Sprintf("http://127.0.0.1:%s/mcp/devices/%s", serverPort, record.UpstreamID)}, nil
	case record.Source == "remote" && record.URL != "":
		return map[string]any{
			"name":      record.Name,
			"transport": "http",
			"url":       record.URL,
		}, nil
	case record.Source == "custom" || record.Source == managedMCPSource:
		return map[string]any{
			"name":      record.Name,
			"transport": "http",
			"url":       authorizeMCPURL(fmt.Sprintf("http://127.0.0.1:%s/mcp/custom/%d", serverPort, record.ID), instanceSecret),
		}, nil
	default:
		return nil, fmt.Errorf("missing URL or command")
	}
}

func filterSystemMCPConfigs(servers []map[string]any) []map[string]any {
	var out []map[string]any
	for _, srv := range servers {
		if gatewayMCPConfigIsSystem(srv) {
			out = append(out, srv)
		}
	}
	return out
}

func removeMatchingMCPConfigs(servers []map[string]any, targets []map[string]any) []map[string]any {
	identities := map[string]bool{}
	for _, target := range targets {
		for _, identity := range mcpConfigIdentities(target) {
			identities[identity] = true
		}
	}
	out := make([]map[string]any, 0, len(servers))
	for _, srv := range servers {
		remove := false
		for _, identity := range mcpConfigIdentities(srv) {
			if identities[identity] {
				remove = true
				break
			}
		}
		if remove {
			continue
		}
		out = append(out, srv)
	}
	return out
}

func mcpConfigIdentities(config map[string]any) []string {
	var out []string
	if name, _ := config["name"].(string); strings.TrimSpace(name) != "" {
		out = append(out, "name:"+strings.TrimSpace(name))
	}
	rawURL, _ := config["url"].(string)
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return out
	}
	if installID := strings.TrimSpace(parsed.Query().Get("install_id")); installID != "" {
		out = append(out, "app-install:"+installID)
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) == 2 && parts[0] == "mcp" {
		if _, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
			out = append(out, "registry:"+parts[1])
		}
	}
	if len(parts) == 3 && parts[0] == "mcp" && parts[1] == "custom" {
		if _, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
			out = append(out, "registry:"+parts[2])
		}
	}
	return out
}

func gatewayMCPConfigIsSystem(srv map[string]any) bool {
	name, _ := srv["name"].(string)
	return isServerOwnedOutputMCP(name)
}

func optionalBoolArg(v any) (bool, bool, error) {
	if v == nil {
		return false, false, nil
	}
	switch val := v.(type) {
	case bool:
		return val, true, nil
	case string:
		if strings.TrimSpace(val) == "" {
			return false, false, nil
		}
		parsed, err := strconv.ParseBool(strings.TrimSpace(val))
		return parsed, true, err
	default:
		return false, false, fmt.Errorf("invalid boolean")
	}
}

func optionalConfigArg(v any) (string, bool, error) {
	if v == nil {
		return "", false, nil
	}
	switch val := v.(type) {
	case string:
		val = strings.TrimSpace(val)
		if val == "" {
			return "", false, nil
		}
		if !json.Valid([]byte(val)) {
			return "", false, fmt.Errorf("config must be valid JSON")
		}
		return val, true, nil
	case map[string]any:
		data, err := json.Marshal(val)
		if err != nil {
			return "", false, err
		}
		return string(data), true, nil
	default:
		return "", false, fmt.Errorf("config must be a JSON object or JSON string")
	}
}

func optionalObjectArg(v any) (map[string]any, bool, error) {
	if v == nil {
		return nil, false, nil
	}
	switch val := v.(type) {
	case string:
		val = strings.TrimSpace(val)
		if val == "" {
			return nil, false, nil
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(val), &out); err != nil {
			return nil, false, err
		}
		if out == nil {
			out = map[string]any{}
		}
		return out, true, nil
	case map[string]any:
		return val, true, nil
	default:
		return nil, false, fmt.Errorf("must be a JSON object or object string")
	}
}

func optionalStringMapArg(v any) (map[string]string, bool, error) {
	obj, ok, err := optionalObjectArg(v)
	if err != nil || !ok {
		return nil, ok, err
	}
	out := make(map[string]string, len(obj))
	for k, val := range obj {
		switch typed := val.(type) {
		case string:
			out[k] = typed
		case nil:
			out[k] = ""
		default:
			out[k] = fmt.Sprintf("%v", typed)
		}
	}
	return out, true, nil
}

func parseIntListArg(v any) ([]int64, error) {
	if v == nil {
		return nil, nil
	}
	switch val := v.(type) {
	case string:
		if strings.TrimSpace(val) == "" {
			return nil, nil
		}
		parts := strings.Split(val, ",")
		out := make([]int64, 0, len(parts))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, nil
	case []any:
		out := make([]int64, 0, len(val))
		for _, item := range val {
			id, err := parseIntArg(item)
			if err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("invalid integer list")
	}
}

func splitArgs(s string) []string {
	var args []string
	for _, a := range strings.Split(s, ",") {
		a = strings.TrimSpace(a)
		if a != "" {
			args = append(args, a)
		}
	}
	return args
}

// parseCSV accepts either a comma-separated string, a JSON string array, or
// a native []any / []string value (depending on how the MCP client encoded
// the arg) and returns a clean de-duped slice of names. Used by the gateway
// tools that take an allowed_tools list.
func parseCSV(v any) []string {
	if v == nil {
		return nil
	}
	var raw []string
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		// Accept JSON array syntax ["a","b"] too.
		if strings.HasPrefix(s, "[") {
			_ = json.Unmarshal([]byte(s), &raw)
		}
		if len(raw) == 0 {
			raw = splitArgs(s)
		}
	case []any:
		for _, item := range t {
			if str, ok := item.(string); ok {
				raw = append(raw, str)
			}
		}
	case []string:
		raw = t
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// gatewaySaveAgentTemplate creates a template or saves a new version of
// one. Updates start from the stored template, so fields the agent leaves
// out keep their values, and require the version the agent read.
func gatewaySaveAgentTemplate(serverAPI gatewayAPIClient, args map[string]any) (any, error) {
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	body := map[string]any{}
	if id != "" {
		expected, err := parseIntArg(args["expected_version"])
		if err != nil || expected <= 0 {
			return nil, fmt.Errorf("expected_version is required when updating a template")
		}
		var current map[string]any
		if err := serverAPI.do(http.MethodGet, "/agent-templates/"+url.PathEscape(id), nil, &current); err != nil {
			return nil, err
		}
		for _, key := range []string{"name", "icon", "description", "highlights", "directive", "mode", "unconscious", "memory_level", "recommended_apps", "requirements", "sort_order"} {
			if value, ok := current[key]; ok {
				body[key] = value
			}
		}
		body["expected_version"] = expected
	}
	for _, key := range []string{"name", "directive", "mode", "description"} {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			body[key] = value
		}
	}
	var saved struct {
		AgentTemplate
		Agents []agentTemplateFollower `json:"agents"`
	}
	if id == "" {
		if body["name"] == nil || body["directive"] == nil {
			return nil, fmt.Errorf("name and directive are required to create a template")
		}
		if err := serverAPI.do(http.MethodPost, "/agent-templates", body, &saved.AgentTemplate); err != nil {
			return nil, err
		}
	} else if err := serverAPI.do(http.MethodPut, "/agent-templates/"+url.PathEscape(id), body, &saved); err != nil {
		return nil, err
	}
	following := 0
	for _, agent := range saved.Agents {
		if agent.FollowLatest {
			following++
		}
	}
	return map[string]any{
		"id": saved.ID, "name": saved.Name, "version": saved.Version,
		"linked_agents": len(saved.Agents), "following_agents": following,
	}, nil
}
