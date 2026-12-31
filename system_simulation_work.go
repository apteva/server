package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Work, owner requests, permissions, triggers and budgets run through the same
// Server code in a simulation as live. This file only plays the outside world:
// the owner, the clock and usage that has already happened.

const (
	blockedDenied   = "denied"
	blockedApproval = "approval"
)

func (r *simulationRun) toolRules(capability string) toolRules {
	if v, ok := r.rules.Load(capability); ok {
		return v.(toolRules)
	}
	t, err := r.s.capabilityRules(r.uid, r.pid, anyMember(r.st.Doc, capability, systemAgentBindingMap(r.st.Doc)[capability]))
	if err != nil {
		// Rules that name a tool still work without the live definition.
		t = toolRules{name: capability}
	}
	r.rules.Store(capability, t)
	return t
}

// gate applies the permissions of the tested definition to a simulated call.
func (r *simulationRun) gate(alias, capability, tool string, args map[string]any) (string, error) {
	p, ok := r.st.Doc.Agents[alias].Permissions[capability]
	t := r.toolRules(capability)
	if !ok && !t.tool(tool).HumanApproval {
		return "", nil
	}
	effect, err := t.reviewEffect(p, r.st.Rows[alias].ID, "main", tool, args)
	if err != nil {
		return blockedDenied, invalidRoute(err.Error())
	}
	switch effect {
	case "deny":
		return blockedDenied, deniedTool(tool)
	case "ask":
		_, err = r.s.requireApproval(r.ctx, r.pid, interactionActor{sim: r, agent: r.st.Rows[alias], thread: "main"}, t, p.Approver, tool, args)
		if err != nil {
			return blockedBy(err), err
		}
	}
	return "", nil
}

// blockedBy tells a call that waits for the owner from one that is refused.
func blockedBy(err error) string {
	var e routeError
	if errors.As(err, &e) && e.status == http.StatusConflict {
		return blockedApproval
	}
	return blockedDenied
}

// recordGate keeps the calls that sandbox apps got or did not get.
func (r *simulationRun) recordGate(agent int64, name string, args map[string]any, err error) {
	call := simulatedCall{agent: r.st.alias(agent), name: name, args: visibleArguments(args)}
	if err != nil {
		call.result, call.blocked = truncateText(err.Error(), maxReportedValue), blockedBy(err)
	}
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	r.calls = append(r.calls, call)
}

// scriptedCapability finds the capability that a scripted tool name belongs to.
func (r *simulationRun) scriptedCapability(alias, name string) (string, string) {
	m := r.c.Mocks[name]
	best := m.Capability
	if best == "" {
		for _, k := range r.st.Doc.Agents[alias].Capabilities {
			if strings.HasPrefix(name, k+"_") && len(k) > len(best) {
				best = k
			}
		}
	}
	// Permission rules use the name that the app or connection declares.
	for _, t := range r.toolRules(best).tools {
		if t.Name == name || best+"_"+t.Name == name {
			return best, t.Name
		}
	}
	return best, strings.TrimPrefix(name, best+"_")
}

// scriptTool runs one scripted call. A held or denied call is a result to
// check, not an error of the script.
func (r *simulationRun) scriptTool(step spec.ScriptStep, execution string) error {
	if r.scriptedTool(step.Agent, step.Tool) {
		capability, tool := r.scriptedCapability(step.Agent, step.Tool)
		if blocked, err := r.gate(step.Agent, capability, tool, step.Input); blocked != "" {
			r.fixtureMu.Lock()
			defer r.fixtureMu.Unlock()
			r.calls = append(r.calls, simulatedCall{agent: step.Agent, name: step.Tool, args: step.Input, result: truncateText(err.Error(), maxReportedValue), blocked: blocked})
			return r.toolEvents(step.Agent, step.Tool, execution, true)
		}
	}
	_, err := r.mock(step.Agent, step.Tool, execution, false, step.Input)
	return err
}

func (r *simulationRun) toolEvents(alias, name, execution string, failed bool) error {
	var events []TelemetryEvent
	for _, kind := range []string{"tool.call", "tool.result"} {
		events = append(events, TelemetryEvent{ID: generateID(), AgentID: r.st.Rows[alias].ID, ThreadID: "main", Time: time.Now().UTC(), Type: kind, Data: json.RawMessage(systemJSON(map[string]any{"name": name, "execution_id": execution, "success": !failed, "is_error": failed}))})
	}
	return r.s.store.InsertTelemetry(events)
}

// ownerRequest finds the oldest open request that an input answers.
func (r *simulationRun) ownerRequest(in spec.ScenarioInput) (interactionRow, bool) {
	row := r.st.Rows[r.destination(in)]
	if row == nil {
		return interactionRow{}, false
	}
	open, err := r.s.store.ownerRequests(r.ctx, r.pid, r.id, row.ID)
	if err != nil {
		return interactionRow{}, false
	}
	for _, x := range open {
		if in.Kind == "answer" && x.Approval == nil {
			return x, true
		}
		if in.Kind == "approval" && x.Approval != nil {
			names := []string{x.Approval.Tool, x.Approval.Capability + "_" + x.Approval.Tool}
			for capability, b := range systemAgentBindingMap(r.st.Doc) {
				if b.Name == x.Approval.Capability {
					names = append(names, capability+"_"+x.Approval.Tool)
				}
			}
			if slices.Contains(names, in.Topic) {
				return x, true
			}
		}
	}
	return interactionRow{}, false
}

func (r *simulationRun) answerInput(in spec.ScenarioInput) (spec.Interaction, bool, error) {
	x, ok := r.ownerRequest(in)
	if !ok {
		return spec.Interaction{}, false, nil
	}
	reply, err := r.s.answerOwner(r.ctx, r.pid, interactionActor{sim: r, user: r.uid}, spec.Answer{ID: x.ID, Decision: in.Decision, Message: in.Message}, false)
	return reply, true, err
}

// peopleBlock reports whether time alone cannot finish the run, because every
// open exchange waits for the owner or for something that an agent named.
func (r *simulationRun) peopleBlock() bool {
	list, err := r.s.store.listWork(r.ctx, r.pid, workFilter{run: r.id, open: true, now: r.env.clock.Now()})
	if err != nil {
		return false
	}
	open, err := r.s.store.ownerRequests(r.ctx, r.pid, r.id, 0)
	if err != nil {
		return false
	}
	asks := map[int64]bool{}
	for _, x := range open {
		asks[x.SenderID] = true
	}
	blocked := len(open) > 0
	for _, w := range list.Items {
		switch {
		case w.Problem != "":
		case w.Status == spec.WorkWaiting || asks[w.OwnerID] || w.Requester == spec.Owner:
			blocked = true // Work that was agreed on in a chat goes on after the scenario.
		case w.RequesterID != 0:
			return false
		}
	}
	for _, x := range r.report.Trace {
		if x.Status == "pending" && x.RecipientID != 0 && x.Action == "request" {
			if !asks[x.RecipientID] {
				return false
			}
			blocked = true
		}
	}
	return blocked
}

// openQuestions names what the run still waited for when it ended.
func (r *simulationRun) openQuestions() []string {
	out := r.unanswered()
	open, err := r.s.store.ownerRequests(context.Background(), r.pid, r.id, 0)
	if err != nil {
		return out
	}
	for _, x := range open {
		if x.Approval != nil {
			out = append(out, x.From+" for "+x.Approval.Tool)
		} else {
			out = append(out, x.From+" asked: "+truncateText(x.workTitle(), 80))
		}
	}
	return out
}

// expectsWaiting reports whether open work or an open question is the result
// under test.
func (r *simulationRun) expectsWaiting() bool {
	return r.expectsApproval() || slices.ContainsFunc(r.c.Expect, func(a spec.Expectation) bool {
		return a.Work != nil && !spec.WorkFinal(a.Work.Status) || a.AgentRequested != nil && r.st.Doc.IsPerson(a.AgentRequested.To) || a.BudgetReached != nil && a.BudgetReached.Percent >= 100
	})
}

func (r *simulationRun) evaluateWork(c *spec.WorkCheck) (string, bool, string) {
	label := c.Owner + " has " + c.Status + " work"
	if c.Title != "" {
		label += " \"" + c.Title + "\""
	}
	if c.Progress != "" {
		label += " with progress \"" + c.Progress + "\""
	}
	if c.File != "" {
		label += " with a file \"" + c.File + "\""
	}
	list, err := r.s.store.listWork(context.Background(), r.pid, workFilter{run: r.id, now: r.env.clock.Now()})
	if err != nil {
		return label, false, "Work is unavailable"
	}
	var seen []string
	for _, w := range list.Items {
		if w.Owner != c.Owner || c.Title != "" && !strings.Contains(strings.ToLower(w.Title), strings.ToLower(c.Title)) {
			continue
		}
		if w.Status == c.Status {
			if !spec.HasFile(w.ResultFiles, c.File) {
				seen = append(seen, "\""+w.Title+"\" has no such file")
				continue
			}
			if c.Progress == "" || slices.ContainsFunc(w.Progress, func(p spec.Progress) bool {
				return strings.Contains(strings.ToLower(p.Message), strings.ToLower(c.Progress))
			}) {
				return label, true, ""
			}
			seen = append(seen, "\""+w.Title+"\" has no such progress")
			continue
		}
		seen = append(seen, "\""+w.Title+"\" is "+w.Status)
	}
	if len(seen) == 0 {
		return label, false, "No such work item"
	}
	return label, false, strings.Join(seen, ". ")
}

type simulatedBudget struct {
	extra         int
	warned, asked bool
}

func (r *simulationRun) extendBudget(agent int64) {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	if v := r.budgets[agent]; v != nil {
		*v = simulatedBudget{extra: v.extra + 1}
	}
}

// tellReleased gives simulated agents the notice that live agents get.
func (r *simulationRun) tellReleased(q budgetRequest) error {
	for _, b := range projectBudgets(r.st) {
		if b.agent != q.agent {
			continue
		}
		for _, id := range b.members {
			if r.standIn(r.st.alias(id)) {
				continue
			}
			if err := r.s.budgetNotice(r.ctx, r.pid, r.id, r.st, id, fmt.Sprintf("%d-%d-released", b.agent, q.extra), budgetReleased); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *simulationRun) budgetUse(b budgetScope) (spec.Usage, map[int64]spec.Usage) {
	var total spec.Usage
	each := map[int64]spec.Usage{}
	for _, id := range b.members {
		alias := r.st.alias(id)
		u, used := r.c.Usage[alias], r.used[alias]
		u.CostUSD += used.CostUSD
		u.Tokens += used.Tokens
		each[id] = u
		total.CostUSD += u.CostUSD
		total.Tokens += u.Tokens
	}
	return total, each
}

// checkBudgets gives the warnings and questions that live budgets give. The
// run itself is limited by its own limits, so no process is paused.
func (r *simulationRun) checkBudgets() error {
	if r.mode == "fixture" {
		return nil
	}
	now := r.env.clock.Now()
	for _, b := range projectBudgets(r.st) {
		r.fixtureMu.Lock()
		if r.budgets == nil {
			r.budgets = map[int64]*simulatedBudget{}
		}
		if r.budgets[b.agent] == nil {
			r.budgets[b.agent] = &simulatedBudget{}
		}
		v := r.budgets[b.agent]
		state := *v
		r.fixtureMu.Unlock()
		used, each := r.budgetUse(b)
		percent := b.Percent(used, state.extra)
		if percent >= budgetWarning && !state.warned {
			for _, id := range b.members {
				if r.standIn(r.st.alias(id)) {
					continue
				}
				if err := r.s.budgetNotice(r.ctx, r.pid, r.id, r.st, id, fmt.Sprintf("%d-%d", b.agent, state.extra), b.warning(used, percent, state.extra)); err != nil {
					return err
				}
			}
			state.warned = true
		}
		if percent >= 100 && !state.asked {
			asker := slices.MaxFunc(b.members, func(x, y int64) int { return b.Percent(each[x], 0) - b.Percent(each[y], 0) })
			if err := r.s.askBudget(r.ctx, r.pid, interactionActor{sim: r}, r.st, b, asker, used, budgetState{Start: b.Start(now).Format(time.RFC3339), Extra: state.extra}); err != nil {
				return err
			}
			state.asked = true
		}
		r.fixtureMu.Lock()
		*v = state
		r.fixtureMu.Unlock()
	}
	return nil
}

func (r *simulationRun) evaluateBudget(c *spec.BudgetCheck) (string, bool, string) {
	label := fmt.Sprintf("%s used at least %d%% of its budget", c.Agent, c.Percent)
	for _, b := range projectBudgets(r.st) {
		if b.alias == c.Agent {
			used, _ := r.budgetUse(b)
			percent := b.Percent(used, 0)
			return label, percent >= c.Percent, fmt.Sprintf("Used %d%% of %s", percent, b.Budget.String())
		}
	}
	return label, false, "The agent has no budget"
}

// paused reports whether a live agent would wait for the owner now.
func (r *simulationRun) paused(alias string) bool {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	row := r.st.Rows[alias]
	if row == nil {
		return false
	}
	for _, id := range []int64{row.ID, 0} {
		if v := r.budgets[id]; v != nil && v.asked {
			return true
		}
	}
	return false
}

// tick runs the clock-driven part of the Server after simulated time moved.
func (r *simulationRun) tick() error {
	if r.mode == "fixture" {
		return nil
	}
	return r.s.followWork(r.ctx, handoffScope{sim: r})
}

// scriptWork handles the steps that manage work.
func (r *simulationRun) scriptWork(step spec.ScriptStep, parent spec.Interaction) (*spec.Interaction, error) {
	in := spec.WorkUpdate{ID: parent.ID, Action: step.Action, Reason: step.Message, Until: step.Until, Due: step.Due}
	if step.Action == "accept" {
		in.ID, in.Title = "", step.Title
	}
	w, err := r.s.updateWork(r.ctx, r.pid, interactionActor{sim: r, agent: r.st.Rows[step.Agent], thread: "main"}, in)
	if err != nil {
		return nil, err
	}
	x, err := r.s.store.openItem(r.pid, w.ID)
	return &x.Interaction, err
}
