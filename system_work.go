package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Work items are records of their own. Messages hand work over, ask about it
// and bring its result, but the status of a message never says how the work
// stands. Every change of an item goes through changeWork, which also writes
// its history.

const (
	maxTitle    = 200
	maxReason   = 1000
	workPerPage = 100

	workOpenStatus = `status IN ('open','working','waiting')`
)

const workSchema = `
CREATE TABLE IF NOT EXISTS system_work_items(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE,
 run_id TEXT NOT NULL DEFAULT '',
 parent_id TEXT NOT NULL DEFAULT '',
 trace_id TEXT NOT NULL,
 message_id TEXT NOT NULL DEFAULT '',
 title TEXT NOT NULL,
 instructions TEXT NOT NULL DEFAULT '',
 worker TEXT NOT NULL DEFAULT '',
 worker_id INTEGER NOT NULL DEFAULT 0,
 worker_thread TEXT NOT NULL DEFAULT 'main',
 requester TEXT NOT NULL,
 requester_id INTEGER NOT NULL DEFAULT 0,
 requester_thread TEXT NOT NULL DEFAULT 'main',
 user_id INTEGER NOT NULL DEFAULT 0,
 install_id INTEGER NOT NULL DEFAULT 0,
 conversation TEXT NOT NULL DEFAULT '',
 trigger_name TEXT NOT NULL DEFAULT '',
 urgent INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL,
 waiting TEXT NOT NULL DEFAULT '',
 until_at TEXT NOT NULL DEFAULT '',
 due TEXT NOT NULL DEFAULT '',
 due_told TEXT NOT NULL DEFAULT '',
 problem TEXT NOT NULL DEFAULT '',
 told INTEGER NOT NULL DEFAULT 0,
 reminded INTEGER NOT NULL DEFAULT 0,
 reminders INTEGER NOT NULL DEFAULT 0,
 result TEXT NOT NULL DEFAULT '',
 data TEXT NOT NULL DEFAULT '',
 files TEXT NOT NULL DEFAULT '',
 result_files TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS system_work_project ON system_work_items(project_id,seq);
CREATE INDEX IF NOT EXISTS system_work_trace ON system_work_items(project_id,trace_id);
CREATE INDEX IF NOT EXISTS system_work_parts ON system_work_items(parent_id) WHERE parent_id<>'';
CREATE INDEX IF NOT EXISTS system_work_open ON system_work_items(worker_id,worker_thread) WHERE ` + workOpenStatus + `;
CREATE INDEX IF NOT EXISTS system_work_untold ON system_work_items(told) WHERE told=0 AND problem<>'';
CREATE TABLE IF NOT EXISTS system_work_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 work_id TEXT NOT NULL REFERENCES system_work_items(id) ON DELETE CASCADE,
 at TEXT NOT NULL,
 action TEXT NOT NULL,
 who TEXT NOT NULL,
 user_id INTEGER NOT NULL DEFAULT 0,
 note TEXT NOT NULL DEFAULT '',
 done INTEGER NOT NULL DEFAULT 0,
 total INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS system_work_origins(
 work_id TEXT PRIMARY KEY REFERENCES system_work_items(id) ON DELETE CASCADE,
 operation TEXT NOT NULL UNIQUE,
 digest TEXT NOT NULL,
 source_id TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS system_work_source ON system_work_origins(source_id) WHERE source_id<>'';
CREATE TABLE IF NOT EXISTS system_work_files(
 work_id TEXT NOT NULL REFERENCES system_work_items(id) ON DELETE CASCADE,
 file_id TEXT NOT NULL REFERENCES system_files(id) ON DELETE CASCADE,
 PRIMARY KEY(work_id,file_id)
);
CREATE INDEX IF NOT EXISTS system_files_work ON system_work_files(file_id);
DROP TRIGGER IF EXISTS system_file_unused;
CREATE TRIGGER IF NOT EXISTS system_message_file_unused AFTER DELETE ON system_interaction_files
WHEN NOT EXISTS(SELECT 1 FROM system_interaction_files WHERE file_id=OLD.file_id) AND NOT EXISTS(SELECT 1 FROM system_work_files WHERE file_id=OLD.file_id) BEGIN
 DELETE FROM system_files WHERE id=OLD.file_id; END;
CREATE TRIGGER IF NOT EXISTS system_work_file_unused AFTER DELETE ON system_work_files
WHEN NOT EXISTS(SELECT 1 FROM system_work_files WHERE file_id=OLD.file_id)
 AND NOT EXISTS(SELECT 1 FROM system_interaction_files WHERE file_id=OLD.file_id) BEGIN
 DELETE FROM system_files WHERE id=OLD.file_id; END;
CREATE INDEX IF NOT EXISTS system_work_history ON system_work_events(work_id,seq);
`

// The entries of the history of a work item.
const (
	workCreated   = "created"
	workEdited    = "edited"
	workAssigned  = "assigned"
	workStarted   = "started"
	workWaits     = "waiting"
	workResumed   = "resumed"
	workProgress  = "progress"
	workDue       = "due"
	workReminded  = "reminded"
	workProblem   = "problem"
	workFinished  = "done"
	workFailed    = "failed"
	workCancelled = "cancelled"
	workReopened  = "reopened"
)

type workRow struct {
	spec.WorkItem
	origin                      *workOrigin
	attachments                 []attachment
	seq                         int64
	project, run                string
	workerThread, requestThread string
	user                        int64
	urgent                      bool
	// message is the last message that handed the work over. Work that was agreed
	// on in a conversation has none.
	message string
	// told says that whoever asked knows about the problem, and dueTold is the
	// deadline that was already reported as missed.
	told    bool
	dueTold string
	// reminded is set until the worker does something with the item.
	reminded  bool
	reminders int
}

// workEvent is one entry of the history.
type workEvent struct {
	action, who, note string
	user              int64
	done, total       int
	at                time.Time
}

const workColumns = `seq,project_id,id,run_id,parent_id,trace_id,message_id,title,instructions,worker,worker_id,worker_thread,requester,requester_id,requester_thread,
 user_id,install_id,conversation,trigger_name,urgent,status,waiting,until_at,due,due_told,problem,told,reminded,reminders,result,data,files,result_files,created_at,updated_at`

func scanWork(row interface{ Scan(...any) error }) (workRow, error) {
	var w workRow
	var data, files, results string
	if err := row.Scan(&w.seq, &w.project, &w.ID, &w.run, &w.Parent, &w.TraceID, &w.message, &w.Title, &w.Instructions, &w.Owner, &w.OwnerID, &w.workerThread, &w.Requester, &w.RequesterID, &w.requestThread,
		&w.user, &w.InstallID, &w.Conversation, &w.Trigger, &w.urgent, &w.Status, &w.Waiting, &w.Until, &w.Due, &w.dueTold, &w.Problem, &w.told, &w.reminded, &w.reminders, &w.Result, &data, &files, &results, &w.CreatedAt, &w.UpdatedAt); err != nil {
		return w, err
	}
	for raw, to := range map[*string]any{&data: &w.Data, &files: &w.Files, &results: &w.ResultFiles} {
		if *raw != "" {
			if err := json.Unmarshal([]byte(*raw), to); err != nil {
				return w, err
			}
		}
	}
	return w, nil
}

// optionalJSON keeps empty values out of the table.
func optionalJSON(v any, empty bool) string {
	if empty {
		return ""
	}
	return systemJSON(v)
}

func (w *workRow) values() []any {
	return []any{w.message, w.Owner, w.OwnerID, w.workerThread, w.Status, w.Waiting, w.Until, w.Due, w.dueTold, w.Problem, w.told, w.reminded, w.reminders,
		w.Result, optionalJSON(w.Data, w.Data == nil), optionalJSON(w.ResultFiles, len(w.ResultFiles) == 0), w.UpdatedAt}
}

func (s *Store) work(pid, id string) (workRow, error) {
	return scanWork(s.dbQueryRow("SELECT "+workColumns+" FROM system_work_items WHERE project_id=? AND id=?", pid, id))
}

func addWork(tx *sql.Tx, w *workRow, ev workEvent) error {
	if w.CreatedAt == "" {
		w.CreatedAt = systemNow()
	}
	if w.UpdatedAt == "" {
		w.UpdatedAt = w.CreatedAt
	}
	if w.workerThread == "" {
		w.workerThread = "main"
	}
	if w.requestThread == "" {
		w.requestThread = "main"
	}
	args := append([]any{w.project, w.ID, w.run, w.Parent, w.TraceID, w.Title, w.Instructions, w.Requester, w.RequesterID, w.requestThread, w.user, w.InstallID, w.Conversation, w.Trigger, w.urgent,
		optionalJSON(w.Files, len(w.Files) == 0), w.CreatedAt}, w.values()...)
	if _, err := tx.Exec(`INSERT INTO system_work_items(project_id,id,run_id,parent_id,trace_id,title,instructions,requester,requester_id,requester_thread,user_id,install_id,conversation,trigger_name,urgent,files,created_at,
 message_id,worker,worker_id,worker_thread,status,waiting,until_at,due,due_told,problem,told,reminded,reminders,result,data,result_files,updated_at) VALUES(?`+strings.Repeat(",?", len(args)-1)+`)`, args...); err != nil {
		return err
	}
	if o := w.origin; o != nil {
		if _, err := tx.Exec("INSERT INTO system_work_origins(work_id,operation,digest,source_id) VALUES(?,?,?,?)", w.ID, o.operation, o.digest, o.source); err != nil {
			return err
		}
	}
	for _, f := range w.attachments {
		if err := saveAttachment(tx, w.project, f); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO system_work_files(work_id,file_id) VALUES(?,?)", w.ID, f.id); err != nil {
			return err
		}
	}
	return addWorkEvent(tx, w.ID, ev)
}

func addWorkEvent(tx *sql.Tx, id string, ev workEvent) error {
	if ev.at.IsZero() {
		ev.at = time.Now()
	}
	_, err := tx.Exec("INSERT INTO system_work_events(work_id,at,action,who,user_id,note,done,total) VALUES(?,?,?,?,?,?,?,?)", id, ev.at.UTC().Format(time.RFC3339Nano), ev.action, ev.who, ev.user, ev.note, ev.done, ev.total)
	return err
}

var errWorkFinished = routeError{409, "this work is already finished"}

// changeWork is the only way to change an item. Finished work can only be
// opened again.
func changeWork(tx *sql.Tx, pid, id string, ev workEvent, change func(*workRow) error) (workRow, error) {
	w, err := scanWork(tx.QueryRow("SELECT "+workColumns+" FROM system_work_items WHERE project_id=? AND id=?", pid, id))
	if errors.Is(err, sql.ErrNoRows) {
		return w, routeError{404, "unknown work item"}
	}
	if err != nil {
		return w, err
	}
	// Whether somebody was told is no change of the work itself.
	quiet := ev.action == "" || ev.action == workReminded || ev.action == workProblem || ev.action == workDue
	if spec.WorkFinal(w.Status) != (ev.action == workReopened) && ev.action != "" {
		if ev.action == workReopened {
			return w, routeError{409, "this work is still open"}
		}
		return w, errWorkFinished
	}
	if err = change(&w); err != nil {
		return w, err
	}
	if !quiet {
		w.UpdatedAt = systemNow()
	}
	if _, err = tx.Exec(`UPDATE system_work_items SET message_id=?,worker=?,worker_id=?,worker_thread=?,status=?,waiting=?,until_at=?,due=?,due_told=?,problem=?,told=?,reminded=?,reminders=?,result=?,data=?,result_files=?,updated_at=?,title=?,instructions=? WHERE id=?`,
		append(w.values(), w.Title, w.Instructions, w.ID)...); err != nil {
		return w, err
	}
	if ev.action == "" {
		return w, nil
	}
	return w, addWorkEvent(tx, w.ID, ev)
}

func (s *Store) changeWork(pid, id string, ev workEvent, change func(*workRow) error) (workRow, error) {
	tx, err := s.dbBegin()
	if err != nil {
		return workRow{}, err
	}
	defer tx.Rollback()
	w, err := changeWork(tx, pid, id, ev, change)
	if err != nil {
		return w, err
	}
	return w, tx.Commit()
}

// noteWork records something that Server did about open work. The worker can
// finish it at the same moment, and then there is nothing left to note.
func (s *Store) noteWork(w *workRow, ev workEvent, change func(*workRow)) error {
	_, err := s.changeWork(w.project, w.ID, ev, func(v *workRow) error { change(v); return nil })
	if errors.Is(err, errWorkFinished) {
		return nil
	}
	return err
}

// active notes that the worker did something, so earlier warnings are over.
func (w *workRow) active() {
	w.Status, w.Waiting, w.Until = spec.WorkWorking, "", ""
	w.Problem, w.told, w.reminded = "", false, false
}

// close ends the work with a result, or with the reason why there is none.
func (w *workRow) close(status, result string) {
	w.Status, w.Result, w.Waiting, w.Until, w.Problem = status, result, "", "", ""
}

// asMessage shows the work as the message that would hand it over. Follow-ups
// treat questions and work alike.
func (w workRow) asMessage() interactionRow {
	x := interactionRow{Interaction: spec.Interaction{SimulationID: w.run, ID: w.ID, WorkID: w.ID, TraceID: w.TraceID, Parent: w.Parent, Action: "receive", From: w.Requester, To: w.Owner, SenderID: w.RequesterID,
		RecipientID: w.OwnerID, InstallID: w.InstallID, UserID: w.user, Title: w.Title, Due: w.Due, Message: w.Instructions, Files: w.Files, Trigger: w.Trigger, Conversation: w.Conversation, Urgent: w.urgent,
		Status: "delivered", Problem: w.Problem, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}, senderThread: w.requestThread, recipientThread: w.workerThread, work: &w}
	if w.RequesterID > 0 {
		x.Action = "delegate"
	}
	return x
}

type workFilter struct {
	recent                                bool
	search                                string
	owner                                 int64
	status                                string
	timed                                 bool
	run                                   string
	agent, install                        int64
	open, attention, problems, showActors bool
	id, before                            string
	conversation                          string
	now                                   time.Time
}

// waitsFor names whom the worker of an item still waits for: for an answer
// about it, for a part of it, or for a decision.
const waitsFor = `(SELECT group_concat(name,', ') FROM (
 SELECT json_extract(q.envelope,'$.to') AS name FROM system_interactions q WHERE q.work_id=system_work_items.id AND q.sender_id=system_work_items.worker_id AND q.action='request' AND q.status IN ('pending','delivering','unknown')
 UNION SELECT c.worker FROM system_work_items c WHERE c.parent_id=system_work_items.id AND c.requester_id=system_work_items.worker_id AND c.requester_id>0 AND c.status IN ('open','working','waiting') AND c.problem=''
 UNION SELECT a.approver FROM system_approvals a WHERE a.work_id=system_work_items.id AND a.agent_id=system_work_items.worker_id AND a.status='waiting'))`

// Compute the visible status before pagination, including automatic waits.
const workBlocker = `CASE WHEN ` + workOpenStatus + ` THEN CASE
 WHEN EXISTS(SELECT 1 FROM system_approvals a WHERE a.work_id=system_work_items.id AND a.agent_id=system_work_items.worker_id AND a.status='waiting') THEN 'approval'
 WHEN EXISTS(SELECT 1 FROM system_interactions q WHERE q.work_id=system_work_items.id AND q.sender_id=system_work_items.worker_id AND q.action='request' AND q.status IN ('pending','delivering','unknown')) THEN 'question'
 END END`

func (s *Store) listWork(ctx context.Context, pid string, f workFilter) (spec.WorkList, error) {
	out := spec.WorkList{Items: []spec.WorkItem{}}
	query := `SELECT ` + workColumns + `,coalesce(CASE WHEN ` + workOpenStatus + ` THEN ` + waitsFor + ` END,'') AS waiting_for, coalesce(` + workBlocker + `,''),

 coalesce(CASE WHEN ` + workOpenStatus + ` THEN (SELECT m.problem FROM system_interactions m WHERE m.id=system_work_items.message_id AND m.status IN ('delivering','unknown')) END,''),
 (SELECT json_group_array(json_object('message',note,'done',done,'total',total,'created_at',at)) FROM (SELECT note,done,total,at FROM (SELECT seq,note,done,total,at FROM system_work_events WHERE work_id=system_work_items.id AND action='` + workProgress + `' ORDER BY seq DESC LIMIT ` + strconv.Itoa(spec.MaxProgress) + `) ORDER BY seq))
 ,coalesce((SELECT o.source_id FROM system_work_origins o WHERE o.work_id=system_work_items.id),'')
 FROM system_work_items WHERE project_id=? AND run_id=?`
	args := []any{pid, f.run}
	where := func(condition string, more ...any) {
		query += " AND " + condition
		args = append(args, more...)
	}
	if f.agent > 0 {
		where("(requester_id=? OR worker_id=?)", f.agent, f.agent)
	}
	if f.owner > 0 {
		where("worker_id=?", f.owner)
	}
	if f.timed {
		where("status='waiting' AND until_at<>''")
	}
	switch f.status {
	case "", "all":
	case "active":
		where(workOpenStatus)
	case "history":
		where("status IN ('done','cancelled','failed')")
	case "waiting":
		where("(status='waiting' OR waiting_for<>'')")
	case "working", "open":
		where("status=? AND waiting_for=''", f.status)
	case "scheduled", "done", "cancelled", "failed":
		where("status=?", f.status)
	default:
		return out, invalidRoute("unknown work status")
	}
	if f.install > 0 {
		where("install_id=?", f.install)
	}
	if f.id != "" {
		where("id=?", f.id)
	}
	if f.problems {
		where("status NOT IN ('done','cancelled')")
	}
	if f.attention || f.problems {
		where("(status IN ('done','failed') OR problem<>'' OR EXISTS (SELECT 1 FROM system_interactions m WHERE m.id=system_work_items.message_id AND m.status IN ('delivering','unknown') AND m.problem<>'') OR (status IN ('open','working','waiting') AND due<>'' AND due<=?))", f.now.UTC().Format(time.RFC3339))
	}
	if f.open {
		where(workOpenStatus)
	}
	if f.conversation != "" {
		where("conversation=?", f.conversation)
	}
	if f.search != "" {
		where("(instr(lower(title),lower(?))>0 OR instr(lower(instructions),lower(?))>0)", f.search, f.search)
	}
	order := "seq DESC"
	if f.recent {
		order = "updated_at DESC,seq DESC"
	}
	if f.before != "" {
		cursor, stamp, _ := strings.Cut(f.before, "|")
		n, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || n <= 0 {
			return out, invalidRoute("invalid cursor")
		}
		if f.recent {
			if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
				return out, invalidRoute("invalid cursor")
			}
			where("(updated_at,seq)<(?,?)", stamp, n)
		} else {
			if cursor != f.before {
				return out, invalidRoute("invalid cursor")
			}
			where("seq<?", n)
		}
	}
	rows, err := s.dbQueryContext(ctx, query+" ORDER BY "+order+" LIMIT "+strconv.Itoa(workPerPage+1), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		if len(out.Items) == workPerPage {
			out.Next = strconv.FormatInt(last, 10)
			if f.recent {
				out.Next += "|" + out.Items[len(out.Items)-1].UpdatedAt
			}
			break
		}
		var waits, blocked, undelivered, progress, source string
		w, err := scanWork(extraColumns{rows, []any{&waits, &blocked, &undelivered, &progress, &source}})
		w.SourceID = source
		w.BlockedBy = blocked
		if err != nil {
			return out, err
		}
		if err = json.Unmarshal([]byte(progress), &w.Progress); err != nil {
			return out, err
		}
		if w.Problem == "" {
			w.Problem = undelivered
		}
		last = w.seq
		out.Items = append(out.Items, w.shown(waits, f.now))
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	if f.id != "" && len(out.Items) == 1 {
		out.Items[0].Events, err = s.workEvents(ctx, f.id)
		if !f.showActors {
			for i := range out.Items[0].Events {
				out.Items[0].Events[i].UserID = 0
			}
		}
	}
	return out, err
}

func (s *Store) workEvents(ctx context.Context, id string) ([]spec.WorkEvent, error) {
	rows, err := s.dbQueryContext(ctx, "SELECT action,who,note,at,user_id FROM (SELECT seq,action,who,note,at,user_id FROM system_work_events WHERE work_id=? ORDER BY seq DESC LIMIT 200) ORDER BY seq", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spec.WorkEvent
	for rows.Next() {
		var v spec.WorkEvent
		if err = rows.Scan(&v.Action, &v.By, &v.Note, &v.At, &v.UserID); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// extraColumns reads columns that follow the ordinary columns of a row.
type extraColumns struct {
	row  interface{ Scan(...any) error }
	more []any
}

func (r extraColumns) Scan(dest ...any) error { return r.row.Scan(append(dest, r.more...)...) }

// shown is the item as people and agents see it.
func (w workRow) shown(waits string, now time.Time) spec.WorkItem {
	v := w.WorkItem
	if v.Status != spec.WorkWaiting && waits != "" {
		names := strings.Split(waits, ", ")
		slices.Sort(names)
		v.Status, v.Waiting = spec.WorkWaiting, "An answer from "+strings.Join(personNames(slices.Compact(names)), ", ")
	}
	v.Overdue = !spec.WorkFinal(v.Status) && v.Due != "" && v.Due <= now.UTC().Format(time.RFC3339)
	return v
}

func personNames(addresses []string) []string {
	var out []string
	for _, k := range addresses {
		out = append(out, strings.TrimPrefix(personName(k), "@"))
	}
	return out
}

func (x interactionRow) workTitle() string {
	if x.Title != "" {
		return x.Title
	}
	return titleOf(x.Message)
}

func titleOf(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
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
	list, err := s.store.listWork(ctx, pid, workFilter{showActors: actor.user > 0 && actor.agent == nil, run: actor.runID(), id: id, now: actor.now()})
	if err != nil {
		return spec.WorkItem{}, err
	}
	if len(list.Items) == 0 {
		return spec.WorkItem{}, routeError{404, "unknown work item"}
	}
	return list.Items[0], nil
}

// notifyWork tells open pages that an item changed, without its contents.
func (s *Server) notifyWork(w workRow) {
	if w.run != "" || s.appBus == nil {
		return
	}
	v := spec.WorkItem{ID: w.ID, TraceID: w.TraceID, Parent: w.Parent, Owner: w.Owner, OwnerID: w.OwnerID, Requester: w.Requester, RequesterID: w.RequesterID, InstallID: w.InstallID, Status: w.Status, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}
	s.appBus.Publish("apteva-server", w.project, 0, spec.WorkTopic, json.RawMessage(systemJSON(v)))
}

func (s *Server) handleSystemWork(w http.ResponseWriter, r *http.Request, pid string, uid int64) {
	actor := interactionActor{user: uid}
	if r.Method == http.MethodPost {
		var in struct {
			spec.WorkUpdate
			ExpectedUpdatedAt string `json:"expected_updated_at"`
		}
		if !decodeSystemUpload(w, r, &in) {
			return
		}
		var v spec.WorkItem
		var err error
		if in.Action == "edit" {
			v, err = s.editWork(r.Context(), pid, uid, in.WorkUpdate, in.ExpectedUpdatedAt)
		} else {
			v, err = s.updateWork(r.Context(), pid, actor, in.WorkUpdate)
		}
		if err != nil {
			writeRouteError(w, err)
			return
		}
		writeJSON(w, v)
		return
	}
	q := r.URL.Query()
	f := workFilter{showActors: true, attention: q.Get("attention") == "1", open: q.Get("open") == "1", before: q.Get("before"), id: q.Get("id"), now: actor.now()}
	if q.Has("span") {
		s.handleWorkCall(w, r, pid, f.id, q.Get("span"))
		return
	}
	f.search = strings.TrimSpace(q.Get("search"))
	f.recent = q.Get("order") == "recent"
	f.status = q.Get("status")
	f.timed = q.Get("timed") == "1"
	if owner := q.Get("owner"); owner != "" {
		n, e := strconv.ParseInt(owner, 10, 64)
		if e != nil || n < 1 {
			writeRouteError(w, invalidRoute("invalid owner"))
			return
		}
		f.owner = n
	}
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
