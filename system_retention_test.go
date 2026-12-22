package main

import (
	"fmt"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestSystemHistoryRetention(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	run, e := c.Simulate(ctx, pid, spec.SimulationRequest{Scenario: "review"})
	if e != nil {
		t.Fatal(e)
	}
	kept := awaitSim(t, c, pid, run.ID)
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if e := s.store.db.QueryRow(query, args...).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return
	}
	for range 200 {
		if count("SELECT count(*) FROM system_interactions") == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := count("SELECT count(*) FROM system_interactions"); n != 0 || len(kept.Trace) != 4 {
		t.Fatal("test messages remain outside the report", n)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := s.store.db.Exec(query, args...); e != nil {
			t.Fatal(e)
		}
	}
	now := time.Now()
	old, recent := now.AddDate(0, 0, -40).UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano)
	message := func(id, trace, status, at string) {
		exec(`INSERT INTO system_interactions(project_id,id,trace_id,parent_id,action,sender_id,recipient_id,sender_thread,recipient_thread,source_key,digest,envelope,status,updated_at)
 VALUES(?,?,?,'','send',0,0,'','',?,'','{}',?,?)`, pid, id, trace, id, status, at)
	}
	message("old", "closed", "completed", old)
	message("open-a", "open", "completed", old)
	message("open-b", "open", "pending", old)
	message("mixed-a", "active", "completed", old)
	message("mixed-b", "active", "completed", recent)
	// An evaluation keeps the old reports it is made of.
	job, e := c.Evaluate(ctx, pid, spec.EvaluationRequest{Base: list.Revision})
	if e != nil {
		t.Fatal(e)
	}
	used := awaitEvaluation(t, c, pid, job.ID).Results[0].Run.ID
	exec("UPDATE system_simulations SET report=json_set(report,'$.updated_at',?)", old)
	// Automatic versions a year apart and three within one week.
	first := count("SELECT max(revision) FROM system_revisions WHERE project_id=?", pid)
	week := time.Date(2020, 3, 2, 0, 0, 0, 0, time.UTC)
	for i, v := range []struct {
		reason string
		at     time.Time
	}{{"Agent saved", week}, {"Approved proposal X", week.AddDate(0, 0, 1)}, {"Agent saved", week.AddDate(0, 0, 2)}, {"Agent saved", week.AddDate(0, 0, 3)}, {"Agent saved", week.AddDate(1, 0, 0)}} {
		exec("INSERT INTO system_revisions(project_id,revision,definition,author,reason,created_at) VALUES(?,?,'{}',1,?,?)", pid, first+1+i, v.reason, v.at.Format(time.DateTime))
	}
	for range 2 {
		if e := s.store.cleanSystemHistory(now, 30*24*time.Hour); e != nil {
			t.Fatal(e)
		}
	}
	for id, want := range map[string]int{"old": 0, "open-a": 1, "open-b": 1, "mixed-a": 1, "mixed-b": 1} {
		if n := count("SELECT count(*) FROM system_interactions WHERE id=?", id); n != want {
			t.Error(id, n)
		}
	}
	for id, want := range map[string]int{run.ID: 0, used: 1} {
		if n := count("SELECT count(*) FROM system_simulations WHERE id=?", id); n != want {
			t.Error("report", id, n)
		}
	}
	for i, want := range []int{0, 1, 0, 1, 1} {
		if n := count("SELECT count(*) FROM system_revisions WHERE project_id=? AND revision=?", pid, first+1+i); n != want {
			t.Error(fmt.Sprintf("version %d", i), n)
		}
	}
	if count("SELECT count(*) FROM system_revisions WHERE project_id=? AND revision=?", pid, list.Revision) != 1 {
		t.Error("lost a deployed version")
	}
}

// Tests are versioned apart from the team, so saving one never outdates work
// on the other.
func TestSystemTestsHaveTheirOwnVersion(t *testing.T) {
	s, pid, c, list := simFixture(t)
	ctx := t.Context()
	st, _ := s.store.routingState(pid)
	d := st.Doc
	d.Description = "New description"
	q, e := c.Propose(ctx, pid, spec.ProposalInput{Base: list.Revision, Reason: "Clarify", Document: systemJSON(d)})
	if e != nil {
		t.Fatal(e)
	}
	next, e := c.SaveScenario(ctx, pid, spec.ScenarioChange{Name: "second", Base: list.TestsVersion, Document: simulationCase, CreateOnly: true})
	if e != nil || next.Revision != list.Revision || next.TestsVersion != list.TestsVersion+1 || len(next.Scenarios) != 2 {
		t.Fatal(e, next)
	}
	q = testDraft(t, s, c, pid, q)
	if q.Status != "verified" || len(q.Comparisons) != 2 || q.TestsVersion != next.TestsVersion {
		t.Fatal("the draft must be tested with the current tests", q)
	}
	last, e := c.SaveScenario(ctx, pid, spec.ScenarioChange{Name: "third", Base: next.TestsVersion, Document: simulationCase, CreateOnly: true})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version}); e == nil {
		t.Fatal("deployed with evidence from older tests")
	}
	q, _ = c.Proposal(ctx, pid, q.ID)
	q = testDraft(t, s, c, pid, q)
	q, e = c.ApplyProposal(ctx, pid, q.ID, spec.ProposalAction{Version: q.Version})
	if e != nil {
		t.Fatal(e)
	}
	after, e := c.Export(ctx, pid)
	if e != nil || after.Revision != list.Revision+1 || after.TestsVersion != last.TestsVersion || len(after.Definition.Scenarios) != 3 || after.Definition.Description != "New description" {
		t.Fatal(e, after)
	}
}
