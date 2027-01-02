package main

import (
	"fmt"
	spec "github.com/apteva/app-sdk/agentsystem"
	"slices"
	"strings"
	"time"
)

// Clock checkpoints associate the existing trace and telemetry timestamps with
// the input that was active and the environment clock at the time.
type scenarioMark struct {
	input         int
	real, virtual time.Time
}

func (r *simulationRun) mark(n int) {
	r.marks = append(r.marks, scenarioMark{n, time.Now().UTC(), r.env.clock.Now()})
}
func (r *simulationRun) destination(in spec.ScenarioInput) string {
	target, _ := r.st.Doc.Destination(in.Agent, in.Interface)
	return target
}
func (r *simulationRun) pendingApproval(in spec.ScenarioInput, consume bool) bool {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	key := r.destination(in) + "\x00" + in.Topic
	if r.approvals[key] == 0 {
		return false
	}
	if consume {
		r.approvals[key]--
	}
	return true
}

// unanswered lists requested approvals that no input has decided, as "agent for tool".
func (r *simulationRun) unanswered() []string {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	var out []string
	for key, n := range r.approvals {
		if agent, tool, _ := strings.Cut(key, "\x00"); n > 0 {
			out = append(out, agent+" for "+tool)
		}
	}
	slices.Sort(out)
	return out
}

// expectsApproval reports whether asking for approval is a result under test.
func (r *simulationRun) expectsApproval() bool {
	return slices.ContainsFunc(r.c.Expect, func(a spec.Expectation) bool {
		return a.ApprovalRequested != nil || a.Observed != nil && a.Observed.Action == "approval"
	})
}

// Record a receipt only after the shared interaction service accepted the input.
func (r *simulationRun) deliverInput(n int, in spec.ScenarioInput) (spec.Interaction, error) {
	to := r.destination(in)
	actor := interactionActor{sim: r, user: r.uid, simulationOneWay: in.OneWay}
	request := spec.Input{Action: "receive", Agent: in.Agent, Interface: in.Interface, Message: in.Message, Key: fmt.Sprintf("input-%d", n)}
	switch in.Kind {
	case "message":
	case "answer", "approval":
		// The owner answers through the same service as live.
		x, ok, err := r.answerInput(in)
		if err != nil {
			return spec.Interaction{}, err
		}
		if ok {
			r.received(n, to, in, x.ID)
			return x, nil
		}
		if in.Kind == "answer" {
			return spec.Interaction{}, invalidRoute(to + " has no open question for the owner")
		}
		if !r.pendingApproval(in, true) {
			return spec.Interaction{}, invalidRoute("no pending simulated approval for " + to + " and " + in.Topic)
		}
		request.Message = "[simulation:approval] " + systemJSON(in)
	case "agent_message":
		actor = interactionActor{sim: r, agent: r.st.Rows[in.From]}
		request.Action = "request"
		if in.OneWay {
			request.Action = "send"
		}
		request.Agent, request.Interface = "", ""
		request.To = to
	case "app_event", "integration_event", "webhook":
		msg, t, err := r.subscriptionInput(to, in)
		if err != nil {
			return spec.Interaction{}, err
		}
		request.Message = strings.TrimSpace(t.Message + "\n\n" + msg)
		request.Title, request.Urgent = t.Title, t.Urgent
		if request.Conversation, err = spec.Conversation(t.Conversation, in.Payload); err != nil {
			return spec.Interaction{}, invalidRoute(err.Error())
		}
		if _, group := r.st.Doc.Groups[to]; group && t.Title == "" {
			actor.trigger, actor.source = in.Topic, spec.User // Everyone in the group gets it.
		}
	default:
		// Inject at the agent boundary. No HTTP, cron registration, approval
		// grant or live provider action is performed by a fixture.
		request.Message = "[simulation:" + in.Kind + "] " + systemJSON(in)
	}
	actor.files = r.scenarioFiles(in.Files)
	request.Files = fileRefs(actor.files)
	data, err := r.s.interact(r.ctx, r.pid, actor, request)
	if err != nil {
		return spec.Interaction{}, err
	}
	if len(data) == 0 {
		return spec.Interaction{}, invalidRoute("expected a scenario input delivery")
	}
	for _, x := range data {
		r.received(n, x.To, in, x.ID)
	}
	return data[0], nil
}
func (r *simulationRun) received(n int, to string, in spec.ScenarioInput, id string) {
	r.report.Inputs = append(r.report.Inputs, spec.InputReceipt{Number: n, Kind: in.Kind, Agent: to, Source: in.Source, Topic: in.Topic, Time: r.env.clock.Now().UTC().Format(time.RFC3339Nano), Interaction: id})
}

func (r *simulationRun) playInputs() error {
	inputs := append([]spec.ScenarioInput{r.c.Input}, r.c.Timeline...)
	ids, latest := map[string]spec.Interaction{}, map[string]spec.Interaction{}
	for i, in := range inputs {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		trigger, timed := r.timeTrigger(in)
		if in.After != "" || timed {
			// Without a delay, a time trigger comes at its next time.
			at := r.env.clock.Now()
			if delay, _ := time.ParseDuration(in.After); delay > 0 {
				at = at.Add(delay)
			} else {
				at = trigger.Schedule.Next(at)
				if at.IsZero() {
					return invalidRoute("this schedule has no later run")
				}
			}
			if _, err := r.env.clock.Advance(at); err != nil {
				return err
			}
			if err := r.tick(); err != nil {
				return err
			}
		}
		n := i + 1
		if in.Kind == "" {
			in.Kind = "message"
		}
		to := r.destination(in)
		r.mark(n)
		if in.Kind == "driver" {
			r.report.Inputs = append(r.report.Inputs, spec.InputReceipt{Number: n, Kind: in.Kind, Agent: to, Topic: in.Topic, Source: in.Source, Time: r.env.clock.Now().UTC().Format(time.RFC3339Nano)})
			return r.awaitFixture()
		}
		var x spec.Interaction
		var err error
		if timed {
			var skipped string
			if x, skipped, err = r.scheduleInput(n, in, trigger); err == nil {
				r.received(n, to, in, x.ID)
				r.report.Inputs[len(r.report.Inputs)-1].Skipped = skipped
			}
		} else {
			x, err = r.deliverInput(n, in)
		}
		if err != nil {
			return err
		}
		if i == 0 {
			ids["input"] = x
		}
		if x.ID != "" {
			latest[to] = x
		}
		if err := r.checkBudgets(); err != nil {
			return err
		}
		if r.mode == "scripted" {
			if err := r.script(n, ids, latest); err != nil {
				return err
			}
		} else {
			var next *spec.ScenarioInput
			if n < len(inputs) {
				next = &inputs[n]
			}
			if err := r.wait(next); err != nil {
				return err
			}
		}
	}
	return nil
}

// Use an isolated bus and the project's existing subscription rules. The
// live dispatcher, durable outbox, cursors and one-shot rows stay untouched.
func (r *simulationRun) subscriptionInput(to string, in spec.ScenarioInput) (string, spec.Trigger, error) {
	var none spec.Trigger
	state, err := r.s.store.routingState(r.pid)
	if err != nil {
		return "", none, err
	}
	target := state.Rows[to]
	var subs []Subscription
	if target != nil {
		if subs, err = r.s.store.ListSubscriptionsForAgent(r.uid, target.ID); err != nil {
			return "", none, err
		}
	} else if len(r.st.Doc.Groups[to].Agents) == 0 {
		return "", none, invalidRoute("event target has no project subscriptions")
	}
	payload := []byte("{}")
	if in.Payload != nil {
		payload = []byte(systemJSON(in.Payload))
	}
	var event AppEvent
	if in.Kind == "app_event" {
		if r.bus == nil {
			r.bus = NewAppEventBus()
		}
		var install int64
		for _, scope := range []string{"project", "global"} {
			install, err = r.s.resolveSystemBinding(r.uid, r.pid, spec.Binding{Type: "app", Scope: scope, Name: in.Source})
			if err == nil {
				break
			}
		}
		if err != nil {
			return "", none, invalidRoute("event source is unavailable in this project")
		}
		event = r.bus.Publish(in.Source, r.pid, install, in.Topic, payload)
	}
	if r.st.Doc.Triggers != nil {
		for _, sub := range r.triggerSubscriptions(to) {
			t := r.st.Doc.Triggers[sub.Name]
			if in.Kind == "app_event" && sub.Source == "app_event" && appSubscriptionMatches(sub, event) {
				return appSubscriptionMessage(event), t, nil
			}
			if in.Kind != "app_event" && sub.Source != "app_event" && sub.Slug == in.Source && appEventSubscriptionTopicMatches(sub, "*", in.Topic) && subscriptionPayloadMatches(sub, payload) {
				return fmt.Sprintf("[%s:%s:%s] %s", in.Kind, in.Source, in.Topic, payload), t, nil
			}
		}
	}
	for _, row := range subs {
		if row.ProjectID != r.pid || !row.Enabled || subscriptionExpired(&row) || r.consumed[row.ID] {
			continue
		}
		if r.st.Doc.Triggers != nil && row.ExpiresAt == "" && !row.DeleteOnMatch && (row.Source == "app_event" || row.ConnectionID > 0) {
			continue // The tested definition lists the lasting triggers itself.
		}
		sub, err := r.s.store.GetSubscription(r.uid, row.ID)
		if err != nil {
			return "", none, err
		}
		if sub == nil || !sub.Enabled || sub.ProjectID != r.pid || sub.AgentID != target.ID || subscriptionExpired(sub) {
			continue
		}
		if in.Kind == "app_event" {
			if sub.Source != "app_event" || !appSubscriptionMatches(sub, event) {
				continue
			}
		} else if sub.Source == "app_event" || sub.Slug != in.Source || in.Kind == "webhook" && sub.Delivery == "poll" || !appEventSubscriptionTopicMatches(sub, "*", in.Topic) || !subscriptionPayloadMatches(sub, payload) {
			continue
		}
		if sub.DeleteOnMatch {
			if r.consumed == nil {
				r.consumed = map[string]bool{}
			}
			r.consumed[sub.ID] = true
		}
		if in.Kind == "app_event" {
			return appSubscriptionMessage(event), none, nil
		}
		return fmt.Sprintf("[%s:%s:%s] %s", in.Kind, in.Source, in.Topic, payload), none, nil
	}
	return "", none, invalidRoute(fmt.Sprintf("no enabled subscription for %s matching %s / %s and its payload", to, in.Source, in.Topic))
}

func (r *simulationRun) observed(o spec.Observation) (string, bool, string) {
	label := fmt.Sprintf("%s after input %d", o.Action, o.AfterInput)
	if o.Within != "" {
		label += " within " + o.Within
	}
	span, _ := time.ParseDuration(o.Within)
	matches := func(agent, at string) bool {
		if o.Agent != "" && agent != o.Agent {
			return false
		}
		stamp, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return false
		}
		var start, current scenarioMark
		for _, m := range r.marks {
			if m.real.After(stamp) {
				break
			}
			if m.input == o.AfterInput && start.input == 0 {
				start = m
			}
			current = m
		}
		if current.input != o.AfterInput {
			return false
		}
		elapsed := current.virtual.Sub(start.virtual)
		if r.mode != "scripted" {
			elapsed += stamp.Sub(start.real)
		}
		return span == 0 || elapsed <= span
	}
	for _, x := range r.report.Trace {
		agent := x.From
		if x.Action == "receive" || x.Action == spec.ActionRemind || x.Action == spec.ActionNotice {
			agent = x.To
		}
		if x.Action == o.Action && matches(agent, x.CreatedAt) {
			return label, true, ""
		}
	}
	for _, x := range r.report.Tools {
		action := "tool"
		if strings.HasPrefix(x.Name, "approval:") {
			action = "approval"
		} else if x.Blocked == blockedApproval {
			action = "approval"
		} else if x.Blocked != "" {
			action = "failed_tool"
		} else if x.Failed && o.Action == "failed_tool" {
			action = "failed_tool"
		}
		if o.Action == action && (o.Tool == "" || r.sameTool(strings.TrimPrefix(x.Name, "approval:"), &spec.ToolCheck{Tool: o.Tool})) && matches(x.Agent, x.Time) {
			return label, true, ""
		}
	}
	return label, false, "No matching action in this input window"
}
