package main

import (
	"database/sql"
	"encoding/json"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Work and approvals used to be messages with a flag. oldWork is what such a
// row kept in its state.
type oldWork struct {
	Work     bool            `json:"work"`
	Due      string          `json:"due"`
	Waiting  string          `json:"waiting"`
	Until    string          `json:"until"`
	Told     string          `json:"told"`
	Reason   string          `json:"reason"`
	Progress []spec.Progress `json:"progress"`
}

const messageIndexes = `
CREATE UNIQUE INDEX IF NOT EXISTS system_reply_once ON system_interactions(parent_id) WHERE action='reply' AND parent_id<>'';
CREATE INDEX IF NOT EXISTS system_owner_requests ON system_interactions(project_id,sender_id,seq) WHERE recipient_id=0 AND action='request';
CREATE INDEX IF NOT EXISTS system_work_messages ON system_interactions(work_id,seq) WHERE work_id<>'';
`

// migrateWork gives work and approvals tables of their own, once. Messages keep
// their IDs, and work keeps the ID of the message that created it. Several
// server processes can open the database at the same time.
func (s *Store) migrateWork() error {
	tx, err := s.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	column := func(name string) (found bool, err error) {
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('system_interactions') WHERE name=?)`, name).Scan(&found)
		return
	}
	run := func(queries ...string) error {
		for _, q := range queries {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	}
	for _, col := range []struct{ name, definition string }{
		{"used_span", "TEXT NOT NULL DEFAULT ''"},
		{"remembered_calls", "INTEGER NOT NULL DEFAULT 0"},
		{"last_remembered_at", "TEXT NOT NULL DEFAULT ''"},
	} {
		var exists bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('system_approvals') WHERE name=?)", col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if err = run("ALTER TABLE system_approvals ADD COLUMN " + col.name + " " + col.definition); err != nil {
				return err
			}
		}
	}
	state, err := column("state")
	if err != nil {
		return err
	}
	if !state {
		if err = run(`ALTER TABLE system_interactions ADD COLUMN state TEXT NOT NULL DEFAULT '{}'`, `UPDATE system_interactions SET state='{"work":true}' WHERE action='delegate'`); err != nil {
			return err
		}
	}
	own, err := column("work_id")
	if err != nil {
		return err
	}
	if !own {
		if err = run(`DROP INDEX IF EXISTS system_work`, `DROP INDEX IF EXISTS system_reply_once`, `ALTER TABLE system_interactions ADD COLUMN work_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if err = run(workSchema, messageIndexes); err != nil {
		return err
	}
	if !own {
		if err = moveWork(tx); err != nil {
			return err
		}
		if err = moveApprovals(tx); err != nil {
			return err
		}
		if err = run(`UPDATE system_interactions SET state=json_remove(state,'$.work','$.due','$.waiting','$.until','$.told','$.used','$.progress') WHERE state<>'{}'`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func moveWork(tx *sql.Tx) error {
	const isWork = `json_extract(state,'$.work')=1`
	if _, err := tx.Exec(`UPDATE system_interactions SET work_id=id WHERE ` + isWork); err != nil {
		return err
	}
	// Every message below a work item is about that item.
	for {
		res, err := tx.Exec(`UPDATE system_interactions SET work_id=(SELECT p.work_id FROM system_interactions p WHERE p.id=system_interactions.parent_id)
 WHERE work_id='' AND parent_id<>'' AND EXISTS(SELECT 1 FROM system_interactions p WHERE p.id=system_interactions.parent_id AND p.work_id<>'')`)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			break
		}
	}
	rows, err := tx.Query(`SELECT project_id,` + interactionColumns + `,state,
 coalesce((SELECT p.work_id FROM system_interactions p WHERE p.id=system_interactions.parent_id),''),
 coalesce((SELECT json_object('message',json_extract(r.envelope,'$.message'),'data',json_extract(r.envelope,'$.data'),'files',json_extract(r.envelope,'$.files'),'created_at',json_extract(r.envelope,'$.created_at'))
  FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='reply'),'{}'),
 EXISTS(SELECT 1 FROM system_interactions r WHERE r.parent_id=system_interactions.id AND r.action='remind')
 FROM system_interactions WHERE ` + isWork + ` ORDER BY seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type moved struct {
		workRow
		events []workEvent
	}
	var list []moved
	for rows.Next() {
		var project, raw, parent, result string
		var reminded bool
		x, err := scanInteraction(projectRow{extraColumns{rows, []any{&raw, &parent, &result, &reminded}}, &project})
		if err != nil {
			return err
		}
		var old oldWork
		var reply struct {
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
			Files   []spec.File    `json:"files"`
			At      string         `json:"created_at"`
		}
		if err = json.Unmarshal([]byte(raw), &old); err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(result), &reply); err != nil {
			return err
		}
		w := newWork(project, x)
		w.Parent, w.Due, w.dueTold, w.reminded = parent, old.Due, old.Told, reminded
		w.CreatedAt, w.UpdatedAt = x.CreatedAt, x.UpdatedAt
		if x.From == spec.Owner {
			w.message = "" // It was agreed on in a chat.
		}
		if reminded {
			w.reminders = 1
		}
		created, _ := time.Parse(time.RFC3339Nano, x.CreatedAt)
		ended, _ := time.Parse(time.RFC3339Nano, x.UpdatedAt)
		if at, err := time.Parse(time.RFC3339Nano, reply.At); err == nil {
			ended = at
		}
		events := []workEvent{{action: workCreated, who: x.From, user: x.UserID, at: created}}
		for _, p := range old.Progress {
			at, _ := time.Parse(time.RFC3339, p.CreatedAt)
			events = append(events, workEvent{action: workProgress, who: x.To, note: p.Message, done: p.Done, total: p.Total, at: at})
		}
		end := func(status, action, who, note string) {
			w.close(status, note)
			events = append(events, workEvent{action: action, who: who, note: truncateText(note, maxReason), at: ended})
		}
		switch {
		case x.Status == "completed":
			end(spec.WorkDone, workFinished, x.To, reply.Message)
		case x.Status == spec.StatusCancelled:
			end(spec.WorkCancelled, workCancelled, x.From, old.Reason)
		case x.Status == "failed" && x.Problem == "":
			end(spec.WorkFailed, workFailed, x.To, reply.Message)
		case x.Status == "failed" && x.ExecutionID == "" && x.RecipientID > 0:
			end(spec.WorkFailed, workFailed, systemSender, x.Problem)
			w.told = true
		case old.Waiting != "":
			w.Status, w.Waiting, w.Until = spec.WorkWaiting, old.Waiting, old.Until
		case x.Lifecycle != "" || x.From == spec.Owner || len(old.Progress) > 0:
			w.Status = spec.WorkWorking
		}
		if spec.WorkFinal(w.Status) {
			w.Data, w.ResultFiles = reply.Data, reply.Files
		} else if x.ExecutionID != "" || x.Status == spec.StatusUnanswered {
			w.Problem, w.told = x.Problem, true
		}
		list = append(list, moved{w, events})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, m := range list {
		if err = addWork(tx, &m.workRow, m.events[0]); err != nil {
			return err
		}
		for _, ev := range m.events[1:] {
			if err = addWorkEvent(tx, m.ID, ev); err != nil {
				return err
			}
		}
	}
	// What was agreed on in a chat never was a message.
	for _, q := range []string{
		`UPDATE system_interactions SET parent_id='',envelope=json_remove(envelope,'$.parent_id') WHERE parent_id IN (SELECT id FROM system_interactions WHERE ` + isWork + ` AND source_key LIKE 'accept-%')`,
		`DELETE FROM system_interactions WHERE ` + isWork + ` AND source_key LIKE 'accept-%'`,
		`UPDATE system_interactions SET status=CASE WHEN lifecycle='` + sdk.AgentEventSettled + `' THEN 'settled' ELSE 'delivered' END,problem=''
 WHERE ` + isWork + ` AND (status IN ('pending','completed') OR status='failed' AND problem='' OR status IN ('unanswered','cancelled') AND execution_id<>'')`,
	} {
		if _, err = tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func moveApprovals(tx *sql.Tx) error {
	const asked = `json_extract(envelope,'$.approval') IS NOT NULL AND action='request' AND recipient_id=0`
	of := func(field string) string {
		return `coalesce((SELECT ` + field + ` FROM system_interactions r WHERE r.parent_id=x.id AND r.action='reply'),'')`
	}
	decision := of(`json_extract(r.envelope,'$.decision')`)
	answered := of(`json_extract(r.envelope,'$.created_at')`)
	if _, err := tx.Exec(`INSERT INTO system_approvals(project_id,id,run_id,scope,agent_id,agent,approver,capability,tool,arguments,conversation,trace_id,work_id,status,note,decided_by,created_at,decided_at,used_at)
 SELECT project_id,id,coalesce(json_extract(envelope,'$.simulation_id'),''),substr(source_key,10,64),sender_id,json_extract(envelope,'$.from'),json_extract(envelope,'$.to'),
 json_extract(envelope,'$.approval.capability'),json_extract(envelope,'$.approval.tool'),coalesce(json_extract(envelope,'$.approval.arguments'),''),coalesce(json_extract(envelope,'$.conversation'),''),trace_id,work_id,
 CASE WHEN ` + decision + `='approve' THEN 'approved' WHEN ` + decision + `='reject' THEN 'rejected' WHEN status IN ('pending','unanswered','delivering') THEN 'waiting' ELSE 'cancelled' END,
 ` + of(`json_extract(r.envelope,'$.message')`) + `,CAST(` + of(`json_extract(r.envelope,'$.user_id')`) + ` AS INTEGER),json_extract(envelope,'$.created_at'),` + answered + `,
 CASE WHEN json_extract(state,'$.used')=1 THEN ` + answered + ` ELSE '' END
 FROM system_interactions x WHERE ` + asked + ` ORDER BY seq`); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE system_interactions SET status='delivered',problem='' WHERE ` + asked)
	return err
}
