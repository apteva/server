package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strconv"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// The ledger is the queue. A row without an execution has not reached its agent
// yet, and the Server sends it again until it has. Core drops a repeated event
// ID, so a lost receipt never makes an agent do the work twice.
const (
	// A stopped agent gets its messages once it runs again.
	waitsForAgent = "The agent is not running. It gets this message when it runs again. No need to send it twice."
	unconfirmed   = "No confirmed receipt yet. The Server tries again."
	// Older versions gave up on these.
	legacyNotRunning = "Recipient is not running"

	deliveryRetry = 90 * time.Second
	// What an agent was asked a week ago may be out of date. The one who asked
	// hears about it. Answers of the owner stay valid.
	deliveryExpiry = 7 * 24 * time.Hour
)

const deliverySchema = `CREATE INDEX IF NOT EXISTS system_undelivered ON system_interactions(status,seq) WHERE execution_id='' AND status IN ('delivering','unknown','failed');
CREATE INDEX IF NOT EXISTS system_sent ON system_interactions(sender_id,seq) WHERE sender_id>0;
` + talkSchema

// followDeliveries sends what has not reached its agent: urgent messages first,
// then in the order in which they were written.
func (s *Server) followDeliveries(ctx context.Context, scope handoffScope, now time.Time) error {
	rows, err := s.store.dbQuery(`SELECT project_id,`+interactionColumns+` FROM system_interactions
 WHERE execution_id='' AND status IN ('delivering','unknown','failed') AND recipient_id>0 AND json_extract(envelope,'$.simulation_id') IS NULL
 AND (status='delivering' AND problem=? OR status IN ('delivering','unknown') AND updated_at<=?
  OR status='failed' AND problem=? AND sender_id=0 AND action IN ('reply','notice') AND json_extract(envelope,'$.from') IN (?,?))
 ORDER BY coalesce(json_extract(envelope,'$.urgent'),0) DESC,seq LIMIT 1000`, waitsForAgent, handoffTime(now.Add(-deliveryRetry)), legacyNotRunning, spec.Owner, systemSender)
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
	states := map[string]*systemState{}
	for _, x := range waiting {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st := states[x.project]
		if st == nil {
			if st, err = s.store.routingState(x.project); err != nil {
				log.Printf("[AGENT-EVENTS] deliver in project %s: %v", x.project, err)
				continue
			}
			states[x.project] = st
		}
		if err := s.followDelivery(ctx, scope, st, x, now); err != nil {
			log.Printf("[AGENT-EVENTS] deliver %s: %v", x.ID, err)
		}
	}
	return nil
}

func (s *Server) followDelivery(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, now time.Time) error {
	s.restoreHelper(st, x.project, x.interactionRow)
	created, _ := time.Parse(time.RFC3339Nano, x.CreatedAt)
	to := st.alias(x.RecipientID)
	switch {
	case to == "":
		return s.dropDelivery(ctx, scope, st, x, "The agent no longer exists.")
	case x.ExpiresAt != "" && x.ExpiresAt <= now.UTC().Format(time.RFC3339):
		return s.expireDelivery(ctx, st, x)
	case x.Action != "reply" && x.From != systemSender && now.Sub(created) > deliveryExpiry:
		return s.dropDelivery(ctx, scope, st, x, "The agent did not run for a week, so it never got this.")
	case !scope.canWork(s, st.Rows[to]):
		return nil
	}
	if x.InstallID > 0 && x.recipientThread != "main" {
		defer lockAsyncThreadDelivery(x.RecipientID, x.recipientThread)()
	}
	// The rules may have changed since the message was written.
	allowed, err := s.stillPermitted(st, x, to)
	if err != nil {
		return err
	}
	if !allowed {
		return s.dropDelivery(ctx, scope, st, x, "The rules no longer permit this message.")
	}
	x.Revision = st.Revision
	claimed, err := s.reserveInteraction(ctx, x.project, &x.interactionRow, x.key)
	if err != nil || !claimed {
		return err
	}
	x.prepare(st)
	return s.deliverInteraction(ctx, x.project, &x.interactionRow, st.Rows[to])
}

func (s *Server) stillPermitted(st *systemState, x openHandoff, to string) (bool, error) {
	root := x.interactionRow
	switch x.Action {
	case "send", "request", "delegate", "publish":
		if x.SenderID > 0 && !st.Doc.CanInitiate(st.alias(x.SenderID), x.Action, to) {
			return false, nil
		}
	case "reply":
		if x.Parent == "" {
			break
		}
		var err error
		if root, err = s.store.interaction(x.project, x.Parent); err != nil {
			return false, err
		}
	}
	if root.InstallID == 0 || root.Action != "receive" && root.Action != "delegate" {
		return true, nil
	}
	err := s.checkAppExchange(x.project, root.InstallID, root)
	var problem routeError
	if errors.As(err, &problem) {
		return false, nil
	}
	return err == nil, err
}

// expireDelivery drops a message that is of no use any more. The agent that sent
// it hears so, also if it does not run at the moment.
func (s *Server) expireDelivery(ctx context.Context, st *systemState, x openHandoff) error {
	reason := "It did not arrive in time."
	if dropped, _, err := s.giveUp(x, spec.StatusCancelled, reason, workEvent{action: workCancelled, who: systemSender, note: reason}, func(w *workRow) { w.close(spec.WorkCancelled, reason) }); err != nil || !dropped {
		return err
	}
	if x.SenderID == 0 {
		return nil
	}
	return s.sendFollowUp(ctx, st, x, spec.ActionNotice, "expired", x.SenderID, x.senderThread,
		"Your message "+x.ID+" did not reach "+x.To+" in time, so it was dropped. It said: "+truncateText(x.Message, 300)+"\nDecide how to go on. Send it again only if it is still of use.")
}

// dropDelivery gives up on a message and tells the agent that waits for it.
func (s *Server) dropDelivery(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, reason string) error {
	status := "failed"
	question := x.asks() && !x.untitledInput() && x.InstallID == 0
	if question {
		status = spec.StatusUnanswered
	}
	dropped, w, err := s.giveUp(x, status, reason, workEvent{action: workFailed, who: systemSender, note: reason}, func(w *workRow) {
		w.close(spec.WorkFailed, reason)
		w.Problem, w.told = reason, w.InstallID > 0 // An app watches its own work.
	})
	switch {
	case err != nil || !dropped:
		return err
	case w != nil && w.InstallID == 0:
		return s.tellRequester(ctx, scope, st, openHandoff{x.project, w.asMessage()}, reason)
	case question:
		return s.tellRequester(ctx, scope, st, x, reason)
	}
	return nil
}

// giveUp closes a message that will not arrive, with the work that it was about
// to hand over.
func (s *Server) giveUp(x openHandoff, status, reason string, ev workEvent, change func(*workRow)) (bool, *workRow, error) {
	tx, err := s.store.dbBegin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec("UPDATE system_interactions SET status=?,problem=?,state=json_set(state,'$.reason',?),updated_at=? WHERE id=? AND project_id=? AND status=? AND execution_id=''",
		status, reason, reason, systemNow(), x.ID, x.project, x.Status)
	if err != nil {
		return false, nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, nil, err
	}
	var work *workRow
	if x.handsOver() {
		w, err := scanWork(tx.QueryRow("SELECT "+workColumns+" FROM system_work_items WHERE project_id=? AND id=?", x.project, x.WorkID))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, nil, err
		}
		if err == nil && w.message == x.ID && !spec.WorkFinal(w.Status) {
			if w, err = changeWork(tx, x.project, x.WorkID, ev, func(v *workRow) error { change(v); return nil }); err != nil {
				return false, nil, err
			}
			work = &w
		}
	}
	if err = tx.Commit(); err != nil {
		return false, nil, err
	}
	saved, err := s.store.interaction(x.project, x.ID)
	if err != nil {
		return false, nil, err
	}
	s.notifyInteraction(x.project, saved.Interaction, true)
	if work != nil {
		s.notifyWork(*work)
	}
	return true, work, nil
}

// Two agents can keep each other busy for ever, each with a good reason. After
// this many messages the owner decides. It counts what agents start, not their
// answers, once per exchange and once per agent and hour.
const (
	loopLimit    = 200
	loopWindow   = time.Hour
	loopContinue = "Continue"
	loopStop     = "Stop"
)

// limitMessages refuses more messages between agents until the owner agrees.
func (s *Server) limitMessages(ctx context.Context, pid string, actor interactionActor, st *systemState, in spec.Input, trace string, recipients []string) error {
	hour := handoffTime(time.Now().Add(-loopWindow))
	// Each conversation has its own count. Many customers are no loop.
	scope, where, args := "agent-"+strconv.FormatInt(actor.agent.ID, 10), "sender_id=? AND json_extract(envelope,'$.created_at')>?", [][]any{{actor.agent.ID, hour}}
	if isTalkThread(actor.thread) {
		scope, where = scope+"-"+actor.thread, where+" AND sender_thread=?"
		args[0] = append(args[0], actor.thread)
	} else {
		where += " AND sender_thread NOT LIKE '" + talkPrefix + "%'"
	}
	scopes := []struct{ key, where, what string }{{scope, where, "in the last hour"}}
	if in.Parent != "" {
		scopes = append(scopes, struct{ key, where, what string }{"trace-" + trace, "trace_id=?", "about one request"})
		args = append(args, []any{trace})
	}
	for i, scope := range scopes {
		prefix := "loop-" + systemDigest([]any{pid, scope.key})[:32]
		since, key := int64(0), prefix+"-first"
		last, err := scanInteraction(s.store.dbQueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND source_key>=? AND source_key<? ORDER BY seq DESC LIMIT 1", pid, prefix+"-", prefix+"."))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		open, stopped := false, false
		if err == nil {
			key = prefix + "-" + last.ID
			reply, e := scanInteraction(s.store.dbQueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE parent_id=? AND action='reply'", last.ID))
			switch {
			case errors.Is(e, sql.ErrNoRows):
				open = last.Status != spec.StatusCancelled
			case e != nil:
				return e
			default:
				since = reply.seq
				at, _ := time.Parse(time.RFC3339Nano, reply.CreatedAt)
				stopped = reply.Message != loopContinue && (scope.key == "trace-"+trace || time.Since(at) < loopWindow)
			}
		}
		if stopped {
			return routeError{403, "the owner stopped these messages. Do not look for another way. Finish with what you have and answer whoever waits for you"}
		}
		if open {
			return routeError{409, "you sent very many messages, and the owner has not decided yet whether you may go on (request " + last.ID + "). Send no more messages and end your turn. The decision will reach you"}
		}
		var sent int
		query := "SELECT count(*) FROM system_interactions WHERE project_id=? AND seq>? AND sender_id>0 AND recipient_id>0 AND action IN ('send','request','delegate','publish') AND json_extract(envelope,'$.simulation_id') IS NULL AND " + scope.where
		if err = s.store.dbQueryRowContext(ctx, query, append([]any{pid, since}, args[i]...)...).Scan(&sent); err != nil {
			return err
		}
		// One message to a large group is one step.
		if sent+min(len(recipients), loopLimit/2) <= loopLimit {
			continue
		}
		me := st.alias(actor.agent.ID)
		name := me
		if a := st.Doc.Agents[me]; a.Name != "" {
			name = a.Name
		}
		text := name + " wants to go on after " + strconv.Itoa(sent) + " messages between agents " + scope.what + "\nThis can be a loop, or simply a lot of work. The next message, to " + recipients[0] + ", starts with: " +
			truncateText(in.Message, 300) + "\n\nContinue allows " + strconv.Itoa(loopLimit) + " more."
		// The question is the agent's own, also when an app started the work.
		actor.key, actor.files = key, nil
		actor.install, actor.expectedTarget, actor.targetThread, actor.notify = 0, 0, "", false
		asked, err := s.interact(ctx, pid, actor, spec.Input{Action: "request", To: spec.Owner, Parent: in.Parent, Message: text, Key: "loop", Choices: []string{loopContinue, loopStop}})
		if err != nil {
			return err
		}
		return routeError{409, "you sent very many messages, so the owner was asked whether you may go on (request " + asked[0].ID + "). This message was not sent. Send no more messages and end your turn. The decision will reach you"}
	}
	return nil
}
