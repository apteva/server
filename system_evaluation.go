package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	spec "github.com/apteva/app-sdk/agentsystem"
	"log"
	"slices"
	"sync"
	"time"
)

// Keep only references to ordinary simulation reports and compact verdicts.
const evaluationSchema = `
CREATE TABLE IF NOT EXISTS system_evaluations(
 id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 status TEXT NOT NULL,report TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS system_eval_project ON system_evaluations(project_id);
CREATE UNIQUE INDEX IF NOT EXISTS system_eval_running ON system_evaluations(project_id) WHERE status='running';
UPDATE system_evaluations SET status='interrupted',report=json_set(report,'$.status','interrupted','$.active_run','','$.error','Server restarted') WHERE status='running';
` + scheduleSchema
const scheduleSchema = `CREATE TABLE IF NOT EXISTS system_evaluation_schedules(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE, evaluation_key TEXT NOT NULL DEFAULT 'default',
 owner INTEGER NOT NULL,next_at INTEGER NOT NULL,consent_revision INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(project_id,evaluation_key));
`

func evaluationInterval(schedule string) time.Duration {
	switch schedule {
	case "hourly":
		return time.Hour
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	}
	return 0
}

// Preserve the existing due time, owner and revision-bound consent exactly once.
func (st *Store) migrateEvaluationSchedules() error {
	tx, err := st.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err = tx.QueryRow("SELECT count(*) FROM pragma_table_info('system_evaluation_schedules') WHERE name='evaluation_key'").Scan(&n); err != nil || n != 0 {
		return err
	}
	_, err = tx.Exec(`ALTER TABLE system_evaluation_schedules RENAME TO old_evaluation_schedules;` + scheduleSchema + `
 INSERT INTO system_evaluation_schedules(project_id,owner,next_at,consent_revision)
 SELECT project_id,owner,next_at,consent_revision FROM old_evaluation_schedules;
 DROP TABLE old_evaluation_schedules;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func evaluationKey(k string) string {
	if k == "" {
		return "default"
	}
	return k
}
func resolveEvaluation(d spec.System, k string) (spec.Evaluation, error) {
	defs := d.EvaluationDefinitions()
	p, ok := defs[evaluationKey(k)]
	if (!ok && (len(defs) > 0 || k != "")) || p.Archived {
		return p, invalidRoute("choose an active evaluation")
	}
	return p.WithDefaults(), nil
}
func syncEvaluationSchedule(tx *sql.Tx, pid string, uid int64, prior, current spec.System, now time.Time) error {
	before, after := prior.EvaluationDefinitions(), current.EvaluationDefinitions()
	for k := range before {
		if _, ok := after[k]; !ok {
			if _, err := tx.Exec("DELETE FROM system_evaluation_schedules WHERE project_id=? AND evaluation_key=?", pid, k); err != nil {
				return err
			}
		}
	}
	for k, p := range after {
		if old, ok := before[k]; ok && systemJSON(old.WithDefaults()) == systemJSON(p.WithDefaults()) {
			continue
		}
		interval := evaluationInterval(p.Schedule)
		if interval == 0 || p.Archived {
			if _, err := tx.Exec("DELETE FROM system_evaluation_schedules WHERE project_id=? AND evaluation_key=?", pid, k); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(`INSERT INTO system_evaluation_schedules(project_id,evaluation_key,owner,next_at) VALUES(?,?,?,?)
 ON CONFLICT(project_id,evaluation_key) DO UPDATE SET owner=excluded.owner,next_at=excluded.next_at,consent_revision=0`, pid, k, uid, now.Add(interval).Unix()); err != nil {
			return err
		}
	}
	return nil
}
func (st *Store) evaluation(pid, id string) (v spec.EvaluationRun, e error) {
	var data string
	if e = st.dbQueryRow("SELECT report FROM system_evaluations WHERE project_id=? AND id=?", pid, id).Scan(&data); e == nil {
		e = json.Unmarshal([]byte(data), &v)
	}
	return
}
func (s *Server) health(pid string, uid int64, summary bool) (h spec.SystemHealth, e error) {
	st, e := s.store.routingState(pid)
	// Rendering navigation must never checkpoint a previously untouched project.
	if e == nil && st.Revision == 0 && !summary {
		st, e = s.store.systemCheckpoint(pid, uid, "Project health")
	}
	if e != nil {
		return h, e
	}
	h.Revision, h.TestsVersion = st.Revision, st.Tests
	h.Policy = st.Doc.EvaluationPolicy()
	h.CanDecide = s.effectiveRoleOnProject(uid, pid) == ProjectOwner
	h.History = []spec.EvaluationRun{}
	if !summary {
		h.Evaluations = st.Doc.EvaluationDefinitions()
		h.Schedules = map[string]spec.EvaluationSchedule{}
		rows, err := s.store.dbQuery("SELECT evaluation_key,next_at,consent_revision FROM system_evaluation_schedules WHERE project_id=?", pid)
		if err != nil {
			return h, err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			var next int64
			var consent int
			if err = rows.Scan(&k, &next, &consent); err != nil {
				return h, err
			}
			item := spec.EvaluationSchedule{NextRun: time.Unix(next, 0).UTC().Format(time.RFC3339), ApprovalRequired: h.Evaluations[k].WithDefaults().Mode != "scripted" && consent != h.Revision}
			h.Schedules[k] = item
			if k == "default" {
				h.NextRun = item.NextRun
				h.ApprovalRequired = item.ApprovalRequired
			}
		}
		if err = rows.Err(); err != nil {
			return h, err
		}
	}
	e = s.store.dbQueryRow(`SELECT COUNT(*) FROM system_proposals WHERE project_id=? AND json_extract(data,'$.status') NOT IN ('rejected','deployed') AND json_extract(data,'$.base')=?`, pid, h.Revision).Scan(&h.PendingProposals)
	if e != nil {
		return h, e
	}
	// A busy schedule must not hide another evaluation's last report.
	query := `WITH ranked AS (SELECT rowid, row_number() OVER (PARTITION BY coalesce(json_extract(report,'$.key'),'default') ORDER BY rowid DESC) AS position FROM system_evaluations WHERE project_id=?)
 SELECT json_remove(report,'$.results') FROM system_evaluations WHERE rowid IN (SELECT rowid FROM ranked WHERE position<=50) ORDER BY rowid DESC`
	if summary {
		query = `SELECT json_remove(report,'$.results') FROM system_evaluations WHERE project_id=? AND status IN ('passed','failed','not_judged') ORDER BY rowid DESC LIMIT 1`
	}
	rows, e := s.store.dbQuery(query, pid)
	if e != nil {
		return h, e
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var v spec.EvaluationRun
		if e = rows.Scan(&raw); e != nil {
			return h, e
		}
		if e = json.Unmarshal([]byte(raw), &v); e != nil {
			return h, e
		}
		v.Key = evaluationKey(v.Key)
		if !summary {
			h.History = append(h.History, v)
		}
		if h.Latest == nil && v.Revision == h.Revision && v.TestsVersion == h.TestsVersion && (finished(v.Status) || v.Status == spec.StatusNotJudged) {
			h.Latest = &v
			h.Policy = v.Policy
			if summary {
				break
			}
		}
	}
	return h, rows.Err()
}
func (s *Server) publishEvaluation(r *spec.EvaluationRun) {
	if s.appBus != nil {
		s.appBus.Publish("apteva-server", r.ProjectID, 0, spec.EvaluationTopic, json.RawMessage(systemJSON(evaluationReceipt(r))))
	}
}
func evaluationReceipt(r *spec.EvaluationRun) spec.EvaluationReceipt {
	return spec.EvaluationReceipt{Key: r.Key, ID: r.ID, Revision: r.Revision, Status: r.Status, Total: r.Total, Completed: r.Completed, Passed: r.Passed, Regressions: r.Regressions}
}
func (s *Server) saveEvaluation(r *spec.EvaluationRun) error {
	r.UpdatedAt = systemNow()
	res, e := s.store.dbExec("UPDATE system_evaluations SET report=?,status=? WHERE project_id=? AND id=? AND status='running'", systemJSON(r), r.Status, r.ProjectID, r.ID)
	if e != nil {
		return e
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errSystemConflict
	}
	s.publishEvaluation(r)
	return nil
}
func evaluationSuite(d spec.System, p spec.Evaluation) ([]string, error) {
	keys := p.Scenarios.Resolve(d)
	if len(keys) == 0 || p.Repetitions < 1 || p.Repetitions > 20 || len(keys)*p.Repetitions > 200 {
		return nil, invalidRoute("select 1 to 200 runs with at most 20 repetitions")
	}
	for _, key := range keys {
		c, ok := d.Scenarios[key]
		if !ok {
			return nil, invalidRoute("unknown evaluation scenario")
		}
		if err := d.ValidateScenario(c); err != nil {
			return nil, invalidRoute(err.Error())
		}
		if p.Mode == "scripted" && (len(c.Script) == 0 || c.Judge != "") {
			return nil, invalidRoute("routing checks need a script and deterministic expectations for " + key)
		}
		if p.Mode != "sandbox" && (len(c.Seeds) > 0 || c.Snapshot != "") || p.Mode == "sandbox" && sandboxMocks(d, c) != nil {
			return nil, invalidRoute("scenario fixtures incompatible with evaluation mode: " + key)
		}
	}
	return keys, nil
}
func (s *Server) startEvaluation(pid string, uid int64, in spec.EvaluationRequest, origin string, install, due int64) (r spec.EvaluationRun, e error) {
	if s.environments == nil {
		return r, routeError{503, "environment runtime unavailable"}
	}
	role := s.effectiveRoleOnProject(uid, pid)
	if role.Rank() < ProjectEditor.Rank() || due != 0 && role != ProjectOwner {
		return r, deniedRoute()
	}
	st, e := s.store.systemCheckpoint(pid, uid, "Before evaluation")
	if e != nil {
		return r, e
	}
	if st.Revision != in.Base {
		return r, errSystemConflict
	}
	p, e := resolveEvaluation(st.Doc, in.Key)
	if e != nil {
		return r, e
	}
	if p.Mode != "scripted" && (!in.AllowModels || install != 0) {
		return r, invalidRoute("model charges require explicit consent")
	}
	suite, e := evaluationSuite(st.Doc, p)
	if e != nil {
		return r, e
	}
	now := systemNow()
	r = spec.EvaluationRun{TestsVersion: st.Tests, Key: evaluationKey(in.Key), ID: rand.Text(), ProjectID: pid, Revision: in.Base, Policy: p, Origin: origin, InstallID: install, Author: uid, Status: "running", StartedAt: now, UpdatedAt: now, Total: len(suite) * p.Repetitions}
	// Only compare complete runs with identical scenario content and scoring rules.
	cases := make(map[string]spec.Scenario, len(suite))
	for _, k := range suite {
		cases[k] = st.Doc.Scenarios[k]
	}
	reviews := []any{}
	for _, k := range suite {
		reviews = append(reviews, evaluationReview(st.Doc, p, cases[k]))
	}
	r.SuiteDigest = systemDigest([]any{cases, p.Mode, p.Repetitions, p.Thresholds, p.Memory, p.PassRate, reviews})
	memory, e := s.freezeMemory(pid, p.Memory)
	if e != nil {
		return r, e
	}
	var raw string
	e = s.store.dbQueryRow(`SELECT json_remove(report,'$.results') FROM system_evaluations
 WHERE project_id=? AND status IN ('passed','failed') AND json_extract(report,'$.key')=?
 AND json_extract(report,'$.revision')<? AND json_extract(report,'$.suite_digest')=?
 AND json_extract(report,'$.total')=json_extract(report,'$.completed') ORDER BY rowid DESC LIMIT 1`, pid, r.Key, in.Base, r.SuiteDigest).Scan(&raw)
	if e == nil {
		if e = json.Unmarshal([]byte(raw), &r.Baseline); e != nil {
			return r, e
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return r, e
	}
	tx, e := s.store.dbBegin()
	if e != nil {
		return r, e
	}
	defer tx.Rollback()
	if due != 0 {
		interval := evaluationInterval(p.Schedule)
		if interval == 0 {
			return r, errSystemConflict
		}
		result, err := tx.Exec(`UPDATE system_evaluation_schedules SET next_at=? WHERE project_id=? AND evaluation_key=? AND owner=? AND next_at=? AND (? OR consent_revision=?)`, time.Now().Add(interval).Unix(), pid, r.Key, uid, due, p.Mode == "scripted", in.Base)
		if err != nil {
			return r, err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return r, errSystemConflict
		}
	}
	result, e := tx.Exec(`INSERT OR IGNORE INTO system_evaluations(id,project_id,status,report)
 SELECT ?,?,'running',? WHERE (SELECT max(revision) FROM system_revisions WHERE project_id=?)=?
 AND NOT EXISTS(SELECT 1 FROM system_simulations WHERE project_id=? AND status='running')
 AND NOT EXISTS(SELECT 1 FROM system_proposals WHERE project_id=? AND json_extract(data,'$.status')='testing')`, r.ID, pid, systemJSON(r), pid, r.Revision, pid, pid)
	if e != nil {
		return r, e
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return r, routeError{409, "project changed or testing already in progress"}
	}
	if e = tx.Commit(); e != nil {
		return r, e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	s.evaluationJobs.Store(r.ID, cancel)
	s.publishEvaluation(&r)
	go func(job spec.EvaluationRun) {
		defer cancel()
		defer s.evaluationJobs.Delete(job.ID)
		s.evaluateSuite(ctx, &job, st.Doc, suite, memory, in.AllowModels)
	}(r)
	return r, nil
}
func evaluationProblems(p spec.Evaluation, x spec.SimulationRun) []string {
	problems := trialProblems(x, *p.Thresholds.MinimumScore)
	if x.Status != "passed" && x.Status != "failed" {
		return problems
	}
	if cost := p.Thresholds.MaximumCostUSD; cost != nil && x.CostUSD > *cost {
		problems = append(problems, "Cost threshold exceeded")
	}
	if limit := p.Thresholds.MaximumDuration; limit != "" {
		d, _ := time.ParseDuration(limit)
		if trialResult(x).DurationMS > d.Milliseconds() {
			problems = append(problems, "Duration threshold exceeded")
		}
	}
	return problems
}
func (s *Server) evaluationResult(r *spec.EvaluationRun, x spec.SimulationRun) (spec.EvaluationResult, error) {
	v := spec.EvaluationResult{Scenario: x.Scenario, Repetition: x.Repetition, Run: trialResult(x), Fingerprint: x.Fingerprint, Problems: evaluationProblems(r.Policy, x)}
	v.Passed = len(v.Problems) == 0
	v.NotJudged = x.Status == spec.StatusNotJudged
	// Match by scenario content, mode and repetition, including across revisions.
	var id string
	e := s.store.dbQueryRow(`SELECT json_extract(t.value,'$.run.id') FROM system_evaluations e,json_each(e.report,'$.results') t
 WHERE e.project_id=? AND COALESCE(json_extract(e.report,'$.key'),'default')=?
 AND json_extract(e.report,'$.policy.thresholds')=json(?)
 AND e.status IN ('passed','failed') AND e.id<>? AND json_extract(t.value,'$.scenario')=?
 AND json_extract(t.value,'$.fingerprint')=? AND json_extract(t.value,'$.repetition')=?
 AND json_extract(t.value,'$.run.status') IN ('passed','failed') ORDER BY e.rowid DESC LIMIT 1`, r.ProjectID, evaluationKey(r.Key), systemJSON(r.Policy.Thresholds), r.ID, x.Scenario, x.Fingerprint, x.Repetition).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return v, nil
	}
	if e != nil {
		return v, e
	}
	old, e := s.store.simulation(r.ProjectID, id)
	if e != nil {
		return v, e
	}
	baseline := trialResult(old)
	v.Previous = &baseline
	v.PreviousRevision = old.Revision
	delta := compareTrials(old, x)
	v.Comparison = &delta
	return v, nil
}
func (s *Server) evaluateSuite(ctx context.Context, r *spec.EvaluationRun, d spec.System, suite []string, memory *frozenMemory, allow bool) {
	finish := func(status, reason string) {
		r.Status = status
		r.Error = reason
		r.ActiveRun = ""
		if e := s.saveEvaluation(r); e != nil {
			log.Printf("evaluation %s persistence failed: %v", r.ID, e)
		}
	}
	defer func() {
		if recover() != nil {
			finish("failed", "evaluation runtime failure")
		}
	}()
	errRevoked := errors.New("Schedule changed or access revoked")
	var mu sync.Mutex
	for _, key := range suite {
		opts := trialOptions{review: evaluationReview(d, r.Policy, d.Scenarios[key]), memory: memory}
		first := len(r.Results)
		e := eachRun(ctx, r.Policy.Repetitions, batchWidth(r.Policy.Mode, d, d.Scenarios[key]), func(ctx context.Context, i int) error {
			if r.Origin == "schedule" {
				var ok int
				if e := s.store.dbQueryRow(`SELECT 1 FROM system_evaluation_schedules WHERE project_id=? AND evaluation_key=? AND owner=? AND (? OR consent_revision=?) AND (SELECT max(revision) FROM system_revisions WHERE project_id=?)=?`, r.ProjectID, r.Key, r.Author, r.Policy.Mode == "scripted", r.Revision, r.ProjectID, r.Revision).Scan(&ok); e != nil || s.effectiveRoleOnProject(r.Author, r.ProjectID) != ProjectOwner {
					return errRevoked
				}
			}
			x, e := s.runTrial(ctx, r.ProjectID, r.Author, r.Revision, r.TestsVersion, d, r.Policy.Mode, key, "", r.ID, "", i, allow, opts, func(id string) error {
				mu.Lock()
				defer mu.Unlock()
				r.ActiveRun = id
				return s.saveEvaluation(r)
			})
			if e != nil {
				return e
			}
			if x.Status == "cancelled" {
				return context.Canceled
			}
			mu.Lock()
			defer mu.Unlock()
			v, e := s.evaluationResult(r, x)
			if e != nil {
				return errors.New("Could not compare simulation results")
			}
			r.ActiveRun = ""
			r.Results = append(r.Results, v)
			slices.SortFunc(r.Results[first:], func(a, b spec.EvaluationResult) int { return a.Repetition - b.Repetition })
			tallyEvaluation(r)
			return s.saveEvaluation(r)
		})
		switch {
		case e == nil:
		case errors.Is(e, errRevoked):
			finish("cancelled", e.Error())
			return
		case ctx.Err() != nil || errors.Is(e, context.Canceled):
			finish("cancelled", "Evaluation cancelled")
			return
		default:
			finish("failed", proposalProblem(e).Error())
			return
		}
	}
	finish(evaluationVerdict(r))
}
func (s *Server) cancelEvaluation(pid, id string) (spec.EvaluationRun, error) {
	r, e := s.store.evaluation(pid, id)
	if e != nil {
		return r, e
	}
	if job, ok := s.evaluationJobs.Load(id); ok && r.Status == "running" {
		job.(context.CancelFunc)()
		return r, nil
	}
	return r, errSystemConflict
}
func (s *Server) runEvaluationScheduler(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.dispatchEvaluations(ctx, now)
		}
	}
}
func (s *Server) dispatchEvaluations(ctx context.Context, now time.Time) {
	rows, e := s.store.dbQueryContext(ctx, `SELECT project_id,evaluation_key,owner,next_at,consent_revision FROM system_evaluation_schedules WHERE next_at<=? ORDER BY next_at`, now.Unix())
	if e != nil {
		return
	}
	type slot struct {
		pid, key string
		uid, at  int64
		consent  int
	}
	var due []slot
	for rows.Next() {
		var t slot
		if rows.Scan(&t.pid, &t.key, &t.uid, &t.at, &t.consent) == nil {
			due = append(due, t)
		}
	}
	rows.Close()
	for _, t := range due {
		if ctx.Err() != nil {
			return
		}
		st, err := s.store.routingState(t.pid)
		if err != nil {
			continue
		}
		p, err := resolveEvaluation(st.Doc, t.key)
		if err != nil || p.Mode != "scripted" && st.Revision != t.consent {
			continue
		}
		_, _ = s.startEvaluation(t.pid, t.uid, spec.EvaluationRequest{Key: t.key, Base: st.Revision, AllowModels: t.consent == st.Revision}, "schedule", 0, t.at)
	}
}

func trialProblems(x spec.SimulationRun, min int) []string {
	var problems []string
	if x.Status == spec.StatusNotJudged {
		return []string{"Not judged: " + x.JudgeError}
	}
	if x.Status != "passed" && x.Status != "failed" {
		reason := "Simulation " + x.Status
		if x.Error != "" {
			reason += ": " + x.Error
		}
		return []string{reason}
	}
	if x.Quality != nil && !x.Quality.Passed {
		problems = append(problems, "Below minimum quality score")
	}
	if len(x.Checks) == 0 || x.Score < min {
		problems = append(problems, "Below minimum score")
	}
	for _, c := range x.Checks {
		if c.Critical && !c.Passed {
			problems = append(problems, "Critical check failed: "+c.Name)
		}
	}
	return problems
}
