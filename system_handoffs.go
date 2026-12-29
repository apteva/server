package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// A request or delegation is a commitment. When the recipient ends its turn
// without an answer, Server reminds it once and then tells the requester. Both
// messages are ordinary ledger rows, so they share its delivery, retries,
// restart safety and history. No agent has to poll.
const (
	handoffCheckInterval = 30 * time.Second
	handoffIdle          = 2 * time.Minute
	// Agents start one after another when Server restarts.
	handoffStopped = 15 * time.Minute
	// An agent busy with other work gets this long before the reminder.
	handoffBusy = 30 * time.Minute
	// Older work is closed without waking anyone.
	handoffExpiry = 24 * time.Hour

	systemSender = "@system"
)

// Core threads can still work after the turn of the main thread ends.
var simulatedHandoffIdle = 15 * time.Second

type handoffScope struct {
	sim   *simulationRun
	idle  time.Duration
	since time.Time // When this Server started.
	// running reports whether an agent can work. Nil asks the agent manager.
	running func(int64) bool
}

func (scope handoffScope) canWork(s *Server, agent *Agent) bool {
	switch {
	case agent == nil:
		return false
	case scope.sim != nil:
		return true
	case scope.running != nil:
		return scope.running(agent.ID)
	}
	return s.agents != nil && s.agents.GetPort(agent.ID) != 0 && !s.store.agentPaused(agent.ID)
}

func (s *Server) followHandoffs(ctx context.Context) {
	ticker := time.NewTicker(handoffCheckInterval)
	defer ticker.Stop()
	scope := handoffScope{idle: handoffIdle, since: time.Now()}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.agentStarted:
			if err := s.followDeliveries(ctx, scope, time.Now()); err != nil && ctx.Err() == nil {
				log.Printf("[AGENT-EVENTS] deliver: %v", err)
			}
			continue
		case <-ticker.C:
		}
		if err := s.followUpHandoffs(ctx, scope); err != nil && ctx.Err() == nil {
			log.Printf("[AGENT-EVENTS] follow up handoffs: %v", err)
		}
		if err := s.followWork(ctx, scope); err != nil && ctx.Err() == nil {
			log.Printf("[AGENT-EVENTS] follow work: %v", err)
		}
		if err := s.followSchedules(ctx, scope, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("[SCHEDULE] follow: %v", err)
		}
		if err := s.followBudgets(ctx, scope, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("[BUDGET] follow: %v", err)
		}
		if err := s.followDeliveries(ctx, scope, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("[AGENT-EVENTS] deliver: %v", err)
		}
	}
}

type openHandoff struct {
	project string
	interactionRow
}

func handoffTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// openHandoffs lists waiting exchanges and those whose requester still has to
// learn that no answer came. Apps track their own exchanges.
func (s *Server) openHandoffs(scope handoffScope, now time.Time) ([]openHandoff, error) {
	project, run := "", ""
	if scope.sim != nil {
		project, run = scope.sim.pid, scope.sim.id
	}
	rows, err := s.store.dbQuery(`SELECT project_id,`+interactionColumns+` FROM system_interactions i
 WHERE i.action IN ('request','delegate') AND i.sender_id>0 AND (?='' OR i.project_id=?)
 AND coalesce(json_extract(i.envelope,'$.simulation_id'),'')=? AND coalesce(json_extract(i.envelope,'$.install_id'),0)=0
 AND (i.status='pending' AND i.updated_at<=?
  OR (i.status='unanswered' OR i.status='failed' AND i.execution_id<>'') AND i.updated_at>?
  AND NOT EXISTS(SELECT 1 FROM system_interactions c WHERE c.project_id=i.project_id AND c.trace_id=i.trace_id AND c.parent_id=i.id
   AND (c.action='reply' OR c.source_key='followup-notice-'||i.id AND c.status IN ('delivered','settled'))))
 ORDER BY i.updated_at DESC LIMIT 500`, project, project, run, handoffTime(now.Add(-scope.idle)), handoffTime(now.Add(-handoffExpiry)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openHandoff
	for rows.Next() {
		var x openHandoff
		if x.interactionRow, err = scanInteraction(projectRow{rows, &x.project}); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// projectRow reads the leading project column of a joined interaction query.
type projectRow struct {
	row     interface{ Scan(...any) error }
	project *string
}

func (r projectRow) Scan(dest ...any) error {
	return r.row.Scan(append([]any{r.project}, dest...)...)
}

func (s *Server) followUpHandoffs(ctx context.Context, scope handoffScope) error {
	now := time.Now().UTC()
	open, err := s.openHandoffs(scope, now)
	if err != nil {
		return err
	}
	states := map[string]*systemState{}
	for _, x := range open {
		if err := ctx.Err(); err != nil {
			return err
		}
		st := states[x.project]
		if scope.sim != nil {
			st = scope.sim.st
		} else if st == nil {
			if st, err = s.store.routingState(x.project); err != nil {
				log.Printf("[AGENT-EVENTS] follow up project %s: %v", x.project, err)
				continue
			}
			states[x.project] = st
		}
		// One broken project must not hold up the others.
		if err := s.followUpHandoff(ctx, scope, st, x, now); err != nil {
			if scope.sim != nil {
				return err
			}
			log.Printf("[AGENT-EVENTS] follow up %s: %v", x.ID, err)
		}
	}
	return nil
}

func (s *Server) followUpHandoff(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, now time.Time) error {
	if x.Status != "pending" {
		reason := "Its work stopped with an error."
		if x.Status == spec.StatusUnanswered {
			reason = x.Problem
		}
		return s.noticeHandoff(ctx, scope, st, x, reason)
	}
	last, _ := time.Parse(time.RFC3339Nano, x.UpdatedAt)
	// No answer never means yes. The agent learns that it is still open, and a
	// late answer counts.
	if isOwnerRequest(x.interactionRow) {
		if now.Sub(last) < handoffExpiry {
			return nil
		}
		return s.closeHandoff(ctx, scope, st, x, "Nobody has decided yet.", true)
	}
	if x.state.Waiting != "" {
		if x.state.Until != "" || now.Sub(last) < handoffExpiry {
			return nil
		}
		return s.closeHandoff(ctx, scope, st, x, "It waits for: "+x.state.Waiting, true)
	}
	trace, err := s.handoffTrace(x)
	if err != nil {
		return err
	}
	settled := x.Lifecycle == sdk.AgentEventSettled
	busy, reminded := false, false
	for _, t := range trace {
		switch {
		case t.ID == x.ID:
			continue
		case t.Parent == x.ID && t.Action == "reply":
			return nil // The answer is on its way.
		case t.SenderID == x.RecipientID && (t.Action == "request" || t.Action == "delegate") && (t.Status == "pending" || t.Status == "delivering" || t.Status == "unknown"):
			busy = true // It waits for another teammate.
		}
		if t.RecipientID != x.RecipientID {
			continue
		}
		reminded = reminded || t.Parent == x.ID && t.Action == spec.ActionRemind
		if t.Status == "delivering" || (t.Status == "delivered" || t.Status == "pending") && t.Lifecycle != sdk.AgentEventSettled {
			settled = false // It has not finished reading its messages.
		}
		if at, _ := time.Parse(time.RFC3339Nano, t.UpdatedAt); at.After(last) {
			last = at
		}
	}
	agent := st.Rows[st.alias(x.RecipientID)]
	running := scope.canWork(s, agent)
	idle := now.Sub(last)
	switch {
	case agent == nil:
		return s.closeHandoff(ctx, scope, st, x, "The agent no longer exists.", true)
	case !running:
		if idle < handoffStopped || now.Sub(scope.since) < handoffStopped {
			return nil
		}
		return s.closeHandoff(ctx, scope, st, x, "The agent is stopped or paused.", idle < handoffExpiry)
	case !settled || busy || idle < scope.idle:
		return nil
	case idle >= handoffExpiry:
		return s.closeHandoff(ctx, scope, st, x, "It finished its turn without an answer.", false)
	}
	if idle < handoffBusy {
		active, err := s.agentActiveSince(agent.ID, now.Add(-scope.idle))
		if err != nil || active {
			return err
		}
	}
	if reminded {
		return s.closeHandoff(ctx, scope, st, x, "It finished its turn without an answer, also after a reminder.", true)
	}
	return s.sendFollowUp(ctx, st, x, spec.ActionRemind, "", x.RecipientID, x.recipientThread,
		"You finished your turn without an answer to this "+handoffName(x.Action)+". Reply now with your result, or with outcome failed and the reason, via "+systemReplyTool+" with parent_id="+x.ID+
			". The reply needs no approval. If you still wait for something, record it with system_work_update for a delegation, or end your turn with one short line that says so.")
}

// resumeDelay is how long an agent has to go on by itself after an answer.
var resumeDelay = 2 * time.Second

func (s *Server) followReply(ctx context.Context, pid, reply string, at time.Time) {
	time.Sleep(resumeDelay)
	if err := s.resumeInterrupted(ctx, pid, reply, at); err != nil {
		log.Printf("[AGENT-EVENTS] resume after %s: %v", reply, err)
	}
}

// resumeInterrupted tells an agent once to go on with a message that it left for
// the one it just answered. The receipt of an answer does not wake an agent, so
// its turn can end there with the earlier work half done.
func (s *Server) resumeInterrupted(ctx context.Context, pid, reply string, at time.Time) error {
	r, err := s.store.interaction(pid, reply)
	if err != nil {
		return err
	}
	x, err := scanInteraction(s.store.dbQueryRowContext(ctx, `SELECT `+interactionColumns+` FROM system_interactions
 WHERE project_id=? AND recipient_id=? AND recipient_thread=? AND action IN ('receive','request','delegate') AND status='pending'
 AND coalesce(json_extract(envelope,'$.simulation_id'),'')=? AND seq<(SELECT seq FROM system_interactions WHERE project_id=? AND id=?) ORDER BY seq DESC LIMIT 1`,
		pid, r.SenderID, r.senderThread, r.SimulationID, pid, r.Parent))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || x.state.Waiting != "" {
		return err
	}
	// It is at work, or waits for somebody who will wake it.
	var busy bool
	if err := s.store.dbQueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM telemetry WHERE agent_id=? AND thread_id=? AND type IN ('llm.start','llm.done','tool.call') AND time>?)
 OR EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND sender_id=? AND sender_thread=? AND action IN ('request','delegate') AND `+answerable+`)`,
		r.SenderID, r.senderThread, handoffTime(at), pid, r.SenderID, r.senderThread).Scan(&busy); err != nil || busy {
		return err
	}
	var st *systemState
	if x.SimulationID == "" {
		if st, err = s.store.routingState(pid); err != nil {
			return err
		}
	} else if run, ok := s.simulations.Load(x.SimulationID); ok {
		st = run.(*simulationRun).st
	} else {
		return nil
	}
	return s.sendFollowUp(ctx, st, openHandoff{pid, x}, spec.ActionNotice, "resume", x.RecipientID, x.recipientThread,
		"Another message came while you worked on "+x.ID+", and that one is still open. Go on with it where you stopped, and answer via "+systemReplyTool+" with parent_id="+x.ID+" if it asks for an answer. If nothing is left to do, end your turn.")
}

func handoffName(action string) string {
	if action == "delegate" {
		return "delegation"
	}
	return action
}

func (s *Server) handoffTrace(x openHandoff) ([]interactionRow, error) {
	rows, err := s.store.dbQuery("SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND trace_id=? AND coalesce(json_extract(envelope,'$.simulation_id'),'')=? ORDER BY seq", x.project, x.TraceID, x.SimulationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []interactionRow
	for rows.Next() {
		t, err := scanInteraction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Server) agentActiveSince(id int64, since time.Time) (bool, error) {
	var active bool
	err := s.store.dbQueryRow(`SELECT EXISTS(SELECT 1 FROM telemetry WHERE agent_id=? AND type IN ('llm.start','llm.done','tool.call','tool.result') AND time>?)`, id, handoffTime(since)).Scan(&active)
	return active, err
}

// closeHandoff stops waiting. A late reply still completes the exchange.
func (s *Server) closeHandoff(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, reason string, tell bool) error {
	at := x.UpdatedAt // Keeps old work outside the notice window.
	if tell {
		at = systemNow()
	}
	res, err := s.store.dbExec("UPDATE system_interactions SET status=?,problem=?,updated_at=? WHERE id=? AND project_id=? AND status='pending'", spec.StatusUnanswered, reason, at, x.ID, x.project)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 || !tell {
		return err
	}
	saved, err := s.store.interaction(x.project, x.ID)
	if err != nil {
		return err
	}
	s.notifyInteraction(x.project, saved.Interaction, true)
	return s.noticeHandoff(ctx, scope, st, x, reason)
}

func (s *Server) noticeHandoff(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, reason string) error {
	if !scope.canWork(s, st.Rows[st.alias(x.SenderID)]) {
		return nil // Told once it runs again.
	}
	text := strings.TrimPrefix(x.To, "@") + " has not answered your " + handoffName(x.Action) + " " + x.ID + ". " + reason +
		" It may still wait for something, such as an approval, and a late answer will reach you. Decide how to go on now: continue without it or report the problem. Do not repeat work that it may have started."
	if x.Parent != "" {
		parent, err := s.store.interaction(x.project, x.Parent)
		if err == nil && parent.Status == "pending" && parent.RecipientID == x.SenderID {
			text += " " + strings.TrimPrefix(parent.From, "@") + " still waits for your own answer. Send it via " + systemReplyTool + " with parent_id=" + parent.ID + "."
		}
	}
	return s.sendFollowUp(ctx, st, x, spec.ActionNotice, "", x.SenderID, x.senderThread, text)
}

func (s *Server) sendFollowUp(ctx context.Context, st *systemState, x openHandoff, action, variant string, to int64, thread, message string) error {
	alias := st.alias(to)
	if alias == "" {
		return nil // The agent was removed. Nobody is left to tell.
	}
	in, key := []any{x.ID, action}, "followup-"+action+"-"+x.ID
	if variant != "" {
		in, key = append(in, variant), key+"-"+variant
	}
	row := interactionRow{Interaction: spec.Interaction{SimulationID: x.SimulationID, ID: systemDigest(in)[:26], TraceID: x.TraceID, Revision: st.Revision,
		Action: action, From: systemSender, To: alias, Parent: x.ID, Conversation: x.Conversation, Urgent: x.Urgent, RecipientID: to, Message: message, CreatedAt: systemNow()},
		senderThread: "main", recipientThread: thread, key: key, digest: systemDigest(in)}
	claimed, err := s.reserveInteraction(ctx, x.project, &row, row.key)
	if err != nil || !claimed {
		return err
	}
	return s.deliverInteraction(ctx, x.project, &row, st.Rows[alias])
}
