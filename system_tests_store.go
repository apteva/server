package main

import (
	"database/sql"
	"encoding/json"
	"errors"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Tests have their own version. Saving a scenario never outdates the team, its
// open proposals or its history. A portable definition still contains both.
const testsSchema = `
CREATE TABLE IF NOT EXISTS system_tests(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 version INTEGER NOT NULL, suite TEXT NOT NULL, author INTEGER NOT NULL,
 reason TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(project_id,version));
CREATE TABLE IF NOT EXISTS system_pending_reviews(
 simulation_id TEXT PRIMARY KEY REFERENCES system_simulations(id) ON DELETE CASCADE,
 review TEXT NOT NULL, evidence TEXT NOT NULL);
`

const latestTests = "SELECT version,suite FROM system_tests WHERE project_id=? ORDER BY version DESC LIMIT 1"

type testSuite struct {
	Scenarios   map[string]spec.Scenario   `json:"scenarios,omitempty"`
	Evaluations map[string]spec.Evaluation `json:"evaluations,omitempty"`
	Quality     *spec.QualityPolicy        `json:"quality,omitempty"`
}

func suiteOf(d spec.System) testSuite {
	return testSuite{Scenarios: d.Scenarios, Evaluations: d.Evaluations, Quality: d.Quality}
}
func (t testSuite) empty() bool {
	return len(t.Scenarios)+len(t.Evaluations) == 0 && t.Quality == nil
}
func (t testSuite) apply(d *spec.System) {
	d.Scenarios, d.Evaluations, d.Quality = t.Scenarios, t.Evaluations, t.Quality
}
func teamOf(d spec.System) spec.System {
	testSuite{}.apply(&d)
	return d
}

// loadTests replaces the tests of any team revision with the current suite.
// Revisions saved before tests were separate still carry their own copy.
func (st *systemState) loadTests(row interface{ Scan(...any) error }) error {
	var raw string
	err := row.Scan(&st.Tests, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var suite testSuite
	if err = json.Unmarshal([]byte(raw), &suite); err != nil {
		return err
	}
	suite.apply(&st.Doc)
	return nil
}

func (st *systemState) remember() {
	st.savedTeam, st.savedTests = systemJSON(teamOf(st.Doc)), systemJSON(suiteOf(st.Doc))
}
func (st *systemState) teamChanged() bool {
	return st.Revision == 0 || systemJSON(teamOf(st.Doc)) != st.savedTeam
}

// save writes only the part that changed.
func (st *systemState) save(tx *sql.Tx, pid string, uid int64, reason string) error {
	suite := suiteOf(st.Doc)
	raw := systemJSON(suite)
	if raw != st.savedTests || st.Tests == 0 && !suite.empty() {
		st.Tests++
		if _, err := tx.Exec("INSERT INTO system_tests(project_id,version,suite,author,reason) VALUES(?,?,?,?,?)", pid, st.Tests, raw, uid, reason); err != nil {
			return err
		}
		// Different tests can cost more. Scheduled model runs need consent again.
		if _, err := tx.Exec("UPDATE system_evaluation_schedules SET consent_revision=0 WHERE project_id=?", pid); err != nil {
			return err
		}
	}
	if st.teamChanged() {
		st.Revision++
		if _, err := tx.Exec("INSERT INTO system_revisions(project_id,revision,definition,author,reason) VALUES(?,?,?,?,?)", pid, st.Revision, systemJSON(teamOf(st.Doc)), uid, reason); err != nil {
			return err
		}
	}
	st.remember()
	return nil
}
