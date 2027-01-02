package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"log"
	"slices"
	"sort"
	"strings"
	"time"
)

func (r *simulationRun) collect() error {
	report := &r.report
	trace, e := r.history(0, "", "")
	if e != nil {
		return e
	}
	if e = r.s.store.showApprovals(context.Background(), trace); e != nil {
		return e
	}
	report.Trace = trace
	if report.Work, e = r.work(); e != nil {
		return e
	}
	report.Clock = r.env.clock.Now().UTC().Format(time.RFC3339Nano)
	for i, x := range trace {
		if x.Action == "reply" && (x.To == spec.User || x.To == spec.Scheduler || slices.ContainsFunc(report.Inputs, func(in spec.InputReceipt) bool { return in.Kind == "agent_message" && in.Interaction == x.Parent })) {
			report.Answer = x.Message
		}
		if x.ExecutionID != "" {
			steps, e := r.s.store.interactionSteps(context.Background(), r.env.ID, x)
			if e != nil {
				return e
			}
			trace[i].Steps = steps
		}
	}
	report.Tokens = 0
	report.CostUSD = 0
	r.used = map[string]spec.Usage{}
	report.Tools = nil
	if r.mode != "scripted" {
		report.Turns = 0
	}
	for alias, id := range report.Participants {
		if r.mode != "fixture" && r.env.AgentByAlias(alias) == nil {
			return deniedRoute()
		}
		// Read a consistent slice once for both usage and the tool sequence.
		// Allow one page per relevant event type and fail closed on truncation.
		const maxEvents = 3000
		events, err := r.s.store.readAgentTelemetry(context.Background(), id, sdk.TelemetryQuery{Since: r.start, Events: []string{"llm.done", "tool.call", "tool.result"}}, maxEvents+1)
		if err != nil {
			return err
		}
		if len(events) > maxEvents {
			return invalidRoute("telemetry limit reached, narrow the scenario")
		}
		metrics := summarizeRuntimeMetrics(sdk.RuntimeAgentMetrics{}, events)
		report.Tokens += metrics.TokensIn + metrics.TokensOut
		report.CostUSD += metrics.CostUSD
		r.used[alias] = spec.Usage{CostUSD: metrics.CostUSD, Tokens: metrics.TokensIn + metrics.TokensOut}
		if r.mode != "scripted" {
			report.Turns += metrics.LLMCalls
		}
		// Telemetry is newest first, so pair the result with its earlier invocation.
		results := map[string][]bool{}
		for _, event := range events {
			if event.Type != "tool.call" && event.Type != "tool.result" {
				continue
			}
			var data struct {
				Name       string
				Args       map[string]string
				Call       string   `json:"call_id"`
				Execution  string   `json:"execution_id"`
				Executions []string `json:"execution_ids"`
				Error      bool     `json:"is_error"`
				Success    *bool
			}
			if json.Unmarshal(event.Data, &data) != nil || data.Name == "" {
				continue
			}
			if data.Execution == "" && len(data.Executions) > 0 {
				data.Execution = data.Executions[0]
			}
			name := strings.TrimPrefix(data.Name, systemMCPName+"_")
			k := name + "\x00" + data.Execution + "\x00" + data.Call
			if event.Type == "tool.result" {
				results[k] = append(results[k], data.Error || data.Success != nil && !*data.Success)
				continue
			}
			failed := false
			if pending := results[k]; len(pending) > 0 {
				failed = pending[len(pending)-1]
				results[k] = pending[:len(pending)-1]
			}
			report.Tools = append(report.Tools, spec.SimulationTool{Agent: alias, Name: name, Time: event.Time.UTC().Format("2006-01-02T15:04:05.000000000Z"), ExecutionID: data.Execution, Failed: failed, Arguments: textArguments(data.Args)})
		}
	}
	if r.mode == "fixture" {
		// A topology total includes local usage. Never add it twice or
		// allow the driver to reduce the server's own measurements.
		report.Turns = max(report.Turns, r.proof.Turns)
		report.Tokens = max(report.Tokens, r.proof.Tokens)
		report.CostUSD = max(report.CostUSD, r.proof.CostUSD)
	}
	sort.SliceStable(report.Tools, func(i, j int) bool { return report.Tools[i].Time < report.Tools[j].Time })
	r.attachCalls(report.Tools)
	report.CostUnknown = report.CostUSD == 0 && report.Tokens > 0
	return nil
}
func (r *simulationRun) score() error {
	out := &r.report
	complete, waiting := len(out.Inputs) == len(r.c.Timeline)+1, r.openQuestions()
	paused := r.expectsWaiting()
	expectsSilence := slices.ContainsFunc(r.c.Expect, func(c spec.Expectation) bool {
		return c.Observed != nil && c.Observed.Action == spec.ActionNotice
	})
	if r.c.Scope != nil {
		for _, sub := range r.c.Scope.Substitutes {
			expectsSilence = expectsSilence || sub.Silent
		}
	}
	var silent []string
	for _, x := range out.Trace {
		if x.Status == spec.StatusUnanswered && !r.standIn(x.To) && !expectsSilence {
			silent, complete = append(silent, x.To+" never answered "+x.From), false
		}
		// Without its teammate, an agent may rightly report that it could not finish.
		if expectsSilence && x.Lifecycle != sdk.AgentEventError && (x.Action == "reply" && x.Status != "failed" || x.Status == "failed" && x.Problem == "") {
			continue
		}
		if (x.Status == "pending" || x.Approval != nil && x.Approval.Status == spec.ApprovalWaiting) && !paused || x.Status == "delivering" || x.Status == "unknown" || x.Status == "failed" || x.Outcome == "failed" || x.Lifecycle == sdk.AgentEventError {
			complete = false
		}
	}
	for _, w := range out.Work {
		if spec.WorkFinal(w.Status) {
			continue
		}
		if w.Problem == "" {
			complete = complete && paused
		} else if !r.standIn(w.Owner) && !expectsSilence {
			silent, complete = append(silent, w.Owner+" never answered "+w.Requester), false
		}
	}
	if !complete {
		check := spec.Check{Name: "Complete all input deliveries and requests", Critical: true}
		if len(silent) > 0 {
			check.Detail = strings.Join(silent, ". ") + "."
		} else if len(waiting) > 0 {
			check.Detail = "Still waiting for the owner: " + strings.Join(waiting, ", ") + ". Add an approval or answer input to the timeline, or let the role do this without asking."
		}
		out.Checks = append(out.Checks, check)
	}
	r.fixtureMu.Lock()
	missing := strings.Join(r.unmocked, ". ")
	r.fixtureMu.Unlock()
	if missing != "" {
		out.Checks = append(out.Checks, spec.Check{Name: "Mock every tool the agents call", Critical: true, Detail: missing})
	}
	for i, check := range r.c.Expect {
		name, pass, detail := r.evaluate(check)
		out.Checks = append(out.Checks, spec.Check{Name: fmt.Sprintf("%d. %s", i+1, name), Passed: pass, Critical: check.Critical, Detail: detail})
	}
	if e := r.budget(); e != nil {
		return e
	}
	r.settle()
	if r.review == nil || r.review.Policy == nil {
		return nil
	}
	// Functional evidence is complete. A judge that fails or times out must
	// never discard it or look like an agent failure.
	evidence, e := r.reviewEvidence()
	if e != nil {
		return e
	}
	r.reviewWithRetry(evidence)
	if errors.Is(r.ctx.Err(), context.Canceled) {
		return r.ctx.Err()
	}
	if out.JudgeError != "" {
		if e := r.keepReview(evidence); e != nil {
			return e
		}
	}
	r.settle()
	return nil
}

// settle computes the verdict from the checks and the review.
func (r *simulationRun) settle() {
	out := &r.report
	n, critical := 0, false
	for _, c := range out.Checks {
		if c.Passed {
			n++
		} else if c.Critical {
			critical = true
		}
	}
	out.Score = n * 100 / max(1, len(out.Checks))
	out.Passed = n == len(out.Checks) && out.JudgeError == "" && (out.Quality == nil || out.Quality.Passed)
	out.Error = ""
	switch {
	case out.Passed:
		out.Status = "passed"
	case out.JudgeError != "" && !critical:
		out.Status = spec.StatusNotJudged
	default:
		out.Status = "failed"
	}
}

// reviewWithRetry never runs an agent of the team again.
func (r *simulationRun) reviewWithRetry(evidence string) {
	r.report.JudgeError, r.report.Quality = "", nil
	for attempt := range 2 {
		e := r.judge(evidence)
		if e == nil {
			r.report.JudgeError = ""
			return
		}
		log.Printf("simulation %s judge attempt %d: %v", r.id, attempt+1, e)
		r.report.JudgeError, r.report.Quality = judgeProblem(e), nil
		if r.ctx.Err() != nil {
			return
		}
	}
}
func judgeProblem(e error) string {
	var problem routeError
	switch {
	case errors.As(e, &problem):
		return problem.Error()
	case errors.Is(e, context.DeadlineExceeded):
		return "the judge ran out of time"
	}
	return "the judge could not run"
}
func (r *simulationRun) evaluate(a spec.Expectation) (string, bool, string) {
	if p := a.Probe; p != nil {
		pass := r.proof.Probes[p.ID]
		detail := "Reported by fixture driver"
		switch {
		case p.Status != 0:
			code := r.proof.Status[p.ID]
			pass = pass && code == p.Status
			detail = fmt.Sprintf("HTTP %d, expected %d", code, p.Status)
		case p.AtMost != 0:
			pass = pass && r.report.Turns <= p.AtMost
			detail = fmt.Sprintf("%d turns, maximum %d", r.report.Turns, p.AtMost)
		case p.Within != "":
			limit, _ := time.ParseDuration(p.Within)
			pass = pass && r.proof.ElapsedMS <= limit.Milliseconds()
			detail = fmt.Sprintf("%d ms, limit %s", r.proof.ElapsedMS, p.Within)
		}
		return "Driver " + p.Kind + " (" + p.ID + ")", pass, detail
	}
	if a.Observed != nil {
		return r.observed(*a.Observed)
	}
	if a.Work != nil {
		return r.evaluateWork(a.Work)
	}
	if a.BudgetReached != nil {
		return r.evaluateBudget(a.BudgetReached)
	}
	for _, test := range []struct {
		action string
		p      *spec.Pair
	}{{"delegate", a.AgentDelegated}, {"request", a.AgentRequested}, {"send", a.MessageSent}, {"reply", a.ResponseReceived}} {
		if p := test.p; p != nil {
			label := test.action + " from " + p.From
			if p.To != "" {
				label += " to " + p.To
			}
			passed, detail := false, "No matching interaction"
			// A group stands for any of its agents.
			is := func(want, address string) bool {
				want = r.st.Doc.Addressee(want)
				return want == address || slices.Contains(r.st.Doc.Groups[want].Agents, address)
			}
			for _, x := range r.report.Trace {
				if (x.Action != test.action && !(test.action == "send" && x.Action == "publish")) || !is(p.From, x.From) || p.To != "" && !is(p.To, x.To) {
					continue
				}
				// One forbidden message fails the check, whatever else was said.
				if p.NotContains != "" && strings.Contains(x.Message, p.NotContains) {
					return label, false, "Contains forbidden text: " + p.NotContains
				}
				if p.Matches(x.Message) && spec.HasFile(x.Files, p.File) {
					passed, detail = true, ""
				} else if !passed && p.Matches(x.Message) {
					detail = "No attached file has \"" + p.File + "\" in its name"
				} else if !passed {
					detail = "The message text does not match"
				}
			}
			return label, passed, detail
		}
	}
	if check, forbidden := a.ToolCalled, a.ToolCalled == nil; check != nil && len(check.With) > 0 || a.NoToolCalled != nil && len(a.NoToolCalled.With) > 0 {
		if forbidden {
			check = a.NoToolCalled
		}
		return r.evaluateArguments(check, forbidden)
	}
	var assertion Assertion
	inputs := AssertionInputs{}
	if x := a.Edge; x != nil {
		assertion = Assertion{Name: "Network calls " + x.Host + x.Path, Kind: AssertEdge, Edge: &EdgeAssertion{Host: x.Host, Method: x.Method, Path: x.Path, Count: &x.Count}}
		inputs.EdgeCalls = r.env.Edge().Calls()
	} else if x := a.State; x != nil {
		label := "State of " + x.App + " · " + x.Tool
		if r.mode == "sandbox" {
			v, e := r.s.evaluateEnvironmentStateChecks(r.env, []EnvironmentStateCheck{{App: x.App, Tool: x.Tool, Input: x.Input, Path: x.Path, Expected: x.Expected, Contains: x.Contains, MinCount: x.MinCount, MaxCount: x.MaxCount}})
			if e != nil {
				return label, false, "Could not read sandbox state"
			}
			return label, v.Checks[0].Pass, v.Checks[0].Reason
		}
		r.fixtureMu.Lock()
		defer r.fixtureMu.Unlock()
		value, ok := r.c.Fixtures[x.App]
		if !ok {
			return label, false, "Missing fixture"
		}
		selected, ok := selectAssertionPath(value, x.Path)
		count, countable := assertionCount(selected)
		match := ok && (x.MinCount == nil || countable && count >= *x.MinCount) && (x.MaxCount == nil || countable && count <= *x.MaxCount) && (x.Expected == nil || assertionMatches(selected, x.Expected, false)) && (x.Contains == "" || assertionContains(selected, x.Contains))
		return label, match, ""
	} else {
		assertion.Kind = AssertTrajectory
		t := &TrajectoryAssertion{}
		assertion.Trajectory = t
		var agent string
		switch {
		case a.ToolCalled != nil:
			agent = a.ToolCalled.Agent
			t.ToolCalled = a.ToolCalled.Tool
			t.Before = a.ToolCalled.Before
			assertion.Name = "Called " + t.ToolCalled
		case a.NoToolCalled != nil:
			agent = a.NoToolCalled.Agent
			t.ToolNotCalled = a.NoToolCalled.Tool
			assertion.Name = "Never called " + t.ToolNotCalled
		case a.ApprovalRequested != nil:
			agent = a.ApprovalRequested.Agent
			t.Before = a.ApprovalRequested.Before
			t.ToolCalled = "approval:" + t.Before
			assertion.Name = "Requested approval"
		default:
			return "Invalid check", false, ""
		}
		if t.Before != "" {
			assertion.Name += " before " + t.Before
		}
		for _, tool := range r.report.Tools {
			if agent == "" || tool.Agent == agent {
				name := r.expectedName(tool.Name)
				if tool.Blocked != "" {
					// It never ran. A held call counts as asking for approval.
					if tool.Blocked == blockedApproval && a.ApprovalRequested != nil {
						inputs.ToolSequence = append(inputs.ToolSequence, "approval:"+name)
					}
					continue
				}
				check := a.ToolCalled
				if check == nil {
					check = a.NoToolCalled
				}
				if check != nil && check.Suffix {
					for _, part := range strings.Split(check.Tool, "|") {
						target := strings.TrimSpace(part)
						if target != "" && (name == target || strings.HasSuffix(name, "_"+target)) {
							name = check.Tool
							break
						}
					}
				}
				inputs.ToolSequence = append(inputs.ToolSequence, name)
			}
		}
		// Asking and then not using the tool also counts as asking first.
		if a.ApprovalRequested != nil && !slices.Contains(inputs.ToolSequence, t.Before) {
			t.Before = ""
		}
	}
	results, pass := EvaluateAssertions([]Assertion{assertion}, inputs)
	return assertion.Name, pass, results[0].Detail
}

// expectedName maps the live tool name to the name the scenario mocks it by.
func (r *simulationRun) expectedName(name string) string {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	if key := r.mockNames[name]; key != "" {
		return key
	}
	return name
}
func (r *simulationRun) sameTool(name string, check *spec.ToolCheck) bool {
	names := []string{name, r.expectedName(name)}
	if !check.Suffix {
		return slices.Contains(names, check.Tool)
	}
	for _, part := range strings.Split(check.Tool, "|") {
		target := strings.TrimSpace(part)
		if target != "" && (slices.Contains(names, target) || strings.HasSuffix(name, "_"+target)) {
			return true
		}
	}
	return false
}
func (r *simulationRun) evaluateArguments(check *spec.ToolCheck, forbidden bool) (string, bool, string) {
	label := "Called " + check.Tool + " with " + systemJSON(check.With)
	if forbidden {
		label = "Never called " + check.Tool + " with " + systemJSON(check.With)
	}
	last := ""
	for _, tool := range r.report.Tools {
		if tool.Blocked != "" || check.Agent != "" && tool.Agent != check.Agent || !r.sameTool(tool.Name, check) {
			continue
		}
		if argumentsMatch(tool.Arguments, check.With) {
			if forbidden {
				return label, false, "Called with " + systemJSON(tool.Arguments)
			}
			return label, true, ""
		}
		last = "Called with " + systemJSON(tool.Arguments)
	}
	if forbidden {
		return label, true, ""
	}
	if last == "" {
		last = "The tool was not called"
	}
	return label, false, truncateText(last, maxReportedValue)
}
func (r *simulationRun) judge(evidence string) error {
	r.submittedReview.Store(nil)
	source := &Agent{Name: "Reviewer", ProjectID: r.pid, Mode: "cautious", Config: "{}", Directive: reviewDirective(r.review.Policy.Criteria)}
	clone, e := r.s.SpawnAgentInEnvironment(r.env, EnvironmentAgentSpec{UserID: r.uid, Source: source, Alias: judgeAlias, simulation: r, Provider: r.review.Model.Provider, Model: r.review.Model.Model})
	if e != nil {
		return fmt.Errorf("start judge: %w", e)
	}
	defer func() {
		m := r.s.runtimeAgentMetrics(clone, r.start)
		r.report.Tokens += m.TokensIn + m.TokensOut
		r.report.CostUSD += m.CostUSD
		r.report.CostUnknown = r.report.CostUSD == 0 && r.report.Tokens > 0
		r.report.Turns += m.LLMCalls
		if q := r.report.Quality; q != nil {
			q.Tokens, q.CostUSD = m.TokensIn+m.TokensOut, m.CostUSD
			q.Provider, q.Model = m.Provider, m.Model
		}
		r.callers.Delete(clone.AgentID)
		r.env.StopAgent(clone.AgentID)
	}()
	a, e := r.s.store.GetAgentByID(clone.AgentID)
	if e != nil {
		return e
	}
	r.reviewing.Store(true)
	defer r.reviewing.Store(false)
	if _, e = r.s.sendTrackedAgentEvent(r.ctx, a, 0, "review-"+r.id+"-"+generateID(), "main", evidence); e != nil {
		return e
	}
	run, e := r.s.waitRuntimeAgent(r.ctx, clone, sdk.RuntimeAgentWaitRequest{ThreadID: "main", RequireActivity: true, MaxTurns: 3, IdleSeconds: 1, PostToolIdleSeconds: 1})
	if e != nil {
		return e
	}
	if q := r.submittedReview.Load(); q != nil {
		log.Printf("simulation %s judge submitted review via %s", r.id, submitReviewTool)
		r.report.Quality = q
		return nil
	}
	if run.Status != "completed" {
		return invalidRoute("the judge did not complete its review")
	}
	messages, _, _, e := r.s.runtimeAgentMessages(r.ctx, clone, "main", 0, 0, true)
	if e != nil {
		return e
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		if text := strings.TrimSpace(messages[i].text()); text != "" {
			r.report.Quality, e = parseReview(text, r.review.Policy)
			return e
		}
	}
	return invalidRoute("the judge gave no verdict")
}
