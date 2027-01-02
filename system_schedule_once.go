package main

import (
	"database/sql"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// A one-time trigger reserves its eventual message ID at apply time. Until
// dispatch, it has no interaction, worker thread, open task or reminder.
func onceKey(id string) string { return "schedule-" + id + "-once" }

func planOnceWork(tx *sql.Tx, pid, id string, c triggerChange, agent *Agent) error {
	t := c.Next
	if t.Title == "" {
		return nil
	}
	due, err := spec.Date(t.Due)
	if err != nil {
		return err
	}
	var worker int64
	if agent != nil {
		worker = agent.ID
	}
	ev := workEvent{action: "scheduled", who: spec.Scheduler, note: t.Schedule.Once}
	if c.Row == nil {
		w := workRow{project: pid, user: c.User, urgent: t.Urgent, WorkItem: spec.WorkItem{
			ID: id, TraceID: systemDigest(onceKey(id))[:32], Requester: spec.Scheduler, Title: t.Title, Instructions: t.Message,
			Trigger: c.Key, Owner: t.Agent, OwnerID: worker, Status: spec.WorkScheduled, Due: due}}
		return addWork(tx, &w, ev)
	}
	result, err := tx.Exec(`UPDATE system_work_items SET worker=?,worker_id=?,user_id=?,title=?,instructions=?,urgent=?,due=?,updated_at=?
 WHERE project_id=? AND id=? AND status='scheduled'`, t.Agent, worker, c.User, t.Title, t.Message, t.Urgent, due, systemNow(), pid, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errSystemConflict
	}
	if t.Paused {
		ev.action = "paused"
		ev.note = ""
	}
	return addWorkEvent(tx, id, ev)
}

// Consume the slot in the transaction that reserves the interaction. A
// concurrently removed, paused, edited or already fired schedule cannot run.
func (a agentSchedule) consume(tx *sql.Tx, now time.Time, skipped bool) error {
	column := "last_at"
	if skipped {
		column = "skipped_at"
	}
	res, err := tx.Exec("UPDATE agent_schedules SET next_at=0,"+column+`=? WHERE project_id=? AND id=? AND next_at=? AND next_at>0 AND enabled=1
 AND data=? AND COALESCE(agent_id,0)=? AND group_name=? AND user_id=?`, now.Unix(), a.project, a.id, a.next, a.raw, a.agent, a.group, a.user)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errSystemConflict
	}
	return nil
}

func (a agentSchedule) activate(tx *sql.Tx, x interactionRow, now time.Time) error {
	if err := a.consume(tx, now, false); err != nil {
		return err
	}
	if x.WorkID == "" {
		return nil
	}
	_, err := changeWork(tx, a.project, a.id, workEvent{action: "dispatched", who: spec.Scheduler, at: now}, func(w *workRow) error {
		if w.Status != spec.WorkScheduled || w.TraceID != x.TraceID {
			return errSystemConflict
		}
		w.Status, w.message, w.workerThread = spec.WorkOpen, x.ID, x.recipientThread
		w.Owner, w.OwnerID = x.To, x.RecipientID
		return nil
	})
	return err
}

func (s *Store) expireOnce(a agentSchedule, now time.Time) error {
	tx, err := s.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = a.consume(tx, now, true); err != nil {
		return err
	}
	if a.trigger.Title != "" {
		_, err = changeWork(tx, a.project, a.id, workEvent{action: workCancelled, who: spec.Scheduler, at: now}, func(w *workRow) error {
			if w.Status != spec.WorkScheduled {
				return errSystemConflict
			}
			w.close(spec.WorkCancelled, "Scheduled start expired.")
			return nil
		})
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
