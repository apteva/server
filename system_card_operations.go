package main

import (
	"encoding/json"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func agentCard(name, instructions, replaces string) messageCard {
	return messageCard{Type: "proposal", Title: "Review your agent", Replaces: replaces,
		Fields:  []cardField{{Key: "name", Label: "Agent name", Type: "text", Value: name, Required: true}, {Key: "instructions", Label: "Instructions", Type: "textarea", Value: instructions, Required: true}},
		Actions: []cardAction{{ID: "create_agent", Label: "Create and start agent"}}}
}
func workCard(title, instructions, replaces string) messageCard {
	return messageCard{Type: "proposal", Title: "Review work item", Replaces: replaces,
		Fields:  []cardField{{Key: "title", Label: "Title", Type: "text", Value: title, Required: true}, {Key: "instructions", Label: "Instructions", Type: "textarea", Value: instructions}},
		Actions: []cardAction{{ID: "create_work", Label: "Create work item"}}}
}
func validateNativeCard(c messageCard) error {
	if len(c.Fields) != 2 || len(c.Actions) != 1 {
		return deniedRoute()
	}
	a, b := c.Fields[0].Value, c.Fields[1].Value
	var expected messageCard
	switch c.Actions[0].ID {
	case "create_agent":
		if len(a) > 100 || strings.TrimSpace(b) == "" {
			return invalidRoute("provide a name and instructions")
		}
		expected = agentCard(a, b, c.Replaces)
	case "create_work":
		if len(a) > maxTitle {
			return invalidRoute("invalid work title")
		}
		expected = workCard(a, b, c.Replaces)
	default:
		return deniedRoute()
	}
	if strings.TrimSpace(a) == "" || systemJSON(c) != systemJSON(expected) {
		return deniedRoute()
	}
	return nil
}

// Only Helper's two built-in workflows have fixed field semantics. A card
// from another agent or app can use the same IDs without acquiring authority.
func validateAgentProposal(actor interactionActor, in spec.Input, c messageCard) error {
	if in.Action != "request" {
		return deniedRoute()
	}
	if actor.agent == nil || actor.agent.Kind != "platform_helper" {
		return nil
	}
	for _, a := range c.Actions {
		if a.ID != "create_agent" && a.ID != "create_work" {
			continue
		}
		if actor.sim != nil || in.Parent == "" || len(c.Fields) != 2 || len(c.Actions) != 1 || c.Fields[1].Key != "instructions" || c.Component != "" {
			return deniedRoute()
		}
		first, b := c.Fields[0], c.Fields[1].Value
		// Localized button text is host-owned. A misleading label can never be
		// used to confirm a different operation.
		switch {
		case a.ID == "create_agent" && first.Key == "name":
			c = agentCard(first.Value, b, c.Replaces)
		case a.ID == "create_work" && first.Key == "title":
			c = workCard(first.Value, b, c.Replaces)
		default:
			return deniedRoute()
		}
		in.Data["card"] = c
		return validateNativeCard(c)
	}
	return nil
}

// Authenticate the owner's actual answer. No model-supplied payload, label,
// ordinary chat message or app event can stand in for that answer.
func (s *Server) reviewedValues(pid, thread string, a *Agent, id, choice string) (map[string]string, error) {
	if id == "" || s.nativeHelperScope(a, pid, thread) != nil {
		return nil, deniedRoute()
	}
	q, e := s.store.interaction(pid, id)
	if e != nil || q.From != helperAddress(a.ID) || q.SenderID != a.ID || q.UserID != a.UserID || q.senderThread != thread || q.state.Review == nil || q.state.Review.Status != "answered" || q.InstallID != 0 {
		return nil, deniedRoute()
	}
	c, ok := proposalCard(q)
	if !ok || validateNativeCard(c) != nil || c.Actions[0].ID != choice {
		return nil, deniedRoute()
	}
	reply, e := scanInteraction(s.store.dbQueryRow(`SELECT `+interactionColumns+` FROM system_interactions WHERE project_id=? AND parent_id=? AND action='reply' AND sender_id=0 AND source_key=?`, pid, id, "answer-"+id))
	if e != nil || reply.From != q.To || reply.To != q.From || reply.UserID != a.UserID || reply.RecipientID != a.ID || reply.recipientThread != thread || reply.Conversation != q.Conversation || reply.Choice != choice || reply.Decision != "" || reply.Outcome != "completed" || reply.SimulationID != "" {
		return nil, deniedRoute()
	}
	var v map[string]string
	if json.Unmarshal([]byte(systemJSON(reply.Data["values"])), &v) != nil {
		return nil, deniedRoute()
	}
	return v, nil
}

// Claim immediately before entering the normal MCP execution pipeline. If
// execution is interrupted the old decision must never be replayed, even
// after deleting the resource or changing the project's evolution policy.
func (s *Server) claimReview(pid, id string) error {
	r, e := s.store.dbExec(`UPDATE system_interactions AS m SET state=json_set(state,'$.review.claimed',1)
 WHERE project_id=? AND id=? AND json_extract(state,'$.review.status')='answered'
 AND json_extract(state,'$.review.claimed') IS NULL
 AND NOT EXISTS (SELECT 1 FROM system_chat_retired r WHERE r.project_id=m.project_id AND r.agent_id=m.sender_id
 AND r.user_id=json_extract(m.envelope,'$.user_id') AND r.conversation=coalesce(json_extract(m.envelope,'$.conversation'),''))`, pid, id)
	if e != nil {
		return e
	}
	if n, e := r.RowsAffected(); e != nil || n != 1 {
		return invalidRoute("Review already used or expired. Check the actual outcome before requesting another review.")
	}
	return nil
}

func (s *Server) reviewedAgentCall(pid, thread string, a *Agent, call systemRPC) ([]byte, string, error) {
	var args map[string]any
	if json.Unmarshal(call.Params.Arguments, &args) != nil {
		return nil, "", deniedRoute()
	}
	id, _ := args["idempotency_key"].(string)
	v, e := s.reviewedValues(pid, thread, a, id, "create_agent")
	if e != nil {
		return nil, "", invalidRoute("No matching confirmed proposal. Use the exact parent_id of the structured owner reply as idempotency_key, never the reply ID or original chat ID.")
	}
	for k, val := range args {
		switch k {
		case "name", "directive", "idempotency_key", "_reason", "_apteva_caller_thread":
		case "project_id":
			if val != pid {
				return nil, "", deniedRoute()
			}
		default:
			return nil, "", invalidRoute("Only name, directive and idempotency_key are allowed for a reviewed agent.")
		}
	}
	directive, supplied := args["directive"]
	if args["name"] != v["name"] || supplied && directive != v["instructions"] || len(v["name"]) > 100 || v["name"] == "" || v["instructions"] == "" {
		return nil, "", invalidRoute("Use exactly the confirmed name and instructions.")
	}
	call.Params.Arguments, _ = json.Marshal(map[string]any{"name": v["name"], "directive": v["instructions"], "mode": "cautious", "include_channels": false, "use_default_apps": false, "bound_app_install_ids": []int64{}, "bound_connection_ids": []int64{}, "idempotency_key": "review-" + id})
	b, e := json.Marshal(call)
	return b, id, e
}
