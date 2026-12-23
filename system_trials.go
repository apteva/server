package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const (
	maxParallelRuns = 3
	// Every simulated agent is its own process.
	maxParallelAgents = 12
	// Marks of one unchanged answer vary by several points between reviews.
	qualityNoise     = 10
	baselineLifetime = 7 * 24 * time.Hour
)

var errSimulationBusy = routeError{409, fmt.Sprintf("testing is busy in this project: up to %d simulations run at once, and none beside an evaluation", maxParallelRuns)}

// trialOptions are shared by all runs of one batch.
type trialOptions struct {
	review *reviewPlan
	memory *frozenMemory
}

// batchWidth keeps large teams from starting dozens of processes.
func batchWidth(mode string, d spec.System, c spec.Scenario) int {
	if mode == "scripted" {
		return 1
	}
	n := len(d.Agents)
	if c.Scope != nil {
		if c.Scope.Group != "" {
			n = len(d.Groups[c.Scope.Group].Agents)
		} else if len(c.Scope.Agents) > 0 {
			n = len(c.Scope.Agents)
		}
	}
	return min(maxParallelRuns, max(1, maxParallelAgents/max(1, n)))
}

// eachRun executes run numbers 1 to n. The first error stops the others.
func eachRun(ctx context.Context, n, width int, run func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slots := make(chan struct{}, width)
	var wg sync.WaitGroup
	for i := 1; i <= n && ctx.Err() == nil; i++ {
		select {
		case <-ctx.Done():
			continue
		case slots <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer func() {
				if recover() != nil {
					cancel(errors.New("trial runtime failure"))
				}
			}()
			if e := run(ctx, i); e != nil {
				cancel(e)
			}
		}()
	}
	wg.Wait()
	return context.Cause(ctx)
}

// reusableBaseline finds an earlier run of the unchanged version with the same
// scenario, judge, memory and tool definitions.
func (s *Server) reusableBaseline(uid int64, pid string, revision, repetition int, fingerprint string, memory *frozenMemory) (spec.SimulationRun, bool) {
	var x spec.SimulationRun
	var raw string
	e := s.store.dbQueryRow(`SELECT report FROM system_simulations WHERE project_id=? AND status IN ('passed','failed')
 AND json_extract(report,'$.revision')=? AND json_extract(report,'$.repetition')=? AND json_extract(report,'$.fingerprint')=?
 AND coalesce(json_extract(report,'$.side'),'')<>'candidate' ORDER BY rowid DESC LIMIT 1`, pid, revision, repetition, fingerprint).Scan(&raw)
	if e != nil || json.Unmarshal([]byte(raw), &x) != nil {
		return x, false
	}
	at, e := time.Parse(time.RFC3339Nano, x.StartedAt)
	if e != nil || time.Since(at) > baselineLifetime || x.JudgeError != "" || len(x.Warnings) > 0 {
		return x, false
	}
	if x.Memory == nil || x.Memory.Mode != memory.mode || x.Memory.Digest != memory.digest() {
		return x, false
	}
	return x, len(s.outdatedTools(uid, x)) == 0
}

func finished(status string) bool { return status == "passed" || status == "failed" }

// pairTrial records one repetition. It decides only whether the candidate run
// itself is acceptable. summarizeTrials compares the versions.
func pairTrial(definitions map[string]spec.Evaluation, evaluations []string, b *spec.SimulationRun, c spec.SimulationRun) spec.Trial {
	pair := spec.Trial{Scenario: c.Scenario, Mode: c.Mode, Repetition: c.Repetition, Evaluations: evaluations, CandidateOnly: b == nil, Candidate: trialResult(c)}
	if b != nil {
		pair.Baseline = trialResult(*b)
		if finished(b.Status) {
			pair.Comparison = compareTrials(*b, c)
		}
	}
	problems := trialProblems(c, 100)
	if len(evaluations) > 0 {
		problems = nil
		for _, id := range evaluations {
			for _, problem := range evaluationProblems(definitions[id].WithDefaults(), c) {
				problems = append(problems, id+": "+problem)
			}
		}
	}
	pair.Passed = len(problems) == 0
	if len(problems) > 0 {
		pair.Error = problems[0]
		for _, problem := range problems[1:] {
			pair.Error += ", " + problem
		}
	}
	return pair
}

// summarizeTrials gives one verdict per scenario. A critical check must pass in
// every run. Otherwise the pass rate decides, so one unlucky answer of a model
// neither blocks a good change nor counts as a regression.
func summarizeTrials(v spec.Verification, definitions map[string]spec.Evaluation, trials []spec.Trial) []spec.TrialSummary {
	var out []spec.TrialSummary
	groups := map[string][]spec.Trial{}
	var order []string
	for _, t := range trials {
		key := t.Scenario + "\x00" + t.Mode
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], t)
	}
	for _, key := range order {
		runs := groups[key]
		x := spec.TrialSummary{Scenario: runs[0].Scenario, Mode: runs[0].Mode, Runs: len(runs)}
		rate := spec.DefaultPassRate
		if v.PassRate != nil {
			rate = *v.PassRate
		}
		for _, id := range runs[0].Evaluations {
			rate = max(rate, *definitions[id].WithDefaults().PassRate)
		}
		x.Required = spec.RequiredPasses(x.Runs, rate)
		var regressions []string
		var before, after, judged float64
		candidateOnly := true
		for _, t := range runs {
			if t.Passed {
				x.CandidatePassed++
			}
			if t.Candidate.JudgeError != "" {
				x.NotJudged++
			}
			for _, name := range t.Candidate.Critical {
				x.Problems = append(x.Problems, fmt.Sprintf("Critical check failed in run %d: %s", t.Repetition, name))
			}
			if t.CandidateOnly {
				continue
			}
			candidateOnly = false
			if !finished(t.Baseline.Status) {
				continue
			}
			x.BaselineRuns++
			if t.Baseline.Status == "passed" {
				x.BaselinePassed++
			}
			if t.Comparison.ScoreDelta < 0 {
				regressions = append(regressions, "Score decreased")
			}
			regressions = append(regressions, t.Comparison.Regressions...)
			if a, b := t.Baseline.Quality, t.Candidate.Quality; a != nil && b != nil {
				before += a.Score
				after += b.Score
				judged++
			}
		}
		if x.NotJudged > 0 {
			x.Problems = append(x.Problems, fmt.Sprintf("%d of %d runs could not be judged. Judge them again", x.NotJudged, x.Runs))
		} else if x.CandidatePassed < x.Required {
			x.Problems = append(x.Problems, fmt.Sprintf("%d of %d runs passed, %d required", x.CandidatePassed, x.Runs, x.Required))
		}
		if !candidateOnly && x.BaselineRuns == 0 {
			x.Problems = append(x.Problems, "The current version could not be tested, so there is nothing to compare with")
		}
		if !v.AllowRegressions && x.BaselineRuns > 0 {
			if x.Runs < spec.DefaultModelRepetitions {
				if len(regressions) > 0 {
					x.Problems = append(x.Problems, "Regression detected: "+regressions[0])
				}
			} else {
				// Tolerate a difference of one run.
				lost := float64(x.BaselinePassed)/float64(x.BaselineRuns) - float64(x.CandidatePassed)/float64(x.Runs)
				if lost*float64(x.Runs) > 1.001 {
					x.Problems = append(x.Problems, fmt.Sprintf("Regression detected: %d of %d runs passed before, %d of %d now", x.BaselinePassed, x.BaselineRuns, x.CandidatePassed, x.Runs))
				}
				if judged > 0 && (before-after)/judged > qualityNoise {
					x.Problems = append(x.Problems, fmt.Sprintf("Regression detected: quality fell from %.0f to %.0f", before/judged, after/judged))
				}
			}
		}
		x.Passed = len(x.Problems) == 0
		out = append(out, x)
	}
	return out
}
func summariesPassed(list []spec.TrialSummary) bool {
	return len(list) > 0 && !slices.ContainsFunc(list, func(x spec.TrialSummary) bool { return !x.Passed })
}

// tallyEvaluation derives every total from the individual results, so a later
// review can correct them.
func tallyEvaluation(r *spec.EvaluationRun) {
	r.Completed, r.Passed, r.NotJudged, r.Judged, r.Tokens, r.Regressions = 0, 0, 0, 0, 0, 0
	r.MeanCostUSD, r.MeanDurationMS, r.Reliability, r.MeanScore, r.MeanQuality, r.CostUnknown = 0, 0, 0, nil, nil, false
	if len(r.Results) == 0 {
		return
	}
	var score, quality float64
	type tally struct{ runs, passed, before, beforePassed, worse int }
	groups := map[string]*tally{}
	for _, v := range r.Results {
		r.Completed++
		r.Tokens += v.Run.Tokens
		r.MeanCostUSD += v.Run.CostUSD
		r.MeanDurationMS += float64(v.Run.DurationMS)
		r.CostUnknown = r.CostUnknown || v.Run.CostUnknown
		score += float64(v.Run.Score)
		if q := v.Run.Quality; q != nil {
			r.Judged++
			quality += q.Score
		}
		g := groups[v.Scenario]
		if g == nil {
			g = &tally{}
			groups[v.Scenario] = g
		}
		g.runs++
		if v.NotJudged {
			r.NotJudged++
		} else if v.Passed {
			r.Passed++
			g.passed++
		}
		if v.Previous != nil && !v.NotJudged {
			g.before++
			if v.Previous.Status == "passed" {
				g.beforePassed++
			}
			if c := v.Comparison; c != nil && (c.ScoreDelta < 0 || len(c.Regressions) > 0) || v.Previous.Status == "passed" && !v.Passed {
				g.worse++
			}
		}
	}
	n := float64(r.Completed)
	r.MeanCostUSD /= n
	r.MeanDurationMS /= n
	score /= n
	r.MeanScore = &score
	if r.Judged > 0 {
		quality /= float64(r.Judged)
		r.MeanQuality = &quality
	}
	if counted := r.Completed - r.NotJudged; counted > 0 {
		r.Reliability = float64(r.Passed) * 100 / float64(counted)
	}
	for _, g := range groups {
		if g.runs < spec.DefaultModelRepetitions {
			r.Regressions += g.worse
		} else if g.beforePassed-g.passed > 1 && g.before == g.runs {
			r.Regressions++
		}
	}
}

// evaluationVerdict applies the pass rate per scenario.
func evaluationVerdict(r *spec.EvaluationRun) (string, string) {
	runs, passed, critical := map[string]int{}, map[string]int{}, 0
	for _, v := range r.Results {
		runs[v.Scenario]++
		if v.Passed {
			passed[v.Scenario]++
		}
		if len(v.Run.Critical) > 0 {
			critical++
		}
	}
	rate := *r.Policy.WithDefaults().PassRate
	failing := 0
	for key, n := range runs {
		if passed[key] < spec.RequiredPasses(n, rate) {
			failing++
		}
	}
	switch {
	case critical > 0:
		return "failed", fmt.Sprintf("Critical checks failed in %d of %d runs", critical, r.Total)
	case r.NotJudged > 0:
		return spec.StatusNotJudged, fmt.Sprintf("%d of %d runs could not be judged", r.NotJudged, r.Total)
	case failing > 0:
		return "failed", fmt.Sprintf("%d of %d runs failed", r.Total-r.Passed, r.Total)
	}
	return "passed", ""
}

// pendingReview is the exact input of a judge that failed.
type pendingReview struct {
	Plan     *reviewPlan
	Evidence string
}

func (r *simulationRun) keepReview(evidence string) error {
	_, e := r.s.store.dbExec("INSERT OR REPLACE INTO system_pending_reviews(simulation_id,review,evidence) VALUES(?,?,?)", r.id, systemJSON(r.review), evidence)
	return e
}
func (st *Store) pendingReview(id string) (v pendingReview, e error) {
	var raw string
	if e = st.dbQueryRow("SELECT review,evidence FROM system_pending_reviews WHERE simulation_id=?", id).Scan(&raw, &v.Evidence); e == nil {
		e = json.Unmarshal([]byte(raw), &v.Plan)
	}
	return
}

// rejudge repeats only the review. The agents do not run again.
func (s *Server) rejudge(pid string, uid int64, x spec.SimulationRun) (any, error) {
	if s.effectiveRoleOnProject(uid, pid).Rank() < ProjectEditor.Rank() {
		return nil, deniedRoute()
	}
	if s.environments == nil {
		return nil, routeError{503, "environment runtime unavailable"}
	}
	p, e := s.store.pendingReview(x.ID)
	if errors.Is(e, sql.ErrNoRows) || e == nil && (p.Plan == nil || p.Plan.Policy == nil) || x.Status == "running" || x.Quality != nil && x.JudgeError == "" {
		return nil, invalidRoute("this run has no failed review to repeat")
	}
	if e != nil {
		return nil, e
	}
	st, e := s.store.systemVersion(pid, x.Revision)
	if e != nil {
		return nil, e
	}
	r := &simulationRun{review: p.Plan, s: s, id: x.ID, pid: pid, uid: uid, st: st, mode: "simulated", start: time.Now().UTC(), subs: map[string][]string{}, allowed: map[string][]string{}, report: x}
	r.ctx, r.cancel = context.WithTimeout(context.Background(), 2*time.Minute)
	res, e := s.store.dbExec(`UPDATE system_simulations SET status='running',report=json_set(report,'$.status','running') WHERE id=? AND project_id=? AND status<>'running'
 AND (SELECT COUNT(*) FROM system_simulations WHERE project_id=? AND status='running')<?`, x.ID, pid, pid, maxParallelRuns)
	if e == nil {
		if n, _ := res.RowsAffected(); n != 1 {
			e = errSimulationBusy
		}
	}
	if e != nil {
		r.cancel()
		return nil, e
	}
	s.simulations.Store(x.ID, r)
	go r.runReview(p.Evidence)
	x.Status = "running"
	return x, nil
}
func (r *simulationRun) runReview(evidence string) {
	defer r.s.simulations.Delete(r.id)
	defer r.cancel()
	func() {
		defer func() {
			if recover() != nil {
				r.report.JudgeError = "judge runtime failed"
			}
		}()
		if e := r.createEnvironment(); e != nil {
			r.report.JudgeError = judgeProblem(e)
			return
		}
		defer r.s.environments.Destroy(r.env.ID)
		r.ready.Store(true)
		r.reviewWithRetry(evidence)
		r.ready.Store(false)
	}()
	r.settle()
	r.persist()
	if r.report.JudgeError != "" {
		return
	}
	_, _ = r.s.store.dbExec("DELETE FROM system_pending_reviews WHERE simulation_id=?", r.id)
	r.s.applyReview(r.report)
}

// applyReview corrects the evaluation or proposal that contains the run.
func (s *Server) applyReview(x spec.SimulationRun) {
	if x.EvaluationID != "" {
		if r, e := s.store.evaluation(x.ProjectID, x.EvaluationID); e == nil && r.Status != "running" {
			for i := range r.Results {
				if r.Results[i].Run.ID == x.ID {
					if v, e := s.evaluationResult(&r, x); e == nil {
						r.Results[i] = v
					}
				}
			}
			tallyEvaluation(&r)
			// A cancelled evaluation stays cancelled.
			if r.Completed == r.Total && (finished(r.Status) || r.Status == spec.StatusNotJudged) {
				r.Status, r.Error = evaluationVerdict(&r)
			}
			r.UpdatedAt = systemNow()
			if _, e = s.store.dbExec("UPDATE system_evaluations SET report=?,status=? WHERE project_id=? AND id=?", systemJSON(r), r.Status, r.ProjectID, r.ID); e == nil {
				s.publishEvaluation(&r)
			}
		}
	}
	if x.ProposalID == "" {
		return
	}
	q, e := s.store.proposal(x.ProjectID, x.ProposalID)
	if e != nil || q.Status != "failed" {
		return
	}
	st, e := s.store.routingState(x.ProjectID)
	if e != nil || st.Tests != q.TestsVersion || st.Revision != q.Base {
		return
	}
	definitions := st.Doc.EvaluationDefinitions()
	complete := len(q.Comparisons) > 0
	for i, t := range q.Comparisons {
		if t.Baseline.ID != x.ID && t.Candidate.ID != x.ID {
			continue
		}
		c, e := s.store.simulation(x.ProjectID, t.Candidate.ID)
		if e != nil {
			return
		}
		var b *spec.SimulationRun
		if !t.CandidateOnly {
			v, e := s.store.simulation(x.ProjectID, t.Baseline.ID)
			if e != nil {
				return
			}
			b = &v
		}
		next := pairTrial(definitions, t.Evaluations, b, c)
		next.ReusedBaseline = t.ReusedBaseline
		q.Comparisons[i] = next
	}
	q.Summary = summarizeTrials(*q.Policy.Verification, definitions, q.Comparisons)
	if complete && summariesPassed(q.Summary) && q.PlannedTrials == len(q.Comparisons) {
		q.Error = ""
		proposalEvent(&q, "verified", q.Author, "All verification requirements met after repeating the review")
	}
	_ = s.saveProposal(&q)
}
