package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Small container images have no time zone files.

	spec "github.com/apteva/app-sdk/agentsystem"
)

// A time trigger sends a message at set times. It has no event source, so it
// has its own table. next_at is the claim: a time stays due until its message
// is recorded, and all the times missed while nobody could work count as one.
const timeTriggerSchema = `
CREATE TABLE IF NOT EXISTS agent_schedules(
 id TEXT PRIMARY KEY,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id INTEGER REFERENCES agents(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL,
 name TEXT NOT NULL,
 data TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1,
 next_at INTEGER NOT NULL,
 last_at INTEGER NOT NULL DEFAULT 0,
 skipped_at INTEGER NOT NULL DEFAULT 0,
 group_name TEXT NOT NULL DEFAULT '',
 UNIQUE(project_id,name));
CREATE INDEX IF NOT EXISTS agent_schedules_due ON agent_schedules(next_at) WHERE enabled=1;
`

// migrateSchedules lets a time trigger belong to a group instead of an agent.
func (s *Store) migrateSchedules() error {
	tx, err := s.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old bool
	if err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM pragma_table_info('agent_schedules') WHERE name='group_name')`).Scan(&old); err != nil || !old {
		return err
	}
	if _, err = tx.Exec(`ALTER TABLE agent_schedules RENAME TO agent_schedules_old; DROP INDEX IF EXISTS agent_schedules_due;` + timeTriggerSchema + `
INSERT INTO agent_schedules(id,project_id,agent_id,user_id,name,data,enabled,next_at,last_at,skipped_at)
 SELECT id,project_id,agent_id,user_id,name,data,enabled,next_at,last_at,skipped_at FROM agent_schedules_old;
DROP TABLE agent_schedules_old;`); err != nil {
		return err
	}
	return tx.Commit()
}

type agentSchedule struct {
	raw                   string
	group                 string
	id, project, name     string
	user, agent           int64
	next, last, skippedAt int64
	trigger               spec.Trigger
}

func readSchedules(query func(string, ...any) (*sql.Rows, error), where string, args ...any) ([]agentSchedule, error) {
	rows, err := query(`SELECT id,project_id,name,user_id,COALESCE(agent_id,0),group_name,data,enabled,next_at,last_at,skipped_at FROM agent_schedules WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agentSchedule
	for rows.Next() {
		var x agentSchedule
		var data string
		var enabled bool
		if err := rows.Scan(&x.id, &x.project, &x.name, &x.user, &x.agent, &x.group, &data, &enabled, &x.next, &x.last, &x.skippedAt); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(data), &x.trigger) != nil || x.trigger.Schedule == nil {
			return nil, fmt.Errorf("invalid stored schedule %s", x.name)
		}
		x.raw = data
		x.trigger.Paused = !enabled
		out = append(out, x)
	}
	return out, rows.Err()
}

func (st *systemState) readSchedules(tx *sql.Tx, pid string) error {
	list, err := readSchedules(tx.Query, "project_id=? ORDER BY name", pid)
	for _, x := range list {
		if x.trigger.Agent = x.target(st); x.trigger.Agent != "" {
			st.triggers[x.name] = triggerRow{ID: x.id, User: x.user, Trigger: x.trigger}
		}
	}
	return err
}

// target is the agent or group that gets the message.
func (x agentSchedule) target(st *systemState) string {
	if x.group == "" {
		return st.alias(x.agent)
	}
	if _, ok := st.Doc.Groups[x.group]; !ok {
		return ""
	}
	return x.group
}

func (s *Server) planSchedule(uid int64, st *systemState, p *systemPlan, k string, next spec.Trigger) (used bool) {
	change := triggerChange{Key: k, Next: &next, User: uid}
	if a := st.Rows[next.Agent]; a != nil {
		change.User = a.UserID
	}
	row, ok := st.triggers[k]
	if used = ok && row.Trigger.Schedule != nil; used {
		if systemJSON(row.Trigger) == systemJSON(next) {
			return true
		}
		change.Row = &row
	}
	sameTime := used && systemJSON(row.Trigger.Schedule) == systemJSON(next.Schedule)
	if used && ((row.Trigger.Schedule.Once != "") != (next.Schedule.Once != "") || next.Schedule.Once != "" && (row.Trigger.Title == "") != (next.Title == "")) {
		p.problem("triggers.%s: create a separate trigger to change the type of a one-time run", k)
	}
	if !sameTime && next.Schedule.Once != "" && next.Schedule.Next(time.Now()).IsZero() {
		p.problem("triggers.%s: choose a future start time", k)
	}
	if !sameTime && s.agentModeAllowedFor(change.User, "autonomous") != "autonomous" {
		p.problem("triggers.%s: this server does not allow scheduled messages", k)
		return used
	}
	p.Triggers = append(p.Triggers, change)
	return used
}

func applySchedule(tx *sql.Tx, pid string, c triggerChange, agent *Agent, group string, now time.Time) error {
	if c.Next == nil {
		_, err := tx.Exec("DELETE FROM agent_schedules WHERE id=?", c.Row.ID)
		return err
	}
	if agent == nil && group == "" {
		return errSystemConflict
	}
	var id any // Null for a group.
	if group == "" {
		id = agent.ID
	}
	t := *c.Next
	at := t.Schedule.Next(now)
	once := t.Schedule.Once != ""
	if once && at.IsZero() && (c.Row == nil || c.Row.Trigger.Schedule.Once != t.Schedule.Once || c.Row.Trigger.Paused && !t.Paused) {
		return invalidRoute("choose a future start time")
	}
	next := at.Unix()
	t.Agent, t.Paused = "", false // The columns hold both.
	if c.Row == nil {
		key := rand.Text()
		_, err := tx.Exec("INSERT INTO agent_schedules(id,project_id,agent_id,group_name,user_id,name,data,enabled,next_at) VALUES(?,?,?,?,?,?,?,?,?)",
			key, pid, id, group, c.User, c.Key, systemJSON(t), !c.Next.Paused, next)
		if err == nil && once {
			return planOnceWork(tx, pid, key, c, agent)
		}
		return err
	}
	// Another text or agent does not move the next time. A pause does: what came
	// due meanwhile is not sent later.
	keep := (once || !c.Row.Trigger.Paused) && systemJSON(c.Row.Trigger.Schedule) == systemJSON(c.Next.Schedule)
	res, err := tx.Exec("UPDATE agent_schedules SET agent_id=?,group_name=?,user_id=?,data=?,enabled=?,next_at=CASE WHEN ? THEN next_at ELSE ? END WHERE id=? AND (?=0 OR next_at>0)",
		id, group, c.User, systemJSON(t), !c.Next.Paused, keep, next, c.Row.ID, once)
	if err == nil && once {
		if n, e := res.RowsAffected(); e != nil || n != 1 {
			return errSystemConflict
		}
		return planOnceWork(tx, pid, c.Row.ID, c, agent)
	}
	return err
}

// A worker can read a due row just before an edit. Check it again while
// reserving delivery, including a manual run racing the automatic one.
func (a agentSchedule) checkRecurring(tx *sql.Tx) error {
	var current, open bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agent_schedules WHERE id=? AND project_id=? AND next_at=? AND enabled=1
 AND data=? AND COALESCE(agent_id,0)=? AND group_name=? AND user_id=?),
 EXISTS(SELECT 1 FROM system_work_items WHERE project_id=? AND trigger_name=? AND run_id='' AND `+workOpenStatus+`)`,
		a.id, a.project, a.next, a.raw, a.agent, a.group, a.user, a.project, a.name).Scan(&current, &open)
	if err != nil {
		return err
	}
	if !current {
		return errSystemConflict
	}
	if open {
		return errWorkOpen
	}
	return nil
}

// followSchedules sends what is due. An agent that is stopped or paused gets
// one message once it works again.
func (s *Server) followSchedules(ctx context.Context, scope handoffScope, now time.Time) error {
	due, err := readSchedules(s.store.dbQuery, "enabled=1 AND next_at>0 AND next_at<=? ORDER BY next_at LIMIT 500", now.Unix())
	if err != nil {
		return err
	}
	for _, x := range due {
		if err := s.followSchedule(ctx, scope, x, now); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("[SCHEDULE] project %s trigger %s: %v", x.project, x.name, err)
		}
	}
	return nil
}

func (s *Server) followSchedule(ctx context.Context, scope handoffScope, x agentSchedule, now time.Time) error {
	st, err := s.store.deliveryState(x.project)
	if err != nil {
		return err
	}
	x.trigger.Agent = x.target(st)
	column := "last_at"
	due := time.Unix(x.next, 0)
	if length, err := spec.Duration(x.trigger.Expires); err == nil && x.trigger.Expires != "" && now.Sub(due) >= length {
		// Nobody could take it while it was of use.
		if x.trigger.Schedule.Once != "" {
			return s.store.expireOnce(x, now)
		}
		_, err = s.store.dbExec("UPDATE agent_schedules SET next_at=?,skipped_at=? WHERE id=? AND next_at=?", x.trigger.Schedule.Next(now).Unix(), now.Unix(), x.id, x.next)
		return err
	}
	if !slices.ContainsFunc(st.Doc.Members(x.trigger.Agent), func(k string) bool { return scope.canWork(s, st.Rows[k]) }) {
		return nil
	}
	actor := interactionActor{schedule: &x, user: x.user, trigger: x.name, since: due, key: "schedule-" + x.id + "-" + strconv.FormatInt(x.next, 10)}
	if x.trigger.Schedule.Once != "" {
		actor.key = onceKey(x.id)
		_, err = s.sendScheduled(ctx, x.project, actor, x.trigger)
		return err
	}
	if _, err = s.sendScheduled(ctx, x.project, actor, x.trigger); errors.Is(err, errWorkOpen) {
		column = "skipped_at"
	} else if err != nil {
		return err
	}
	// A change of the trigger meanwhile has set its own next time.
	_, err = s.store.dbExec("UPDATE agent_schedules SET next_at=?,"+column+"=? WHERE id=? AND next_at=?", x.trigger.Schedule.Next(now).Unix(), now.Unix(), x.id, x.next)
	return err
}

var errWorkOpen = routeError{409, "the work of the time before is still open"}

// sendScheduled is the same live, on demand and in a simulation.
func (s *Server) sendScheduled(ctx context.Context, pid string, actor interactionActor, t spec.Trigger) (spec.Interaction, error) {
	var none spec.Interaction
	// A time is skipped while the message of an earlier one still waits, and
	// with a title also while the work is open.
	var open bool
	if err := s.store.dbQueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND json_extract(envelope,'$.trigger')=?
 AND execution_id='' AND status='delivering' AND problem<>''
 AND coalesce(json_extract(envelope,'$.simulation_id'),'')=? AND substr(source_key,1,?)<>?)
 OR EXISTS(SELECT 1 FROM system_work_items w WHERE project_id=? AND trigger_name=? AND run_id=? AND `+workOpenStatus+`
  AND NOT EXISTS(SELECT 1 FROM system_interactions m WHERE m.id=w.id AND substr(m.source_key,1,?)=?))`, pid, actor.trigger, actor.runID(), len(actor.key)+1, actor.key+"-",
		pid, actor.trigger, actor.runID(), len(actor.key)+1, actor.key+"-").Scan(&open); err != nil {
		return none, err
	}
	if open {
		return none, errWorkOpen
	}
	actor.source = spec.Scheduler
	rows, err := s.interact(ctx, pid, actor, spec.Input{Action: "receive", Agent: t.Agent, Title: t.Title, Message: t.Message, Due: t.Due, Urgent: t.Urgent, Expires: t.Expires, Key: "schedule"})
	if err != nil {
		return none, err
	}
	return rows[0], nil
}

func unixTime(at int64) string {
	if at == 0 {
		return ""
	}
	return time.Unix(at, 0).UTC().Format(time.RFC3339)
}

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request, pid string, uid int64) {
	st, err := s.store.deliveryState(pid)
	var list []agentSchedule
	if err == nil {
		list, err = readSchedules(s.store.dbQuery, "project_id=? ORDER BY name", pid)
	}
	if err != nil {
		writeRouteError(w, err)
		return
	}
	if r.Method != http.MethodPost {
		out := spec.Schedules{Schedules: []spec.ScheduleStatus{}}
		for _, x := range list {
			v := spec.ScheduleStatus{Trigger: x.name, Title: x.trigger.Title, Schedule: x.trigger.Schedule, Agent: x.target(st), Paused: x.trigger.Paused, LastAt: unixTime(x.last), SkippedAt: unixTime(x.skippedAt)}
			if x.trigger.Schedule.Once != "" && v.Title != "" {
				v.WorkID = x.id
				v.Due = x.trigger.Due
			}
			if !v.Paused {
				v.NextAt = unixTime(x.next)
			}
			out.Schedules = append(out.Schedules, v)
		}
		writeJSON(w, out)
		return
	}
	var in spec.RunTrigger
	if !decodeInteraction(w, r, &in) {
		return
	}
	i := slices.IndexFunc(list, func(x agentSchedule) bool { return x.name == in.Trigger })
	if i < 0 {
		writeRouteError(w, routeError{404, "unknown time trigger"})
		return
	}
	x := list[i]
	x.trigger.Agent = x.target(st)
	if x.trigger.Paused {
		writeRouteError(w, routeError{409, "this trigger is paused"})
		return
	}
	actor := interactionActor{schedule: &x, user: uid, trigger: x.name, key: "schedule-" + x.id + "-now-" + rand.Text()}
	if x.trigger.Schedule.Once != "" {
		if x.next <= 0 {
			writeRouteError(w, routeError{409, "this one-time trigger is no longer pending"})
			return
		}
		actor.key = onceKey(x.id)
	}
	v, err := s.sendScheduled(r.Context(), pid, actor, x.trigger)
	if err == nil && x.trigger.Schedule.Once == "" {
		_, err = s.store.dbExec("UPDATE agent_schedules SET last_at=? WHERE id=?", time.Now().Unix(), x.id)
	}
	if err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, v)
}

// timeTrigger is the trigger that a schedule input names, if it is one of the
// tested definition. Other schedule inputs stand for the jobs of an app.
func (r *simulationRun) timeTrigger(in spec.ScenarioInput) (spec.Trigger, bool) {
	t, ok := r.st.Doc.Triggers[in.Topic]
	return t, ok && in.Kind == "schedule" && t.Schedule != nil
}

// scheduleInput delivers a time trigger. The reason is set if it sent nothing.
func (r *simulationRun) scheduleInput(n int, in spec.ScenarioInput, t spec.Trigger) (spec.Interaction, string, error) {
	if t.Paused {
		return spec.Interaction{}, "the trigger is paused", nil
	}
	x, err := r.s.sendScheduled(r.ctx, r.pid, interactionActor{sim: r, user: r.uid, trigger: in.Topic, key: r.id + "-schedule-" + strconv.Itoa(n)}, t)
	if errors.Is(err, errWorkOpen) {
		return x, strings.TrimSpace(errWorkOpen.message), nil
	}
	return x, "", err
}
