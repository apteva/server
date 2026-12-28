package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// A work item is a ledger row that someone counts on. rowState holds what may
// still change after delivery. The envelope of a row never changes.
type rowState struct {
	Work    bool   `json:"work,omitempty"`
	Due     string `json:"due,omitempty"`
	Waiting string `json:"waiting,omitempty"`
	Until   string `json:"until,omitempty"`
	// Told is the deadline that was already reported as missed.
	Told string `json:"told,omitempty"`
	// Reason says why the row was cancelled.
	Reason string `json:"reason,omitempty"`
	// Card is the chat message that shows a request to the owner.
	Card int64 `json:"card,omitempty"`
	// Silent rows are records. The chat, or the Server itself, tells the agent.
	Silent bool `json:"silent,omitempty"`
	// Actions are the card action IDs behind the choices of a silent request.
	Actions []string `json:"actions,omitempty"`
	// Used marks an approval that already let one tool call through.
	Used bool `json:"used,omitempty"`
	// Progress holds the latest updates on open work, oldest first.
	Progress []spec.Progress `json:"progress,omitempty"`
}

const (
	isWork      = `json_extract(state,'$.work')=1`
	maxTitle    = 200
	maxReason   = 1000
	workPerPage = 100
)

const workSchema = `
CREATE INDEX IF NOT EXISTS system_work ON system_interactions(project_id,seq) WHERE ` + isWork + `;
CREATE INDEX IF NOT EXISTS system_owner_requests ON system_interactions(project_id,sender_id,seq) WHERE recipient_id=0 AND action='request';
`

// migrateWork adds the state column once. Existing delegations become work
// items. Several server processes can open the database at the same time.
func (s *Store) migrateWork() error {
	tx, err := s.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var found bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('system_interactions') WHERE name='state')`).Scan(&found); err != nil {
		return err
	}
	if !found {
		if _, err = tx.Exec(`ALTER TABLE system_interactions ADD COLUMN state TEXT NOT NULL DEFAULT '{}';
UPDATE system_interactions SET state='{"work":true}' WHERE action='delegate';`); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(workSchema); err != nil {
		return err
	}
	return tx.Commit()
}

// changeState edits the state of a row that can still get an answer. Touch
// restarts the idle time that reminders use.
func (s *Store) changeState(pid, id string, touch bool, change func(*rowState)) error {
	tx, err := s.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	x, err := scanInteraction(tx.QueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND id=? AND "+answerable, pid, id))
	if errors.Is(err, sql.ErrNoRows) {
		return routeError{409, "this work is already finished"}
	}
	if err != nil {
		return err
	}
	change(&x.state)
	at := x.UpdatedAt
	if touch {
		at = systemNow()
	}
	if _, err = tx.Exec("UPDATE system_interactions SET state=?,updated_at=? WHERE id=?", systemJSON(x.state), at, id); err != nil {
		return err
	}
	return tx.Commit()
}

type workFilter struct {
	run            string
	agent, install int64
	open           bool
	id, before     string
	conversation   string
	now            time.Time
}

func (s *Store) listWork(ctx context.Context, pid string, f workFilter) (spec.WorkList, error) {
	out := spec.WorkList{Items: []spec.WorkItem{}}
	query := `SELECT ` + interactionColumns + `,
 coalesce((SELECT json_extract(r.envelope,'$.message') FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='reply'),''),
 coalesce((SELECT group_concat(json_extract(c.envelope,'$.to'),', ') FROM system_interactions c
  WHERE c.project_id=system_interactions.project_id AND c.trace_id=system_interactions.trace_id AND c.parent_id=system_interactions.id
  AND c.sender_id=system_interactions.recipient_id AND c.action IN ('request','delegate') AND c.status IN ('pending','delivering','unknown')),'')
,
 coalesce((SELECT json_extract(r.envelope,'$.files') FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='reply'),''),
 coalesce((SELECT json_extract(r.envelope,'$.data') FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='reply'),'')
 FROM system_interactions WHERE project_id=? AND ` + isWork + ` AND coalesce(json_extract(envelope,'$.simulation_id'),'')=?`
	args := []any{pid, f.run}
	if f.agent > 0 {
		query += " AND (sender_id=? OR recipient_id=?)"
		args = append(args, f.agent, f.agent)
	}
	if f.install > 0 {
		query += " AND json_extract(envelope,'$.install_id')=?"
		args = append(args, f.install)
	}
	if f.id != "" {
		query += " AND id=?"
		args = append(args, f.id)
	}
	if f.open {
		query += " AND " + answerable
	}
	if f.conversation != "" {
		query += " AND json_extract(envelope,'$.conversation')=?"
		args = append(args, f.conversation)
	}
	if f.before != "" {
		n, err := strconv.ParseInt(f.before, 10, 64)
		if err != nil || n <= 0 {
			return out, invalidRoute("invalid cursor")
		}
		query += " AND seq<?"
		args = append(args, n)
	}
	rows, err := s.dbQueryContext(ctx, query+" ORDER BY seq DESC LIMIT "+strconv.Itoa(workPerPage+1), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		if len(out.Items) == workPerPage {
			out.Next = strconv.FormatInt(last, 10)
			break
		}
		var result, waits, files, data string
		x, err := scanInteraction(extraColumns{rows, []any{&result, &waits, &files, &data}})
		if err != nil {
			return out, err
		}
		last = x.seq
		item := x.workItem(result, waits, f.now)
		if files != "" && item.Status != spec.WorkCancelled {
			if err = json.Unmarshal([]byte(files), &item.ResultFiles); err != nil {
				return out, err
			}
		}
		if data != "" && item.Status != spec.WorkCancelled {
			if err = json.Unmarshal([]byte(data), &item.Data); err != nil {
				return out, err
			}
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}

// extraColumns reads columns that follow the interaction columns.
type extraColumns struct {
	row  interface{ Scan(...any) error }
	more []any
}

func (r extraColumns) Scan(dest ...any) error { return r.row.Scan(append(dest, r.more...)...) }

func (x interactionRow) workItem(result, waits string, now time.Time) spec.WorkItem {
	v := spec.WorkItem{ID: x.ID, TraceID: x.TraceID, Parent: x.Parent, Title: x.workTitle(), Instructions: x.Message, Owner: x.To, OwnerID: x.RecipientID,
		Requester: x.From, RequesterID: x.SenderID, InstallID: x.InstallID, Problem: x.Problem, Result: result, Files: x.Files, Due: x.state.Due, Progress: x.state.Progress,
		CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
	switch {
	case x.Status == "completed":
		v.Status = spec.WorkDone
	case x.Status == spec.StatusCancelled:
		v.Status, v.Result = spec.WorkCancelled, x.state.Reason
	case x.Status == "failed" && x.Problem == "":
		v.Status = spec.WorkFailed
	case x.Status == "failed" && x.ExecutionID == "" && x.RecipientID > 0:
		v.Status, v.Result = spec.WorkFailed, x.Problem // It never reached its agent.
	case x.state.Waiting != "":
		v.Status, v.Waiting, v.Until = spec.WorkWaiting, x.state.Waiting, x.state.Until
	case waits != "":
		v.Status, v.Waiting = spec.WorkWaiting, "An answer from "+strings.ReplaceAll(strings.ReplaceAll(waits, spec.Owner, "the owner"), "@", "")
	case x.Lifecycle != "" || x.From == spec.Owner || len(x.state.Progress) > 0:
		v.Status = spec.WorkWorking
	default:
		v.Status = spec.WorkOpen
	}
	v.Overdue = !spec.WorkFinal(v.Status) && v.Due != "" && v.Due <= now.UTC().Format(time.RFC3339)
	return v
}

func (x interactionRow) workTitle() string {
	if x.Title != "" {
		return x.Title
	}
	line, _, _ := strings.Cut(strings.TrimSpace(x.Message), "\n")
	return truncateText(line, 120)
}

func (a interactionActor) runID() string {
	if a.sim == nil {
		return ""
	}
	return a.sim.id
}
func (a interactionActor) now() time.Time {
	if a.sim == nil {
		return time.Now().UTC()
	}
	return a.sim.env.clock.Now().UTC()
}

func (s *Server) workItem(ctx context.Context, pid string, actor interactionActor, id string) (spec.WorkItem, error) {
	list, err := s.store.listWork(ctx, pid, workFilter{run: actor.runID(), id: id, now: actor.now()})
	if err != nil {
		return spec.WorkItem{}, err
	}
	if len(list.Items) == 0 {
		return spec.WorkItem{}, routeError{404, "unknown work item"}
	}
	return list.Items[0], nil
}

// updateWork is the only way to change a work item besides its reply. An agent
// changes its own part, a person or app what they asked for.
func (s *Server) updateWork(ctx context.Context, pid string, actor interactionActor, in spec.WorkUpdate) (spec.WorkItem, error) {
	var none spec.WorkItem
	in.Reason, in.Title = strings.TrimSpace(in.Reason), strings.TrimSpace(in.Title)
	if len(in.Reason) > maxReason || len(in.Title) > maxTitle {
		return none, invalidRoute("the title or reason is too long")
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
	if in.Action == "accept" {
		return s.acceptWork(ctx, pid, actor, in)
	}
	x, err := s.store.interaction(pid, in.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!x.state.Work || x.SimulationID != actor.runID()) {
		return none, routeError{404, "unknown work item"}
	}
	if err != nil {
		return none, err
	}
	owner := actor.agent != nil && x.RecipientID == actor.agent.ID
	requester := actor.agent != nil && x.SenderID == actor.agent.ID || actor.agent == nil && (actor.user > 0 || actor.install > 0 && x.InstallID == actor.install)
	switch in.Action {
	case "wait", "resume":
		if !owner {
			return none, routeError{403, "only the agent that does the work can wait or resume"}
		}
		if in.Action == "wait" && in.Reason == "" {
			return none, invalidRoute("say what the work waits for")
		}
		if in.Action == "resume" {
			in.Reason, in.Until = "", ""
		}
		err = s.store.changeState(pid, x.ID, true, func(st *rowState) { st.Waiting, st.Until = in.Reason, in.Until })
	case "progress":
		if !owner && (actor.install == 0 || !requester) {
			return none, routeError{403, "only the agent that does the work, or the app that created it, can report progress"}
		}
		if in.Reason == "" && in.Total == 0 || in.Total < 0 || in.Done < 0 || in.Done > in.Total {
			return none, invalidRoute("say what is done, or count the steps with done and total")
		}
		update := spec.Progress{Message: in.Reason, Done: in.Done, Total: in.Total, CreatedAt: actor.now().Format(time.RFC3339)}
		err = s.store.changeState(pid, x.ID, true, func(st *rowState) {
			st.Progress = append(st.Progress, update)
			st.Progress = st.Progress[max(0, len(st.Progress)-spec.MaxProgress):]
		})
	case "due":
		if !requester {
			return none, routeError{403, "only the requester can move the deadline"}
		}
		err = s.store.changeState(pid, x.ID, false, func(st *rowState) { st.Due, st.Told = in.Due, "" })
	case "cancel":
		if !requester {
			return none, routeError{403, "only the requester can cancel. If you cannot do the work, reply with outcome failed"}
		}
		if in.Reason == "" {
			return none, invalidRoute("say why the work is cancelled")
		}
		err = s.cancelWork(ctx, pid, actor, x, in.Reason)
	default:
		err = invalidRoute("choose accept, wait, resume, progress, cancel or due")
	}
	if err != nil {
		return none, err
	}
	if in.Action != "cancel" {
		if x, err = s.store.interaction(pid, x.ID); err != nil {
			return none, err
		}
		s.notifyInteraction(pid, x.Interaction, false)
	}
	return s.workItem(ctx, pid, actor, x.ID)
}

// acceptWork records work that an agent agreed to in a conversation, where no
// interaction exists. It gives nobody new authority.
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
	if actor.thread == "" {
		actor.thread = "main"
	}
	// A repeated call returns the open item instead of a copy.
	var prior string
	err = s.store.dbQueryRow(`SELECT id FROM system_interactions WHERE project_id=? AND `+isWork+` AND recipient_id=? AND sender_id=0
 AND json_extract(envelope,'$.from')=? AND json_extract(envelope,'$.title')=? AND coalesce(json_extract(envelope,'$.simulation_id'),'')=? AND `+answerable, pid, actor.agent.ID, spec.Owner, in.Title, actor.runID()).Scan(&prior)
	if err == nil {
		return s.workItem(ctx, pid, actor, prior)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return none, err
	}
	message := in.Reason
	if message == "" {
		message = in.Title
	}
	work, err := s.store.threadWork(pid, actor.runID(), actor.agent.ID, actor.thread)
	if err != nil {
		return none, err
	}
	id := rand.Text()
	x := interactionRow{Interaction: spec.Interaction{SimulationID: actor.runID(), ID: id, TraceID: systemDigest([]string{"work", id})[:32], Revision: st.Revision,
		Action: "receive", From: spec.Owner, To: me, RecipientID: actor.agent.ID, Title: in.Title, Due: in.Due, Message: message, Conversation: work.Conversation, CreatedAt: systemNow()},
		senderThread: "main", recipientThread: actor.thread, key: "accept-" + id, digest: systemDigest(in), state: rowState{Work: true, Due: in.Due}}
	if _, err = s.reserveInteraction(ctx, pid, &x, x.key); err != nil {
		return none, err
	}
	// The agent already knows the work, so nothing is delivered to it.
	if err = s.deliverInteraction(ctx, pid, &x, nil); err != nil {
		return none, err
	}
	return s.workItem(ctx, pid, actor, id)
}

// cancelWork stops an item and everything its owner handed on because of it.
func (s *Server) cancelWork(ctx context.Context, pid string, actor interactionActor, root interactionRow, reason string) error {
	tx, err := s.store.dbBeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`WITH RECURSIVE tree(id) AS (SELECT ? UNION
 SELECT c.id FROM system_interactions c JOIN tree ON c.parent_id=tree.id WHERE c.project_id=? AND c.trace_id=? AND c.action IN ('request','delegate'))
 SELECT `+interactionColumns+` FROM system_interactions WHERE project_id=? AND id IN (SELECT id FROM tree) AND `+answerable+` ORDER BY seq`, root.ID, pid, root.TraceID, pid)
	if err != nil {
		return err
	}
	var stopped []interactionRow
	for rows.Next() {
		x, err := scanInteraction(rows)
		if err != nil {
			rows.Close()
			return err
		}
		stopped = append(stopped, x)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	if len(stopped) == 0 || stopped[0].ID != root.ID {
		return routeError{409, "this work is already finished"}
	}
	for _, x := range stopped {
		if _, err = tx.Exec("UPDATE system_interactions SET status=?,problem='',state=json_set(state,'$.reason',?),updated_at=? WHERE id=?", spec.StatusCancelled, reason, systemNow(), x.ID); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	st, err := actor.routing(s, pid)
	if err != nil {
		return err
	}
	for _, x := range stopped {
		never := x.ExecutionID == "" && x.Problem == waitsForAgent
		x.Status, x.Problem = spec.StatusCancelled, ""
		s.notifyInteraction(pid, x.Interaction, false)
		if never {
			continue // It never got the work.
		}
		if x.RecipientID == 0 {
			s.settleCard(x, "", "", 0)
			s.settleQuestion(x)
			continue
		}
		if err := s.sendFollowUp(ctx, st, openHandoff{pid, x}, spec.ActionNotice, "cancel", x.RecipientID, x.recipientThread,
			"The work "+x.ID+" was cancelled. Reason: "+reason+" Stop it now and do not send a result. Undo nothing without a new request."); err != nil {
			log.Printf("[AGENT-EVENTS] cancel notice %s: %v", x.ID, err)
		}
	}
	return nil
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
	rows, err := s.store.dbQuery(`SELECT project_id,`+interactionColumns+` FROM system_interactions WHERE `+isWork+` AND `+answerable+`
 AND (?='' OR project_id=?) AND coalesce(json_extract(envelope,'$.simulation_id'),'')=?
 AND (json_extract(state,'$.until')<=? OR json_extract(state,'$.due')<=? AND coalesce(json_extract(state,'$.told'),'')<>json_extract(state,'$.due'))
 ORDER BY seq LIMIT 500`, project, project, actor.runID(), at, at)
	if err != nil {
		return err
	}
	defer rows.Close()
	var due []openHandoff
	for rows.Next() {
		var x openHandoff
		if x.interactionRow, err = scanInteraction(projectRow{rows, &x.project}); err != nil {
			return err
		}
		due = append(due, x)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	states := map[string]*systemState{}
	for _, x := range due {
		st := states[x.project]
		if scope.sim != nil {
			st = scope.sim.st
		} else if st == nil {
			if st, err = s.store.routingState(x.project); err != nil {
				log.Printf("[AGENT-EVENTS] follow work of project %s: %v", x.project, err)
				continue
			}
			states[x.project] = st
		}
		if err := s.followWorkItem(ctx, scope, st, x, at); err != nil {
			if scope.sim != nil {
				return err
			}
			log.Printf("[AGENT-EVENTS] follow work %s: %v", x.ID, err)
		}
	}
	return nil
}

func (s *Server) followWorkItem(ctx context.Context, scope handoffScope, st *systemState, x openHandoff, now string) error {
	owner := st.Rows[st.alias(x.RecipientID)]
	if until := x.state.Until; until != "" && until <= now && scope.canWork(s, owner) {
		if err := s.sendFollowUp(ctx, st, x, spec.ActionRemind, "wake-"+until, x.RecipientID, x.recipientThread,
			"The time you set for \""+x.workTitle()+"\" has come. It waited for: "+x.state.Waiting+" Go on now and answer via "+systemReplyTool+" with parent_id="+x.ID+". If you must wait longer, say so with system_work_update."); err != nil {
			return err
		}
		if err := s.store.changeState(x.project, x.ID, true, func(v *rowState) {
			if v.Until == until {
				v.Waiting, v.Until = "", ""
			}
		}); err != nil {
			return err
		}
	}
	due := x.state.Due
	if due == "" || due > now || x.state.Told == due {
		return nil
	}
	// An agent that asked for the work decides. Work for a person or an app has
	// no agent to tell, so its owner gets the message.
	action, to, thread := spec.ActionNotice, x.SenderID, x.senderThread
	text := x.To + " has not finished \"" + x.workTitle() + "\" (" + x.ID + "), which was due " + due + ". The work goes on. Decide whether to wait, move the deadline or cancel it."
	if x.SenderID == 0 || st.alias(x.SenderID) == "" {
		action, to, thread = spec.ActionRemind, x.RecipientID, x.recipientThread
		text = "\"" + x.workTitle() + "\" was due " + due + ". Finish it now, or answer with what is done and what is missing, via " + systemReplyTool + " with parent_id=" + x.ID + "."
	}
	if !scope.canWork(s, st.Rows[st.alias(to)]) {
		return nil // Told once it runs again.
	}
	if err := s.sendFollowUp(ctx, st, x, action, "due-"+due, to, thread, text); err != nil {
		return err
	}
	return s.store.changeState(x.project, x.ID, false, func(v *rowState) { v.Told = due })
}

func (s *Server) handleSystemWork(w http.ResponseWriter, r *http.Request, pid string, uid int64) {
	actor := interactionActor{user: uid}
	if r.Method == http.MethodPost {
		var in spec.WorkUpdate
		if !decodeInteraction(w, r, &in) {
			return
		}
		v, err := s.updateWork(r.Context(), pid, actor, in)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		writeJSON(w, v)
		return
	}
	q := r.URL.Query()
	f := workFilter{open: q.Get("open") == "1", before: q.Get("before"), id: q.Get("id"), now: actor.now()}
	if key := q.Get("agent"); key != "" {
		st, err := s.store.deliveryState(pid)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		if st.Rows[key] == nil {
			writeRouteError(w, routeError{404, "unknown agent"})
			return
		}
		f.agent = st.Rows[key].ID
	}
	v, err := s.store.listWork(r.Context(), pid, f)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, v)
}

func decodeState(raw string) (v rowState, err error) {
	err = json.Unmarshal([]byte(raw), &v)
	return
}
