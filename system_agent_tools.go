package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Only the authenticated platform gateway can supply these fields. They are
// applied to the candidate before the normal diff, policy and verification checks.
type agentToolChange struct {
	requestID, key, name, mode string
	targetID                   int64
	proactivity                *int
	model                      *gatewayModelSelection
	reasoning                  string
	action                     string
	bindings                   []spec.Binding
	permission                 *spec.PermissionSet
}

func (edit *agentToolChange) apply(d *spec.System) error {
	a, ok := d.Agents[edit.key]
	if !ok {
		return errSystemConflict
	}
	if edit.name != "" {
		a.Name = edit.name
	}
	if edit.mode != "" {
		a.Mode = edit.mode
	}
	if edit.proactivity != nil {
		a.Proactivity = edit.proactivity
	}
	if edit.reasoning != "" {
		a.Reasoning = &spec.Reasoning{Effort: edit.reasoning}
	}
	if selection := edit.model; selection != nil {
		model := systemAgentModel(*d, d.Resolve(edit.key))
		if selection.Provider != "" && model.Provider != selection.Provider {
			model = spec.Model{Provider: selection.Provider}
		}
		if model.Provider == "" {
			return invalidRoute("provide a provider with model")
		}
		if selection.ModelSet {
			model.Model = selection.Model
		}
		if d.Bindings == nil {
			d.Bindings = &spec.Bindings{}
		}
		if d.Bindings.Models == nil {
			d.Bindings.Models = map[string]spec.Model{}
		}
		a.Model = systemModel(model, d)
	}
	if edit.action != "" {
		if d.Bindings == nil {
			d.Bindings = &spec.Bindings{}
		}
		if d.Bindings.Capabilities == nil {
			d.Bindings.Capabilities = map[string]spec.Binding{}
		}
		if d.Capabilities == nil {
			d.Capabilities = map[string]spec.Capability{}
		}
		if edit.action == "set" {
			a.Capabilities = nil
		}
		for _, b := range edit.bindings {
			if edit.action == "remove" {
				a.Capabilities = slices.DeleteFunc(a.Capabilities, func(k string) bool { own, _ := d.Binding(edit.key, k); return own == b })
			} else {
				k := systemBinding(b, d, edit.key)
				if edit.permission != nil {
					if a.Permissions == nil {
						a.Permissions = map[string]spec.PermissionSet{}
					}
					a.Permissions[k] = *edit.permission
				}
				if !slices.Contains(a.Capabilities, k) {
					a.Capabilities = append(a.Capabilities, k)
				}
			}
		}
		for k := range a.Permissions {
			if !slices.Contains(a.Capabilities, k) {
				delete(a.Permissions, k)
			}
		}
		slices.Sort(a.Capabilities)
	}
	d.Agents[edit.key] = a
	return nil
}

// Return false only for ordinary immediate operations. A managed call must
// never fall through to the gateway, even when preparation or storage fails.
func (s *Server) agentChangeRPC(w http.ResponseWriter, r *http.Request, body []byte, rpc systemRPC, actor *Agent, pid string) bool {
	fail := func(err error) bool { writePlatformGatewayToolError(w, body, err); return true }
	var args map[string]any
	if json.Unmarshal(rpc.Params.Arguments, &args) != nil || args == nil {
		return fail(invalidRoute("provide agent arguments"))
	}
	create := rpc.Params.Name == "agents_create"
	var targetID int64
	if !create {
		id, err := parseIntArg(args["id"])
		if err != nil || id <= 0 {
			return fail(invalidRoute("id must be a positive integer"))
		}
		target, err := s.store.GetAgentByID(id)
		if err != nil || target == nil || pid != "" && pid != target.ProjectID {
			return fail(deniedRoute())
		}
		pid = target.ProjectID
		targetID = id
	} else if pid == "" {
		global, _, err := optionalBoolArg(args["global"])
		if err != nil {
			return fail(invalidRoute("global must be true or false"))
		}
		if !global {
			pid = gatewayProjectIDArg(args, "")
		}
	}
	if pid == "" {
		return false
	}
	_, access := args["access"]
	_, apps := args["bound_app_install_ids"]
	_, connections := args["bound_connection_ids"]
	// Legacy attachment arguments go through the same review as access edits.
	reviewAccess := access || (!create && (apps || connections))
	var st *systemState
	var err error
	if reviewAccess {
		if (access && actor.Kind != "platform_helper") || s.effectiveRoleOnProject(actor.UserID, pid).Rank() < ProjectEditor.Rank() {
			return fail(deniedRoute())
		}
		st, err = s.store.systemCheckpoint(pid, actor.UserID, "Refresh project access")
	} else {
		st, err = s.store.routingState(pid)
	}
	if err != nil {
		return fail(deniedRoute())
	}
	if !reviewAccess && !st.requiresProposal(rpc.Params.Name, actor.ID) {
		return false
	}
	if s.effectiveRoleOnProject(actor.UserID, pid).Rank() < ProjectEditor.Rank() || actor.Kind != "platform_helper" && (actor.Kind != "user" || actor.ProjectID != pid || st.alias(actor.ID) == "") {
		return fail(deniedRoute())
	}
	if st.Doc.EvolutionPolicy().Mode == "manual" {
		return fail(invalidRoute("Manual evolution requires an operator to submit the change in Testing → Changes"))
	}
	if targetID != 0 && (st.alias(targetID) == "" || actor.Kind != "platform_helper" && actor.ID != targetID) {
		return fail(deniedRoute())
	}

	var requestID string
	if raw, ok := args["idempotency_key"]; ok && create {
		key, ok := raw.(string)
		key = strings.TrimSpace(key)
		if !ok || len(key) > 256 || strings.ContainsAny(key, "\r\n\x00") {
			return fail(invalidRoute("invalid idempotency_key"))
		}
		if key != "" {
			// The proposal primary key serializes retries, including concurrent callers.
			requestID = systemDigest([]any{"agents_create", pid, actor.UserID, actor.ID, key})
			prior, e := s.store.proposal(pid, requestID)
			if e == nil {
				return agentChangeReceipt(w, rpc, prior, true)
			}
			if !errors.Is(e, sql.ErrNoRows) {
				return fail(proposalProblem(e))
			}
		}
	}
	in, edit, err := s.agentToolProposal(st, pid, actor, targetID, args)
	if err != nil {
		return fail(err)
	}
	edit.requestID = requestID
	q, err := s.proposeFrom(r.Context(), pid, actor.UserID, actor, nil, in, edit)
	if err != nil {
		if requestID != "" {
			if prior, e := s.store.proposal(pid, requestID); e == nil {
				return agentChangeReceipt(w, rpc, prior, true)
			}
		}
		return fail(proposalProblem(err))
	}
	// Never grant spending consent on behalf of an agent. The existing worker
	// performs automatic deployment only for eligible verified candidates.
	if q.Automatic && !q.RequiresModels && q.Policy.Verification.Mode == "scripted" {
		if err := s.verifyProposal(&q, actor.UserID, false); err != nil {
			saved, e := s.store.proposal(pid, q.ID)
			if e != nil {
				return fail(proposalProblem(e))
			}
			q = saved
			q.Error = proposalProblem(err).Error()
		}
	}
	return agentChangeReceipt(w, rpc, q, false)
}

func agentChangeReceipt(w http.ResponseWriter, rpc systemRPC, q spec.Proposal, replay bool) bool {
	result := proposalReceipt(q)
	delete(result, "id") // Never present a proposal ID as a live agent ID.
	result["proposal_id"] = q.ID
	result["project_id"] = q.ProjectID
	result["automatic"] = q.Automatic
	result["idempotent_replay"] = replay
	result["next_step"] = "Inspect the proposal in Testing → Changes. Only a deployed proposal changes live agents."
	if q.Status == "draft" {
		result["next_step"] = "Verify in Testing → Changes. The live agent has not changed."
		if q.RequiresModels || q.Policy.Verification.Mode != "scripted" {
			result["next_step"] = "Verification uses a model. Ask the operator to run it in Testing → Changes."
		}
		if q.Error != "" {
			result["verification_error"] = q.Error
		}
	}
	simulationToolResult(w, rpc, result)
	return true
}

func (s *Server) agentToolProposal(st *systemState, pid string, actor *Agent, targetID int64, args map[string]any) (spec.ProposalInput, *agentToolChange, error) {
	var in spec.ProposalInput
	if raw, ok := args["access"]; ok {
		if targetID == 0 || actor.Kind != "platform_helper" {
			return in, nil, deniedRoute()
		}
		for k := range args {
			switch k {
			case "id", "access", "project_id", "_reason", "_apteva_caller_thread":
			default:
				return in, nil, invalidRoute("propose access separately from other agent changes")
			}
		}
		var change accessEdit
		decoder := json.NewDecoder(strings.NewReader(systemJSON(raw)))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&change) != nil || change.AgentID != 0 || change.Default != "" || change.Approver != "" {
			return in, nil, invalidRoute("invalid access change")
		}
		for _, r := range change.Rules {
			if r.Effect != "ask" && r.Effect != "deny" {
				return in, nil, deniedRoute()
			}
		}
		change.AgentID = targetID
		update, err := s.accessChange(pid, actor.UserID, st, change, true)
		if err != nil {
			return in, nil, err
		}
		in.Base, in.Agent, in.Reason = st.Revision, update.key, "Update access for "+st.Doc.Resolve(update.key).Name
		return in, update, nil
	}
	edit := &agentToolChange{targetID: targetID}
	create := targetID == 0
	text := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	// Reject an unrepresentable payload as a unit. In particular never embed a
	// raw Core config, secrets or management grants in a versioned definition.
	for k, v := range args {
		switch k {
		case "project_id", "_reason", "_apteva_caller_thread":
			continue
		case "name", "directive", "mode":
			if text(k) == "" {
				return in, nil, invalidRoute(k + " must be a non-empty string")
			}
			continue
		case "proactivity", "provider", "model", "reasoning", "bound_app_install_ids", "bound_connection_ids":
			continue
		case "id", "mcp_action", "directive_edit_mode", "directive_section", "directive_match", "directive_content", "directive_edits":
			if !create {
				continue
			}
		case "template_id":
			if create && text(k) != "" {
				continue
			}
		case "idempotency_key":
			if create {
				continue
			}
		case "global", "start", "include_channels", "use_default_apps", "follow_template":
			if create && v == false {
				continue
			}
		}
		return in, nil, invalidRoute(fmt.Sprintf("%s cannot be included in this project proposal. No changes were made.", k))
	}
	var err error
	edit.name = text("name")
	edit.mode = text("mode")
	if edit.model, err = gatewayParseModelSelection(args); err != nil {
		return in, nil, err
	}
	if edit.reasoning, err = gatewayReasoningArg(args); err != nil {
		return in, nil, err
	}
	if level, ok, e := gatewayProactivityArg(args); e != nil {
		return in, nil, e
	} else if ok {
		edit.proactivity = &level
	}
	if err = s.agentToolBindings(pid, actor.UserID, args, edit); err != nil {
		return in, nil, err
	}
	in.Base = st.Revision
	in.Reason = text("_reason")
	directive := text("directive")
	if !create {
		edit.key = st.alias(targetID)
		a := st.Doc.Resolve(edit.key)
		if in.Reason == "" {
			in.Reason = "Update " + a.Name
		}
		in.Agent = edit.key
		if hasGatewayDirectiveEditArgs(args) {
			if directive != "" {
				return in, nil, invalidRoute("choose a directive or section edits")
			}
			if directive, _, err = applyServerDirectiveEdits(a.Instructions, args); err != nil {
				return in, nil, err
			}
		}
		in.Instructions = directive
		return in, edit, nil
	}
	if edit.name == "" {
		return in, nil, invalidRoute("name is required")
	}
	if in.Reason == "" {
		in.Reason = "Create " + edit.name
	}
	template := text("template_id")
	if template != "" {
		if _, ok := st.Doc.Templates[template]; !ok {
			return in, nil, invalidRoute("choose a saved project template or provide a directive. Linked agent templates require operator setup")
		}
	}
	if (directive == "") == (template == "") {
		return in, nil, invalidRoute("provide either a directive or a project template_id")
	}
	edit.key = systemAlias(edit.name, func(k string) bool { _, ok := st.Doc.Agents[k]; return ok || takenByGroup(&st.Doc, k) })
	if actor.Kind == "platform_helper" {
		// A standalone Helper create is one addition to the current definition.
		// Never guess a parent or add an unrequested communication route.
		if st.Doc.Agents == nil {
			st.Doc.Agents = map[string]spec.Agent{}
		}
		st.Doc.Agents[edit.key] = spec.Agent{Name: edit.name, Template: template, Instructions: directive}
		in.Document = systemJSON(st.Doc)
	} else {
		// Let specialist() copy the parent's exact restrictions. Never
		// synthesize a fresh or unrestricted grant for a child.
		parent := st.alias(actor.ID)
		var caps []string
		for _, binding := range edit.bindings {
			index := slices.IndexFunc(st.Doc.Agents[parent].Capabilities, func(k string) bool { own, _ := st.Doc.Binding(parent, k); return own == binding })
			if index < 0 {
				return in, nil, deniedRoute()
			}
			caps = append(caps, st.Doc.Agents[parent].Capabilities[index])
		}
		edit.action = ""
		in.Create = &spec.CreateSpecialist{Parent: parent, Key: edit.key, Name: edit.name, Template: template, Instructions: directive, Capabilities: caps}
	}
	return in, edit, nil
}

// Translate local IDs to the portable names used by the existing planner.
// Resolving the names again must select the very same installation or connection.
func (s *Server) agentToolBindings(pid string, uid int64, args map[string]any, edit *agentToolChange) error {
	for _, field := range []string{"bound_app_install_ids", "bound_connection_ids"} {
		raw, ok := args[field]
		if !ok {
			continue
		}
		ids, err := positiveAttachmentIDs(raw)
		if err != nil || raw == nil {
			return invalidRoute(field + " needs positive IDs")
		}
		edit.action = "add"
		for _, id := range ids {
			var b spec.Binding
			var scope string
			expected := id
			if field == "bound_app_install_ids" {
				b.Type = "app"
				err = s.store.dbQueryRow(`SELECT a.name,COALESCE(i.project_id,'') FROM app_installs i JOIN apps a ON i.app_id=a.id WHERE i.id=? AND i.private=0 AND i.owner_install_id=0`, id).Scan(&b.Name, &scope)
			} else {
				b.Type = "connection"
				err = s.store.dbQueryRow(`SELECT name,app_slug,COALESCE(project_id,'') FROM connections WHERE id=? AND user_id=? AND COALESCE(owner_app_install_id,0)=0 AND COALESCE(created_via,'')<>'app_install' AND COALESCE(credential_management,'')<>'platform'`, id, uid).Scan(&b.Name, &b.Service, &scope)
				if err == nil {
					record, e := s.store.FindCanonicalMCPServerByConnection(id)
					if e != nil || record == nil {
						return invalidRoute("connection needs an existing authorized MCP attachment")
					}
					expected = record.ID
				}
			}
			if err != nil || scope != "" && scope != pid {
				return deniedRoute()
			}
			b.Scope = "project"
			if scope == "" {
				b.Scope = "global"
			}
			resolved, e := s.resolveSystemBinding(uid, pid, b)
			if e != nil || resolved != expected {
				return invalidRoute("attachment must resolve uniquely in the project")
			}
			if !slices.Contains(edit.bindings, b) {
				edit.bindings = append(edit.bindings, b)
			}
		}
	}
	if v, ok := args["mcp_action"]; ok {
		action, _ := v.(string)
		action = strings.ToLower(strings.TrimSpace(action))
		if edit.action == "" || !slices.Contains([]string{"add", "set", "remove"}, action) {
			return invalidRoute("provide attachment IDs and use add, set or remove")
		}
		edit.action = action
	}
	return nil
}
