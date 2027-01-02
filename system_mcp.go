package main

import (
	"context"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const systemMCPName = "apteva-system"
const systemRequestTool = systemMCPName + "_system_request"
const systemReplyTool = systemMCPName + "_system_reply"
const systemMCPPath = "/api/apps/apteva-system/mcp"

func (s *Server) systemToken(a *Agent) string {
	return internalMCPCapability(s.instanceSecret, fmt.Sprintf("%s/agent/%d/project/%s", systemMCPPath, a.ID, a.ProjectID))
}

// Rebuild the transport from trusted identity at both startup and adoption.
// It is independent of the high-privilege management attachment.
func (s *Server) authorizeRuntimeMCPs(a *Agent, cfg map[string]any) error {
	entries := mcpMaps(cfg["mcp_servers"])
	out := make([]any, 0, len(entries)+1)
	for _, m := range entries {
		if m["name"] != systemMCPName || (a.Kind == "environment_agent" && s.simulationCaller(a) != nil) {
			out = append(out, m)
		}
	}
	if a.Kind == "platform_helper" || a.ProjectID != "" && (a.Kind == "user" || a.Kind == "") && !strings.HasPrefix(a.Name, "__environment_") {
		out = append(out, map[string]any{"name": systemMCPName, "transport": "http",
			"url":          addQueryParam("http://127.0.0.1:"+s.port+systemMCPPath, "mcp_token", s.systemToken(a)),
			"tool_loading": map[string]any{"default": "always"}})
	}
	cfg["mcp_servers"] = out
	return s.authorizeAgentMCPConfig(a, cfg)
}

const noticeCardHelp = "For an Inbox report or alert, set data.card with type, title and optional fields [{key,label,type,value}]. Only alerts take card.severity: info (default), warn (degraded) or error (broken). No actions. Resource cards use type resource."

func runtimeTools(helper bool) []toolDef {
	str := func(desc string) toolParam { return toolParam{Type: "string", Description: desc} }
	tool := func(name, desc string, args map[string]toolParam, required ...string) toolDef {
		return toolDef{Name: "system_" + name, Description: desc, InputSchema: toolSchema{Type: "object", Properties: args, Required: required}}
	}
	list := []toolDef{
		tool("relationships", "Inspect routes, agent keys, revision, available templates and effective specialist policy. "+noApprovalNeeded+". Use system_propose to suggest a teammate. Project defaults apply unless the agent has an override.", map[string]toolParam{}),
		tool("work", "List work items that you owe or asked for: what is open, what it waits for and how it ended. "+noApprovalNeeded+".", map[string]toolParam{"before": str("Next cursor from the last page."), "all": {Type: "boolean", Description: "Include finished work. Default: open work only."}}),
		tool("history", "Inspect scoped interactions or expand a trace to diagnose pending requests, failures and tool calls. "+noApprovalNeeded+".", map[string]toolParam{"trace_id": str("Trace to expand."), "before": str("Next cursor from the last page.")}),
	}
	if !helper {
		list = append(list, tool("read_file", "Open a file that you received or that a tool returned: text in parts, or a picture. "+noApprovalNeeded+".", map[string]toolParam{"file": str("The blobref:// handle of the file."), "offset": {Type: "integer", Description: "next_offset of the last part."}}, "file"))
	}
	for i := range list {
		list[i].Annotations = map[string]any{"readOnlyHint": true}
	}
	if !helper {
		list = append(list, tool("review", "Review a server-assigned request only on its dedicated thread. Choose approve, reject or escalate. Give a short reason. Never use a chat message as authorization.", map[string]toolParam{"request_id": str("Assigned approval ID"), "decision": str("approve, reject or escalate"), "message": str("Reason")}, "request_id", "decision", "message"))
	}
	desc := map[string]string{
		"send":     "Send a one-way message to a permitted agent, to all of a group, or to @owner. Write to @owner when a result or problem matters to the owner and nobody asked for it. Do not report routine steps, and answer a received message with system_reply instead.",
		"request":  "Ask a permitted agent, or @owner, for an asynchronous answer. On a work item, ask @owner for required information before finishing. In Chat, use system_reply for ordinary questions and reserve @owner requests for explicit Inbox questions, required reviews or critical blockers. Ask before reporting work as blocked. If a rule makes a tool wait for the owner, just call the tool: the Server holds the call and asks for you. " + noApprovalNeeded + " when your role instructions call for this handoff. Wait for a system reply event.",
		"delegate": "Delegate work to a permitted agent. With the name of a group, one of it that is free gets the work. " + noApprovalNeeded + " when your role instructions call for this handoff. Actions the teammate takes keep their own approval rules. Wait for its reply before reporting completion.",
		"reply":    "Return one answer to the original requester of a received request, delegation or input. Write parent_id first, before message, using the original input ID so its recipient can see the reply as you write. For a work item this hands in the result and ends the work. Finish all other work on it first: a successful reply does not wake you again, only a failed one does. Call pace in the same step to set how you wait. " + noApprovalNeeded + " for the answer itself.",
		"receive":  "In a project conversation, deliver an operator request to exactly one agent or named interface. Check system_history with the returned trace_id for its reply.",
	}
	actions := []string{"send", "request", "delegate", "reply"}
	if helper {
		actions = []string{"receive"}
	}
	for _, action := range actions {
		args := map[string]toolParam{"key": str("Unique operation key. Reuse unchanged for transport retries."), "message": str("Message or result text.")}
		required := []string{"key", "message"}
		if !helper {
			args["parent_id"] = str("ID of the message or work item that this is about. Supply this to keep all related work in the same trace.")
			args["files"] = toolParam{Type: "array", Items: &toolParam{Type: "string"}, Description: "blobref:// handles of files to attach. Naming a handle in the text gives no access to it."}
		}
		if action == "send" || action == "request" || action == "delegate" {
			args["urgent"] = toolParam{Type: "boolean", Description: "Only for what cannot wait: it goes ahead of all other work. What you send because of an urgent message is urgent by itself."}
			args["expires"] = str("Drop the message if it does not arrive within this time, such as 30m or 2h. You are told if it does.")
		}
		switch action {
		case "receive":
			args["agent"] = str("Agent key. Choose this or interface.")
			args["interface"] = str("Named external interface. Choose this or agent.")
			args["title"], args["due"] = str("Set a short name to track the request as work."), str("Deadline of titled work, RFC 3339.")
		case "reply":
			args["outcome"] = str("completed or failed")
			args["data"] = toolParam{Type: "object", Description: "Data of the result. Needed when the request came with a JSON schema. For a person, include the card in this reply instead of sending a second message. " + noticeCardHelp}
			required = append(required, "parent_id")
		case "delegate":
			args["to"], args["title"], args["due"] = str("Recipient agent key."), str("Short name of the work."), str("Deadline, RFC 3339. Only if one is needed.")
			required = append(required, "to")
		case "send":
			args["to"] = str("Recipient agent key or @owner.")
			required = append(required, "to")
		case "request":
			args["to"] = str("Recipient agent key or @owner.")
			args["choices"] = toolParam{Type: "array", Items: &toolParam{Type: "string"}, Description: "Suggested answers for @owner."}
			required = append(required, "to")
		default:
			args["to"] = str("Recipient agent key.")
			required = append(required, "to")
		}
		if action == "send" || action == "request" {
			kind := noticeCardHelp
			if action == "request" {
				kind = "Card type form, proposal or confirmation. Include actions [{id,label}]. Use decline to skip required fields. Returns data.action and data.values. Never grants tool permissions."
			}
			args["data"] = toolParam{Type: "object", Description: "Optional for a person only: {card:{type,title,fields:[{key,label,type,value,required}]}}. Field type text, email or textarea. " + kind}
		}
		def := tool(action, desc[action], args, required...)
		if action == "reply" {
			// The receipt of a delivered answer asks for nothing.
			def.Meta = map[string]any{"io.apteva/wakeOnResult": "on_error", "io.apteva/toolReceipt": true}
		}
		list = append(list, def)
	}
	update := map[string]toolParam{"id": str("Work item ID."), "action": str("cancel, or due to move the deadline"), "reason": str("Why it is cancelled."), "due": str("Deadline, RFC 3339.")}
	text := "Cancel work or move its deadline."
	if !helper {
		update["action"] = str("wait, resume or progress for your own work. cancel, due, assign or reopen for work you asked for. Or accept.")
		update["reason"] = str("What you wait for, what is done so far, why you cancel or reopen, a note for the next agent, or details of accepted work.")
		update["agent"] = str("Who does the work from now on. Needed to assign, optional to reopen.")
		update["until"] = str("When to wake you, RFC 3339. Only with wait.")
		update["key"] = str("Unique key for each accept. Reuse unchanged only for retries.")
		update["source_id"] = str("Original user input ID if accepting a commitment from native Chat. Do not send it again.")
		update["title"] = str("Name of work you accept.")
		update["done"] = toolParam{Type: "integer", Description: "Steps done. Only with progress."}
		update["total"] = toolParam{Type: "integer", Description: "All steps. Only with progress."}
		text = "Record that work waits, goes on, is cancelled or has a new deadline. Assign gives work that you asked for to another agent, and reopen sends it back when its result is not enough. Report progress on longer work at real milestones, not for every step. Use accept with a title for longer work agreed in a conversation, then finish it with system_reply. Finish work with system_reply, not here. " + noApprovalNeeded + "."
	}
	list = append(list, tool("work_update", text, update, "action"))
	if !helper {
		list = append(list, hireTools()...)
	}
	return list
}

// takesFiles names the tools whose arguments can hold the bytes of files that
// only Core has.
func takesFiles(tool string) bool {
	switch tool {
	case "system_send", "system_request", "system_delegate", "system_reply", systemReadTool:
		return true
	}
	return false
}

type systemRPC struct {
	ID     any    `json:"id"`
	Method string `json:"method"`
	Params struct {
		Name      string          `json:"name"`
		Thread    string          `json:"thread"`
		Receipt   string          `json:"receipt"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"params"`
}

func validToolReceipt(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (s *Server) handleSystemMCP(w http.ResponseWriter, r *http.Request) {
	if !requestFromLoopback(r) || r.Method != "POST" {
		http.NotFound(w, r)
		return
	}
	id, e := strconv.ParseInt(r.Header.Get("X-Apteva-Caller-Agent"), 10, 64)
	if e != nil || id <= 0 {
		http.Error(w, "caller required", 401)
		return
	}
	a, e := s.store.GetAgentByIDContext(r.Context(), id)
	sim := s.simulationCaller(a)
	if e != nil || a == nil || (a.Kind != "platform_helper" && ((a.Kind != "user" && sim == nil) || a.ProjectID == "")) || s.instanceSecret == "" || !hmac.Equal([]byte(s.systemToken(a)), []byte(r.URL.Query().Get("mcp_token"))) {
		http.Error(w, "invalid system capability", 403)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFilesCall)
	if extractCallerThreadFromMCPRequest(r) != nil {
		http.Error(w, "invalid caller context", 400)
		return
	}
	body, e := io.ReadAll(r.Body)
	if e != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	var rpc systemRPC
	if json.Unmarshal(body, &rpc) != nil {
		http.Error(w, "invalid RPC", 400)
		return
	}
	if r.Context().Value(finalSystemReplyOnly{}) == true &&
		(sim != nil || rpc.Method != "tools/call" || rpc.Params.Name != "system_reply" || r.URL.Query().Get(simulatedCapabilityParam) != "") {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	if len(body) > maxSystemCall && !takesFiles(rpc.Params.Name) {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if capability := r.URL.Query().Get(simulatedCapabilityParam); capability != "" && (rpc.Method == "tools/list" || rpc.Method == "tools/call") {
		if sim == nil || sim.isReviewer(a.ID) {
			writePlatformGatewayToolError(w, body, deniedRoute())
			return
		}
		sim.serveTools(w, body, rpc, a.ID, capability)
		return
	}
	var result any
	switch rpc.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": systemMCPName, "version": "1"}}
	case "notifications/initialized":
		w.WriteHeader(202)
		return
	case "ping":
		result = map[string]any{}
	case "tools/list":
		if a.Kind == "platform_helper" {
			tools := slices.DeleteFunc(runtimeTools(false), func(t toolDef) bool { return !helperChatTool(t.Name) })
			for i, t := range tools {
				if t.Name == "system_work_update" {
					tools[i].Description = "Create a reviewed work item. Only after a structured create_work reply."
					tools[i].InputSchema = toolSchema{Type: "object", Properties: map[string]toolParam{"action": {Type: "string", Description: "create"}, "key": {Type: "string", Description: "Reviewed request ID"}}, Required: []string{"action", "key"}}
				}
			}
			result = map[string]any{"tools": tools}
			break
		}
		if sim != nil && sim.isReviewer(a.ID) {
			result = map[string]any{"tools": []toolDef{sim.reviewTool()}}
			break
		}
		role := s.systemAudienceFor(a, a.ProjectID, sim)
		doc, me := s.ownRole(a, sim)
		list := showHire(showTeam(showResult(slices.Clone(systemCatalogs[role].list), doc, me), doc, me), doc, me, sim != nil)
		if sim != nil {
			list = append(list, sim.tools()...)
		}
		result = map[string]any{"tools": list}
	case "io.apteva/toolReceipt":
		// Never execute the requested tool or expose message contents.
		// Match only the authenticated sender's committed delivery.
		confirmed := false
		thread := rpc.Params.Thread
		if sim == nil && rpc.Params.Name == "system_reply" && thread != "" && validToolReceipt(rpc.Params.Receipt) {
			pid := a.ProjectID
			if a.Kind == "platform_helper" {
				pid, e = s.store.AgentThreadProjectForUser(a.UserID, a.ID, thread)
				if e != nil || pid == "" || !isTalkThread(thread) || s.nativeHelperScope(a, pid, thread) != nil {
					pid = ""
				}
			}
			if pid != "" {
				err := s.store.dbQueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM system_interactions
                    WHERE project_id=? AND sender_id=? AND sender_thread=? AND action='reply'
                    AND recipient_id=0 AND status='delivered' AND json_extract(state,'$.tool_receipt')=?)`, pid, a.ID, thread, rpc.Params.Receipt).Scan(&confirmed)
				if err != nil {
					confirmed = false
				}
			}
		}
		result = map[string]bool{"confirmed": confirmed}
	case "tools/call":
		thread := r.Header.Get("X-Apteva-Caller-Thread")
		if thread == "" {
			thread = "main"
		}
		pid := a.ProjectID
		if a.Kind == "platform_helper" {
			pid, e = s.store.AgentThreadProjectForUser(a.UserID, a.ID, thread)
			if e != nil || pid == "" || !helperChatTool(rpc.Params.Name) || !isTalkThread(thread) || s.nativeHelperScope(a, pid, thread) != nil {
				writePlatformGatewayToolError(w, body, deniedRoute())
				return
			}
			h, err := s.chatHelper(pid, a.UserID, a.ID)
			if err != nil {
				writePlatformGatewayToolError(w, body, err)
				return
			}
			s.callRuntimeTool(w, r, body, rpc, pid, interactionActor{agent: h, thread: thread})
			return
		}
		if sim != nil {
			if sim.isReviewer(a.ID) {
				sim.callReviewer(w, body, rpc, thread)
				return
			}
			if !sim.ready.Load() || sim.ctx.Err() != nil {
				writePlatformGatewayToolError(w, body, deniedRoute())
				return
			}
			pid = sim.pid
			if sim.callApproval(w, body, rpc, a.ID) {
				return
			}
		}
		if !s.dispatchSystemTool(w, r, body, rpc, pid, a, sim, thread) {
			writePlatformGatewayToolError(w, body, deniedRoute())
		}
		return
	default:
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}})
		return
	}
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
}

// ownRole finds an agent in the definition that applies to it.
func (s *Server) ownRole(a *Agent, sim *simulationRun) (spec.System, string) {
	if sim != nil {
		// Its row does not exist yet while the agent starts.
		if key, ok := sim.callers.Load(a.ID); ok {
			return sim.st.Doc, key.(string)
		}
	} else if st, err := s.store.routingState(a.ProjectID); err == nil {
		return st.Doc, st.alias(a.ID)
	}
	return spec.System{}, ""
}

const shownTeammates = 20

// showTeam names the permitted recipients in the tools that need one, so an
// agent does not have to look them up. Core reads the tools once, when an agent
// starts, and routes can change later. The names are therefore a hint and not
// an enum: the Server still checks every call.
func showTeam(list []toolDef, doc spec.System, me string) []toolDef {
	team := map[string][]string{}
	// A group and a person have one address. The agents behind a group are not
	// listed one by one.
	each := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(doc.Groups)) {
		g := doc.Groups[k]
		if g.Member == nil {
			continue
		}
		text := fmt.Sprintf("%s (a group of %d alike: %s)", k, len(g.Agents), shortList(g.Agents))
		for _, action := range []string{"send", "request", "delegate"} {
			if doc.CanInitiate(me, action, k) {
				team[action] = append(team[action], text)
				for _, member := range g.Agents {
					each[member+" "+action] = true
				}
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(doc.People)) {
		text := "@" + k
		if p := doc.People[k]; p.Description != "" {
			text += " (" + p.Description + ")"
		} else if p.Name != "" {
			text += " (" + p.Name + ")"
		}
		for _, action := range []string{"send", "request"} {
			if doc.CanInitiate(me, action, "@"+k) {
				team[action] = append(team[action], text)
			}
		}
	}
	for _, edge := range doc.Relationships() {
		if edge.From != me {
			continue
		}
		mate := doc.Resolve(edge.To)
		var about []string
		if mate.Name != "" && mate.Name != edge.To {
			about = append(about, strconv.Quote(mate.Name))
		}
		if len(mate.Capabilities) > 0 {
			about = append(about, "uses "+strings.Join(mate.Capabilities, ", "))
		}
		text := edge.To
		if len(about) > 0 {
			text += " (" + strings.Join(about, "; ") + ")"
		}
		for _, action := range edge.Actions {
			if !each[edge.To+" "+action] {
				team[action] = append(team[action], text)
			}
		}
	}
	for i, t := range list {
		names := team[strings.TrimPrefix(t.Name, "system_")]
		to, ok := t.InputSchema.Properties["to"]
		if !ok || len(names) == 0 {
			continue
		}
		more := ""
		if n := len(names) - shownTeammates; n > 0 {
			names, more = names[:shownTeammates], fmt.Sprintf("; and %d more", n)
		}
		to.Description += " Permitted when you started: " + strings.Join(names, "; ") + more + ". Call system_relationships only if the agent you need is not listed."
		args := maps.Clone(t.InputSchema.Properties)
		args["to"] = to
		list[i].InputSchema.Properties = args
	}
	return list
}

func shortList(names []string) string {
	if len(names) > 6 {
		return strings.Join(names[:5], ", ") + ", … " + names[len(names)-1]
	}
	return strings.Join(names, ", ")
}

// namedGroups lists only which agents belong to a group.
func namedGroups(groups map[string]spec.Group) map[string][]string {
	out := map[string][]string{}
	for k, g := range groups {
		out[k] = g.Agents
	}
	return out
}

// showResult puts the fields that an agent promised into its reply tool. A model
// leaves out an object that the tool does not describe.
func showResult(list []toolDef, doc spec.System, me string) []toolDef {
	result := doc.Resolve(me).Result
	i := slices.IndexFunc(list, func(t toolDef) bool { return t.Name == "system_reply" })
	if result == nil || i < 0 {
		return list
	}
	args := maps.Clone(list[i].InputSchema.Properties)
	data := args["data"]
	data.Description = "Data of the result. Always set it when you complete work."
	data.Properties, _ = result["properties"].(map[string]any)
	data.Required, _ = result["required"].([]any)
	args["data"] = data
	list[i].InputSchema.Properties = args
	return list
}

// receipt is what somebody needs to know about what they just sent. They know
// the text, and a message to a group would repeat it for every agent.
func receipt(sent []spec.Interaction) []map[string]any {
	out := []map[string]any{}
	for _, x := range sent {
		v := map[string]any{"id": x.ID, "trace_id": x.TraceID, "action": x.Action, "to": x.To, "status": x.Status}
		for k, more := range map[string]string{"group": x.Group, "title": x.Title, "conversation": x.Conversation, "problem": x.Problem, "expires_at": x.ExpiresAt} {
			if more != "" {
				v[k] = more
			}
		}
		if len(x.Files) > 0 {
			v["files"] = x.Files
		}
		if x.Duplicate {
			v["duplicate"] = true
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) callRuntimeTool(w http.ResponseWriter, r *http.Request, body []byte, rpc systemRPC, pid string, actor interactionActor) {
	var args struct {
		RequestID string `json:"request_id"`
		Decision  string `json:"decision"`
		spec.Input
		Files   any    `json:"files"`
		File    any    `json:"file"`
		Offset  int    `json:"offset"`
		Trace   string `json:"trace_id"`
		Before  string `json:"before"`
		Reason  string `json:"_reason"`
		Project string `json:"project_id"`
		All     bool   `json:"all"`
	}
	var hire hireInput
	var update struct {
		spec.WorkUpdate
		Note    string `json:"_reason"`
		Project string `json:"project_id"`
	}
	var e error
	var result any
	var content []map[string]any
	var id int64
	if actor.agent != nil {
		id = actor.agent.ID
	}
	if len(rpc.Params.Arguments) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(rpc.Params.Arguments)))
		dec.DisallowUnknownFields()
		var in any = &args
		if rpc.Params.Name == "system_work_update" {
			in = &update
		}
		if rpc.Params.Name == addAgentTool || rpc.Params.Name == removeAgentTool {
			in = &hire
		}
		if dec.Decode(in) != nil {
			e = invalidRoute("invalid tool arguments")
		}
	}
	workID := ""
	if e == nil && actor.agent != nil && isWorkThread(actor.thread) {
		var w workRow
		w, e = s.store.assignedWork(pid, id, actor.thread)
		if e == nil {
			workID = w.ID
			switch rpc.Params.Name {
			case "system_history":
				args.Trace = w.TraceID
			case "system_work_update":
				if update.ID == "" {
					update.ID = w.ID
				}
				if !w.allowsUpdate(update.WorkUpdate) {
					e = deniedRoute()
				}
			}
		}
	}
	// A thread of a conversation sees nothing of the others.
	conversation := ""
	if e == nil && actor.agent != nil && isTalkThread(actor.thread) {
		var x interactionRow
		x, e = s.store.threadWork(pid, actor.runID(), id, actor.thread)
		conversation = x.Conversation
		if actor.agent.Kind == "platform_helper" && actor.thread != helperThread(pid, conversation) {
			e = deniedRoute()
		}
	}
	if e == nil {
		switch rpc.Params.Name {
		case "system_review":
			result, e = s.reviewCall(r.Context(), pid, actor, args.RequestID, args.Decision, args.Message)
		case "system_relationships":
			st, err := actor.routing(s, pid)
			if err != nil {
				e = err
				break
			}
			v := st.runtime()
			if id != 0 {
				own := []spec.Relationship{}
				me := st.alias(id)
				for _, edge := range v.Relationships {
					if edge.From == me {
						own = append(own, edge)
					}
				}
				self := st.Doc.Agents[me]
				info := map[string]any{"revision": st.Revision, "self": me, "permissions": self.Permissions, "relationships": own, "groups": namedGroups(v.Groups), "people": st.Doc.People}
				if actor.sim == nil {
					policy := st.Doc.EvolutionPolicy()
					rule := st.specialistRule(me)
					if policy.Mode == "manual" || slices.Contains(policy.Protected, "create_agent") || len(policy.AllowedChanges) > 0 && !slices.Contains(policy.AllowedChanges, "create_agent") {
						rule = spec.Creation{}
					}
					templates := map[string]string{}
					if rule.MaxChildren > 0 {
						for _, key := range rule.Templates {
							templates[key] = st.Doc.Templates[key].Instructions
						}
					}
					info["creation"] = rule
					info["protected"] = policy.Protected
					info["specialist_templates"] = templates
					info["allowed_changes"] = policy.AllowedChanges
					info["evolution_mode"] = policy.Mode
					info["verification_mode"] = policy.Verification.Mode
					info["capabilities"] = self.Capabilities
				}
				result = info
			} else {
				result = v
			}
		case "system_history":
			if actor.sim != nil {
				result, e = actor.sim.history(id, args.Trace, conversation)
			} else {
				result, e = s.store.filteredInteractionHistory(r.Context(), pid, args.Trace, args.Before, id, 0, conversation)
			}
		case "system_work":
			result, e = s.store.listWork(r.Context(), pid, workFilter{run: actor.runID(), agent: id, id: workID, before: args.Before, open: !args.All, conversation: conversation, now: actor.now()})
		case "system_work_update":
			if actor.agent != nil && actor.agent.Kind == "platform_helper" {
				id := update.Key
				if update.Action != "create" || systemJSON(update.WorkUpdate) != systemJSON(spec.WorkUpdate{Key: id, Action: "create"}) {
					e = deniedRoute()
					break
				}
				var v map[string]string
				v, e = s.reviewedValues(pid, actor.thread, actor.agent, id, "create_work")
				if e != nil {
					break
				}
				if e = s.claimReview(pid, id); e != nil {
					break
				}
				update.WorkUpdate = spec.WorkUpdate{Action: "create", Key: "review-" + id, Title: v["title"], Message: v["instructions"]}
				actor = interactionActor{user: actor.agent.UserID, reviewedHelper: actor.agent.ID, thread: actor.thread}
			}
			result, e = s.updateWork(r.Context(), pid, actor, update.WorkUpdate)
		case "system_receive", "system_send", "system_request", "system_delegate", "system_reply":
			args.Action = strings.TrimPrefix(rpc.Params.Name, "system_")
			if id := r.Header.Get("X-Apteva-Receipt-ID"); args.Action == "reply" && validToolReceipt(id) {
				actor.state.ToolReceipt = id
			}
			if args.Files != nil {
				if actor.files, e = s.openFiles(r.Context(), pid, actor, args.Files); e != nil {
					break
				}
				args.Input.Files = fileRefs(actor.files)
			}
			var sent []spec.Interaction
			if sent, e = s.interact(r.Context(), pid, actor, args.Input); e == nil {
				result = receipt(sent)
				if args.Action == "reply" && actor.agent != nil && len(sent) == 1 {
					go s.followReply(context.WithoutCancel(r.Context()), pid, sent[0].ID, time.Now())
				}
			}
		case addAgentTool:
			result, e = s.hire(r.Context(), pid, actor, hire)
		case removeAgentTool:
			result, e = s.dismiss(r.Context(), pid, actor, hire)
		case systemReadTool:
			content, e = s.readFile(r.Context(), pid, actor, args.File, args.Offset)
		default:
			e = deniedRoute()
		}
	}
	if e != nil {
		var problem routeError
		if !errors.As(e, &problem) {
			e = errors.New("interaction service unavailable")
		}
		writePlatformGatewayToolError(w, body, e)
		return
	}
	if content == nil {
		content = []map[string]any{{"type": "text", "text": systemJSON(result)}}
	}
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"content": content}})
}

// Use the Helper's trusted thread scope. It cannot supply an agent identity.
func (s *Server) interceptRuntimeMCP(w http.ResponseWriter, r *http.Request, a *Agent, pid string, body []byte) bool {
	var rpc systemRPC
	if json.Unmarshal(body, &rpc) != nil || rpc.Method != "tools/call" {
		return false
	}
	if rpc.Params.Name == "agents_create" || rpc.Params.Name == "agents_update" {
		return s.agentChangeRPC(w, r, body, rpc, a, pid)
	}
	if rpc.Params.Name == "agents_delete" {
		var args map[string]any
		_ = json.Unmarshal(rpc.Params.Arguments, &args)
		if id, err := parseIntArg(args["id"]); err == nil {
			if target, e := s.store.GetAgentByID(id); e == nil && target != nil {
				st, e := s.store.routingState(target.ProjectID)
				if e != nil || st.requiresProposal(rpc.Params.Name, a.ID) {
					writePlatformGatewayToolError(w, body, errors.New("use a version proposal for managed agents"))
					return true
				}
			}
		}
	}
	if rpc.Params.Name == "agents_send_event" {
		// A global Helper conversation has no thread-bound project. Resolve
		// the actual target before permitting the legacy gateway tool.
		if pid == "" {
			var args map[string]any
			_ = json.Unmarshal(rpc.Params.Arguments, &args)
			if id, err := parseIntArg(args["id"]); err == nil && id > 0 {
				target, err := s.store.GetAgentByID(id)
				if err != nil || target == nil {
					writePlatformGatewayToolError(w, body, deniedRoute())
					return true
				}
				pid = target.ProjectID
			}
		}
		if pid != "" || a.ProjectID != "" {
			writePlatformGatewayToolError(w, body, errors.New("use the project system communication tools for this project"))
			return true
		}
		return false
	}
	if a.Kind != "platform_helper" {
		return false
	}
	return s.dispatchSystemTool(w, r, body, rpc, pid, a, nil, r.Header.Get("X-Apteva-Caller-Thread"))
}
func (s *Server) callSimulationTool(w http.ResponseWriter, body []byte, rpc systemRPC, pid string, a *Agent) {
	var args simulationArgs
	if pid == "" || s.effectiveRoleOnProject(a.UserID, pid).Rank() < ProjectEditor.Rank() || len(rpc.Params.Arguments) > 0 && json.Unmarshal(rpc.Params.Arguments, &args) != nil {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return
	}
	// A local test owner must attach the driver and submit its evidence.
	if args.Mode == "fixture" {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return
	}
	if rpc.Params.Name == "system_scenario_create" {
		st, err := s.store.routingState(pid)
		if err != nil || st.requiresProposal(rpc.Params.Name, a.ID) {
			writePlatformGatewayToolError(w, body, deniedRoute())
			return
		}
	}
	value, err := s.simulationAction(pid, a.UserID, rpc.Params.Name, args)
	if err != nil {
		var problem routeError
		if !errors.As(err, &problem) {
			err = errors.New("simulation unavailable")
		}
		writePlatformGatewayToolError(w, body, err)
	} else {
		simulationToolResult(w, rpc, value)
	}
}
