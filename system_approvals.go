package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// An approval is one exact tool call that waits for a person, and what was
// decided. The gate reads only this table. The messages that ask for it and
// bring the decision are ordinary messages.

const approvalSchema = `
CREATE TABLE IF NOT EXISTS system_approvals(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE,
 run_id TEXT NOT NULL DEFAULT '',
 scope TEXT NOT NULL,
 agent_id INTEGER NOT NULL,
 agent TEXT NOT NULL,
 approver TEXT NOT NULL,
 capability TEXT NOT NULL,
 tool TEXT NOT NULL,
 arguments TEXT NOT NULL DEFAULT '',
 conversation TEXT NOT NULL DEFAULT '',
 trace_id TEXT NOT NULL,
 work_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL,
 note TEXT NOT NULL DEFAULT '',
 decided_by INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL,
 decided_at TEXT NOT NULL DEFAULT '',
 used_at TEXT NOT NULL DEFAULT '',
 used_span TEXT NOT NULL DEFAULT '',
 remembered_calls INTEGER NOT NULL DEFAULT 0,
 last_remembered_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS system_approval_scope ON system_approvals(project_id,scope,seq);
CREATE INDEX IF NOT EXISTS system_approval_list ON system_approvals(project_id,run_id,seq);
CREATE INDEX IF NOT EXISTS system_approval_trace ON system_approvals(project_id,trace_id);
CREATE INDEX IF NOT EXISTS system_approval_work ON system_approvals(work_id) WHERE work_id<>'';
`

const approvalColumns = `seq,id,agent_id,agent,approver,capability,tool,arguments,conversation,trace_id,work_id,status,note,decided_by,created_at,decided_at,used_at,used_span,remembered_calls,last_remembered_at,
 (SELECT json_extract(x.envelope,'$.approval') FROM system_interactions x WHERE x.id=system_approvals.id AND x.project_id=system_approvals.project_id)`

func scanApproval(row interface{ Scan(...any) error }) (seq int64, a spec.ApprovalRecord, err error) {
	var args string
	var display sql.NullString
	if err = row.Scan(&seq, &a.ID, &a.AgentID, &a.Agent, &a.Approver, &a.Capability, &a.Tool, &args, &a.Conversation, &a.TraceID, &a.WorkID, &a.Status, &a.Note, &a.DecidedBy, &a.CreatedAt, &a.DecidedAt, &a.UsedAt, &a.UsedSpanID, &a.RememberedCalls, &a.LastRememberedAt, &display); err == nil && args != "" {
		err = json.Unmarshal([]byte(args), &a.Arguments)
	}
	if display.Valid {
		// Only copy display fields. The gate always reads the decision from system_approvals.
		var metadata spec.Approval
		if json.Unmarshal([]byte(display.String), &metadata) == nil {
			a.Reason = metadata.Reason
			a.ReviewAgent, a.ReviewID, a.Advisory = metadata.ReviewAgent, metadata.ReviewID, metadata.Advisory
			a.ReadOnly = metadata.ReadOnly
			a.SpanID = metadata.SpanID
			a.Truncated = metadata.Truncated
			a.Fingerprint = metadata.Fingerprint
		}
	}
	return
}

// addApproval belongs to the message that asks for it.
func addApproval(tx *sql.Tx, pid, scope string, x *interactionRow) error {
	_, err := tx.Exec(`INSERT INTO system_approvals(project_id,id,run_id,scope,agent_id,agent,approver,capability,tool,arguments,conversation,trace_id,work_id,status,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,'waiting',?)`,
		pid, x.ID, x.SimulationID, scope, x.SenderID, x.From, x.To, x.Approval.Capability, x.Approval.Tool, optionalJSON(x.Approval.Arguments, x.Approval.Arguments == nil), x.Conversation, x.TraceID, x.WorkID, x.CreatedAt)
	return err
}

// lastApproval is the latest one for exactly the same call, if there is any.
func (s *Store) lastApproval(pid, scope string) (*spec.ApprovalRecord, error) {
	_, a, err := scanApproval(s.dbQueryRow("SELECT "+approvalColumns+" FROM system_approvals WHERE project_id=? AND scope=? ORDER BY seq DESC LIMIT 1", pid, scope))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// Record admission at the gate, never a preview, decision or tool result.
// Do not consume the one-shot token or attach unrelated calls to its span.
func (s *Store) recordRememberedCall(ctx context.Context, pid string, agentID, generation int64, tool, id string) error {
	// Revocation can commit while waiting for the database writer.
	res, err := s.dbExecContext(ctx, `UPDATE system_approvals SET remembered_calls=remembered_calls+1, last_remembered_at=?
 WHERE id=? AND project_id=? AND agent_id=? AND tool=? AND status='approved' AND run_id=''
 AND COALESCE((SELECT generation FROM system_access_sync WHERE agent_id=system_approvals.agent_id),0)=?`, systemNow(), id, pid, agentID, tool, generation)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, deniedRoute())
	}
	return nil
}

// useApproval lets one call through. Only the first of two calls gets it.
func (s *Store) useApproval(id, span, scope string) (bool, error) {
	res, err := s.dbExec(`UPDATE system_approvals SET used_at=?, used_span=?
 WHERE id=? AND scope=? AND status='approved' AND used_at=''
 AND (work_id='' OR EXISTS (
   SELECT 1 FROM system_work_items w
   WHERE w.id=system_approvals.work_id AND w.project_id=system_approvals.project_id
   AND w.worker_id=system_approvals.agent_id AND w.`+workOpenStatus+`))`, systemNow(), span, id, scope)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func decideApproval(tx *sql.Tx, id, status, note string, user int64) error {
	res, err := tx.Exec("UPDATE system_approvals SET status=?,note=?,decided_by=?,decided_at=? WHERE id=? AND status='waiting'", status, note, user, systemNow(), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, conflictRoute())
	}
	return nil
}

func (s *Store) approvalStatus(id string) (status string, err error) {
	err = s.dbQueryRow("SELECT status FROM system_approvals WHERE id=?", id).Scan(&status)
	return
}

// showApprovals adds to messages that ask for an approval how it stands.
func (s *Store) showApprovals(ctx context.Context, list []spec.Interaction) error {
	ids := []string{}
	for _, x := range list {
		if x.Approval != nil {
			ids = append(ids, x.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.dbQueryContext(ctx, "SELECT id,status,used_span FROM system_approvals WHERE id IN (SELECT value FROM json_each(?))", systemJSON(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	type decision struct{ status, used string }
	found := map[string]decision{}
	for rows.Next() {
		var id string
		var d decision
		if err = rows.Scan(&id, &d.status, &d.used); err != nil {
			return err
		}
		found[id] = d
	}
	for _, x := range list {
		if x.Approval != nil {
			x.Approval.Status = found[x.ID].status
			x.Approval.UsedSpanID = found[x.ID].used
		}
	}
	return rows.Err()
}

const approvalsPerPage = 50

// handleApprovals lists approvals for the owner. Others see those they decide.
func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request, pid string, uid int64) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	own, err := s.ownAddresses(pid, uid)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	before := int64(1) << 62
	if raw := r.URL.Query().Get("before"); raw != "" {
		if before, err = strconv.ParseInt(raw, 10, 64); err != nil || before <= 0 {
			writeRouteError(w, invalidRoute("invalid cursor"))
			return
		}
	}
	rows, err := s.store.dbQueryContext(r.Context(), "SELECT "+approvalColumns+" FROM system_approvals WHERE project_id=? AND run_id='' AND seq<? AND (? OR approver IN (SELECT value FROM json_each(?))) ORDER BY seq DESC LIMIT ?",
		pid, before, own == nil, systemJSON(append([]string{}, own...)), approvalsPerPage+1)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	defer rows.Close()
	out := spec.Approvals{Approvals: []spec.ApprovalRecord{}}
	var last int64
	for rows.Next() {
		if len(out.Approvals) == approvalsPerPage {
			out.Next = strconv.FormatInt(last, 10)
			break
		}
		seq, a, err := scanApproval(rows)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		last = seq
		out.Approvals = append(out.Approvals, a)
	}
	if err = rows.Err(); err != nil {
		writeRouteError(w, err)
		return
	}
	rows.Close()
	if s.effectiveRoleOnProject(uid, pid) == ProjectOwner {
		saved := map[string]*spec.Approval{}
		for i := range out.Approvals {
			a := &out.Approvals[i]
			if a.Status == spec.ApprovalApproved {
				saved[a.ID] = &a.Approval
			}
		}
		if err := s.store.savedPermissions(pid, saved); err != nil {
			writeRouteError(w, err)
			return
		}
	} else {
		// The original approver may lack access to subsequent conversations.
		for i := range out.Approvals {
			out.Approvals[i].RememberedCalls = 0
			out.Approvals[i].LastRememberedAt = ""
		}
	}
	writeJSON(w, out)
}

// Decorate owner history with the current grants only. A past approval alone
// cannot establish whether a permission has expired or been revoked.
func (s *Store) savedPermissions(pid string, approvals map[string]*spec.Approval) error {
	if len(approvals) == 0 {
		return nil
	}
	ids := make([]string, 0, len(approvals))
	for id := range approvals {
		ids = append(ids, id)
	}
	rows, err := s.dbQuery(`SELECT a.id,p.kind,p.target_id,g.value
      FROM system_approvals a JOIN agent_tool_policies p ON p.agent_id=a.agent_id
      JOIN json_each(p.policy,'$.review.remembered') g ON json_extract(g.value,'$.approval')=a.id
      WHERE a.project_id=? AND a.status='approved' AND a.id IN (SELECT value FROM json_each(?))`, pid, systemJSON(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind, raw string
		var target int64
		if err := rows.Scan(&id, &kind, &target, &raw); err != nil {
			return err
		}
		var g spec.RememberedCall
		if err := json.Unmarshal([]byte(raw), &g); err != nil {
			return err
		}
		a := approvals[id]
		if a == nil || a.Tool != g.Tool {
			continue
		}
		scope := "project"
		if g.Thread != "" {
			scope = "conversation"
		}
		if g.Expires != "" {
			end, err := time.Parse(time.RFC3339, g.Expires)
			if err != nil || !time.Now().Before(end) {
				continue
			}
			scope = "until"
		}
		a.TargetKind, a.TargetID = kind, target
		a.SavedPermission = &spec.SavedPermission{Scope: scope, AnyArguments: g.Arguments == "", Expires: g.Expires}
	}
	return rows.Err()
}

// approvalAge is the time since the decision.
func approvalAge(a *spec.ApprovalRecord) time.Duration {
	at, _ := time.Parse(time.RFC3339Nano, a.DecidedAt)
	return time.Since(at)
}
