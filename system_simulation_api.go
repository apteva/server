package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var scenarioKey = regexp.MustCompile(spec.KeyPattern)

func (s *Server) handleSimulations(w http.ResponseWriter, r *http.Request, pid string, uid int64, op string) {
	q := r.URL.Query()
	var args simulationArgs
	args.With = q.Get("with")
	if n := q.Get("revision"); n != "" {
		v, e := strconv.Atoi(n)
		if e != nil || v < 0 {
			http.Error(w, "invalid revision", 400)
			return
		}
		args.Revision = v
	}
	verb := r.Method
	var name string
	parts := strings.Split(op, "/")
	switch {
	case op == "system/scenarios" && verb == "GET":
		name = "system_scenarios_list"
	case op == "system/scenarios" && verb == "POST":
		name = "system_scenario_create"
		var in spec.ScenarioChange
		if !decodeInteraction(w, r, &in) {
			return
		}
		args.CreateOnly = in.CreateOnly
		args.Name = in.Name
		args.Document = in.Document
		args.Base = in.Base
	case op == "system/simulations" && verb == "GET":
		name = "system_simulations_list"
	case op == "system/simulations" && verb == "POST":
		name = "system_simulate"
		if !decodeInteraction(w, r, &args.SimulationRequest) {
			return
		}
	case len(parts) >= 3 && parts[1] == "simulations":
		args.ID = parts[2]
		if len(parts) == 4 && parts[3] == "evidence" && verb == "POST" {
			var in spec.FixtureEvidence
			if !decodeInteraction(w, r, &in) {
				return
			}
			x, e := s.acceptFixtureEvidence(pid, uid, args.ID, in)
			if e != nil {
				writeRouteError(w, e)
				return
			}
			writeJSON(w, x)
			return
		}
		if len(parts) == 3 && verb == "GET" {
			name = "system_simulation_get"
		}
		if len(parts) == 4 && parts[3] == "cancel" && verb == "POST" {
			name = "system_simulation_cancel"
		}
		if len(parts) == 4 && parts[3] == "judge" && verb == "POST" {
			name = "system_simulation_judge"
		}
		if len(parts) == 4 && parts[3] == "compare" && verb == "GET" {
			name = "system_simulation_compare"
		}
	}
	if name == "" {
		http.NotFound(w, r)
		return
	}
	result, e := s.simulationAction(pid, uid, name, args)
	if e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		writeRouteError(w, e)
		return
	}
	writeJSON(w, result)
}

type simulationArgs struct {
	CreateOnly bool `json:"create_only,omitempty"`
	spec.SimulationRequest
	ID     string `json:"id"`
	With   string `json:"with"`
	Name   string `json:"name"`
	Base   int    `json:"base"`
	Reason string `json:"_reason"`
}

func (s *Server) simulationAction(pid string, uid int64, name string, a simulationArgs) (any, error) {
	switch name {
	case "system_scenarios_list", "system_simulate", "system_scenario_create":
		if a.Revision < 0 {
			return nil, invalidRoute("invalid revision")
		}
		var st *systemState
		var e error
		if name == "system_scenario_create" {
			if st, e := s.store.routingState(pid); e != nil || (st.Doc.Quality != nil || st.Doc.Evolution != nil || len(st.Doc.Evaluations) > 0 || st.Doc.EvaluationAccess != nil) && s.effectiveRoleOnProject(uid, pid) != ProjectOwner {
				return nil, deniedRoute()
			}
			if !scenarioKey.MatchString(a.Name) || a.Base < 0 {
				return nil, invalidRoute("supply scenario name and base tests version")
			}
			tx, err := s.store.dbBegin()
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			st, e = checkpointSystem(tx, pid, uid, "Project configuration")
			if e != nil {
				return nil, e
			}
			if st.Tests != a.Base {
				return nil, conflictRoute()
			}
			c, err := st.Doc.ParseScenario([]byte(a.Document))
			if err != nil {
				return nil, invalidRoute(err.Error())
			}
			if c.Input.Kind == "driver" {
				return nil, invalidRoute("fixture scenarios must be inline")
			}
			if st.Doc.Scenarios == nil {
				st.Doc.Scenarios = map[string]spec.Scenario{}
			}
			if _, exists := st.Doc.Scenarios[a.Name]; exists && a.CreateOnly {
				return nil, routeError{409, "scenario already exists. Choose another key"}
			}
			st.Doc.Scenarios[a.Name] = c
			if len(st.Doc.Evaluations) > 0 {
				if err := st.Doc.Validate(); err != nil {
					return nil, invalidRoute(err.Error())
				}
			}
			if len(systemJSON(st.Doc)) > spec.MaxBytes {
				return nil, invalidRoute("system exceeds 2 MiB")
			}
			if e = st.save(tx, pid, uid, "Scenario "+a.Name); e == nil {
				e = tx.Commit()
			}
		} else if a.Revision == 0 || a.Mode == "fixture" {
			st, e = s.store.systemCheckpoint(pid, uid, "Project configuration")
		} else {
			st, e = s.store.systemVersion(pid, a.Revision)
		}
		if e != nil {
			return nil, e
		}
		if name == "system_simulate" {
			return s.startSimulation(pid, uid, st, a.SimulationRequest)
		}
		if st.Doc.Scenarios == nil {
			st.Doc.Scenarios = map[string]spec.Scenario{}
		}
		return spec.ScenarioList{Revision: st.Revision, TestsVersion: st.Tests, Scenarios: st.Doc.Scenarios}, nil
	case "system_simulations_list":
		rows, e := s.store.dbQuery("SELECT json_remove(report,'$.trace','$.tools','$.checks','$.answer','$.tool_versions') FROM system_simulations WHERE project_id=? ORDER BY rowid DESC LIMIT 50", pid)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		runs := []spec.SimulationRun{}
		for rows.Next() {
			var raw string
			var v spec.SimulationRun
			if e = rows.Scan(&raw); e != nil {
				return nil, e
			}
			if e = json.Unmarshal([]byte(raw), &v); e != nil {
				return nil, e
			}
			runs = append(runs, v)
		}
		return runs, rows.Err()
	}
	x, e := s.store.simulation(pid, a.ID)
	if e != nil {
		return nil, e
	}
	switch name {
	case "system_simulation_get":
		if x.Status != "running" {
			x.Outdated = s.outdatedTools(uid, x)
		}
		return x, nil
	case "system_simulation_judge":
		return s.rejudge(pid, uid, x)
	case "system_simulation_trace":
		return x.Trace, nil
	case "system_simulation_cancel":
		if v, ok := s.simulations.Load(x.ID); ok {
			v.(*simulationRun).cancel()
		}
		return x, nil
	case "system_simulation_compare":
		b, e := s.store.simulation(pid, a.With)
		if e != nil {
			return nil, e
		}
		if x.Status == "running" || b.Status == "running" {
			return nil, invalidRoute("wait for both simulations to finish")
		}
		return compareTrials(b, x), nil
	}
	return nil, deniedRoute()
}
func compareTrials(b, x spec.SimulationRun) spec.Comparison {
	out := spec.Comparison{Baseline: b.ID, Candidate: x.ID, ScoreDelta: x.Score - b.Score, TokensDelta: x.Tokens - b.Tokens, CostDelta: x.CostUSD - b.CostUSD, SameScenario: x.Fingerprint == b.Fingerprint, Regressions: []string{}}
	if b.Quality != nil && x.Quality != nil && out.SameScenario {
		delta := x.Quality.Score - b.Quality.Score
		out.QualityDelta = &delta
		// Marks of the same answer vary by a few points between reviews.
		if delta < -qualityNoise {
			out.Regressions = append(out.Regressions, "Quality score decreased")
		}
	}
	for _, check := range b.Checks {
		if !check.Passed {
			continue
		}
		found := false
		for _, cur := range x.Checks {
			if check.Name == cur.Name && cur.Passed {
				found = true
			}
		}
		if !found {
			out.Regressions = append(out.Regressions, check.Name)
		}
	}
	return out
}
func (st *Store) simulation(pid, id string) (x spec.SimulationRun, e error) {
	var raw string
	e = st.dbQueryRow("SELECT report FROM system_simulations WHERE project_id=? AND id=?", pid, id).Scan(&raw)
	if e == nil {
		e = json.Unmarshal([]byte(raw), &x)
	}
	return
}
func (s *Server) startSimulation(pid string, uid int64, st *systemState, in spec.SimulationRequest) (any, error) {
	return s.startTrial(pid, uid, st, in, "", "", "", 0, trialOptions{})
}
func (s *Server) startTrial(pid string, uid int64, st *systemState, in spec.SimulationRequest, proposalID, evaluationID, side string, repetition int, opts trialOptions) (any, error) {
	if s.environments == nil {
		return nil, routeError{503, "environment runtime unavailable"}
	}
	if !scenarioKey.MatchString(in.Scenario) {
		return nil, invalidRoute("invalid scenario name")
	}
	c, ok := st.Doc.Scenarios[in.Scenario]
	if in.Document != "" {
		v, e := st.Doc.ParseScenario([]byte(in.Document))
		if e != nil {
			return nil, invalidRoute(e.Error())
		}
		c = v
	} else if !ok {
		return nil, invalidRoute("unknown scenario")
	}
	if e := st.Doc.ValidateScenario(c); e != nil {
		return nil, invalidRoute(e.Error())
	}
	if in.Mode == "" {
		in.Mode = "scripted"
	}
	if (in.Mode == "fixture") != (c.Input.Kind == "driver") {
		return nil, invalidRoute("fixture mode requires a driver input")
	}
	switch in.Mode {
	case "fixture":
		if in.Document == "" || !in.AllowModels || in.Agent != "" || proposalID != "" || evaluationID != "" || in.Revision <= 0 || s.effectiveRoleOnProject(uid, pid) != ProjectOwner {
			return nil, deniedRoute()
		}
		if st.Revision != in.Revision {
			return nil, conflictRoute()
		}
	case "scripted":
		if len(c.Script) == 0 || c.Judge != "" {
			return nil, invalidRoute("a routing check needs scripted steps and no judge notes")
		}
	case "simulated", "sandbox":
		if !in.AllowModels {
			return nil, invalidRoute("model execution requires explicit allow_models consent")
		}
	default:
		return nil, invalidRoute("mode must be scripted, simulated, sandbox or fixture")
	}
	if in.Mode != "sandbox" && (len(c.Seeds) > 0 || c.Snapshot != "") {
		return nil, invalidRoute("app seeds and snapshots require sandbox mode")
	}
	if in.Mode == "sandbox" {
		if e := sandboxMocks(st.Doc, c); e != nil {
			return nil, e
		}
	}
	review, memory := opts.review, opts.memory
	if in.Mode == "simulated" || in.Mode == "sandbox" {
		if review == nil {
			review = evaluationReview(st.Doc, spec.Evaluation{Mode: in.Mode}, c)
		}
		if memory == nil {
			var e error
			if memory, e = s.freezeMemory(pid, in.Memory); e != nil {
				return nil, e
			}
		}
	} else if in.Memory != "" && in.Memory != spec.MemoryNone {
		return nil, invalidRoute("a routing check never runs an agent, so memory does not apply")
	}
	start := time.Now().UTC()
	id := rand.Text()
	r := &simulationRun{review: review, memory: memory, s: s, id: id, pid: pid, uid: uid, st: st, c: c, mode: in.Mode, start: start, subs: map[string][]string{}, allowed: map[string][]string{}}
	rows := st.Rows
	if e := r.scope(in.Agent); e != nil {
		return nil, e
	}
	timeout := 2 * time.Minute
	if c.Limits != nil && c.Limits.Duration != "" {
		timeout, _ = time.ParseDuration(c.Limits.Duration)
	}
	r.ctx, r.cancel = context.WithTimeout(context.Background(), timeout)
	now := start.Format(time.RFC3339Nano)
	initial := spec.SimulationRun{TestsVersion: st.Tests, EvaluationID: evaluationID, ProposalID: proposalID, Side: side, Repetition: repetition, ID: id, ProjectID: pid, Revision: st.Revision, Scenario: in.Scenario, Mode: in.Mode, Agent: in.Agent, Status: "running", StartedAt: now, UpdatedAt: now, Fingerprint: review.digest(c, in.Agent, in.Mode)}
	if memory != nil {
		initial.Memory = &spec.RunMemory{Mode: memory.mode}
	}
	r.report = initial
	r.report.Participants = map[string]int64{}
	r.report.Checks = []spec.Check{}
	if in.Mode == "fixture" {
		r.evidence = make(chan spec.FixtureEvidence, 1)
		for _, key := range c.Scope.Agents {
			a := rows[key]
			if a == nil || a.ProjectID != pid || a.Kind != "user" {
				r.cancel()
				return nil, deniedRoute()
			}
			r.report.Participants[key] = a.ID
		}
	}
	s.simulations.Store(id, r)
	res, e := s.store.dbExec("INSERT OR IGNORE INTO system_simulations(id,project_id,status,report) SELECT ?,?,'running',? WHERE NOT EXISTS(SELECT 1 FROM system_evaluations WHERE project_id=? AND status='running' AND id<>?) AND (SELECT COUNT(*) FROM system_simulations WHERE project_id=? AND status='running')<?", id, pid, systemJSON(initial), pid, evaluationID, pid, maxParallelRuns)
	if e == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			e = errSimulationBusy
		}
	}
	if e != nil {
		s.simulations.Delete(id)
		r.cancel()
		return nil, e
	}
	go r.run()
	return initial, nil
}
