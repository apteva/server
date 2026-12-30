package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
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

// Requests to the owner, or to another person of the system, are ordinary
// requests without a recipient agent. The ledger holds the question and the
// answer, and system_approvals what was decided about a tool call. The card in
// the inbox and on the phone only shows them.

func isOwnerRequest(x interactionRow) bool {
	return x.Action == "request" && x.RecipientID == 0 && isPersonAddress(x.To)
}

// currentExchange is the one open question or work that an agent handles on a
// thread. With several, nothing says which of them a tool call belongs to.
func (s *Store) currentExchange(pid string, actor interactionActor) string {
	return s.openExchange(pid, actor.runID(), actor.agent.ID, actor.thread)
}

func (s *Store) openExchange(pid, run string, agent int64, thread string) string {
	rows, err := s.dbQuery(`SELECT id FROM system_interactions WHERE project_id=? AND recipient_id=? AND recipient_thread=?
 AND status='pending' AND coalesce(json_extract(envelope,'$.simulation_id'),'')=?
 UNION ALL SELECT id FROM system_work_items w WHERE project_id=? AND worker_id=? AND worker_thread=? AND run_id=? AND `+workOpenStatus+`
 AND NOT EXISTS(SELECT 1 FROM system_interactions m WHERE m.id=w.message_id AND m.status IN ('delivering','unknown')) LIMIT 2`,
		pid, agent, thread, run, pid, agent, thread, run)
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

// ownerRequests lists what still needs an answer of a person.
func (s *Store) ownerRequests(ctx context.Context, pid, run string, agent int64) ([]interactionRow, error) {
	return s.requestPage(ctx, pid, run, agent, nil, 0, 200)
}

func (s *Store) requestPage(ctx context.Context, pid, run string, agent int64, addresses []string, after int64, limit int) ([]interactionRow, error) {
	rows, err := s.dbQueryContext(ctx, `SELECT `+interactionColumns+` FROM system_interactions
 WHERE project_id=? AND recipient_id=0 AND action='request' AND (?=0 OR sender_id=?)
 AND (`+openQuestion+` OR id IN (SELECT id FROM system_approvals WHERE status='waiting'))
 AND coalesce(json_extract(envelope,'$.simulation_id'),'')=?
 AND NOT EXISTS(SELECT 1 FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='reply')
 AND (sender_id>0 OR json_extract(envelope,'$.install_id') IS NULL OR EXISTS(SELECT 1 FROM app_installs i WHERE i.id=json_extract(envelope,'$.install_id')))
 AND seq>? AND (? OR json_extract(envelope,'$.to') IN (SELECT value FROM json_each(?)))
 ORDER BY seq LIMIT ?`, pid, agent, agent, run, after, addresses == nil, systemJSON(append([]string{}, addresses...)), limit)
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
		if x.Approval != nil {
			// Whoever lists what is open looks for one status.
			x.Status, x.Approval.Status = "pending", spec.ApprovalWaiting
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// answerOwner records what a person says and passes it to the agent. Only the
// person who was asked and a project owner can answer, so one answer never
// widens what a member may do.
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
	st, err := actor.routing(s, pid)
	if err != nil {
		return none, err
	}
	if actor.agent != nil || actor.user <= 0 || actor.sim == nil && s.effectiveRoleOnProject(actor.user, pid) != ProjectOwner && !slices.Contains(s.addresses(pid, st.Doc, actor.user), x.To) {
		return none, routeError{403, "only " + strings.TrimPrefix(x.To, "@") + " or the project owner can answer"}
	}
	withdrawn := x.Status == spec.StatusCancelled
	if x.Approval != nil {
		status, err := s.store.approvalStatus(x.ID)
		if err != nil {
			return none, err
		}
		withdrawn = status == spec.ApprovalCancelled
	}
	if withdrawn {
		return none, routeError{409, "this request was cancelled"}
	}
	in.Message = strings.TrimSpace(in.Message)
	budget, isBudget := budgetOfRequest(x)
	switch {
	case isBudget && in.Message == continueBudget && !slices.Contains(x.Choices, continueBudget):
		return none, invalidRoute("cannot extend a budget with unknown model pricing")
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
	reply := interactionRow{Interaction: spec.Interaction{SimulationID: x.SimulationID, ID: rand.Text(), TraceID: x.TraceID, Revision: st.Revision, Action: "reply",
		From: x.To, To: x.From, Conversation: x.Conversation, Urgent: x.Urgent, Parent: x.ID, RecipientID: x.SenderID, UserID: actor.user, Message: in.Message, Decision: in.Decision, WorkID: x.WorkID, Choice: chosen(x.Choices, in.Message), InstallID: questionInstall(x), Outcome: "completed", CreatedAt: systemNow()},
		senderThread: "main", recipientThread: x.senderThread, key: "answer-" + x.ID, digest: systemDigest(in)}
	if x.Approval != nil {
		status := spec.ApprovalApproved
		if in.Decision == "reject" {
			status = spec.ApprovalRejected
		}
		reply.then = func(tx *sql.Tx) error { return decideApproval(tx, x.ID, status, in.Message, actor.user) }
	}
	claimed, err := s.reserveInteraction(ctx, pid, &reply, reply.key)
	if err != nil {
		return none, err
	}
	target := st.Rows[st.alias(x.SenderID)]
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
	var after int64
	if raw := r.URL.Query().Get("after"); raw != "" {
		var err error
		if after, err = strconv.ParseInt(raw, 10, 64); err != nil || after <= 0 {
			writeRouteError(w, invalidRoute("invalid cursor"))
			return
		}
	}
	own, err := s.ownAddresses(pid, uid)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	if r.URL.Query().Get("answered") == "1" {
		s.answeredRequests(w, r, pid, own, after)
		return
	}
	rows, err := s.store.requestPage(r.Context(), pid, "", 0, own, after, 201)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	out := spec.Requests{Requests: []spec.Interaction{}}
	if len(rows) > 200 {
		rows = rows[:200]
		out.Next = strconv.FormatInt(rows[199].seq, 10)
	}
	for _, x := range rows {
		out.Requests = append(out.Requests, x.Interaction)
	}
	if err = s.decisionAccess(pid, uid, out.Requests); err != nil {
		writeRouteError(w, err)
		return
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
		_, err = s.store.dbExec("UPDATE system_interactions SET state=json_set(state,'$.card',?) WHERE id=?", card.MessageID, x.ID)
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
	var v rowState
	err := json.Unmarshal([]byte(raw), &v)
	return v, err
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

// Inspection and decision rights differ for editors. The write handler always
// rechecks the current binding independently of this presentation hint.
func (s *Server) decisionAccess(pid string, uid int64, items []spec.Interaction) error {
	var addresses []string
	owner := s.effectiveRoleOnProject(uid, pid) == ProjectOwner
	for i := range items {
		x := &items[i]
		if x.Action != "request" || !isPersonAddress(x.To) {
			continue
		}
		if !owner && addresses == nil {
			st, e := s.store.deliveryState(pid)
			if e != nil {
				return e
			}
			addresses = append([]string{}, s.addresses(pid, st.Doc, uid)...)
		}
		can := owner || slices.Contains(addresses, x.To)
		x.CanAnswer = &can
	}
	return nil
}

// Answer history follows the same address rules as pending questions. Use
// the reply sequence for pagination so delayed replies appear at the top.
func (s *Server) answeredRequests(w http.ResponseWriter, r *http.Request, pid string, own []string, before int64) {
	type pair struct {
		Question spec.Interaction `json:"question"`
		Answer   spec.Interaction `json:"answer"`
	}
	out := struct {
		Items []pair `json:"items"`
		Next  string `json:"next,omitempty"`
	}{Items: []pair{}}
	rows, err := s.store.dbQueryContext(r.Context(), `SELECT q.envelope,a.envelope,a.seq FROM system_interactions a
 JOIN system_interactions q ON q.id=a.parent_id AND q.project_id=a.project_id
 WHERE a.project_id=? AND a.action='reply' AND q.action='request' AND q.recipient_id=0
 AND json_extract(q.envelope,'$.simulation_id') IS NULL AND json_extract(q.envelope,'$.approval') IS NULL
 AND (? OR json_extract(q.envelope,'$.to') IN (SELECT value FROM json_each(?)))
 AND (?=0 OR a.seq<?) ORDER BY a.seq DESC LIMIT 51`, pid, own == nil, systemJSON(append([]string{}, own...)), before, before)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		if len(out.Items) == 50 {
			out.Next = itoa64(last)
			break
		}
		var v pair
		var q, a string
		if err = rows.Scan(&q, &a, &last); err == nil {
			err = json.Unmarshal([]byte(q), &v.Question)
		}
		if err == nil {
			err = json.Unmarshal([]byte(a), &v.Answer)
		}
		if err != nil {
			writeRouteError(w, err)
			return
		}
		v.Question.Status = "completed"
		v.Answer.Status = "delivered"
		out.Items = append(out.Items, v)
	}
	if err = rows.Err(); err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, out)
}
