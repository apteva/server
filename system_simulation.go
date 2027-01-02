package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// One worker owns the report and mutable script state. Core handlers can
// read the resolved participants only after ready is published.
type simulationRun struct {
	reviewing       atomic.Bool
	submittedReview atomic.Pointer[spec.QualityResult]
	review          *reviewPlan
	s               *Server
	id, pid, mode   string
	uid             int64
	st              *systemState
	c               spec.Scenario
	ctx             context.Context
	cancel          context.CancelFunc
	start           time.Time
	env             *Environment
	ready           atomic.Bool
	evidence        chan spec.FixtureEvidence
	submitted       atomic.Bool
	proof           spec.FixtureEvidence
	report          spec.SimulationRun
	subs            map[string][]string
	allowed         map[string][]string
	callers         sync.Map
	fixtureMu       sync.Mutex
	marks           []scenarioMark
	bus             *AppEventBus
	consumed        map[string]bool
	approvals       map[string]int
	memory          *frozenMemory
	servers         map[string]*simulatedServer
	// Tool state below is written by request handlers under fixtureMu.
	calls     []simulatedCall
	unmocked  []string
	mockNames map[string]string
	answered  map[string]int
	budgets   map[int64]*simulatedBudget
	rules     sync.Map
	used      map[string]spec.Usage
}

func (a interactionActor) routing(s *Server, pid string) (*systemState, error) {
	if a.sim == nil {
		return s.store.deliveryState(pid)
	}
	if a.sim.pid != pid || !a.sim.ready.Load() || a.sim.ctx.Err() != nil {
		return nil, deniedRoute()
	}
	return a.sim.st, nil
}
func (r *simulationRun) scope(agent string) error {
	d := &r.st.Doc
	r.st.Rows = map[string]*Agent{}
	var selected []string
	if scope := r.c.Scope; scope != nil {
		selected = scope.Agents
		if scope.Group != "" {
			selected = d.Groups[scope.Group].Agents
		}
		for k, sub := range scope.Substitutes {
			r.subs[k] = append([]string{}, sub.Replies...)
		}
	}
	if agent != "" {
		if len(selected) > 0 && !slices.Contains(selected, agent) {
			return invalidRoute("agent outside scenario scope")
		}
		selected = []string{agent}
		r.c.Input.Agent = agent
		r.c.Input.Interface = ""
	}
	for k := range d.Agents {
		if len(selected) > 0 && !slices.Contains(selected, k) && r.subs[k] == nil {
			delete(d.Agents, k)
		}
	}
	if len(d.Agents) > 64 {
		return invalidRoute("select at most 64 participants")
	}
	for _, in := range append([]spec.ScenarioInput{r.c.Input}, r.c.Timeline...) {
		target := r.destination(in)
		if target == "" {
			return invalidRoute("input needs an active agent in scope")
		}
		for _, k := range []string{target, in.From} {
			if k != "" {
				if _, ok := d.Agents[k]; !ok || r.subs[k] != nil {
					return invalidRoute("input participant outside active scope")
				}
			}
		}
	}
	pruneSystemRefs(d)
	if r.mode == "scripted" {
		for _, step := range r.c.Script {
			if _, ok := d.Agents[step.Agent]; !ok || r.subs[step.Agent] != nil {
				return invalidRoute("script actor outside active scope")
			}
		}
	}
	return nil
}
func (r *simulationRun) createEnvironment() error {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if r.mode == "fixture" {
		now = r.start
	}
	if r.c.Clock != "" {
		now, _ = time.Parse(time.RFC3339, r.c.Clock)
	}
	cfg := EnvironmentSpec{ID: "rt_env_" + strings.ToLower(rand.Text()), ProjectID: r.pid, CreatorUserID: r.uid, GatewayURL: "http://127.0.0.1:" + r.s.port, NetworkMode: EdgeBlock, IntegrationMode: "mock", Clock: &sdk.RuntimeClockSpec{Mode: "manual", InitialTime: &now}, SourceInstallIDs: map[string]int64{}}
	if r.mode == "sandbox" {
		var ids []int64
		for key, a := range r.st.Doc.Agents {
			if r.subs[key] != nil {
				continue
			}
			for _, binding := range systemAgentBindings(r.st.Doc, key, a) {
				if binding.Type != "app" {
					// Served from the scenario's mocks, see prepareTools.
					continue
				}
				install, e := r.s.resolveSystemBinding(r.uid, r.pid, binding)
				if e != nil {
					return invalidRoute("unavailable sandbox app binding")
				}
				if prior := cfg.SourceInstallIDs[binding.Name]; prior != 0 && prior != install {
					return invalidRoute("ambiguous app binding")
				}
				cfg.SourceInstallIDs[binding.Name] = install
				ids = append(ids, install)
				r.allowed[key] = append(r.allowed[key], binding.Name)
			}
		}
		dirs, e := r.s.environmentAppSrcDirsForInstalls(r.pid, ids)
		if e != nil {
			return invalidRoute("sandbox app sources unavailable")
		}
		cfg.AppSrcDirs = dirs
	}
	var e error
	if snapshot := r.c.Snapshot; snapshot != "" {
		if strings.ContainsAny(snapshot, "/\\") || strings.Contains(snapshot, "..") {
			return deniedRoute()
		}
		m, err := r.s.environments.Snapshots().Get(snapshot)
		if err != nil || m.ProjectID != r.pid || m.OwnerInstallID != 0 || len(m.Subscriptions) != 0 || len(m.ManagedMCPs) != 0 || len(m.IntegrationSimulations) != 0 {
			return deniedRoute()
		}
		for _, app := range m.Apps {
			if cfg.SourceInstallIDs[app] == 0 || m.SourceInstallIDs[app] != cfg.SourceInstallIDs[app] {
				return deniedRoute()
			}
		}
		r.env, e = r.s.environments.CreateFromSnapshot(cfg, snapshot)
	} else {
		r.env, e = r.s.environments.Create(cfg)
	}
	if e != nil {
		return fmt.Errorf("create simulation environment: %w", e)
	}
	if len(r.c.Seeds) > 0 {
		var calls []SeedCall
		for _, seed := range r.c.Seeds {
			if cfg.SourceInstallIDs[seed.App] == 0 {
				return deniedRoute()
			}
			calls = append(calls, SeedCall{App: seed.App, Tool: seed.Tool, Input: seed.Input})
		}
		if _, e = r.s.ExecuteSeedPlan(r.env, calls); e != nil {
			return invalidRoute("could not seed sandbox apps")
		}
	}
	return nil
}
func (r *simulationRun) spawn(key string) error {
	a := r.st.Doc.Resolve(key)
	scripted := r.mode == "scripted" || r.subs[key] != nil
	model := systemAgentModel(r.st.Doc, a)
	if !scripted && a.Model != "" && model.Provider == "" {
		return invalidRoute("missing model binding")
	}
	source := &Agent{Name: key, ProjectID: r.pid, Directive: a.Instructions, Mode: a.Mode, Config: "{}", Proactivity: defaultAgentProactivity}
	if a.Proactivity != nil {
		source.Proactivity = *a.Proactivity
	}
	clone, e := r.s.SpawnAgentInEnvironment(r.env, EnvironmentAgentSpec{UserID: r.uid, Source: source, Alias: key, Provider: model.Provider, Model: model.Model, simulation: r, scripted: scripted})
	if e != nil {
		return fmt.Errorf("spawn simulation participant: %w", e)
	}
	id := clone.AgentID
	row, e := r.s.store.GetAgentByID(id)
	if e != nil || row == nil || row.Kind != "environment_agent" || row.ProjectID != r.env.ID {
		return deniedRoute()
	}
	r.st.Rows[key] = row
	r.report.Participants[key] = id
	return nil
}
func (r *simulationRun) standIn(alias string) bool {
	if r.c.Scope == nil {
		return false
	}
	_, ok := r.c.Scope.Substitutes[alias]
	return ok
}
func (r *simulationRun) Deliver(ctx context.Context, a *Agent, id, thread string, message any) (*sdk.AgentEventReceipt, error) {
	if a.ProjectID != r.env.ID || a.Kind != "environment_agent" {
		return nil, deniedRoute()
	}
	if r.standIn(r.st.alias(a.ID)) || r.mode == "scripted" {
		return &sdk.AgentEventReceipt{Accepted: true, ExecutionID: "sim_" + id, SourceEventID: id, ThreadID: thread}, nil
	}
	return (coreInteractionTransport{r.s}).Deliver(ctx, a, id, thread, message)
}
func (r *simulationRun) persist() bool {
	r.report.UpdatedAt = systemNow()
	if _, e := r.s.store.dbExec("UPDATE system_simulations SET status=?,report=? WHERE id=? AND project_id=?", r.report.Status, systemJSON(r.report), r.id, r.pid); e != nil {
		log.Printf("simulation %s persistence failed: %v", r.id, e)
		return false
	}
	if r.s.appBus != nil {
		r.s.appBus.Publish("apteva-server", r.pid, 0, spec.SimulationTopic, json.RawMessage(systemJSON(map[string]any{"id": r.id, "status": r.report.Status, "turns": r.report.Turns})))
	}
	return true
}
func (r *simulationRun) run() {
	defer r.s.simulations.Delete(r.id)
	defer r.cancel()
	defer func() {
		if p := recover(); p != nil {
			log.Printf("simulation %s panic: %v", r.id, p)
			r.report.Status = "error"
			r.report.Error = "simulation execution failed"
			r.report.Passed = false
		}
		r.ready.Store(false)
		if r.env != nil {
			r.s.environments.Destroy(r.env.ID)
		}
		if r.persist() {
			r.dropMessages()
		}
	}()
	r.persist()
	e := r.execute()
	r.ready.Store(false)
	if r.env != nil {
		if err := r.collect(); err != nil && e == nil {
			e = err
		}
		if e == nil {
			e = r.score()
		}
	}
	if r.ctx.Err() != nil {
		e = r.ctx.Err()
	}
	if e != nil {
		r.report.Status = "error"
		var problem routeError
		switch {
		case errors.Is(e, context.Canceled):
			r.report.Status = "cancelled"
			r.report.Error = "cancelled"
		case errors.Is(e, context.DeadlineExceeded):
			r.report.Status = "timed_out"
			r.report.Error = "duration limit exceeded"
		case errors.As(e, &problem):
			r.report.Error = e.Error()
		default:
			log.Printf("simulation %s: %v", r.id, e)
			r.report.Error = "simulation runtime failed"
		}
		r.report.Passed = false
	}
}
func (r *simulationRun) execute() error {
	if e := r.ctx.Err(); e != nil {
		return e
	}
	if e := r.createEnvironment(); e != nil {
		return e
	}
	if r.mode == "fixture" {
		// External participants are never attached to the environment or its cleanup.
		return r.playInputs()
	}
	r.prepareTools()
	var keys []string
	for k := range r.st.Doc.Agents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if e := r.ctx.Err(); e != nil {
			return e
		}
		if e := r.spawn(key); e != nil {
			return e
		}
	}
	r.ready.Store(true)
	return r.playInputs()
}
func (r *simulationRun) history(agent int64, trace, conversation string) ([]spec.Interaction, error) {
	rows, e := r.s.store.dbQuery("SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND json_extract(envelope,'$.simulation_id')=? ORDER BY seq LIMIT 1001", r.pid, r.id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []spec.Interaction
	for rows.Next() {
		x, e := scanInteraction(rows)
		if e != nil {
			return nil, e
		}
		if conversation != "" && x.Conversation != conversation {
			continue
		}
		if (agent == 0 || x.SenderID == agent || x.RecipientID == agent) && (trace == "" || x.TraceID == trace) {
			out = append(out, x.Interaction)
		}
	}
	if len(out) > 1000 {
		return nil, invalidRoute("interaction limit exceeded")
	}
	return out, rows.Err()
}
func (r *simulationRun) substitute(x spec.Interaction) (*spec.Interaction, error) {
	replies, ok := r.subs[x.To]
	if ok && r.c.Scope.Substitutes[x.To].Silent {
		// It accepts the message and ends its turn without an answer.
		_, e := r.s.store.dbExec(`UPDATE system_interactions SET lifecycle=?,status=CASE status WHEN 'delivered' THEN 'settled' ELSE status END,updated_at=?
 WHERE id=? AND lifecycle='' AND status IN ('pending','delivered')`, sdk.AgentEventSettled, systemNow(), x.ID)
		return nil, e
	}
	if !ok || x.Status != "pending" && !r.awaitsResult(x) {
		return nil, nil
	}
	if len(replies) == 0 {
		return nil, invalidRoute("missing substitute reply for " + x.To)
	}
	r.subs[x.To] = replies[1:]
	data, e := r.s.interact(r.ctx, r.pid, interactionActor{sim: r, agent: r.st.Rows[x.To]}, spec.Input{Action: "reply", Parent: x.ID, Message: replies[0], Data: r.c.Scope.Substitutes[x.To].Data, Key: "sub-" + x.ID})
	if e != nil {
		return nil, e
	}
	return &data[0], nil
}

// work lists the items of this run, oldest first.
func (r *simulationRun) work() ([]spec.WorkItem, error) {
	var out []spec.WorkItem
	f := workFilter{run: r.id, now: r.env.clock.Now()}
	for {
		page, e := r.s.store.listWork(context.Background(), r.pid, f)
		if e != nil {
			return nil, e
		}
		out = append(out, page.Items...)
		if f.before = page.Next; f.before == "" {
			slices.Reverse(out)
			return out, nil
		}
	}
}

// awaitsResult reports whether a message handed over work that is still open.
func (r *simulationRun) awaitsResult(x spec.Interaction) bool {
	if x.WorkID == "" || x.Status != "delivered" && x.Status != "settled" || !(interactionRow{Interaction: x}).handsOver() {
		return false
	}
	w, e := r.s.store.work(r.pid, x.WorkID)
	return e == nil && w.message == x.ID && !spec.WorkFinal(w.Status)
}
func (r *simulationRun) script(n int, ids, latest map[string]spec.Interaction) error {
	for i, step := range r.c.Script {
		if max(1, step.AfterInput) != n {
			continue
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		r.report.Turns++
		if e := r.budget(); e != nil {
			return e
		}
		parent := latest[step.Agent]
		if step.Parent != "" {
			parent = ids[step.Parent]
		}
		if step.Action != "advance" && r.paused(step.Agent) {
			return invalidRoute(step.Agent + " reached its budget and waits for the owner. Add an answer input before its next step")
		}
		switch step.Action {
		case "advance":
			d, _ := time.ParseDuration(step.Duration)
			if _, e := r.env.clock.Advance(r.env.clock.Now().Add(d)); e != nil {
				return e
			}
			r.mark(n)
			if e := r.tick(); e != nil {
				return e
			}
		case "wait", "cancel", "accept", "progress":
			x, e := r.scriptWork(step, parent)
			if e != nil {
				return e
			}
			if step.ID != "" {
				ids[step.ID] = *x
			}
			if step.Action == "accept" {
				latest[step.Agent] = *x
			}
		case "tool", "approval":
			if parent.To != step.Agent {
				return deniedRoute()
			}
			if step.Action == "tool" {
				if e := r.scriptTool(step, parent.ExecutionID); e != nil {
					return e
				}
			} else if _, e := r.mock(step.Agent, step.Tool, parent.ExecutionID, true, step.Input); e != nil {
				return e
			}
		default:
			files := r.scenarioFiles(step.Files)
			data, e := r.s.interact(r.ctx, r.pid, interactionActor{sim: r, agent: r.st.Rows[step.Agent], files: files}, spec.Input{Files: fileRefs(files), Action: step.Action, Parent: parent.ID, To: step.To, Group: step.Group, Message: step.Message, Outcome: step.Outcome, Data: step.Data, Title: step.Title, Due: step.Due, Key: fmt.Sprintf("step-%d", i)})
			if e != nil {
				// In a saved suite a denied handoff is a reproducible failure.
				// Keep it as a critical check so a repair can be compared with
				// the blocked baseline. Infrastructure errors still abort.
				if (r.report.EvaluationID != "" || r.report.ProposalID != "") && errors.Is(e, deniedRoute()) && (step.Action == "send" || step.Action == "request" || step.Action == "delegate" || step.Action == "publish") {
					r.report.Checks = append(r.report.Checks, spec.Check{Name: fmt.Sprintf("Permit %s from %s to %s", step.Action, step.Agent, step.To+step.Group), Critical: true, Detail: e.Error()})
					return nil
				}
				return e
			}
			for _, x := range data {
				if step.ID != "" {
					ids[step.ID] = x
				}
				latest[x.To] = x
				reply, e := r.substitute(x)
				if e != nil {
					return e
				}
				if reply != nil {
					latest[reply.To] = *reply
				}
			}
		}
	}
	return nil
}
func (r *simulationRun) budget() error {
	l := r.c.Limits
	if l == nil {
		return nil
	}
	if l.Turns > 0 && r.report.Turns > l.Turns || l.Tokens > 0 && r.report.Tokens > l.Tokens || l.CostCents > 0 && 100*r.report.CostUSD > float64(l.CostCents) {
		return invalidRoute("simulation budget exceeded")
	}
	return nil
}
func (r *simulationRun) wait(next *spec.ScenarioInput) error {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	relay := NewAgentEventLifecycleService(r.s)
	last, idle := time.Time{}, time.Time{}
	for {
		select {
		case <-r.ctx.Done():
			return r.ctx.Err()
		case <-tick.C:
		}
		for alias, a := range r.st.Rows {
			if _, ok := r.subs[alias]; !ok {
				_, _ = relay.relayAgentTransitions(r.ctx, a)
			}
		}
		if e := r.collect(); e != nil {
			return e
		}
		if e := r.budget(); e != nil {
			return e
		}
		if e := r.checkBudgets(); e != nil {
			return e
		}
		done, settled := true, true
		for _, x := range r.report.Trace {
			if x.Status == "unknown" || x.Status == "failed" {
				return nil
			}
			if _, sub := r.subs[x.To]; sub {
				if _, e := r.substitute(x); e != nil {
					return e
				}
			} else if x.RecipientID > 0 && (x.ExecutionID != "" || x.Status == "delivering") && x.Lifecycle != sdk.AgentEventSettled && x.Lifecycle != sdk.AgentEventError {
				done, settled = false, false
			}
			if x.Status == "delivering" || x.Status == "pending" {
				done = false
			}
		}
		for _, w := range r.report.Work {
			done = done && (spec.WorkFinal(w.Status) || w.Problem != "")
		}
		if open, e := r.s.store.ownerRequests(r.ctx, r.pid, r.id, 0); e != nil {
			return e
		} else if len(open) > 0 {
			done = false
		}
		if done || next != nil && next.Kind == "approval" && r.pendingApproval(*next, false) {
			return nil
		}
		if settled && next != nil && (next.Kind == "approval" || next.Kind == "answer") {
			if _, ok := r.ownerRequest(*next); ok {
				return nil
			}
		}
		if settled && len(r.unanswered()) == 0 && (r.mode == "simulated" || r.mode == "sandbox") {
			if e := r.s.followUpHandoffs(r.ctx, handoffScope{sim: r, idle: simulatedHandoffIdle}); e != nil {
				return e
			}
		}
		// Every agent is idle and waits for a decision that no input gives.
		// More time cannot change the result, so score what happened.
		if !settled || len(r.unanswered()) == 0 && !r.peopleBlock() {
			idle = time.Time{}
		} else if idle.IsZero() {
			idle = time.Now()
		} else if time.Since(idle) > 3*time.Second {
			return nil
		}
		if time.Since(last) > time.Second {
			r.persist()
			last = time.Now()
		}
	}
}
