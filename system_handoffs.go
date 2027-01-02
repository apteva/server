package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// An open question and open work are commitments: somebody counts on them. When
// an agent goes quiet with one open, Server reminds it and then tells whoever
// asked. All of these are ordinary messages, so they share its delivery,
// retries, restart safety and history. No agent has to poll.
const (
	handoffCheckInterval = 30 * time.Second
	handoffIdle          = 2 * time.Minute
	// Agents start one after another when Server restarts.
	handoffStopped = 15 * time.Minute
	// An agent busy with other work gets this long before the reminder.
	handoffBusy = 30 * time.Minute
	// Older work is closed without waking anyone.
	handoffExpiry = 24 * time.Hour
	// Core sometimes leaves a turn open that is long over. Without any sign of
	// life for this long, the turn counts as ended.
	handoffUnsettled = 5 * time.Minute
	// Allow restarted workers to resume queued turns before a reminder.
	handoffRestartGrace = time.Minute
	// An agent that reported something after a reminder may get another one.
	maxReminders = 3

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

// openHandoffs lists what agents owe somebody, and what they failed to do while
// whoever asked still has to hear of it. Apps track their own exchanges.
func (s *Server) openHandoffs(scope handoffScope, now time.Time) ([]openHandoff, error) {
	project, run := "", ""
	if scope.sim != nil {
		project, run = scope.sim.pid, scope.sim.id
	}
	idle, recent := handoffTime(now.Add(-scope.idle)), handoffTime(now.Add(-handoffExpiry))
	rows, err := s.store.dbQuery(`SELECT project_id,`+interactionColumns+` FROM system_interactions i
 WHERE (i.status IN ('pending','unanswered','failed') AND (i.action='request' OR i.action='receive' AND i.work_id='' AND json_extract(i.envelope,'$.from') NOT IN (?,?))
 AND (?='' OR i.project_id=?) AND coalesce(json_extract(i.envelope,'$.simulation_id'),'')=? AND coalesce(json_extract(i.envelope,'$.install_id'),0)=0
  AND (i.status='pending' AND i.updated_at<=?
  OR (i.status='unanswered' OR i.status='failed' AND i.execution_id<>'' AND i.problem<>'') AND i.updated_at>?
  AND NOT EXISTS(SELECT 1 FROM system_interactions c WHERE c.project_id=i.project_id AND c.trace_id=i.trace_id AND c.parent_id=i.id
   AND (c.action='reply' OR c.source_key='followup-notice-'||i.id AND c.status IN ('delivered','settled'))))
  OR i.id IN (SELECT a.id FROM system_approvals a WHERE a.status='waiting' AND (?='' OR a.project_id=?) AND a.run_id=? AND a.created_at<=? AND a.created_at>?
   AND NOT EXISTS(SELECT 1 FROM system_interactions c WHERE c.source_key='followup-notice-'||a.id AND c.project_id=a.project_id)))
 ORDER BY i.updated_at DESC LIMIT 500`, spec.Events, spec.Scheduler, project, project, run, idle, recent, project, project, run, recent, handoffTime(now.Add(-2*handoffExpiry)))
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
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// During startup, include work whose active event Core just replayed.
	// followUpHandoff still checks the delivery, dependencies and activity.
	workCutoff := idle
	if uptime := now.Sub(scope.since); scope.sim == nil && uptime >= handoffRestartGrace && uptime < scope.idle {
		workCutoff = handoffTime(now.Add(-handoffRestartGrace))
	}
	work, err := s.store.workRows(`WHERE (?='' OR project_id=?) AND run_id=? AND install_id=0 AND worker_id>0
 AND (`+workOpenStatus+` AND problem='' AND updated_at<=? OR problem<>'' AND told=0) ORDER BY updated_at DESC LIMIT 500`, project, project, run, workCutoff)
	for _, w := range work {
		out = append(out, openHandoff{w.project, w.asMessage()})
	}
	return out, err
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
	states := projectStates{s: s, scope: scope}
	for _, x := range open {
		if err := ctx.Err(); err != nil {
			return err
		}
		// One broken project must not hold up the others.
		st, err := states.of(x.project)
		if err == nil {
			err = s.followUpHandoff(ctx, scope, st, x, now)
		}
		if err != nil {
			if scope.sim != nil {
				return err
			}
			log.Printf("[AGENT-EVENTS] follow up %s: %v", x.ID, err)
		}
	}
	return nil
}

// projectStates reads the definition of each project once.
type projectStates struct {
	s     *Server
	scope handoffScope
	known map[string]*systemState
}

func (p *projectStates) of(project string) (*systemState, error) {
	if p.scope.sim != nil {
		return p.scope.sim.st, nil
	}
	if st := p.known[project]; st != nil {
		return st, nil
	}
	st, err := p.s.store.routingState(project)
	if err != nil {
		return nil, err
	}
	if p.known == nil {
		p.known = map[string]*systemState{}
	}
	p.known[project] = st
	return st, nil
}

func (s *Server) followUpHandoff(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, now time.Time) error {
	s.restoreHelper(st, x.project, x.interactionRow)
	w := x.work
	switch {
	case x.Approval != nil:
		return s.tellRequester(ctx, scope, st, x, "Nobody has decided yet.")
	case w != nil && w.Problem != "":
		return s.tellRequester(ctx, scope, st, x, w.Problem)
	case w == nil && x.Status == spec.StatusUnanswered:
		return s.tellRequester(ctx, scope, st, x, x.Problem)
	case w == nil && x.Status == "failed":
		return s.tellRequester(ctx, scope, st, x, "Its work stopped with an error.")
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
	if w != nil && w.Waiting != "" {
		if w.Until != "" || now.Sub(last) < handoffExpiry {
			return nil
		}
		return s.closeHandoff(ctx, scope, st, x, "It waits for: "+w.Waiting, true)
	}
	// Work that was agreed on in a chat has no message whose turn could be open.
	message, settled := x.ID, true
	if w != nil {
		message = w.message
	}
	trace, err := s.handoffTrace(x)
	if err != nil {
		return err
	}
	reminded := w != nil && w.reminded
	activeExecution := ""
	for _, t := range trace {
		if t.Parent == x.ID && t.Action == "reply" && w == nil {
			return nil // The answer is on its way.
		}
		if t.RecipientID != x.RecipientID {
			continue
		}
		reminded = reminded || w == nil && t.Parent == x.ID && t.Action == spec.ActionRemind
		switch t.Status {
		case "delivering", "unknown":
			if t.ID == message {
				return nil // It has not arrived. Delivery tries again.
			}
			settled = false
		case "delivered", "pending":
			if w != nil && t.ID == message && t.Lifecycle == sdk.AgentEventActive {
				activeExecution = t.ExecutionID
			}
			// It may not have finished reading its messages.
			settled = settled && t.Lifecycle == sdk.AgentEventSettled
		}
		if at, _ := time.Parse(time.RFC3339Nano, t.UpdatedAt); at.After(last) {
			last = at
		}
	}
	agent := st.Rows[st.alias(x.RecipientID)]
	running := scope.canWork(s, agent)
	idle, need := now.Sub(last), scope.idle
	if !settled {
		need = max(need, handoffUnsettled)
		// On restart Core can replay an active event. The write time is
		// new, but the original telemetry timestamp identifies an interrupted
		// turn. Give Core a quiet minute to resume before reminding once.
		if activeExecution != "" && !reminded && scope.sim == nil && idle < need && now.Sub(scope.since) >= handoffRestartGrace {
			start, _ := time.Parse(time.RFC3339Nano, x.CreatedAt)
			if !start.IsZero() && start.Before(scope.since) {
				var interrupted bool
				err := s.store.dbQueryRow(`SELECT EXISTS(SELECT 1 FROM telemetry
                    WHERE agent_id=? AND type=? AND time>=? AND time<?
                    AND json_extract(data,'$.execution_id')=?)`,
					x.RecipientID, sdk.AgentEventActive, handoffTime(start), handoffTime(scope.since), activeExecution).Scan(&interrupted)
				if err != nil {
					return err
				}
				if interrupted {
					need = handoffRestartGrace
				}
			}
		}
	}
	switch {
	case agent == nil:
		return s.closeHandoff(ctx, scope, st, x, "The agent no longer exists.", true)
	case !running:
		if idle < handoffStopped || now.Sub(scope.since) < handoffStopped {
			return nil
		}
		return s.closeHandoff(ctx, scope, st, x, "The agent is stopped or paused.", idle < handoffExpiry)
	case idle < need:
		return nil
	}
	if waits, err := s.store.waitsInTrace(x); err != nil || waits {
		return err
	}
	if idle >= handoffExpiry {
		return s.closeHandoff(ctx, scope, st, x, "It finished its turn without an answer.", false)
	}
	// Other work holds a reminder back for a while. A turn that is still open on
	// this thread does so for as long as it shows signs of life.
	thread := x.recipientThread
	if idle < handoffBusy {
		thread = ""
	}
	if !settled || thread == "" {
		if busy, err := s.agentBusy(agent.ID, thread, now, need); err != nil || busy {
			return err
		}
	}
	if reminded || w != nil && w.reminders >= maxReminders {
		return s.closeHandoff(ctx, scope, st, x, "It finished its turn without an answer, also after a reminder.", true)
	}
	text := "You finished your turn without an answer to this " + handoffName(x.Action) + ". Reply now with your result, or with outcome failed and the reason, via " + systemReplyTool + " with parent_id=" + x.ID +
		". The reply needs no approval."
	if w == nil {
		return s.sendFollowUp(ctx, st, x, spec.ActionRemind, "", x.RecipientID, x.recipientThread, text+" If you still wait for something, end your turn with one short line that says so.")
	}
	text = "The work \"" + w.Title + "\" (" + w.ID + ") is still open, and you ended your turn without a result. Go on with it now. Hand in the result, or outcome failed and the reason, via " + systemReplyTool + " with parent_id=" + w.ID +
		". The reply needs no approval. If the work waits for something, record it with system_work_update."
	variant := ""
	if w.reminders > 0 || w.message != w.ID {
		variant = systemDigest([]any{w.message, w.reminders})[:12]
	}
	if err = s.sendFollowUp(ctx, st, x, spec.ActionRemind, variant, w.OwnerID, w.workerThread, text); err != nil {
		return err
	}
	return s.store.noteWork(w, workEvent{action: workReminded, who: systemSender}, func(v *workRow) { v.reminded = true; v.reminders++ })
}

// waitsInTrace reports whether an agent waits for somebody else in the same
// matter: for an answer, for work that it gave away, or for a decision.
func (s *Store) waitsInTrace(x openHandoff) (waits bool, err error) {
	err = s.dbQueryRow(`SELECT EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND trace_id=? AND sender_id=? AND action='request' AND status IN ('pending','delivering','unknown') AND id<>?)
 OR EXISTS(SELECT 1 FROM system_work_items WHERE project_id=? AND trace_id=? AND requester_id=? AND id<>? AND `+workOpenStatus+` AND problem='')
 OR EXISTS(SELECT 1 FROM system_approvals WHERE project_id=? AND trace_id=? AND agent_id=? AND status='waiting')`,
		x.project, x.TraceID, x.RecipientID, x.ID, x.project, x.TraceID, x.RecipientID, x.ID, x.project, x.TraceID, x.RecipientID).Scan(&waits)
	return
}

// resumeDelay is how long an agent has to go on by itself after an answer.
var resumeDelay = 2 * time.Second

func (s *Server) followReply(ctx context.Context, pid, reply string, at time.Time) {
	time.Sleep(resumeDelay)
	if err := s.resumeInterrupted(ctx, pid, reply, at); err != nil {
		log.Printf("[AGENT-EVENTS] resume after %s: %v", reply, err)
	}
}

// resumeInterrupted tells an agent once to go on with something else that is
// open on the thread where it just answered. The receipt of an answer does not
// wake an agent, so its turn can end there: with earlier work half done, or with
// a newer message that it read along the way and left for later.
func (s *Server) resumeInterrupted(ctx context.Context, pid, reply string, at time.Time) error {
	r, err := s.store.interaction(pid, reply)
	if err != nil {
		return err
	}
	// It is at work, or waits for somebody who will wake it.
	var busy bool
	if err := s.store.dbQueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM telemetry WHERE agent_id=? AND thread_id=? AND type IN ('llm.start','llm.done','tool.call') AND time>?)
 OR EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND sender_id=? AND sender_thread=? AND action='request' AND `+openQuestion+`)
 OR EXISTS(SELECT 1 FROM system_work_items WHERE project_id=? AND requester_id=? AND requester_thread=? AND `+workOpenStatus+` AND problem='')
 OR EXISTS(SELECT 1 FROM system_approvals a JOIN system_interactions m ON m.id=a.id WHERE a.project_id=? AND a.agent_id=? AND a.status='waiting' AND m.sender_thread=?)`,
		r.SenderID, r.senderThread, handoffTime(at), pid, r.SenderID, r.senderThread, pid, r.SenderID, r.senderThread, pid, r.SenderID, r.senderThread).Scan(&busy); err != nil || busy {
		return err
	}
	open, err := s.store.openOnThread(ctx, pid, r)
	if err != nil || len(open) == 0 {
		return err
	}
	since := r.CreatedAt
	if r.Parent != "" {
		if p, err := s.store.interaction(pid, r.Parent); err == nil {
			since = p.CreatedAt
		}
	}
	// The latest one before the answered message was interrupted by it. Else the
	// first one after it came too early to start a turn of its own.
	x, later := open[0], true
	for _, k := range open {
		if k.CreatedAt < since {
			x, later = k, false
		}
	}
	if later && x.CreatedAt > handoffTime(at) {
		return nil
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
	text := "Another message came while you worked on " + x.ID + ", and that one is still open. Go on with it where you stopped, and answer"
	if later {
		text = "The message " + x.ID + " came while you were busy, and it is still open. It says: " + truncateText(x.Message, 1000) + "\nHandle it now, and answer"
	}
	return s.sendFollowUp(ctx, st, x, spec.ActionNotice, "resume", x.RecipientID, x.recipientThread,
		text+" via "+systemReplyTool+" with parent_id="+x.ID+" if it asks for an answer. If nothing is left to do, end your turn.")
}

// openOnThread lists what is open on the thread that sent a reply, oldest first.
// What waits for something that its agent named is left alone.
func (s *Store) openOnThread(ctx context.Context, pid string, r interactionRow) ([]openHandoff, error) {
	rows, err := s.dbQueryContext(ctx, `SELECT `+interactionColumns+` FROM system_interactions
 WHERE project_id=? AND recipient_id=? AND recipient_thread=? AND status='pending' AND execution_id<>'' AND lifecycle<>? AND coalesce(json_extract(envelope,'$.simulation_id'),'')=? ORDER BY seq`,
		pid, r.SenderID, r.senderThread, sdk.AgentEventError, r.SimulationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openHandoff
	for rows.Next() {
		x, err := scanInteraction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, openHandoff{pid, x})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	work, err := s.workRows(`w WHERE project_id=? AND run_id=? AND worker_id=? AND worker_thread=? AND status IN ('open','working') AND id<>?
 AND (message_id='' OR EXISTS(SELECT 1 FROM system_interactions m WHERE m.id=w.message_id AND m.execution_id<>''))`, pid, r.SimulationID, r.SenderID, r.senderThread, r.WorkID)
	for _, w := range work {
		out = append(out, openHandoff{pid, w.asMessage()})
	}
	slices.SortStableFunc(out, func(a, b openHandoff) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
	return out, err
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

// agentBusy reports whether an agent did something just now, or is in the middle
// of a model or tool call that takes long. An empty thread means any.
func (s *Server) agentBusy(id int64, thread string, now time.Time, quiet time.Duration) (bool, error) {
	var kind, at string
	err := s.store.dbQueryRow(`SELECT type,CAST(time AS TEXT) FROM telemetry WHERE agent_id=? AND type IN ('llm.start','llm.done','tool.call','tool.result') AND time>? AND (?='' OR thread_id=?) ORDER BY time DESC,rowid DESC LIMIT 1`,
		id, handoffTime(now.Add(-handoffBusy)), thread, thread).Scan(&kind, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && (kind == "llm.start" || kind == "tool.call" || at > handoffTime(now.Add(-quiet))), err
}

// closeHandoff stops waiting. A late answer still counts, and work stays open
// until somebody finishes or cancels it.
func (s *Server) closeHandoff(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, reason string, tell bool) error {
	if x.work != nil {
		w, err := s.store.changeWork(x.project, x.work.ID, workEvent{action: workProblem, who: systemSender, note: reason}, func(v *workRow) error { v.Problem, v.told = reason, !tell; return nil })
		if errors.Is(err, errWorkFinished) {
			return nil
		}
		if err != nil {
			return err
		}
		s.notifyWork(w)
		if !tell {
			return nil
		}
		return s.tellRequester(ctx, scope, st, openHandoff{x.project, w.asMessage()}, reason)
	}
	at := x.UpdatedAt // Keeps old questions outside the notice window.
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
	return s.tellRequester(ctx, scope, st, x, reason)
}

// tellRequester tells whoever asked that no answer came: the agent, or else the
// owner of the project.
func (s *Server) tellRequester(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, reason string) error {
	who, w := strings.TrimPrefix(x.To, "@"), x.work
	variant := ""
	if w != nil && (w.reminders > 1 || w.message != w.ID) {
		variant = systemDigest([]any{w.message, w.reminders, reason})[:12]
	}
	if x.SenderID == 0 || st.alias(x.SenderID) == "" {
		text := who + " has not answered this message: " + truncateText(x.Message, 300) + "\n" + reason
		if w != nil {
			text = who + " has not finished \"" + w.Title + "\". " + reason + " The work is still open. You can wait, give it to another agent or cancel it."
			if spec.WorkFinal(w.Status) {
				text = "\"" + w.Title + "\" was not done by " + who + ". " + reason
			}
		}
		if err := s.tellOwnerAbout(ctx, st, x, variant, text); err != nil {
			return err
		}
	} else {
		if !scope.canWork(s, st.Rows[st.alias(x.SenderID)]) {
			return nil // Told once it runs again.
		}
		text := who + " has not answered your " + handoffName(x.Action) + " " + x.ID + ". " + reason
		if w != nil && spec.WorkFinal(w.Status) {
			text += " This work is closed. Decide how to go on now: do it another way or report the problem."
		} else {
			text += " It may still wait for something, such as an approval, and a late answer will reach you. Decide how to go on now: continue without it or report the problem. Do not repeat work that it may have started."
		}
		if owed, err := s.store.owedBy(x); err != nil {
			return err
		} else if owed.ID != "" {
			text += " " + strings.TrimPrefix(owed.From, "@") + " still waits for your own answer. Send it via " + systemReplyTool + " with parent_id=" + owed.ID + "."
		}
		if err := s.sendFollowUp(ctx, st, x, spec.ActionNotice, variant, x.SenderID, x.senderThread, text); err != nil {
			return err
		}
	}
	if w == nil {
		return nil
	}
	return s.store.noteWork(w, workEvent{}, func(v *workRow) { v.told = true })
}

// owedBy finds what the agent that asked owes itself: the question or work that
// made it ask.
func (s *Store) owedBy(x openHandoff) (interactionRow, error) {
	ids := []string{x.Parent, x.WorkID}
	if x.work != nil && x.work.message != "" {
		m, err := s.interaction(x.project, x.work.message)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return m, err
		}
		ids = append([]string{m.Parent}, ids...)
	}
	for _, id := range ids {
		if id == "" || id == x.ID {
			continue
		}
		p, err := s.openItem(x.project, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return p, err
		}
		if p.RecipientID == x.SenderID && (p.work != nil && !spec.WorkFinal(p.work.Status) || p.work == nil && p.Status == "pending") {
			return p, nil
		}
	}
	return interactionRow{}, nil
}

// tellOwnerAbout sends the owner a message about something that is stuck.
func (s *Server) tellOwnerAbout(ctx context.Context, st *systemState, x openHandoff, variant, text string) error {
	in := []any{x.ID, "stuck", variant}
	row := interactionRow{Interaction: spec.Interaction{SimulationID: x.SimulationID, ID: systemDigest(in)[:26], TraceID: x.TraceID, Revision: st.Revision, Action: "send", From: systemSender, To: spec.Owner,
		Parent: x.ID, WorkID: x.WorkID, Conversation: x.Conversation, Message: text, CreatedAt: systemNow()}, senderThread: "main", recipientThread: "main", key: "followup-notice-" + x.ID + variant, digest: systemDigest(in)}
	claimed, err := s.reserveInteraction(ctx, x.project, &row, row.key)
	if err != nil || !claimed {
		return err
	}
	return s.deliverInteraction(ctx, x.project, &row, nil)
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
		Action: action, From: systemSender, To: alias, Parent: x.ID, WorkID: x.WorkID, Conversation: x.Conversation, Urgent: x.Urgent, RecipientID: to, Message: message, CreatedAt: systemNow()},
		senderThread: "main", recipientThread: thread, key: key, digest: systemDigest(in)}
	claimed, err := s.reserveInteraction(ctx, x.project, &row, row.key)
	if err != nil || !claimed {
		return err
	}
	return s.deliverInteraction(ctx, x.project, &row, st.Rows[alias])
}
