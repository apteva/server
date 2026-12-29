package main

import (
	"log"
	"time"
)

const (
	automaticVersionRetention = 90 * 24 * time.Hour
	maxRetentionBatch         = 1000
)

// deployedVersion marks revisions a person applied, approved or restored.
// Every other revision is a snapshot the server took of a manual change.
const deployedVersion = `(reason IN ('Applied system definition','` + packageReason + `') OR reason LIKE 'Approved proposal %' OR reason LIKE 'Automatically applied proposal %' OR reason LIKE 'Restored revision %')`

// cleanSystemHistory bounds agent messages, work, approvals, test reports and automatic
// versions. It never removes anything still open or still referenced.
func (s *Store) cleanSystemHistory(now time.Time, maxAge time.Duration) error {
	cutoff := now.Add(-maxAge).UTC().Format(time.RFC3339Nano)
	repeat := func(query string, args ...any) error {
		for {
			res, err := s.dbExec(query, args...)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n < maxRetentionBatch {
				return err
			}
		}
	}
	// A conversation goes as a whole, and only when nothing in it waits.
	if err := repeat(`DELETE FROM system_interactions WHERE seq IN (
 SELECT i.seq FROM system_interactions i WHERE i.updated_at<? AND NOT EXISTS(
  SELECT 1 FROM system_interactions t WHERE t.project_id=i.project_id AND t.trace_id=i.trace_id
  AND (t.updated_at>=? OR t.status IN ('pending','delivering','unknown')))
  AND NOT EXISTS(SELECT 1 FROM system_work_items w WHERE w.project_id=i.project_id AND w.trace_id=i.trace_id AND (w.updated_at>=? OR w.`+workOpenStatus+`))
  AND NOT EXISTS(SELECT 1 FROM system_approvals a WHERE a.project_id=i.project_id AND a.trace_id=i.trace_id AND a.status='waiting') LIMIT ?)`, cutoff, cutoff, cutoff, maxRetentionBatch); err != nil {
		return err
	}
	// Work and approvals go once the messages about them are gone.
	for _, table := range []string{"system_work_items", "system_approvals"} {
		age, open := "updated_at", workOpenStatus
		if table == "system_approvals" {
			age, open = "max(created_at,decided_at,used_at)", "status='waiting'"
		}
		if err := repeat(`DELETE FROM `+table+` WHERE seq IN (SELECT w.seq FROM `+table+` w WHERE `+age+`<? AND NOT `+open+`
 AND NOT EXISTS(SELECT 1 FROM system_interactions t WHERE t.project_id=w.project_id AND t.trace_id=w.trace_id)
 AND NOT EXISTS(SELECT 1 FROM system_work_items o WHERE o.project_id=w.project_id AND o.trace_id=w.trace_id AND o.`+workOpenStatus+`) LIMIT ?)`, cutoff, maxRetentionBatch); err != nil {
			return err
		}
	}
	// Reports keep their own copy of a test run's messages. This catches runs
	// that a restart interrupted.
	if err := repeat(`DELETE FROM system_interactions WHERE seq IN (
 SELECT i.seq FROM system_interactions i WHERE json_extract(i.envelope,'$.simulation_id') IS NOT NULL AND NOT EXISTS(
  SELECT 1 FROM system_simulations r WHERE r.id=json_extract(i.envelope,'$.simulation_id') AND r.status='running') LIMIT ?)`, maxRetentionBatch); err != nil {
		return err
	}
	for _, table := range []string{"system_work_items", "system_approvals"} {
		if err := repeat(`DELETE FROM `+table+` WHERE seq IN (SELECT seq FROM `+table+` WHERE run_id<>'' AND run_id NOT IN (SELECT id FROM system_simulations WHERE status='running') LIMIT ?)`, maxRetentionBatch); err != nil {
			return err
		}
	}
	if err := repeat(`WITH used(id) AS (
 SELECT json_extract(t.value,'$.run.id') FROM system_evaluations e,json_each(e.report,'$.results') t
 UNION SELECT json_extract(t.value,'$.previous.id') FROM system_evaluations e,json_each(e.report,'$.results') t
 UNION SELECT json_extract(t.value,'$.baseline.id') FROM system_proposals p,json_each(p.data,'$.comparisons') t
 UNION SELECT json_extract(t.value,'$.candidate.id') FROM system_proposals p,json_each(p.data,'$.comparisons') t)
 DELETE FROM system_simulations WHERE id IN (
 SELECT r.id FROM system_simulations r WHERE r.status<>'running' AND json_extract(r.report,'$.updated_at')<?
 AND NOT EXISTS(SELECT 1 FROM used WHERE used.id=r.id) LIMIT ?)`, cutoff, maxRetentionBatch); err != nil {
		return err
	}
	// Of old automatic versions, the last one of each week stays, with the
	// current one and all that a report or a proposal refers to.
	return repeat(`DELETE FROM system_revisions WHERE rowid IN (
 SELECT v.rowid FROM system_revisions v WHERE v.created_at<? AND NOT `+deployedVersion+`
 AND EXISTS(SELECT 1 FROM system_revisions n WHERE n.project_id=v.project_id AND n.revision>v.revision
  AND strftime('%Y-%W',n.created_at)=strftime('%Y-%W',v.created_at))
 AND NOT EXISTS(SELECT 1 FROM system_simulations r WHERE r.project_id=v.project_id AND json_extract(r.report,'$.revision')=v.revision)
 AND NOT EXISTS(SELECT 1 FROM system_evaluations e WHERE e.project_id=v.project_id AND json_extract(e.report,'$.revision')=v.revision)
 AND NOT EXISTS(SELECT 1 FROM system_proposals p WHERE p.project_id=v.project_id AND (json_extract(p.data,'$.base')=v.revision OR json_extract(p.data,'$.restore')=v.revision))
 LIMIT ?)`, now.Add(-automaticVersionRetention).UTC().Format(time.DateTime), maxRetentionBatch)
}

// dropMessages removes a finished test run's messages. Its report has them.
func (r *simulationRun) dropMessages() {
	if r.report.Status == "running" {
		return
	}
	for _, query := range []string{`DELETE FROM system_interactions WHERE json_extract(envelope,'$.simulation_id')=? AND project_id=?`,
		`DELETE FROM system_work_items WHERE run_id=? AND project_id=?`, `DELETE FROM system_approvals WHERE run_id=? AND project_id=?`} {
		if _, err := r.s.store.dbExec(query, r.id, r.pid); err != nil {
			log.Printf("simulation %s message clean-up failed: %v", r.id, err)
		}
	}
}
