package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Read the active policy and still-attached identities in one snapshot.
// Message delivery must not re-export the project, reconcile credentials,
// or take the SQLite writer lock just to read a route.
func (s *Store) routingState(pid string) (*systemState, error) {
	st := &systemState{Rows: map[string]*Agent{}}
	var raw, refs string
	err := s.dbQueryRow(`SELECT revision,definition,
 (SELECT json_group_object(r.alias,r.agent_id) FROM system_refs r
 JOIN agents a ON a.id=r.agent_id AND a.project_id=r.project_id
 WHERE r.project_id=v.project_id AND a.kind='user' AND substr(a.name,1,14)<>'__environment_')
 FROM system_revisions v WHERE project_id=? ORDER BY revision DESC LIMIT 1`, pid).Scan(&st.Revision, &raw, &refs)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), &st.Doc); err != nil {
		return nil, err
	}
	if err = st.loadTests(s.dbQueryRow(latestTests, pid)); err != nil {
		return nil, err
	}
	var agents map[string]int64
	if err = json.Unmarshal([]byte(refs), &agents); err != nil {
		return nil, err
	}
	for key := range st.Doc.Agents {
		if id := agents[key]; id != 0 {
			st.Rows[key] = &Agent{ID: id, ProjectID: pid, Kind: "user"}
		} else {
			delete(st.Doc.Agents, key)
		}
	}
	pruneSystemRefs(&st.Doc)
	return st, nil
}

// Projects created before revision tracking may have agents but no aliases.
// Initialize them only on an explicit runtime operation. Navigation and policy
// checks keep using the read-only routingState path.
func (s *Store) deliveryState(pid string) (*systemState, error) {
	st, err := s.routingState(pid)
	if err != nil || st.Revision != 0 {
		return st, err
	}
	var populated bool
	if err = s.dbQueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE project_id=? AND kind='user' AND substr(name,1,14)<>'__environment_')`, pid).Scan(&populated); err != nil || !populated {
		return st, err
	}
	if _, err = s.systemCheckpoint(pid, 0, "Initialize agent addresses"); err != nil {
		return nil, err
	}
	return s.routingState(pid)
}

func (st *systemState) runtime() spec.Runtime {
	d := st.Doc
	names := make(map[string]string, len(d.Agents))
	for k, a := range d.Agents {
		names[k] = a.Name
		if names[k] == "" {
			names[k] = k
		}
	}
	return spec.Runtime{Enabled: d.CommunicationEnabled(), Revision: st.Revision, Agents: names, Interfaces: d.Interfaces, Groups: d.Groups, Relationships: d.Relationships()}
}

func decodeInteraction(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeSystemBody(w, r, v, maxSystemCall)
}
func decodeSystemUpload(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeSystemBody(w, r, v, maxFilesCall)
}
func decodeSystemBody(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "invalid interaction input", 400)
		return false
	}
	return true
}

func (s *Server) handleSystemRuntime(w http.ResponseWriter, r *http.Request, pid string, uid int64, op string) {
	if op == "system/runtime" && r.Method == "GET" {
		st, e := s.store.deliveryState(pid)
		if e != nil {
			writeRouteError(w, e)
			return
		}
		runtime := st.runtime()
		runtime.AgentIDs = st.agentIDs()
		runtime.Protocol = spec.RuntimeProtocol
		runtime.ServerVersion = Version
		runtime.ProjectID = pid
		runtime.Features = []string{"work", "approvals", "event_checks", "conversation_names", "budget_cost", "budget_tokens", "effort", "connection_tool_filter"}
		if st.Doc.Policies != nil && st.Doc.Policies.Parallel != nil {
			runtime.Parallel = *st.Doc.Policies.Parallel
		}
		if s.agents != nil {
			info := s.agents.systemCapabilities()
			runtime.CoreVersion = info.Version
			runtime.Features = append(runtime.Features, info.Features...)
		}
		writeJSON(w, runtime)
		return
	}
	if id, ok := strings.CutPrefix(op, filesPath); ok {
		s.handleSystemFile(w, r, pid, id)
		return
	}
	switch op {
	case "system/conversations":
		s.handleConversations(w, r, pid, uid)
		return
	case "system/news":
		own, e := s.ownAddresses(pid, uid)
		if e != nil {
			writeRouteError(w, e)
			return
		}
		if r.Method == http.MethodPost || r.URL.Query().Get("inbox") == "1" {
			s.handleInboxNews(w, r, pid, uid, own)
			return
		}
		v, e := s.store.ownerNews(r.Context(), pid, own, uid)
		if e != nil {
			writeRouteError(w, e)
			return
		}
		writeJSON(w, v)
		return
	case "system/work":
		s.handleSystemWork(w, r, pid, uid)
		return
	case "system/approvals":
		s.handleApprovals(w, r, pid, uid)
		return
	case "system/requests":
		s.handleOwnerRequests(w, r, pid, uid)
		return
	case "system/schedules":
		s.handleSchedules(w, r, pid, uid)
		return
	case "system/budgets":
		s.handleBudgets(w, r, pid)
		return
	}
	if op == "system/interactions" {
		q := r.URL.Query()
		var agent int64
		if q.Has("agent_id") {
			id, err := strconv.ParseInt(q.Get("agent_id"), 10, 64)
			if err != nil || id <= 0 || len(q["agent_id"]) != 1 {
				writeRouteError(w, invalidRoute("invalid agent id"))
				return
			}
			agent = id
		}
		switch r.Method {
		case "GET":
			var operator int64
			if q.Has("mine") {
				if uid <= 0 || agent == 0 || q.Get("mine") != "1" {
					writeRouteError(w, invalidRoute("choose an agent for personal history"))
					return
				}
				operator = uid
			}
			h, e := s.store.filteredInteractionHistory(r.Context(), pid, q.Get("trace_id"), q.Get("before"), agent, operator, q.Get("conversation"), uid)
			if e != nil {
				writeRouteError(w, e)
				return
			}
			if e = s.decisionAccess(pid, uid, h.Interactions); e == nil {
				e = s.store.linkWork(r.Context(), pid, h.Interactions)
			}
			if e != nil {
				writeRouteError(w, e)
				return
			}
			writeJSON(w, h)
			return
		case "POST":
			var in struct {
				spec.Input
				Uploads []spec.Upload `json:"uploads"`
			}
			if !decodeSystemUpload(w, r, &in) {
				return
			}
			files, e := operatorUploads(pid, in.Uploads)
			if e != nil {
				writeRouteError(w, e)
				return
			}
			if len(in.Files) > 0 {
				writeRouteError(w, invalidRoute("attach file content instead of a handle"))
				return
			}
			in.Files = fileRefs(files)
			rows, e := s.interact(r.Context(), pid, interactionActor{user: uid, expectedTarget: agent, files: files}, in.Input)
			if e != nil {
				writeRouteError(w, e)
				return
			}
			writeJSON(w, rows[0])
			return
		}
	}
	http.Error(w, "unsupported runtime operation", 405)
}

// ownerNews is what agents told people while nobody waited for it: messages,
// answers to schedules and events, and results of work that was agreed on in a
// chat. With addresses it is only for these.
func (s *Store) ownerNews(ctx context.Context, pid string, addresses []string, viewer ...int64) (spec.History, error) {
	out := spec.History{Interactions: []spec.Interaction{}}
	scope, args := newsScope(pid, addresses, helperViewer(viewer), false)
	rows, err := s.dbQueryContext(ctx, "SELECT "+interactionColumns+scope+" ORDER BY seq DESC LIMIT 20", args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		x, err := scanInteraction(rows)
		if err != nil {
			return out, err
		}
		out.Interactions = append(out.Interactions, x.Interaction)
	}
	return out, rows.Err()
}

func (s *Store) interactionHistory(ctx context.Context, pid, trace, before string, agent int64) (spec.History, error) {
	return s.filteredInteractionHistory(ctx, pid, trace, before, agent, 0, "")
}

func newsScope(pid string, addresses []string, uid int64, inbox bool) (string, []any) {
	extra := ""
	args := []any{pid, addresses == nil, systemJSON(append([]string{}, addresses...)), addresses == nil}
	if inbox && addresses == nil {
		extra = " OR (action='reply' AND " + inboxCardSQL + operatorScope("system_interactions.sender_id") + ")"
		args = append(args, uid, uid)
	}
	return ` FROM system_interactions WHERE project_id=? AND recipient_id=0
 AND (action='send' AND (? OR json_extract(envelope,'$.from') LIKE 'helper:%' OR json_extract(envelope,'$.to') IN (SELECT value FROM json_each(?)))
  OR action='reply' AND ? AND (json_extract(envelope,'$.to') IN ('` + spec.Scheduler + `','` + spec.Events + `') OR parent_id='')` + extra + `)
 AND json_extract(envelope,'$.simulation_id') IS NULL` + helperVisibility, append(args, uid)
}

// formerUser is the sender of what a person entered, in older rows.
const formerUser = "@operator"

// Use exactly the same operator and agent visibility for the conversation list,
// text search and message pages, including replies with an agent sender.
func historyScope(pid string, agent, operator int64) (string, []any) {
	query := " FROM system_interactions WHERE project_id=? AND json_extract(envelope,'$.simulation_id') IS NULL"
	args := []any{pid}
	if agent > 0 {
		query += " AND (sender_id=? OR recipient_id=?)"
		args = append(args, agent, agent)
	}
	// Scope the entire exchange to the authenticated operator's input, including
	// replies and delegations whose sender is an agent. Never match by name.
	// What the agent tells or asks people, and the work of its triggers, belongs
	// to the same conversation.
	if operator > 0 {
		query += chatThreads("?") + operatorScope("?")
		args = append(args, agent, agent)
		args = append(args, agent, operator, agent, operator)
	}
	return query, args
}

// Only chat surfaces exclude dedicated work. Inbox, trace and work history
// still use normal project and audience checks.
func chatThreads(agent string) string {
	// The requester can still see work delegated from a conversation. Its
	// worker handles it in a separate context.
	return " AND (sender_id<>" + agent + " OR sender_thread NOT LIKE '" + workPrefix + "%') AND (recipient_id<>" + agent + " OR recipient_thread NOT LIKE '" + workPrefix + "%')"
}

// agentExpr is either a bound agent ID or the incoming row's sender_id.
func operatorScope(agentExpr string) string {
	const others = "substr(%[1]s,1,1)='@' AND %[1]s NOT IN ('" + spec.User + "','" + formerUser + "','" + spec.App + "','" + systemSender + "')"
	query := ` AND (` + fmt.Sprintf(others, "json_extract(envelope,'$.to')") + ` OR ` + fmt.Sprintf(others, "json_extract(envelope,'$.from')") + ` OR EXISTS (SELECT 1 FROM system_interactions root
			WHERE root.project_id=system_interactions.project_id AND root.trace_id=system_interactions.trace_id
			AND root.action='receive' AND root.recipient_id=` + agentExpr + ` AND root.sender_id=0
			AND json_extract(root.envelope,'$.from') IN ('` + spec.User + `','` + formerUser + `') AND json_extract(root.envelope,'$.user_id')=?))`
	query += ` AND NOT EXISTS(SELECT 1 FROM system_chat_retired retired WHERE
 retired.project_id=system_interactions.project_id AND retired.agent_id=` + agentExpr + ` AND retired.user_id=?
 AND retired.conversation=coalesce(json_extract(system_interactions.envelope,'$.conversation'),''))`
	return query
}

func (s *Store) filteredInteractionHistory(ctx context.Context, pid, trace, before string, agent, operator int64, conversation string, viewer ...int64) (spec.History, error) {
	out := spec.History{Interactions: []spec.Interaction{}}
	scope, args := historyScope(pid, agent, operator)
	if operator > 0 {
		viewer = []int64{operator}
	}
	args = append(args, helperViewer(viewer))
	query := "SELECT " + interactionColumns + scope + helperVisibility
	if trace != "" {
		query += " AND trace_id=?"
		args = append(args, trace)
	}
	if conversation == "default" && operator > 0 {
		query += " AND json_extract(envelope,'$.conversation') IS NULL"
	} else if conversation != "" {
		query += " AND json_extract(envelope,'$.conversation')=?"
		args = append(args, conversation)
	}
	if before != "" {
		n, e := strconv.ParseInt(before, 10, 64)
		if e != nil || n <= 0 {
			return out, invalidRoute("invalid cursor")
		}
		query += " AND seq<?"
		args = append(args, n)
	}
	rs, e := s.dbQueryContext(ctx, query+" ORDER BY seq DESC LIMIT 51", args...)
	if e != nil {
		return out, e
	}
	defer rs.Close()
	var last int64
	for rs.Next() {
		if len(out.Interactions) == 50 {
			out.Next = strconv.FormatInt(last, 10)
			break
		}
		x, e := scanInteraction(rs)
		if e != nil {
			return out, e
		}
		last = x.seq
		out.Interactions = append(out.Interactions, x.Interaction)
	}
	if e = rs.Err(); e != nil {
		return out, e
	}
	rs.Close()
	if e = s.showApprovals(ctx, out.Interactions); e != nil {
		return out, e
	}
	if operator > 0 {
		if e = s.linkHelperCreations(ctx, pid, operator, out.Interactions); e != nil {
			return out, e
		}
	}
	// Operator chat includes compact activity on reload. Only expanded traces
	// need the event lifecycle. Never attribute a call by name or proximity.
	if trace != "" || operator > 0 {
		// Include phase timing in a signed-in viewer's expanded work trace.
		phasesFor := operator
		if trace != "" && phasesFor == 0 {
			for _, x := range out.Interactions {
				if x.WorkID != "" {
					phasesFor = helperViewer(viewer)
					break
				}
			}
		}
		if e = s.attachInteractionSteps(ctx, pid, out.Interactions, agent, trace != "", phasesFor); e != nil {
			return out, e
		}
	}
	return out, nil
}

// Only a confirmed gateway creation by this Helper can produce a shortcut.
// Resolve the entire page together, independent of model-supplied result text.
func (s *Store) linkHelperCreations(ctx context.Context, pid string, uid int64, items []spec.Interaction) error {
	results := map[string]*spec.Interaction{}
	var roots []string
	for i := range items {
		x := &items[i]
		if x.Action == "reply" && x.SenderID > 0 && x.From == helperAddress(x.SenderID) && x.UserID == uid && x.Parent != "" {
			results[x.Parent] = x
			roots = append(roots, x.Parent)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	rows, e := s.dbQueryContext(ctx, `SELECT q.parent_id,q.sender_id,a.id,a.name FROM system_interactions q
    JOIN agent_creation_keys k ON k.project_id=q.project_id AND k.scope_user_id=0 AND k.idempotency_key='review-'||q.id
    JOIN agents a ON a.id=k.agent_id AND a.project_id=k.project_id
    JOIN agent_meta m ON m.agent_id=a.id AND m.created_via='helper' AND m.created_by_agent_id=q.sender_id
    WHERE q.project_id=? AND q.parent_id IN (SELECT value FROM json_each(?)) AND json_extract(q.state,'$.review.claimed')=1
    AND json_extract(q.envelope,'$.user_id')=?`, pid, systemJSON(roots), uid)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var parent, name string
		var sender, id int64
		if e = rows.Scan(&parent, &sender, &id, &name); e != nil {
			return e
		}
		if x := results[parent]; x != nil && x.SenderID == sender {
			if x.Data == nil {
				x.Data = map[string]any{}
			}
			x.Data["created_agent"] = map[string]any{"id": id, "name": name}
		}
	}
	return rows.Err()
}
func (s *Store) interactionSteps(ctx context.Context, pid string, x spec.Interaction) ([]spec.Step, error) {
	items := []spec.Interaction{x}
	err := s.attachInteractionSteps(ctx, pid, items, x.RecipientID, true, 0)
	return items[0].Steps, err
}

// Batch one page per recipient. Only inspect the explicitly authorized
// execution IDs, and never project tool arguments or raw results into Chat.
func (s *Store) attachInteractionSteps(ctx context.Context, pid string, items []spec.Interaction, agent int64, expanded bool, operator int64) error {
	groups := map[int64]map[string]*spec.Interaction{}
	legacy := map[string]*spec.Interaction{}
	for i := range items {
		x := &items[i]
		if x.Approval != nil && x.Approval.SpanID == "" {
			legacy[x.ID] = x
		}
		if x.ExecutionID == "" || x.RecipientID == 0 || (agent != 0 && x.RecipientID != agent) {
			continue
		}
		if groups[x.RecipientID] == nil {
			groups[x.RecipientID] = map[string]*spec.Interaction{}
		}
		groups[x.RecipientID][x.ExecutionID] = x
	}
	for id, group := range groups {
		if err := s.executionSteps(ctx, pid, id, group, expanded, operator, legacy); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) executionSteps(ctx context.Context, pid string, agent int64, group map[string]*spec.Interaction, expanded bool, operator int64, legacy map[string]*spec.Interaction) error {
	var ids []string
	var since string
	for id, x := range group {
		ids = append(ids, id)
		if since == "" || x.CreatedAt < since {
			since = x.CreatedAt
		}
	}
	kinds := "'tool.call','tool.result'"
	if expanded {
		kinds += ",'event.claimed','event.active','event.settled','event.error'"
	}
	// Only the operator's own chat needs phase boundaries. Core attempts
	// (including retries) have request IDs, tools have invocation span IDs.
	// Keep them separate from the tool history budget.
	const phases = "'llm.request.started','llm.request.finished','tool.execution.started','tool.execution.finished'"
	if operator > 0 {
		kinds += "," + phases
	}
	rows, e := s.dbQueryContext(ctx, `SELECT DISTINCT t.rowid,ex.value,t.time,t.type,t.thread_id,a.kind,
 CASE WHEN t.type IN ('tool.call','tool.result') THEN substr(json_extract(t.data,'$.name'),1,160) END,
 CASE WHEN t.type='tool.result' THEN json_extract(t.data,'$.success') END,
 substr(CASE WHEN t.type IN ('llm.request.started','llm.request.finished') THEN json_extract(t.data,'$.request_id') ELSE json_extract(t.data,'$.tool_span_id') END,1,128),
 CASE WHEN ? AND t.type='tool.call' THEN substr(json_extract(t.data,'$.reason'),1,160) END,
 CASE WHEN ? AND t.type='tool.call' THEN json_extract(t.data,'$.reason_source') END,
 CASE WHEN ? AND t.type='tool.result' AND json_extract(t.data,'$.success')=0
 THEN substr(json_extract(t.data,'$.result'),1,512) END
 FROM telemetry t JOIN agents a ON a.id=t.agent_id
 CROSS JOIN json_each(CASE WHEN json_valid(t.data) THEN
 json_insert(CASE WHEN json_type(t.data,'$.execution_ids')='array'
 THEN json_extract(t.data,'$.execution_ids') ELSE '[]' END,'$[#]',json_extract(t.data,'$.execution_id')) ELSE '[]' END) ex
 WHERE t.agent_id=? AND (a.project_id=? OR
 (a.kind='platform_helper' AND a.user_id=? AND t.type IN (`+phases+`)))
 AND t.time>=? AND t.type IN (`+kinds+`)
 AND ex.value IN (SELECT value FROM json_each(?))
 ORDER BY t.time,t.rowid`, operator > 0, operator > 0, len(legacy) > 0, agent, pid, operator, strings.Split(since, ".")[0], systemJSON(ids))
	if e != nil {
		return e
	}
	defer rows.Close()
	timing := make(map[string][]spec.Step)
	for rows.Next() {
		var row int64
		var id string
		var thread, kind sql.NullString
		var step spec.Step
		var name, span, reason, source, failure sql.NullString
		var success sql.NullBool
		if e = rows.Scan(&row, &id, &step.Time, &step.Type, &thread, &kind, &name, &success, &span, &reason, &source, &failure); e != nil {
			return e
		}
		x := group[id]
		if x == nil || step.Time < strings.Split(x.CreatedAt, ".")[0] {
			continue
		}
		if kind.String == "platform_helper" && (operator == 0 || thread.String != helperThread(pid, x.Conversation)) {
			continue
		}
		if strings.HasPrefix(step.Type, "llm.request.") || strings.HasPrefix(step.Type, "tool.execution.") {
			if span.String != "" {
				step.SpanID = span.String
				// Bound long-running traces without dropping the latest live span.
				// Never present a partial total as the full processing time.
				steps := timing[id]
				if len(steps) == 200 {
					steps = append([]spec.Step{{Type: "timing.truncated", Time: step.Time}}, steps[100:]...)
				}
				timing[id] = append(steps, step)
			}
			continue
		}
		if len(x.Steps) >= 100 {
			continue
		}
		step.Name, step.SpanID = name.String, span.String
		step.Reason, step.ReasonSource = activityLabel(reason.String), source.String
		if success.Valid {
			step.Success = &success.Bool
		}
		// Before span metadata, the gateway returned the durable request ID
		// in a fixed error. Only link an existing approval in this same
		// execution's trace. Never expose the error or use it for permission.
		if failure.Valid && step.SpanID != "" && strings.HasPrefix(failure.String, "this call needs the approval of ") {
			_, rest, _ := strings.Cut(failure.String, "(request ")
			request, _, matched := strings.Cut(rest, "). Nothing was changed.")
			if q := legacy[request]; matched && q != nil && q.SenderID == agent && q.TraceID == x.TraceID {
				q.Approval.SpanID = step.SpanID
				for _, start := range x.Steps {
					if start.SpanID == step.SpanID && start.ReasonSource == "model" {
						q.Approval.Reason = start.Reason
						q.Message = start.Reason
					}
				}
			}
		}
		x.Steps = append(x.Steps, step)
	}
	for id, steps := range timing {
		x := group[id]
		x.Steps = append(x.Steps, steps...)
	}
	return rows.Err()
}

// An app can address an attached agent directly or via an interface and
// retrieve only the direct replies to its own inputs. No agent impersonation.
func (s *Server) handleCallbackSystem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, e := requireInstallID(r)
	if e != nil {
		http.Error(w, "app installation required", 403)
		return
	}
	writer := installHasPermission(s, id, sdk.PermInstancesWrite)
	if !writer && !installHasPermission(s, id, sdk.PermOwnerAsk) {
		http.Error(w, "attached app with agent write permission required", 403)
		return
	}
	if r.Method != "POST" {
		http.Error(w, "POST required", 405)
		return
	}
	var b struct {
		sdk.SystemDelivery
		Delegate    string                  `json:"delegate"`
		Caller      string                  `json:"caller"`
		Lookup      string                  `json:"lookup"`
		RevisionFor string                  `json:"revision_for"`
		Capture     *spec.CaptureRequest    `json:"capture"`
		Evaluation  *spec.EvaluationRequest `json:"evaluation"`
		Proposal    *spec.ProposalInput     `json:"proposal"`
		Work        *struct{ Open bool }    `json:"work"`
		WorkUpdate  *spec.WorkUpdate        `json:"work_update"`
		Project     string                  `json:"project_id"`
		sdk.SystemTarget
		Key     string `json:"key"`
		Message string `json:"message"`
		ID      string `json:"id"`
	}
	if !decodeInteraction(w, r, &b) {
		return
	}
	deny := func() { http.Error(w, "destination or interaction unavailable", 403) }
	if b.ID != "" {
		if x, err := s.store.interaction(b.Project, b.ID); err == nil && isAppQuestion(x) {
			if s.checkAppQuestion(b.Project, id, x) != nil {
				deny()
				return
			}
			v, err := s.appQuestionHistory(r.Context(), b.Project, x)
			if err != nil {
				writeRouteError(w, err)
				return
			}
			writeJSON(w, v)
			return
		}
	}
	if !writer {
		deny()
		return
	}
	// Do not checkpoint a project on behalf of an unrelated installation.
	var allowed int
	if b.Project == "" || s.store.dbQueryRowContext(r.Context(), `SELECT 1 FROM app_installs i
 JOIN app_agent_bindings b ON b.install_id=i.id AND b.enabled=1
 JOIN agents a ON a.id=b.agent_id
 WHERE i.id=? AND i.status='running' AND (COALESCE(i.project_id,'')='' OR i.project_id=?) AND a.project_id=? LIMIT 1`, id, b.Project, b.Project).Scan(&allowed) != nil {
		deny()
		return
	}
	targets := boolToInt(b.Interface != "") + boolToInt(b.Agent != "") + boolToInt(b.Delegate != "")
	dispatch := targets > 0
	operations := boolToInt(dispatch) + boolToInt(b.ID != "") + boolToInt(b.Lookup != "") + boolToInt(b.RevisionFor != "") + boolToInt(b.Proposal != nil) + boolToInt(b.Evaluation != nil) + boolToInt(b.Capture != nil) + boolToInt(b.Work != nil) + boolToInt(b.WorkUpdate != nil)
	hasDeliveryFields := b.Key != "" || b.Message != "" || b.SystemDelivery != (sdk.SystemDelivery{})
	invalidDelegate := (b.Caller != "") != (b.Delegate != "") || b.Delegate == "" && b.Parent != ""
	if operations != 1 || !dispatch && hasDeliveryFields || invalidDelegate || targets > 1 {
		deny()
		return
	}
	if b.Lookup != "" {
		v, err := s.resolveAppExchange(r, b.Project, id, b.Lookup)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		writeJSON(w, v)
		return
	}
	if b.Work != nil || b.WorkUpdate != nil {
		actor := interactionActor{install: id}
		var v any
		var err error
		if b.Work != nil {
			v, err = s.store.listWork(r.Context(), b.Project, workFilter{install: id, open: b.Work.Open, now: actor.now()})
		} else {
			v, err = s.updateWork(r.Context(), b.Project, actor, *b.WorkUpdate)
		}
		if err != nil {
			writeRouteError(w, err)
			return
		}
		writeJSON(w, v)
		return
	}
	if b.Evaluation != nil || b.Capture != nil {
		s.appEvaluation(w, r, b.Project, id, b.Evaluation, b.Capture)
		return
	}
	if b.Proposal != nil || b.RevisionFor != "" {
		var in spec.ProposalInput
		if b.Proposal != nil {
			in = *b.Proposal
		} else {
			in.Agent = b.RevisionFor
		}
		st, err := s.store.routingState(b.Project)
		target := in.Agent
		if in.Create != nil {
			target = in.Create.Parent
		}
		if err != nil || b.ID != "" || b.Interface != "" || st.Rows[target] == nil || st.Doc.Evolution == nil {
			deny()
			return
		}
		a, err := s.callbackAgentForInstall(r, id, st.Rows[target].ID)
		if err != nil || a.ProjectID != b.Project {
			deny()
			return
		}
		var uid int64
		var name string
		if err = s.store.dbQueryRowContext(r.Context(), "SELECT i.installed_by,apps.name FROM app_installs i JOIN apps ON i.app_id=apps.id WHERE i.id=?", id).Scan(&uid, &name); err != nil || s.effectiveRoleOnProject(uid, b.Project).Rank() < ProjectEditor.Rank() {
			deny()
			return
		}
		if b.RevisionFor != "" {
			attached, e := s.store.agentAttachedToInstall(a.ID, id)
			if b.Proposal != nil || e != nil || !attached || st.Doc.Evolution.Mode == "manual" || len(st.Doc.Evolution.AllowedChanges) == 0 {
				deny()
				return
			}
			writeJSON(w, map[string]int{"revision": st.Revision})
			return
		}
		q, err := s.proposeFrom(r.Context(), b.Project, uid, nil, &proposalApp{installID: id, agentID: a.ID, name: name}, in, nil)
		if err != nil {
			http.Error(w, "proposal unavailable or outside project policy", 403)
			return
		}
		writeJSON(w, proposalReceipt(q))
		return
	}
	if b.ID != "" {
		x, err := s.store.interaction(b.Project, b.ID)
		if err != nil || s.checkAppExchange(b.Project, id, x) != nil {
			deny()
			return
		}
		if _, err = s.appParticipant(r, b.Project, id, x.RecipientID); err != nil {
			deny()
			return
		}
		if x.SenderID > 0 {
			if _, err = s.appParticipant(r, b.Project, id, x.SenderID); err != nil {
				deny()
				return
			}
		}
		out := spec.History{Interactions: []spec.Interaction{x.Interaction}}
		reply, e := scanInteraction(s.store.dbQueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE parent_id=? AND action='reply' AND project_id=? AND status IN ('delivered','settled')", x.ID, b.Project))
		if e == nil {
			out.Interactions = append(out.Interactions, reply.Interaction)
		} else if !errors.Is(e, sql.ErrNoRows) {
			writeRouteError(w, e)
			return
		}
		writeJSON(w, out)
		return
	}
	if b.Notify && !installHasPermission(s, id, sdk.PermEventsSubscribe) {
		deny()
		return
	}
	st, err := s.store.deliveryState(b.Project)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	actor := interactionActor{install: id, targetThread: b.ThreadID, notify: b.Notify}
	in := spec.Input{Action: "receive", Agent: b.Agent, Interface: b.Interface, Key: b.Key, Message: b.Message, Title: b.Title, Due: b.Due}
	key, _ := st.Doc.Destination(b.Agent, b.Interface)
	target := st.Rows[key]
	if b.Delegate != "" {
		caller, err := s.claimSystemCall(b.Caller, b.Project, id, b.Key)
		if err != nil {
			deny()
			return
		}
		actor.agent, err = s.appParticipant(r, b.Project, id, caller.agent)
		if err != nil {
			deny()
			return
		}
		actor.thread, actor.senderEpoch = caller.thread, caller.epoch
		in.Action, in.To, in.Parent = "delegate", b.Delegate, b.Parent
		target = st.Rows[b.Delegate]
	}
	if target == nil {
		deny()
		return
	}
	if _, err = s.appParticipant(r, b.Project, id, target.ID); err != nil {
		deny()
		return
	}
	actor.expectedTarget = target.ID
	v, e := s.interact(r.Context(), b.Project, actor, in)
	if e != nil {
		writeRouteError(w, e)
		return
	}
	writeJSON(w, v[0])
}
