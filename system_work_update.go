package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Only the project UI can revise a draft. Delivered messages, approvals and
// trigger definitions must never silently acquire different instructions.
func (s *Server) editWork(ctx context.Context, pid string, uid int64, in spec.WorkUpdate, expected string) (spec.WorkItem, error) {
	var none spec.WorkItem
	if uid <= 0 {
		return none, deniedRoute()
	}
	title, instructions := strings.TrimSpace(in.Title), strings.TrimSpace(in.Message)
	if in.ID == "" || expected == "" || title == "" || len(title) > maxTitle || len(instructions) > 32768 {
		return none, invalidRoute("editing work requires its id, current version, a valid title and up to 32768 bytes of instructions")
	}
	if in.Agent != "" || in.Key != "" || in.SourceID != "" || in.Parent != "" || in.Due != "" || in.Until != "" || in.Reason != "" || in.Done != 0 || in.Total != 0 || len(in.Uploads) != 0 {
		return none, invalidRoute("edit only changes the title and instructions")
	}
	if instructions == "" {
		instructions = title
	}
	ev := workEvent{action: workEdited, who: spec.Owner, user: uid, at: time.Now().UTC()}
	w, err := s.store.changeWork(pid, in.ID, ev, func(v *workRow) error {
		if v.run != "" || v.InstallID != 0 || v.Requester != spec.User || v.Status != spec.WorkOpen || v.OwnerID != 0 || v.Owner != "" || v.message != "" || v.Trigger != "" {
			return routeError{409, "only unassigned drafts can be edited"}
		}
		if v.UpdatedAt != expected {
			return routeError{409, "This work has changed. Reopen the editor to see the latest version."}
		}
		if v.Title == title && v.Instructions == instructions {
			return invalidRoute("the title and instructions are unchanged")
		}
		v.Title, v.Instructions = title, instructions
		return nil
	})
	if err != nil {
		return none, err
	}
	s.notifyWork(w)
	return s.workItem(ctx, pid, interactionActor{user: uid}, w.ID)
}

// updateWork changes one work item, or creates one. Whoever does the work
// changes its own part. A person, an app or another agent changes what they
// asked for.
func (s *Server) updateWork(ctx context.Context, pid string, actor interactionActor, in spec.WorkUpdate) (spec.WorkItem, error) {
	var none spec.WorkItem
	in.Reason, in.Title, in.Message = strings.TrimSpace(in.Reason), strings.TrimSpace(in.Title), strings.TrimSpace(in.Message)
	longest := maxReason
	if in.Action == "finish" {
		longest = 32768 // It is the result.
	}
	if len(in.Reason) > longest || len(in.Title) > maxTitle || len(in.Message) > 32768 {
		return none, invalidRoute("the title, message or reason is too long")
	}
	var err error
	if in.Until, err = spec.Date(in.Until); err != nil {
		return none, invalidRoute(err.Error())
	}
	if in.Due, err = spec.Date(in.Due); err != nil {
		return none, invalidRoute(err.Error())
	}
	if in.Action != "progress" && (in.Done != 0 || in.Total != 0) {
		return none, invalidRoute("done and total belong to progress")
	}
	if in.Agent != "" && in.Action != "create" && in.Action != "assign" && in.Action != "reopen" {
		return none, invalidRoute("only create, assign and reopen take an agent")
	}
	if actor.thread == "" {
		actor.thread = "main"
	}
	if in.Action == "create" || in.Action == "accept" {
		return s.beginWork(ctx, pid, actor, in)
	}
	if in.Key != "" || in.SourceID != "" || len(in.Uploads) > 0 {
		return none, invalidRoute("only new work takes a key, source or attachments")
	}
	w, err := s.store.work(pid, in.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && w.run != actor.runID() {
		return none, routeError{404, "unknown work item"}
	}
	if err != nil {
		return none, err
	}
	if w.Status == spec.WorkScheduled {
		return none, routeError{409, "edit the trigger before the scheduled work starts"}
	}
	if isWorkThread(actor.thread) && (actor.agent == nil || w.workerThread != actor.thread || w.OwnerID != actor.agent.ID) {
		return none, deniedRoute()
	}
	worker := actor.agent != nil && w.OwnerID == actor.agent.ID
	requester := actor.agent != nil && w.RequesterID == actor.agent.ID || actor.agent == nil && (actor.user > 0 || actor.install > 0 && w.InstallID == actor.install)
	ev := workEvent{who: spec.Owner, note: in.Reason, user: actor.user, at: actor.now()}
	switch {
	case worker:
		ev.who = w.Owner
	case actor.agent != nil:
		ev.who = w.Requester
	case actor.install > 0:
		ev.who = spec.App
	}
	change := func(action string, apply func(*workRow)) error {
		ev.action = action
		v, err := s.store.changeWork(pid, w.ID, ev, func(v *workRow) error {
			// A reassignment may have committed since we checked the worker.
			if worker && (v.OwnerID != w.OwnerID || v.message != w.message) {
				return conflictRoute()
			}
			apply(v)
			return nil
		})
		if err == nil {
			s.notifyWork(v)
		}
		return err
	}
	switch in.Action {
	case "wait", "resume":
		if !worker {
			return none, routeError{403, "only the agent that does the work can wait or resume"}
		}
		if in.Action == "resume" {
			err = change(workResumed, func(v *workRow) { v.active() })
			break
		}
		if in.Reason == "" {
			return none, invalidRoute("say what the work waits for")
		}
		err = change(workWaits, func(v *workRow) {
			v.active()
			v.Status, v.Waiting, v.Until = spec.WorkWaiting, in.Reason, in.Until
		})
	case "progress":
		if !worker && (actor.install == 0 || !requester) {
			return none, routeError{403, "only the agent that does the work, or the app that created it, can report progress"}
		}
		if in.Reason == "" && in.Total == 0 || in.Total < 0 || in.Done < 0 || in.Done > in.Total {
			return none, invalidRoute("say what is done, or count the steps with done and total")
		}
		ev.done, ev.total = in.Done, in.Total
		err = change(workProgress, func(v *workRow) {
			// What it waits for has not come just because something else moved on.
			waiting, until := v.Waiting, v.Until
			v.active()
			if waiting != "" {
				v.Status, v.Waiting, v.Until = spec.WorkWaiting, waiting, until
			}
		})
	case "finish":
		if in.Reason == "" {
			return none, invalidRoute("say what the result is")
		}
		if worker {
			_, err = s.interact(ctx, pid, actor, spec.Input{Action: "reply", Parent: w.ID, Message: in.Reason, Key: "finish-" + w.ID + "-" + w.message})
			break
		}
		if !requester {
			return none, routeError{403, "only the agent that does the work and those who asked for it can finish it"}
		}
		err = s.endWork(ctx, pid, actor, w, ev, spec.WorkDone)
	case "due":
		if !requester {
			return none, routeError{403, "only the requester can move the deadline"}
		}
		if ev.note = in.Due; in.Due == "" {
			ev.note = "none"
		}
		err = change(workDue, func(v *workRow) { v.Due, v.dueTold = in.Due, "" })
	case "cancel":
		if !requester {
			return none, routeError{403, "only the requester can cancel. If you cannot do the work, reply with outcome failed"}
		}
		if in.Reason == "" {
			return none, invalidRoute("say why the work is cancelled")
		}
		err = s.endWork(ctx, pid, actor, w, ev, spec.WorkCancelled)
	case "assign", "reopen":
		if !requester {
			return none, routeError{403, "only those who asked for the work can assign or reopen it"}
		}
		// The app waits for the answer to the message that it sent.
		if w.InstallID > 0 {
			return none, routeError{409, "this work came from an app, which chose the agent. Cancel it, and start it again in the app"}
		}
		err = s.handOver(ctx, pid, actor, w, ev, in)
	default:
		err = invalidRoute("choose create, accept, assign, wait, resume, progress, finish, cancel, reopen or due")
	}
	if err != nil {
		return none, err
	}
	return s.workItem(ctx, pid, actor, w.ID)
}

// createWork records work for an agent, or for nobody yet. Agents delegate.
func (s *Server) createWork(ctx context.Context, pid string, actor interactionActor, in spec.WorkUpdate) (spec.WorkItem, error) {
	var none spec.WorkItem
	if actor.agent != nil || actor.user <= 0 {
		return none, invalidRoute("agents create work with system_delegate, and apps with a titled message")
	}
	if in.Title == "" || in.ID != "" {
		return none, invalidRoute("new work needs a title")
	}
	if in.Message == "" {
		in.Message = in.Title
	}
	if in.Parent != "" {
		parent, err := s.store.work(pid, in.Parent)
		if errors.Is(err, sql.ErrNoRows) || err == nil && parent.run != actor.runID() {
			return none, routeError{404, "unknown parent work"}
		}
		if err != nil {
			return none, err
		}
		actor.about = &parent
	}
	if in.Agent != "" {
		sent, err := s.interact(ctx, pid, actor, spec.Input{Action: "receive", Agent: in.Agent, Title: in.Title, Due: in.Due, Message: in.Message, Files: fileRefs(actor.files), Key: "work-" + actor.origin.operation})
		if err != nil {
			return none, err
		}
		return s.workItem(ctx, pid, actor, sent[0].WorkID)
	}
	id := rand.Text()
	w := workRow{WorkItem: spec.WorkItem{ID: id, TraceID: systemDigest([]string{"work", id})[:32], Title: in.Title, Instructions: in.Message, Requester: spec.User, Due: in.Due, Status: spec.WorkOpen},
		project: pid, run: actor.runID(), user: actor.user, origin: actor.origin, attachments: actor.files}
	w.Files = fileHandles(actor.files)
	if actor.about != nil {
		w.Parent, w.TraceID, w.Conversation = actor.about.ID, actor.about.TraceID, actor.about.Conversation
	}
	by := spec.Owner
	if actor.reviewedHelper != 0 {
		by = helperAddress(actor.reviewedHelper)
	}
	if err := s.store.addWork(&w, workEvent{action: workCreated, who: by, user: actor.user, at: actor.now()}); err != nil {
		return none, err
	}
	s.notifyWork(w)
	return s.workItem(ctx, pid, actor, id)
}

func (s *Store) addWork(w *workRow, ev workEvent) error {
	tx, err := s.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = addWork(tx, w, ev); err != nil {
		return err
	}
	return tx.Commit()
}

// acceptWork records work that an agent agreed to in a conversation. The chat
// holds the messages, so nothing is sent. It gives nobody new authority.
func (s *Server) acceptWork(ctx context.Context, pid string, actor interactionActor, in spec.WorkUpdate) (spec.WorkItem, error) {
	var none spec.WorkItem
	if actor.agent == nil || in.Title == "" || in.ID != "" {
		return none, invalidRoute("an agent accepts work with a title")
	}
	st, err := actor.routing(s, pid)
	if err != nil {
		return none, err
	}
	me := st.alias(actor.agent.ID)
	if me == "" {
		return none, deniedRoute()
	}
	// Older agents retried without an operation key. Limit that fallback
	// to an exact open commitment on this thread.
	if in.Key == "" {
		details := in.Message
		if details == "" {
			details = in.Reason
		}
		if details == "" {
			details = in.Title
		}
		var prior string
		err := s.store.dbQueryRow(`SELECT id FROM system_work_items WHERE project_id=? AND run_id=? AND worker_id=? AND worker_thread=? AND requester=? AND title=? AND instructions=? AND due=? AND `+workOpenStatus, pid, actor.runID(), actor.agent.ID, actor.thread, spec.Owner, in.Title, details, in.Due).Scan(&prior)
		if err == nil {
			return s.workItem(ctx, pid, actor, prior)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return none, err
		}
	}
	current, err := s.store.threadWork(pid, actor.runID(), actor.agent.ID, actor.thread)
	if err != nil {
		return none, err
	}
	details := in.Message
	if details == "" {
		details = in.Reason
	}
	if details == "" {
		details = in.Title
	}
	id := rand.Text()
	w := workRow{WorkItem: spec.WorkItem{ID: id, TraceID: systemDigest([]string{"work", id})[:32], Title: in.Title, Instructions: details, Owner: me, OwnerID: actor.agent.ID, Requester: spec.Owner,
		Conversation: current.Conversation, Due: in.Due, Status: spec.WorkWorking}, project: pid, run: actor.runID(), workerThread: actor.thread, origin: actor.origin}
	if err = s.store.addWork(&w, workEvent{action: workCreated, who: me, at: actor.now()}); err != nil {
		return none, err
	}
	s.notifyWork(w)
	return s.workItem(ctx, pid, actor, id)
}

// handOver gives work to an agent: to another one, or once more to the same
// after its result was not enough.
func (s *Server) handOver(ctx context.Context, pid string, actor interactionActor, w workRow, ev workEvent, in spec.WorkUpdate) error {
	st, err := actor.routing(s, pid)
	if err != nil {
		return err
	}
	ev.action = workAssigned
	to := in.Agent
	if in.Action == "reopen" {
		ev.action = workReopened
		if in.Reason == "" {
			return invalidRoute("say why the work is opened again")
		}
		if to == "" {
			if to = st.alias(w.OwnerID); to == "" && w.OwnerID != 0 {
				return routeError{409, "its agent no longer exists. Choose another one"}
			}
		}
		if to == "" {
			v, err := s.store.changeWork(pid, w.ID, ev, func(v *workRow) error { v.active(); v.Status, v.Result = spec.WorkOpen, ""; return nil })
			if err == nil {
				s.notifyWork(v)
			}
			return err
		}
	} else if to == "" {
		return invalidRoute("choose the agent that does the work from now on")
	}
	x := w.asMessage().Interaction
	x.ID, x.Revision, x.From, x.SenderID, x.UserID, x.Status, x.Parent, x.CreatedAt = rand.Text(), st.Revision, spec.User, 0, actor.user, "", w.ID, systemNow()
	x.Action, x.Problem, x.Trigger = "receive", "", ""
	if actor.agent != nil {
		x.Action, x.From, x.SenderID, x.UserID = "delegate", st.alias(actor.agent.ID), actor.agent.ID, 0
		if x.From == "" || !st.Doc.CanInitiate(x.From, "delegate", to) && to != w.Owner {
			return deniedRoute()
		}
	}
	key := "work-" + x.ID
	if members := st.Doc.Groups[to].Agents; st.Rows[to] == nil && len(members) > 0 {
		x.Group = to
		members = slices.DeleteFunc(slices.Clone(members), func(k string) bool { return k == x.From || k == w.Owner && in.Action == "assign" })
		s.groupMu.Lock()
		defer s.groupMu.Unlock()
		if to, err = s.chooseMember(ctx, pid, st, w.run, key, w.Conversation, members); err != nil {
			return err
		}
	}
	target := st.Rows[to]
	if target == nil {
		return routeError{404, "unknown agent"}
	}
	if in.Action == "assign" && target.ID == w.OwnerID {
		return routeError{409, to + " already does this work"}
	}
	shown, err := s.workItem(ctx, pid, actor, w.ID)
	if err != nil {
		return err
	}
	x.Message = strings.TrimSpace(w.Instructions + "\n\n" + handOverText(shown, in, to))
	var files []attachment
	for _, f := range append(slices.Clone(w.Files), w.ResultFiles...) {
		if !slices.ContainsFunc(files, func(a attachment) bool { return a.Ref == f.Ref }) {
			files = append(files, attachment{File: f, id: strings.TrimPrefix(f.Ref, sdk.FileReferencePrefix)})
		}
	}
	x.To, x.RecipientID, x.Files = to, target.ID, fileHandles(files)
	if actor.agent != nil && actor.sim == nil {
		if err = s.limitMessages(ctx, pid, actor, st, spec.Input{Action: "delegate", To: to, Parent: w.ID, Message: x.Message}, w.TraceID, []string{to}); err != nil {
			return err
		}
	}
	row := interactionRow{Interaction: x, senderThread: actor.thread, recipientThread: w.workerThread, key: key, digest: systemDigest([]string{key}), files: files}
	if w.run == "" && w.Conversation == "" && w.InstallID == 0 {
		row.recipientThread = workThread(key)
	} else if target.ID != w.OwnerID {
		row.recipientThread = "main"
		if w.Conversation != "" {
			row.recipientThread = talkThread(w.Conversation)
		}
	}
	var over stoppedWork
	var assigned workRow
	if ev.action == workAssigned {
		ev.note = strings.TrimSpace(to + " " + ev.note)
	}
	row.then = func(tx *sql.Tx) error {
		var err error
		assigned, err = changeWork(tx, pid, w.ID, ev, func(v *workRow) error {
			// Do not queue a stale brief if an edit won the race with assignment.
			if v.OwnerID != w.OwnerID || v.message != w.message || v.Title != w.Title || v.Instructions != w.Instructions {
				return conflictRoute()
			}
			if in.Action == "assign" && w.OwnerID != 0 {
				if over, err = stopParts(tx, *v, false, row.ID, "Another agent does the work now."); err != nil {
					return err
				}
			}
			v.active()
			v.Status, v.Result, v.Data, v.ResultFiles, v.reminders = spec.WorkOpen, "", nil, nil, 0
			v.Owner, v.OwnerID, v.workerThread, v.message = to, target.ID, row.recipientThread, row.ID
			return nil
		})
		return err
	}
	if _, err = s.reserveInteraction(ctx, pid, &row, row.key); err != nil {
		return err
	}
	s.notifyWork(assigned)
	row.prepare(st)
	if err = s.deliverInteraction(ctx, pid, &row, target); err != nil {
		return err
	}
	if in.Action == "assign" {
		s.tellWorker(ctx, st, over, w, "assigned", "The work "+w.ID+" (\""+w.Title+"\") now belongs to "+to+". Stop it and send no result.")
		s.tellStopped(ctx, st, over, "Another agent does the work now.")
	}
	return nil
}

func handOverText(w spec.WorkItem, in spec.WorkUpdate, to string) string {
	var b strings.Builder
	if in.Action == "reopen" {
		b.WriteString("This work was finished before and is open again. Reason: " + in.Reason)
		if w.Result != "" {
			b.WriteString("\nWhat was said when it ended: " + truncateText(w.Result, 4000))
		}
		if to == w.Owner {
			return b.String()
		}
	} else if in.Reason != "" {
		b.WriteString("Note: " + in.Reason)
	}
	if w.Owner != "" && to != w.Owner && (w.Status != spec.WorkOpen || len(w.Progress) > 0) {
		b.WriteString("\n" + w.Owner + " worked on it before you. Check what is already done before you repeat anything.")
		for _, p := range w.Progress[max(0, len(w.Progress)-5):] {
			b.WriteString("\n- " + p.Message)
		}
	}
	return b.String()
}

// stoppedWork is what ends together with a work item.
type stoppedWork struct {
	project   string
	works     []workRow
	questions []interactionRow // Approvals too.
	dropped   map[string]bool  // Messages that never arrived.
}

// stopParts ends the parts of an item, and the questions and approvals about
// it. With all it means every part, else only what its worker started.
func stopParts(tx *sql.Tx, root workRow, all bool, except, reason string) (stoppedWork, error) {
	out := stoppedWork{project: root.project, dropped: map[string]bool{}}
	rows, err := tx.Query(`WITH RECURSIVE tree(id) AS (SELECT id FROM system_work_items WHERE parent_id=? AND (? OR requester_id=?)
 UNION SELECT c.id FROM system_work_items c JOIN tree ON c.parent_id=tree.id) SELECT id FROM tree JOIN system_work_items USING(id) WHERE project_id=? AND `+workOpenStatus+` ORDER BY seq`, root.ID, all, root.OwnerID, root.project)
	if err != nil {
		return out, err
	}
	ids, err := textRows(rows)
	if err != nil {
		return out, err
	}
	for _, id := range ids {
		w, err := changeWork(tx, root.project, id, workEvent{action: workCancelled, who: systemSender, note: reason}, func(v *workRow) error { v.close(spec.WorkCancelled, reason); return nil })
		if err != nil {
			return out, err
		}
		out.works = append(out.works, w)
	}
	const about = `project_id=? AND (work_id IN (SELECT value FROM json_each(?)) OR work_id=? AND (? OR sender_id=?))`
	scope := []any{root.project, systemJSON(append([]string{}, ids...)), root.ID, all, root.OwnerID}
	if rows, err = tx.Query(`UPDATE system_interactions SET status='cancelled',problem='',state=json_set(state,'$.reason',?),updated_at=? WHERE id<>? AND action<>'reply' AND execution_id='' AND recipient_id>0 AND status='delivering'
 AND (`+about+` OR id=?) RETURNING id`, append(append([]any{reason, systemNow(), except}, scope...), root.message)...); err != nil {
		return out, err
	}
	dropped, err := textRows(rows)
	if err != nil {
		return out, err
	}
	for _, id := range dropped {
		out.dropped[id] = true
	}
	if rows, err = tx.Query(`UPDATE system_interactions SET status='cancelled',problem='',state=json_set(state,'$.reason',?),updated_at=? WHERE action='request' AND `+openQuestion+` AND `+about+` RETURNING id`, append([]any{reason, systemNow()}, scope...)...); err != nil {
		return out, err
	}
	questions, err := textRows(rows)
	if err != nil {
		return out, err
	}
	about2 := strings.ReplaceAll(about, "sender_id", "agent_id")
	// Preserve the decision in history, but retire unused one-shot grants.
	if _, err = tx.Exec(`UPDATE system_approvals SET scope='retired-'||id WHERE status='approved' AND used_at='' AND `+about2, scope...); err != nil {
		return out, err
	}
	if rows, err = tx.Query(`UPDATE system_approvals SET status='cancelled',note=?,decided_at=? WHERE status='waiting' AND `+about2+` RETURNING id`, append([]any{reason, systemNow()}, scope...)...); err != nil {
		return out, err
	}
	approvals, err := textRows(rows)
	if err != nil {
		return out, err
	}
	for _, id := range append(questions, approvals...) {
		x, err := scanInteraction(tx.QueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE id=?", id))
		if err != nil {
			return out, err
		}
		out.questions = append(out.questions, x)
	}
	return out, nil
}

func textRows(rows *sql.Rows) (out []string, err error) {
	defer rows.Close()
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// endWork is how those who asked for work finish or cancel it.
func (s *Server) endWork(ctx context.Context, pid string, actor interactionActor, w workRow, ev workEvent, status string) error {
	st, err := actor.routing(s, pid)
	if err != nil {
		return err
	}
	parts, stop := ev.note, "The work "+w.ID+" was cancelled. Reason: "+ev.note+" Stop it now and do not send a result. Undo nothing without a new request."
	ev.action = workCancelled
	if status == spec.WorkDone {
		ev.action = workFinished
		parts, stop = "The work that this belongs to is done.", "The work "+w.ID+" (\""+w.Title+"\") was marked as done: "+truncateText(ev.note, 1000)+"\nStop it now and do not send a result."
	}
	tx, err := s.store.dbBeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w, err = changeWork(tx, pid, w.ID, ev, func(v *workRow) error { v.close(status, ev.note); return nil })
	if err != nil {
		return err
	}
	over, err := stopParts(tx, w, true, "", parts)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.notifyWork(w)
	s.tellWorker(ctx, st, over, w, "cancel", stop)
	s.tellStopped(ctx, st, over, parts)
	// An agent that counts on the result has to know that somebody else ended it.
	if w.RequesterID > 0 && (actor.agent == nil || actor.agent.ID != w.RequesterID) {
		what := "cancelled"
		if status == spec.WorkDone {
			what = "marked as done"
		}
		s.follow(ctx, st, w, "ended", w.RequesterID, w.requestThread, "The work "+w.ID+" (\""+w.Title+"\") that you gave to "+w.Owner+" was "+what+" by "+personName(ev.who)+": "+truncateText(ev.note, 4000)+"\nNo other result will come. Go on without waiting for it.")
	}
	return nil
}

func (s *Server) follow(ctx context.Context, st *systemState, w workRow, variant string, to int64, thread, text string) {
	// Work can open again and end once more, so each time has a message of its own.
	if err := s.sendFollowUp(ctx, st, openHandoff{w.project, w.asMessage()}, spec.ActionNotice, variant+"-"+systemDigest(w.UpdatedAt)[:12], to, thread, text); err != nil {
		log.Printf("[AGENT-EVENTS] tell agent %d about work %s: %v", to, w.ID, err)
	}
}

// tellWorker tells the agent that did the work to stop, unless the work never
// reached it.
func (s *Server) tellWorker(ctx context.Context, st *systemState, over stoppedWork, w workRow, variant, text string) {
	if w.OwnerID != 0 && (w.message == "" || !over.dropped[w.message]) {
		s.follow(ctx, st, w, variant, w.OwnerID, w.workerThread, text)
	}
}

func (s *Server) tellStopped(ctx context.Context, st *systemState, over stoppedWork, reason string) {
	for _, w := range over.works {
		s.notifyWork(w)
		s.tellWorker(ctx, st, over, w, "cancel", "The work "+w.ID+" was cancelled. Reason: "+reason+" Stop it now and do not send a result. Undo nothing without a new request.")
	}
	for _, x := range over.questions {
		s.questionClosed(ctx, st, over.project, x, reason)
	}
}

// followWork wakes work whose waiting time ended and reports missed deadlines.
// Neither ever cancels anything.
func (s *Server) followWork(ctx context.Context, scope handoffScope) error {
	actor := interactionActor{sim: scope.sim}
	now := actor.now()
	project := ""
	if scope.sim != nil {
		project = scope.sim.pid
	}
	at := now.Format(time.RFC3339)
	due, err := s.store.workRows(`WHERE `+workOpenStatus+` AND (?='' OR project_id=?) AND run_id=? AND (until_at<>'' AND until_at<=? OR due<>'' AND due<=? AND due_told<>due) ORDER BY seq LIMIT 500`, project, project, actor.runID(), at, at)
	if err != nil {
		return err
	}
	states := projectStates{s: s, scope: scope}
	for _, w := range due {
		st, err := states.of(w.project)
		if err == nil {
			err = s.followWorkItem(ctx, scope, st, w, at)
		}
		if err != nil {
			if scope.sim != nil {
				return err
			}
			log.Printf("[AGENT-EVENTS] follow work %s: %v", w.ID, err)
		}
	}
	return nil
}

func (s *Store) workRows(where string, args ...any) ([]workRow, error) {
	rows, err := s.dbQuery("SELECT "+workColumns+" FROM system_work_items "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workRow
	for rows.Next() {
		w, err := scanWork(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Server) followWorkItem(ctx context.Context, scope handoffScope, st *systemState, w workRow, now string) error {
	x := openHandoff{w.project, w.asMessage()}
	if until := w.Until; until != "" && until <= now && scope.canWork(s, st.Rows[st.alias(w.OwnerID)]) {
		if err := s.sendFollowUp(ctx, st, x, spec.ActionRemind, "wake-"+until, w.OwnerID, w.workerThread,
			"The time you set for \""+w.Title+"\" has come. It waited for: "+w.Waiting+" Go on now and answer via "+systemReplyTool+" with parent_id="+w.ID+". If you must wait longer, say so with system_work_update."); err != nil {
			return err
		}
		if err := s.store.noteWork(&w, workEvent{action: workResumed, who: systemSender, note: "The time has come."}, func(v *workRow) {
			if v.Until == until {
				v.active()
			}
		}); err != nil {
			return err
		}
	}
	due := w.Due
	if due == "" || due > now || w.dueTold == due {
		return nil
	}
	// An agent that asked for the work decides. Work for a person or an app has
	// no agent to tell, so its worker gets the message.
	action, to, thread := spec.ActionNotice, w.RequesterID, w.requestThread
	text := w.Owner + " has not finished \"" + w.Title + "\" (" + w.ID + "), which was due " + due + ". The work goes on. Decide whether to wait, move the deadline or cancel it."
	if w.RequesterID == 0 || st.alias(w.RequesterID) == "" {
		action, to, thread = spec.ActionRemind, w.OwnerID, w.workerThread
		text = "\"" + w.Title + "\" was due " + due + ". Finish it now, or answer with what is done and what is missing, via " + systemReplyTool + " with parent_id=" + w.ID + "."
	}
	if to != 0 {
		if !scope.canWork(s, st.Rows[st.alias(to)]) {
			return nil // Told once it runs again.
		}
		if err := s.sendFollowUp(ctx, st, x, action, "due-"+due, to, thread, text); err != nil {
			return err
		}
	}
	return s.store.noteWork(&w, workEvent{}, func(v *workRow) { v.dueTold = due })
}
