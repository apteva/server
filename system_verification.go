package main

import (
	"context"
	"encoding/json"
	"errors"
	spec "github.com/apteva/app-sdk/agentsystem"
	"log"
	"slices"
	"strings"
	"time"
)

func (s *Server) verifyProposal(q *spec.Proposal, uid int64, allowModels bool) error {
	switch q.Status {
	case "draft", "failed", "cancelled", "interrupted", "verified":
	default:
		return errSystemConflict
	}
	if s.environments == nil {
		return routeError{503, "environment runtime unavailable"}
	}
	st, e := s.store.systemCheckpoint(q.ProjectID, uid, "Before verification")
	if e != nil {
		return e
	}
	if st.Revision != q.Base {
		return errSystemConflict
	}
	suite, e := verificationSuite(st.Doc, q)
	if e != nil {
		return e
	}
	for _, test := range suite {
		if test.mode != "scripted" && !allowModels {
			return invalidRoute("explicit model spending approval required")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	if _, loaded := s.proposalJobs.LoadOrStore(q.ID, cancel); loaded {
		cancel()
		return errSystemConflict
	}
	q.Comparisons = nil
	q.Error = ""
	q.ActiveRun = ""
	proposalEvent(q, "testing", uid, "Testing the base and candidate")
	if e = s.saveProposal(q); e != nil {
		cancel()
		s.proposalJobs.Delete(q.ID)
		return e
	}
	// Keep the HTTP response independent from normalization during auto-apply.
	var worker spec.Proposal
	if e = json.Unmarshal([]byte(systemJSON(q)), &worker); e != nil {
		cancel()
		s.proposalJobs.Delete(q.ID)
		return e
	}
	go func(copy spec.Proposal) {
		defer s.proposalJobs.Delete(copy.ID)
		defer cancel()
		s.verifyTrials(ctx, &copy, uid, st.Doc, suite, allowModels)
	}(worker)
	return nil
}
func (s *Server) trial(ctx context.Context, q *spec.Proposal, uid int64, d spec.System, mode, key, side string, i int, allow bool, review *reviewPlan) (spec.SimulationRun, error) {
	defer func() { q.ActiveRun = "" }()
	return s.runTrial(ctx, q.ProjectID, uid, q.Base, d, mode, key, q.ID, "", side, i, allow, review, func(id string) error { q.ActiveRun = id; return s.saveProposal(q) })
}

// All batch work runs through the same single-flight simulation path.
func (s *Server) runTrial(ctx context.Context, pid string, uid int64, revision int, d spec.System, mode, key, proposal, evaluation, side string, i int, allow bool, review *reviewPlan, started func(string) error) (spec.SimulationRun, error) {
	var zero spec.SimulationRun
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if s.effectiveRoleOnProject(uid, pid).Rank() < ProjectEditor.Rank() {
		return zero, deniedRoute()
	}
	// Scope selection mutates its local state. Never reuse that state for another repetition.
	st := &systemState{Revision: revision}
	if e := json.Unmarshal([]byte(systemJSON(d)), &st.Doc); e != nil {
		return zero, e
	}
	input := spec.SimulationRequest{Scenario: key, Mode: mode, AllowModels: allow}
	v, e := s.startTrial(pid, uid, st, input, proposal, evaluation, side, i, review)
	if e != nil {
		return zero, e
	}
	id := v.(spec.SimulationRun).ID

	stop := func() {
		if job, ok := s.simulations.Load(id); ok {
			job.(*simulationRun).cancel()
		}
	}
	if e = started(id); e != nil {
		stop()
		return zero, e
	}
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			stop()
			return zero, ctx.Err()
		case <-ticker.C:
			run, e := s.store.simulation(pid, id)
			if e != nil {
				stop()
				return zero, e
			}
			if run.Status != "running" {
				return run, nil
			}
			if _, exists := s.simulations.Load(id); !exists {
				// Read once more after observing worker teardown.
				final, e := s.store.simulation(pid, id)
				if e != nil || final.Status == "running" {
					return zero, invalidRoute("simulation did not persist its result")
				}
				return final, nil
			}
		}
	}
}
func trialResult(r spec.SimulationRun) spec.TrialResult {
	a, _ := time.Parse(time.RFC3339Nano, r.StartedAt)
	b, _ := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	return spec.TrialResult{ID: r.ID, Status: r.Status, Quality: r.Quality, Score: r.Score, Tokens: r.Tokens, CostUSD: r.CostUSD, DurationMS: b.Sub(a).Milliseconds()}
}
func evaluateTrial(v spec.Verification, b, c spec.SimulationRun) spec.Trial {
	pair := spec.Trial{Scenario: c.Scenario, Repetition: c.Repetition, Baseline: trialResult(b), Candidate: trialResult(c), Comparison: compareTrials(b, c)}
	for _, x := range []spec.SimulationRun{b, c} {
		if x.Status != "passed" && x.Status != "failed" {
			pair.Error = "Simulation did not finish normally"
			return pair
		}
	}
	if !pair.Comparison.SameScenario || b.Scenario != c.Scenario {
		pair.Error = "Scenario mismatch"
		return pair
	}
	pair = checkCandidate(v, c, pair)
	if !pair.Passed {
		return pair
	}
	if !v.AllowRegressions && (pair.Comparison.ScoreDelta < 0 || len(pair.Comparison.Regressions) > 0) {
		pair.Passed = false
		pair.Error = "Regression detected"
		return pair
	}
	pair.Passed = true
	return pair
}
func checkCandidate(v spec.Verification, c spec.SimulationRun, pair spec.Trial) spec.Trial {
	if c.Status != "passed" && c.Status != "failed" {
		pair.Error = "Simulation did not finish normally"
		return pair
	}
	if problems := trialProblems(c, *v.MinimumScore); len(problems) > 0 {
		pair.Error = problems[0]
		return pair
	}
	pair.Passed = true
	return pair
}
func (s *Server) verifyTrials(ctx context.Context, q *spec.Proposal, uid int64, base spec.System, suite []verificationTest, allow bool) {
	finish := func(status, reason string) {
		if status != "verified" {
			q.Error = reason
		}
		proposalEvent(q, status, uid, reason)
		// Commit verification and automatic deployment together. Pollers
		// must never observe a transient owner decision in the middle.
		if status == "verified" && q.Automatic && ctx.Err() == nil && s.effectiveRoleOnProject(uid, q.ProjectID) == ProjectOwner {
			copy := *q
			if e := s.deployProposal(ctx, &copy, uid, true); e == nil {
				return
			} else {
				q.Error = proposalProblem(e).Error()
				proposalEvent(q, "verified", uid, "Automatic deployment paused. "+q.Error)
			}
		}
		if err := s.saveProposal(q); err != nil {
			log.Printf("proposal %s: could not persist verification result: %v", q.ID, err)
		}
	}
	fail := func(e error) {
		if errors.Is(e, context.Canceled) || ctx.Err() != nil {
			finish("cancelled", "Verification cancelled")
			return
		}
		finish("failed", proposalProblem(e).Error())
	}
	passed := true
	exercised := map[string]bool{}
	definitions := base.EvaluationDefinitions()
	for _, test := range suite {
		key := test.key
		for i := 1; i <= test.repetitions; i++ {
			candidateOnly := slices.Contains(q.NewScenarios, key)
			var b spec.SimulationRun
			if !candidateOnly {
				var e error
				b, e = s.trial(ctx, q, uid, base, test.mode, key, "baseline", i, allow, test.review)
				if e != nil {
					fail(e)
					return
				}
				if b.Status != "passed" && b.Status != "failed" {
					fail(invalidRoute("Baseline " + b.Status + ": " + b.Error))
					return
				}
			}
			c, e := s.trial(ctx, q, uid, *q.Candidate, test.mode, key, "candidate", i, allow, test.review)
			if e != nil {
				fail(e)
				return
			}
			for _, x := range c.Trace {
				if scope := base.Scenarios[key].Scope; scope != nil {
					if _, sub := scope.Substitutes[x.From]; sub {
						continue
					}
				}
				if c.Participants[x.From] != 0 {
					exercised[x.From] = true
				}
			}
			var pair spec.Trial
			if candidateOnly {
				pair = checkCandidate(*q.Policy.Verification, c, spec.Trial{Scenario: key, Repetition: i, CandidateOnly: true, Candidate: trialResult(c)})
			} else {
				pair = evaluateTrial(*q.Policy.Verification, b, c)
			}
			pair.Mode = test.mode
			pair.Evaluations = test.evaluations
			for _, id := range test.evaluations {
				if problems := evaluationProblems(definitions[id].WithDefaults(), c); len(problems) > 0 {
					pair.Passed = false
					pair.Error = strings.TrimSpace(pair.Error + " " + id + ": " + strings.Join(problems, ", "))
				}
			}
			q.Comparisons = append(q.Comparisons, pair)
			passed = passed && pair.Passed
			if c.Status != "passed" && c.Status != "failed" {
				fail(invalidRoute("Candidate " + c.Status + ": " + c.Error))
				return
			}
		}
	}
	if ctx.Err() != nil {
		fail(ctx.Err())
		return
	}
	if !passed {
		finish("failed", "Verification requirements were not met")
		return
	}
	// Do not automatically ship untested behavioral changes, for example
	// when the suite exercises a different group or uses a substitute.
	if q.Automatic && !slices.Equal(q.Categories, []string{"metadata"}) {
		for _, change := range q.Changes {
			if !exercised[change.Target] {
				q.Automatic = false
				q.Warnings = append(q.Warnings, "Owner review required. The selected scenarios did not exercise "+change.Target+".")
				break
			}
		}
	}
	finish("verified", "All verification requirements met")
}
