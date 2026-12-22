package main

import (
	"context"
	"encoding/json"
	spec "github.com/apteva/app-sdk/agentsystem"
	"io"
	"net/http"
	"strings"
)

func (s *Server) handleSystemProposals(w http.ResponseWriter, r *http.Request, pid string, uid int64, role ProjectRole, op string) {
	parts := strings.Split(op, "/")
	var result any
	var e error
	switch {
	case r.Method == "GET" && len(parts) == 2:
		result, e = s.store.proposals(pid)
	case r.Method == "GET" && len(parts) == 3:
		q, err := s.store.proposal(pid, parts[2])
		q.CanDecide = role == ProjectOwner
		result, e = q, err
	case r.Method == "POST" && len(parts) == 2:
		var in spec.ProposalInput
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*spec.MaxBytes+4096))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "invalid proposal", 400)
			return
		}
		result, e = s.propose(r.Context(), pid, uid, nil, in)
	case r.Method == "POST" && len(parts) == 4:
		var a spec.ProposalAction
		if !decodeInteraction(w, r, &a) {
			return
		}
		result, e = s.proposalAction(r, pid, uid, role, parts[2], parts[3], a, false)
	default:
		http.NotFound(w, r)
		return
	}
	if e != nil {
		writeRouteError(w, proposalProblem(e))
		return
	}
	writeJSON(w, result)
}
func (s *Server) proposalAction(r *http.Request, pid string, uid int64, role ProjectRole, id, action string, in spec.ProposalAction, helper bool) (any, error) {
	q, e := s.store.proposal(pid, id)
	if e != nil {
		return nil, e
	}
	if q.Version != in.Version {
		return nil, errSystemConflict
	}
	if q.Status == "deployed" || q.Status == "rejected" {
		return nil, invalidRoute("proposal is closed")
	}
	if len(in.Note) > 2048 {
		return nil, invalidRoute("decision note too long")
	}
	switch action {
	case "test":
		// Return a detached copy. The worker appends progress to its own evidence.
		if e = s.verifyProposal(&q, uid, in.AllowModels); e != nil {
			return nil, e
		}
	case "cancel":
		if q.Status != "testing" {
			return nil, errSystemConflict
		}
		if job, ok := s.proposalJobs.Load(id); ok {
			job.(context.CancelFunc)()
		} else {
			return nil, errSystemConflict
		}
	case "reject":
		if role != ProjectOwner || (helper && (q.Origin != agentOriginHelper || q.Author != uid)) {
			return nil, deniedRoute()
		}
		if q.Status == "testing" {
			return nil, invalidRoute("cancel verification first")
		}
		proposalEvent(&q, "rejected", uid, in.Note)
		e = s.saveProposal(&q)
	case "apply":
		if role != ProjectOwner || helper {
			return nil, deniedRoute()
		}
		e = s.deployProposal(r.Context(), &q, uid, false)
	case "review":
		if !helper || q.Status != "verified" {
			return nil, deniedRoute()
		}
		proposalEvent(&q, "verified", uid, "Requested operator approval")
		e = s.saveProposal(&q)
	default:
		return nil, invalidRoute("unknown proposal action")
	}
	return q, e
}
func proposalTools(helper bool) []toolDef {
	str := func(text string) toolParam { return toolParam{Type: "string", Description: text} }
	var out []toolDef
	for _, item := range []struct{ name, desc string }{
		{"propose", "Save a draft for review. " + noApprovalNeeded + " to save. This does not verify or deploy changes. For a draft-only request, report the proposal ID and stop. For ordinary single-agent operations prefer management tools when available. First read system_relationships (Helper uses system_get). Unless restricted, agents can propose teammates without setup. Supply parent, key and either a suitable project template or original instructions. Respect any creation override. Include delegation_instructions and a handoff_message to demonstrate the new role when permitted. The delegation route is included. For an edit supply agent plus instructions, model or reasoning. Helper can also propose a full document, including standalone changes to named evaluations."},
		{"proposals_list", "List draft and deployed proposals in this conversation project. " + noApprovalNeeded + "."},
		{"proposal_get", "Inspect a draft version, status, evidence and comparisons. " + noApprovalNeeded + "."},
		{"proposal_compare", "Compare baseline and candidate scores, usage and regressions. " + noApprovalNeeded + "."},
		{"proposal_test", "Test a proposal using the deployed verification policy. Team plans always require owner approval. Other eligible changes may deploy automatically. Only allow model charges with explicit operator consent."},
		{"proposal_reject", "Withdraw a draft made by this Helper for the project owner."},
		{"proposal_cancel", "Request cancellation of verification."},
		{"proposal_request_review", "Request owner approval of a verified version in Testing → Changes. This tool cannot give approval."},
		{"rollback", "Propose a return to a previous revision. Test and review it before deployment."},
	} {
		if !helper && item.name != "propose" && item.name != "proposal_get" {
			continue
		}
		fields := map[string]toolParam{}
		required := []string{"id"}
		switch item.name {
		case "proposals_list":
			required = nil
		case "propose", "rollback":
			required = []string{"base", "reason"}
			fields["base"] = toolParam{Type: "integer", Description: "Current project revision"}
			fields["reason"] = str("Why this change is needed")
			fields["evaluation_id"] = str("Failed evaluation on the base revision. Test the fix and submit for approval.")
			if item.name == "rollback" {
				fields["restore"] = toolParam{Type: "integer"}
				required = append(required, "restore")
			} else {
				for _, key := range []string{"agent", "model", "reasoning", "parent", "key", "template", "name"} {
					fields[key] = str(key)
				}
				fields["instructions"] = str("For a new specialist, original role instructions instead of a template. For an agent edit, replacement instructions.")
				fields["delegation_instructions"] = str("When to delegate, what to send and how to use the reply. Appended to the parent role if instruction edits are enabled.")
				fields["handoff_message"] = str("Example user request that must trigger delegation. Adds a candidate-only scenario in simulated or sandbox mode.")
				fields["expected_reply"] = str("Optional text required in the parent's final response to the handoff message.")
				fields["capabilities"] = toolParam{Type: "array", Description: "Only needed app keys held by the parent. Defaults to none.", Items: &toolParam{Type: "string"}}
				if helper {
					fields["document"] = str("Full YAML or JSON definition")
					fields["plan_mode"] = str("For a team plan with scenarios, use scripted (routing only), simulated or sandbox. New agents and new instructions always run with the real model. Keep existing tests unchanged. New tests run against the candidate only. Always requires owner review.")
				}
			}
		default:
			fields["id"] = str("Proposal ID")
			if item.name != "proposal_get" && item.name != "proposal_compare" {
				fields["version"] = toolParam{Type: "integer"}
				required = append(required, "version")
			}
			if item.name == "proposal_test" {
				fields["allow_models"] = toolParam{Type: "boolean"}
			}
		}
		def := toolDef{Name: "system_" + item.name, Description: item.desc, InputSchema: toolSchema{Type: "object", Properties: fields, Required: required}}
		switch item.name {
		case "proposals_list", "proposal_get", "proposal_compare":
			def.Annotations = map[string]any{"readOnlyHint": true}
		}
		out = append(out, def)
	}
	return out
}
func architectActions() []toolDef {
	var actions []toolDef
	for _, tool := range proposalTools(true) {
		switch tool.Name {
		case "system_proposal_test":
			delete(tool.InputSchema.Properties, "allow_models")
			tool.Description = "Run routing checks on your own evaluation-linked repair. A repair that changes how an agent decides needs the real model, so a person starts that test. Deployment requires owner approval."
		case "system_proposal_request_review":
		default:
			continue
		}
		actions = append(actions, tool)
	}
	return actions
}

func (s *Server) proposalRPC(w http.ResponseWriter, r *http.Request, body []byte, rpc systemRPC, pid string, actor *Agent) bool {
	helper := actor.Kind == "platform_helper"
	op := systemCatalogs[s.systemAudienceFor(actor, pid, nil)].byName[rpc.Params.Name]
	if op.family != proposalOps {
		return false
	}
	tool := op.tool
	var args struct {
		spec.ProposalInput
		spec.ProposalAction
		ID, Parent, Key, Template, Name string
		Capabilities                    []string
		DelegationInstructions          string `json:"delegation_instructions"`
		HandoffMessage                  string `json:"handoff_message"`
		ExpectedReply                   string `json:"expected_reply"`
	}
	role := s.effectiveRoleOnProject(actor.UserID, pid)
	if pid == "" || role.Rank() < ProjectEditor.Rank() || len(rpc.Params.Arguments) > 0 && json.Unmarshal(rpc.Params.Arguments, &args) != nil {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return true
	}
	if args.Key != "" || args.Parent != "" || args.Template != "" || args.DelegationInstructions != "" || args.HandoffMessage != "" || args.ExpectedReply != "" {
		if args.Create != nil {
			writePlatformGatewayToolError(w, body, invalidRoute("provide one specialist definition"))
			return true
		}
		args.Create = &spec.CreateSpecialist{Key: args.Key, Template: args.Template, Parent: args.Parent, Name: args.Name, Capabilities: args.Capabilities, Instructions: args.Instructions, DelegationInstructions: args.DelegationInstructions, HandoffMessage: args.HandoffMessage, ExpectedReply: args.ExpectedReply}
		args.Instructions = ""
	}
	var value any
	var e error
	switch tool.Name {
	case "system_propose", "system_rollback":
		if (tool.Name == "system_rollback") != (args.Restore > 0) {
			e = invalidRoute("use system_rollback with a revision")
			break
		}
		value, e = s.propose(r.Context(), pid, actor.UserID, actor, args.ProposalInput)
	case "system_proposals_list":
		value, e = s.store.proposals(pid)
	case "system_proposal_get", "system_proposal_compare":
		var q spec.Proposal
		q, e = s.store.proposal(pid, args.ID)
		if !helper && q.ActorID != actor.ID {
			e = deniedRoute()
		}
		if tool.Name == "system_proposal_compare" {
			value = q.Comparisons
		} else {
			value = q
		}
	default:
		if !helper {
			q, err := s.store.proposal(pid, args.ID)
			if err != nil || q.ActorID != actor.ID || q.Author != actor.UserID || q.EvaluationID == "" || q.Automatic || args.AllowModels {
				writePlatformGatewayToolError(w, body, deniedRoute())
				return true
			}
		}
		action := strings.TrimPrefix(tool.Name, "system_proposal_")
		if action == "request_review" {
			action = "review"
		}
		value, e = s.proposalAction(r, pid, actor.UserID, role, args.ID, action, args.ProposalAction, true)
	}
	if e != nil {
		writePlatformGatewayToolError(w, body, proposalProblem(e))
	} else {
		if !helper {
			q := value.(spec.Proposal)
			value = proposalReceipt(q)
		}
		simulationToolResult(w, rpc, value)
	}
	return true
}
func proposalReceipt(q spec.Proposal) map[string]any {
	return map[string]any{"id": q.ID, "base": q.Base, "version": q.Version, "status": q.Status, "deployed": q.Deployed}
}
