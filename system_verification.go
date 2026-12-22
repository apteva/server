package main

import (
	"context"
	"encoding/json"
	"errors"
	spec "github.com/apteva/app-sdk/agentsystem"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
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
	if e = s.rebaseTests(q, uid, st); e != nil {
		return e
	}
	suite, e := verificationSuite(st.Doc, q)
	if e != nil {
		return e
	}
	memory, e := s.freezeMemory(q.ProjectID, q.Policy.Verification.Memory)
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
	q.Comparisons, q.Summary, q.PlannedTrials = nil, nil, 0
	for _, test := range suite {
		q.PlannedTrials += test.repetitions
	}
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
		s.verifyTrials(ctx, &copy, uid, st.Doc, suite, memory, allowModels)
	}(worker)
	return nil
}

// rebaseTests brings a draft up to the current tests. Saving a scenario does
// not outdate a proposal, but its evidence must come from the current suite.
func (s *Server) rebaseTests(q *spec.Proposal, uid int64, st *systemState) error {
	if q.TestsVersion == st.Tests {
		return nil
	}
	if slices.Contains(q.Categories, "evaluations") {
		return routeError{409, "The tests changed since this proposal. Propose the evaluation change again."}
	}
	suite := suiteOf(st.Doc)
	suite.Scenarios = maps.Clone(suite.Scenarios)
	for _, key := range q.NewScenarios {
		if _, taken := suite.Scenarios[key]; taken {
			return routeError{409, "A test named " + key + " was saved meanwhile. Propose the team plan again."}
		}
		if suite.Scenarios == nil {
			suite.Scenarios = map[string]spec.Scenario{}
		}
		suite.Scenarios[key] = q.Candidate.Scenarios[key]
	}
	d := *q.Candidate
	suite.apply(&d)
	if e := d.Validate(); e != nil {
		return invalidRoute(e.Error())
	}
	p := s.planCandidate(context.Background(), q.ProjectID, uid, st, d, true)
	if len(p.Problems) > 0 {
		return invalidRoute(strings.Join(p.Problems, "\n"))
	}
	q.Candidate, q.Changes, q.Digest, q.TestsVersion = &p.Target, p.Changes, proposalDigest(p), st.Tests
	return nil
}

// All batch work runs through the same limited simulation path.
func (s *Server) runTrial(ctx context.Context, pid string, uid int64, revision, tests int, d spec.System, mode, key, proposal, evaluation, side string, i int, allow bool, opts trialOptions, started func(string) error) (spec.SimulationRun, error) {
	var zero spec.SimulationRun
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if s.effectiveRoleOnProject(uid, pid).Rank() < ProjectEditor.Rank() {
		return zero, deniedRoute()
	}
	// Scope selection mutates its local state. Never reuse that state for another repetition.
	st := &systemState{Revision: revision, Tests: tests}
	if e := json.Unmarshal([]byte(systemJSON(d)), &st.Doc); e != nil {
		return zero, e
	}
	input := spec.SimulationRequest{Scenario: key, Mode: mode, AllowModels: allow}
	v, e := s.startTrial(pid, uid, st, input, proposal, evaluation, side, i, opts)
	// A manual run can hold a slot. A batch waits for it.
	for errors.Is(e, errSimulationBusy) {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		st = &systemState{Revision: revision, Tests: tests}
		if e = json.Unmarshal([]byte(systemJSON(d)), &st.Doc); e == nil {
			v, e = s.startTrial(pid, uid, st, input, proposal, evaluation, side, i, opts)
		}
	}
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
	out := spec.TrialResult{ID: r.ID, Status: r.Status, Quality: r.Quality, Score: r.Score, Tokens: r.Tokens, CostUSD: r.CostUSD, CostUnknown: r.CostUnknown, JudgeError: r.JudgeError, DurationMS: b.Sub(a).Milliseconds()}
	for _, c := range r.Checks {
		if c.Critical && !c.Passed {
			out.Critical = append(out.Critical, c.Name)
		}
	}
	return out
}
func (s *Server) verifyTrials(ctx context.Context, q *spec.Proposal, uid int64, base spec.System, suite []verificationTest, memory *frozenMemory, allow bool) {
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
	// Parallel runs share the proposal record. Every save is under this lock.
	var mu sync.Mutex
	save := func(id string) error {
		mu.Lock()
		defer mu.Unlock()
		q.ActiveRun = id
		return s.saveProposal(q)
	}
	exercised := map[string]bool{}
	definitions := base.EvaluationDefinitions()
	for _, test := range suite {
		key := test.key
		candidateOnly := slices.Contains(q.NewScenarios, key)
		c, ok := base.Scenarios[key]
		if !ok {
			c = q.Candidate.Scenarios[key]
		}
		opts := trialOptions{review: test.review, memory: memory}
		pairs := make([]*spec.Trial, test.repetitions)
		e := eachRun(ctx, test.repetitions, batchWidth(test.mode, *q.Candidate, c), func(ctx context.Context, i int) error {
			var b *spec.SimulationRun
			reused := false
			if !candidateOnly {
				var x spec.SimulationRun
				if test.mode != "scripted" {
					x, reused = s.reusableBaseline(uid, q.ProjectID, q.Base, i, test.review.digest(c, "", test.mode), memory)
				}
				if !reused {
					var e error
					if x, e = s.runTrial(ctx, q.ProjectID, uid, q.Base, q.TestsVersion, base, test.mode, key, q.ID, "", "baseline", i, allow, opts, save); e != nil {
						return e
					}
				}
				if x.Status == "cancelled" {
					return context.Canceled
				}
				b = &x
			}
			x, e := s.runTrial(ctx, q.ProjectID, uid, q.Base, q.TestsVersion, *q.Candidate, test.mode, key, q.ID, "", "candidate", i, allow, opts, save)
			if e != nil {
				return e
			}
			if x.Status == "cancelled" {
				return context.Canceled
			}
			pair := pairTrial(definitions, test.evaluations, b, x)
			pair.ReusedBaseline = reused
			mu.Lock()
			defer mu.Unlock()
			for _, x := range x.Trace {
				if c.Scope != nil {
					if _, sub := c.Scope.Substitutes[x.From]; sub {
						continue
					}
				}
				exercised[x.From] = true
			}
			pairs[i-1] = &pair
			return nil
		})
		for _, pair := range pairs {
			if pair != nil {
				q.Comparisons = append(q.Comparisons, *pair)
			}
		}
		q.Summary = summarizeTrials(*q.Policy.Verification, definitions, q.Comparisons)
		q.ActiveRun = ""
		if e != nil {
			fail(e)
			return
		}
	}
	if ctx.Err() != nil {
		fail(ctx.Err())
		return
	}
	if !summariesPassed(q.Summary) {
		reason := "Verification requirements were not met"
		for _, x := range q.Summary {
			if !x.Passed {
				reason += ". " + x.Scenario + ": " + x.Problems[0]
				break
			}
		}
		finish("failed", reason)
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
