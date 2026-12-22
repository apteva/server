package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"slices"
	"strings"
)

// Turn the example into a standard scenario. Callers cannot supply a script,
// overwrite an existing case or relax the handoff assertions.
func addHandoffScenario(d *spec.System, c *spec.CreateSpecialist) {
	if d.Scenarios == nil {
		d.Scenarios = map[string]spec.Scenario{}
	}
	key := systemAlias(c.Key+"_handoff", func(k string) bool { _, exists := d.Scenarios[k]; return exists })
	d.Scenarios[key] = spec.Scenario{
		Description: "Delegate from " + c.Parent + " to " + c.Key + " and return the decision",
		Input:       spec.ScenarioInput{Kind: "message", Agent: c.Parent, Message: strings.TrimSpace(c.HandoffMessage)},
		Expect: []spec.Expectation{
			{Critical: true, AgentDelegated: &spec.Pair{From: c.Parent, To: c.Key}},
			{Critical: true, ResponseReceived: &spec.Pair{From: c.Key, To: c.Parent}},
			{Critical: true, ResponseReceived: &spec.Pair{From: c.Parent, To: "@operator", Contains: strings.TrimSpace(c.ExpectedReply)}},
		},
	}
}

// Keep the deployed test suite authoritative. Only a genuinely new case may
// run without a baseline, and its result is never reported as an improvement.
func prepareTeamPlan(base, target spec.System, q *spec.Proposal, mode string) error {
	if !slices.Contains([]string{"scripted", "simulated", "sandbox"}, mode) {
		return invalidRoute("choose scripted, simulated or sandbox for the team plan")
	}
	if len(target.Scenarios) == 0 {
		return invalidRoute("include at least one test scenario in the team plan")
	}
	for key, existing := range base.Scenarios {
		test, ok := target.Scenarios[key]
		if !ok || systemJSON(test) != systemJSON(existing) {
			return invalidRoute("team plans must preserve existing scenario " + key)
		}
	}
	v := q.Policy.Verification
	if (base.Evolution != nil && base.Evolution.Verification != nil || len(base.Scenarios) > 0) && v.Mode != mode {
		return invalidRoute("the current suite requires verification mode " + v.Mode)
	}
	v.Mode = mode
	for key := range target.Scenarios {
		if _, ok := base.Scenarios[key]; !ok {
			q.NewScenarios = append(q.NewScenarios, key)
		}
	}
	slices.Sort(q.NewScenarios)
	q.TeamPlan = true
	q.Warnings = append(q.Warnings, "Owner approval required. New scenarios have no baseline. Newly created agents stay stopped.")
	_, err := verificationSuite(base, q)
	return err
}

// Resolve the suite once for both planning and execution. Preserve the
// operator's baseline selector and always include every proposed new case.
type verificationTest struct {
	review      *reviewPlan
	key, mode   string
	repetitions int
	evaluations []string
}

func verificationSuite(base spec.System, q *spec.Proposal) ([]verificationTest, error) {
	v := q.Policy.Verification
	keys := []string{}
	if v.Scenarios == "all" {
		for key := range base.Scenarios {
			keys = append(keys, key)
		}
		slices.Sort(keys)
	} else {
		keys = append(keys, v.Scenarios)
	}
	// Named gates replace the implicit "all" selection. Preserve any explicit base selector.
	if q.NamedOnly && len(v.Evaluations) > 0 {
		keys = nil
	}
	keys = append(keys, q.NewScenarios...)
	if len(keys) == 0 && len(v.Evaluations) == 0 {
		return nil, invalidRoute("save at least one scenario on the base revision first")
	}
	if len(keys)*v.Repetitions > 200 {
		return nil, invalidRoute("select at most 200 trial pairs")
	}
	for _, key := range keys {
		c, ok := base.Scenarios[key]
		if !ok && q.TeamPlan && slices.Contains(q.NewScenarios, key) {
			c, ok = q.Candidate.Scenarios[key]
		}
		if !ok {
			return nil, invalidRoute("verification scenario is missing")
		}
		if v.Mode == "scripted" && (len(c.Script) == 0 || c.Judge != "") {
			return nil, invalidRoute("scripted verification needs scripts and deterministic checks for " + key)
		}
		if v.Mode != "sandbox" && (len(c.Seeds) > 0 || c.Snapshot != "") || v.Mode == "sandbox" && len(c.Mocks) > 0 {
			return nil, invalidRoute("incompatible fixtures for " + key + " in " + v.Mode + " mode")
		}
	}
	var suite []verificationTest
	// One trial pair can satisfy several gates. Never repeat a paid call for the same case.
	type index struct{ key, mode string }
	positions := map[index]int{}
	total := 0
	add := func(key, mode string, reps int, id string) {
		ix := index{key, mode}
		i, ok := positions[ix]
		if !ok {
			i = len(suite)
			positions[ix] = i
			suite = append(suite, verificationTest{key: key, mode: mode})
		}
		t := &suite[i]
		if reps > t.repetitions {
			total += reps - t.repetitions
			t.repetitions = reps
		}
		if id != "" && !slices.Contains(t.evaluations, id) {
			t.evaluations = append(t.evaluations, id)
		}
	}
	for _, k := range keys {
		add(k, v.Mode, v.Repetitions, "")
	}
	ids := slices.Clone(v.Evaluations)
	if q.EvaluationID != "" {
		ids = append(ids, evaluationKey(q.EvaluationKey))
	}
	for _, id := range ids {
		p, err := resolveEvaluation(base, id)
		if id == "default" && len(base.EvaluationDefinitions()) == 0 && q.EvaluationID != "" {
			p, err = resolveEvaluation(base, "")
		}
		if err != nil {
			return nil, err
		}
		cases := base
		// New scenarios are also subject to existing "all" gates. Keep the
		// base policy and model for both sides, even on a model-change proposal.
		if len(q.NewScenarios) > 0 && p.Scenarios[0] == "all" {
			cases = *q.Candidate
		}
		selected, err := evaluationSuite(cases, p)
		if err != nil {
			return nil, err
		}
		for _, k := range selected {
			add(k, p.Mode, max(p.Repetitions, v.Repetitions), id)
			if err := suite[positions[index{k, p.Mode}]].addReview(evaluationReview(base, p)); err != nil {
				return nil, err
			}
		}
	}
	for _, test := range suite {
		if test.review == nil || base.Scenarios[test.key].Judge == "" {
			continue
		}
		for _, id := range test.evaluations {
			if base.EvaluationDefinitions()[id].Quality == nil {
				return nil, invalidRoute("choose the same review mode for overlapping evaluations of " + test.key)
			}
		}
	}
	if total == 0 || total > 200 {
		return nil, invalidRoute("select 1 to 200 trial pairs")
	}
	return suite, nil
}
