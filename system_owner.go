package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apteva/server/apps/framework"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Requests to the owner are ordinary requests without a recipient agent. The
// ledger holds the question and the answer. The approval card in the inbox and
// on the phone only shows them.

func isOwnerRequest(x interactionRow) bool {
	return x.Action == "request" && x.To == spec.Owner && x.RecipientID == 0
}

// currentExchange is the one open exchange an agent handles on a thread. With
// several, nothing says which of them a tool call belongs to.
func (s *Store) currentExchange(pid string, actor interactionActor) string {
	rows, err := s.dbQuery(`SELECT id FROM system_interactions WHERE project_id=? AND recipient_id=? AND recipient_thread=?
 AND action IN ('receive','request','delegate') AND status='pending' AND coalesce(json_extract(envelope,'$.simulation_id'),'')=? LIMIT 2`,
		pid, actor.agent.ID, actor.thread, actor.runID())
	if err != nil {
		return ""
	}
	defer rows.Close()
	var id string
	n := 0
	for rows.Next() {
		if rows.Scan(&id) != nil {
			return ""
		}
		n++
	}
	if n != 1 || rows.Err() != nil {
		return ""
	}
	return id
}

// ownerRequests lists what still needs an answer of the owner.
func (s *Store) ownerRequests(ctx context.Context, pid, run string, agent int64) ([]interactionRow, error) {
	rows, err := s.dbQueryContext(ctx, `SELECT `+interactionColumns+` FROM system_interactions
 WHERE project_id=? AND recipient_id=0 AND action='request' AND (?=0 OR sender_id=?) AND `+answerable+`
 AND coalesce(json_extract(envelope,'$.simulation_id'),'')=?
 AND NOT EXISTS(SELECT 1 FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='reply')
 AND (sender_id>0 OR json_extract(envelope,'$.install_id') IS NULL OR EXISTS(SELECT 1 FROM app_installs i WHERE i.id=json_extract(envelope,'$.install_id')))
 ORDER BY seq LIMIT 200`, pid, agent, agent, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []interactionRow
	for rows.Next() {
		x, err := scanInteraction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// answerOwner records what the owner says and passes it to the agent. Only a
// project owner can answer, so one answer never widens what a member may do.
// viaCard means that the chat delivers the decision itself.
func (s *Server) answerOwner(ctx context.Context, pid string, actor interactionActor, in spec.Answer, viaCard bool) (spec.Interaction, error) {
	var none spec.Interaction
	x, err := s.store.interaction(pid, in.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!isOwnerRequest(x) || x.SimulationID != actor.runID()) {
		return none, routeError{404, "unknown request"}
	}
	if err != nil {
		return none, err
	}
	if actor.agent != nil || actor.user <= 0 || actor.sim == nil && s.effectiveRoleOnProject(actor.user, pid) != ProjectOwner {
		return none, routeError{403, "only the project owner can answer"}
	}
	if x.Status == spec.StatusCancelled {
		return none, routeError{409, "this request was cancelled"}
	}
	in.Message = strings.TrimSpace(in.Message)
	switch {
	case in.Decision != "" && in.Decision != "approve" && in.Decision != "reject":
		return none, invalidRoute("choose approve or reject")
	case x.Approval != nil && in.Decision == "":
		return none, invalidRoute("approve or reject this tool call")
	case x.Approval == nil && in.Message == "" || len(in.Message) > 32768:
		return none, invalidRoute("write an answer")
	case in.Message == "" && in.Decision == "approve":
		in.Message = "Approved."
	case in.Message == "":
		in.Message = "Rejected."
	}
	st, err := actor.routing(s, pid)
	if err != nil {
		return none, err
	}
	reply := interactionRow{Interaction: spec.Interaction{SimulationID: x.SimulationID, ID: rand.Text(), TraceID: x.TraceID, Revision: st.Revision, Action: "reply",
		From: spec.Owner, To: x.From, Parent: x.ID, RecipientID: x.SenderID, UserID: actor.user, Message: in.Message, Decision: in.Decision, Choice: chosen(x.Choices, in.Message), InstallID: questionInstall(x), Outcome: "completed", CreatedAt: systemNow()},
		senderThread: "main", recipientThread: x.senderThread, key: "answer-" + x.ID, digest: systemDigest(in)}
	claimed, err := s.reserveInteraction(ctx, pid, &reply, reply.key)
	if err != nil {
		return none, err
	}
	target := st.Rows[st.alias(x.SenderID)]
	budget, isBudget := budgetOfRequest(x)
	reply.state.Silent = viaCard || isBudget
	if claimed {
		if err = s.deliverInteraction(ctx, pid, &reply, target); err != nil {
			return none, err
		}
		if isBudget {
			s.budgetAnswered(ctx, pid, actor.sim, budget, in.Message)
		}
	}
	s.settleQuestion(x)
	if viaCard {
		return reply.Interaction, nil
	}
	action, note := "", in.Message
	switch {
	case in.Decision == "approve":
		action = "approve"
	case in.Decision == "reject":
		action = "deny"
	default:
		action = "answer"
		if i := slices.Index(x.Choices, in.Message); i >= 0 {
			action, note = "choice-"+strconv.Itoa(i), ""
			if i < len(x.state.Actions) {
				action = x.state.Actions[i]
			}
		}
	}
	s.settleCard(x, action, note, actor.user)
	return reply.Interaction, nil
}

// retryAnswers delivers answers and notices to agents that were not running.
func (s *Server) retryAnswers(ctx context.Context, scope handoffScope) error {
	rows, err := s.store.dbQuery(`SELECT project_id,` + interactionColumns + ` FROM system_interactions
 WHERE status='failed' AND execution_id='' AND problem<>'' AND sender_id=0 AND recipient_id>0 AND action IN ('reply','notice')
 AND json_extract(envelope,'$.from') IN ('` + spec.Owner + `','` + systemSender + `') AND json_extract(envelope,'$.simulation_id') IS NULL ORDER BY seq LIMIT 200`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var waiting []openHandoff
	for rows.Next() {
		var x openHandoff
		if x.interactionRow, err = scanInteraction(projectRow{rows, &x.project}); err != nil {
			return err
		}
		waiting = append(waiting, x)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, x := range waiting {
		st, err := s.store.routingState(x.project)
		if err != nil {
			continue
		}
		agent := st.Rows[st.alias(x.RecipientID)]
		if !scope.canWork(s, agent) {
			continue
		}
		x.Revision = st.Revision
		claimed, err := s.reserveInteraction(ctx, x.project, &x.interactionRow, x.key)
		if err == nil && claimed {
			err = s.deliverInteraction(ctx, x.project, &x.interactionRow, agent)
		}
		if err != nil {
			log.Printf("[AGENT-EVENTS] retry %s: %v", x.ID, err)
		}
	}
	return nil
}

func (s *Server) handleOwnerRequests(w http.ResponseWriter, r *http.Request, pid string, uid int64) {
	if r.Method == http.MethodPost {
		var in spec.Answer
		if !decodeInteraction(w, r, &in) {
			return
		}
		v, err := s.answerOwner(r.Context(), pid, interactionActor{user: uid}, in, false)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		writeJSON(w, v)
		return
	}
	rows, err := s.store.ownerRequests(r.Context(), pid, "", 0)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	out := spec.Requests{Requests: []spec.Interaction{}}
	for _, x := range rows {
		out.Requests = append(out.Requests, x.Interaction)
	}
	writeJSON(w, out)
}

// showOwnerRequest puts the request in the inbox that agents already use. The
// request stays valid without it, and the Work page always lists it.
func (s *Server) showOwnerRequest(pid string, x interactionRow) {
	if x.SimulationID != "" || x.state.Card != 0 || s.agents == nil {
		return
	}
	channels := s.agents.GetChannels(x.SenderID)
	if channels == nil {
		return
	}
	requester, ok := channels.registry.Get("apteva").(framework.ApprovalRequester)
	if !ok {
		return
	}
	req := framework.ApprovalRequest{Title: x.workTitle(), Body: x.Message}
	switch {
	case x.Approval != nil:
		req.Title = "Allow " + x.Approval.Tool + "?"
	case len(x.Choices) > 0:
		for i, label := range x.Choices {
			style := ""
			if i == 0 {
				style = "primary"
			}
			req.Actions = append(req.Actions, framework.ApprovalAction{ID: "choice-" + strconv.Itoa(i), Label: label, Style: style})
		}
	default:
		req.Actions = []framework.ApprovalAction{{ID: "answer", Label: "Send answer", Style: "primary"}}
	}
	card, err := requester.RequestApproval(req)
	if err == nil {
		err = s.store.changeState(pid, x.ID, false, func(v *rowState) { v.Card = card.MessageID })
	}
	if err != nil {
		log.Printf("[AGENT-EVENTS] show owner request %s: %v", x.ID, err)
	}
}

// settleCard shows a decision that was made elsewhere. No action retires it.
func (s *Server) settleCard(x interactionRow, action, note string, uid int64) {
	saved, err := s.store.interactionState(x.ID)
	if err != nil || saved.Card == 0 || s.apps == nil {
		return
	}
	if app, ok := s.apps.AppFor("channel-chat").(interface {
		SettleCard(int64, string, string, int64) error
	}); ok {
		if err := app.SettleCard(saved.Card, action, note, uid); err != nil {
			log.Printf("[AGENT-EVENTS] settle card %d: %v", saved.Card, err)
		}
	}
}
func (s *Store) interactionState(id string) (rowState, error) {
	var raw string
	if err := s.dbQueryRow("SELECT state FROM system_interactions WHERE id=?", id).Scan(&raw); err != nil {
		return rowState{}, err
	}
	return decodeState(raw)
}

// AnswerCard connects a decision on a card with its request. The card is found
// by its message ID, because an agent writes the text of its own cards. It
// reports whether the agent gets the answer from the ledger.
func (s *Server) AnswerCard(ctx context.Context, user, agent, message int64, action, note string) (bool, error) {
	var pid string
	x, err := scanInteraction(projectRow{s.store.dbQueryRow(`SELECT project_id,`+interactionColumns+` FROM system_interactions
 WHERE recipient_id=0 AND action='request' AND sender_id=? AND json_extract(state,'$.card')=?`, agent, message), &pid})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	in := spec.Answer{ID: x.ID, Message: strings.TrimSpace(note)}
	if x.state.Silent {
		if i := slices.Index(x.state.Actions, action); i >= 0 && i < len(x.Choices) {
			in.Message = strings.TrimSpace(x.Choices[i] + "\n" + in.Message)
		} else if in.Message == "" {
			in.Message = action
		}
		// The ledger only keeps this decision. A failure must not stop it.
		if _, err = s.answerOwner(ctx, pid, interactionActor{user: user}, in, true); err != nil {
			log.Printf("[AGENT-EVENTS] record approval %s: %v", x.ID, err)
		}
		return false, nil
	}
	index, isChoice := strings.CutPrefix(action, "choice-")
	switch {
	case action == "approve":
		in.Decision = "approve"
	case action == "deny":
		in.Decision = "reject"
	case action == "dismiss":
		in.Message = "The owner closed this request without a decision. This is not an approval."
		if x.Approval != nil {
			in.Decision = "reject"
		}
	case isChoice:
		i, err := strconv.Atoi(index)
		if err != nil || i < 0 || i >= len(x.Choices) {
			return false, invalidRoute("unknown choice")
		}
		if in.Message != "" {
			in.Message = x.Choices[i] + "\n" + in.Message
		} else {
			in.Message = x.Choices[i]
		}
	}
	_, err = s.answerOwner(ctx, pid, interactionActor{user: user}, in, false)
	return true, err
}

// recordApproval keeps an approval that an agent asked for with its chat tool
// in the same history. The chat still shows it and delivers the decision.
func (s *Server) recordApproval(agentID int64, thread string, req framework.ApprovalRequest, card int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	agent, err := s.store.GetAgentByIDContext(ctx, agentID)
	if err != nil || agent == nil || agent.ProjectID == "" || agent.Kind != "user" || card == 0 {
		return
	}
	if thread == "" {
		thread = "main"
	}
	actor := interactionActor{agent: agent, thread: thread, state: rowState{Card: card, Silent: true}}
	if len(req.Actions) == 0 {
		req.Actions = []framework.ApprovalAction{{ID: "approve", Label: "Approve"}, {ID: "deny", Label: "Deny"}}
	}
	var choices []string
	for _, a := range req.Actions[:min(8, len(req.Actions))] {
		label := truncateText(strings.TrimSpace(a.Label), 100)
		if label == "" {
			label = a.ID
		}
		choices = append(choices, label)
		actor.state.Actions = append(actor.state.Actions, a.ID)
	}
	message := strings.TrimSpace(strings.TrimSpace(req.Title) + "\n" + strings.TrimSpace(req.Body))
	if _, err = s.interact(ctx, agent.ProjectID, actor, spec.Input{Action: "request", To: spec.Owner, Parent: s.store.currentExchange(agent.ProjectID, actor),
		Message: truncateText(message, 16<<10), Choices: choices, Key: "card-" + strconv.FormatInt(card, 10)}); err != nil {
		log.Printf("[AGENT-EVENTS] record approval request agent=%d: %v", agentID, err)
	}
}
