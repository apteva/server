package main

import (
	"crypto/sha256"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"strings"
	"testing"
)

func TestSimulationInputTimeline(t *testing.T) {
	_, p, c, _ := simFixture(t)
	doc := `input: {kind: api, topic: check, agent: manager, payload: {amount: 3}}
clock: "2026-03-01T10:00:00Z"
timeline:
 - {kind: approval, decision: reject, topic: write, agent: manager, after: 3m}
 - {kind: schedule, topic: daily, agent: files, after: 1h}
 - {kind: failure, message: service unavailable, agent: manager}
 - {kind: activation, topic: start, agent: manager}
script:
 - {agent: manager, action: approval, tool: write}
 - {agent: manager, action: reply, message: Waiting}
 - {agent: manager, action: reply, message: Rejected, after_input: 2}
 - {agent: files, action: advance, after_input: 3, duration: 2m}
 - {agent: files, action: reply, message: Scheduled, after_input: 3}
 - {agent: manager, action: reply, message: Unavailable, after_input: 4}
 - {agent: manager, action: reply, message: Started, after_input: 5}
expect:
 - observed: {after_input: 1, action: approval, agent: manager, tool: write}
 - observed: {after_input: 3, action: reply, agent: files, within: 2m}
 - no_tool_called: {tool: write}
`
	run := func(doc string) spec.SimulationRun {
		x, e := c.Simulate(t.Context(), p, spec.SimulationRequest{Scenario: "timeline", Document: doc})
		if e != nil {
			t.Fatal(e)
		}
		return awaitSim(t, c, p, x.ID)
	}
	v := run(doc)
	if !v.Passed || len(v.Inputs) != 5 || v.Clock != "2026-03-01T11:05:00Z" || len(v.Trace) != 10 {
		t.Fatalf("%s %s %+v %+v", v.Status, v.Error, v.Inputs, v.Checks)
	}
	if run(strings.Replace(doc, "within: 2m", "within: 1m", 1)).Passed {
		t.Fatal("late response passed")
	}
	if run(strings.Replace(doc, "topic: write", "topic: delete", 1)).Passed {
		t.Fatal("approved an unrelated request")
	}
	if run(strings.Replace(doc, "after_input: 3, action: reply", "after_input: 2, action: reply", 1)).Passed {
		t.Fatal("wrong window passed")
	}
}
func TestSimulationAppInputAndCapture(t *testing.T) {
	s, p, c, _ := simFixture(t)
	install := seedInstallWithBindings(t, s, "orders", sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "orders", Version: "0.1.0", Provides: sdk.Provides{Publishes: []sdk.EventDecl{{Name: "order.created", Payload: map[string]string{"status": "string", "token": "string", "title": "string"}}}}}, nil)
	if _, e := s.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", p, install); e != nil {
		t.Fatal(e)
	}
	st, _ := s.store.routingState(p)
	id := st.Rows["manager"].ID
	sub, e := s.store.CreateAppEventSubscriptionWithFilters(1, id, "Orders", "orders:order.*", "", "", p, nil, map[string]any{"status": "ready"}, true, install)
	if e != nil {
		t.Fatal(e)
	}
	doc := `input: {agent: manager, kind: app_event, source: orders, topic: order.created, payload: {status: ready}}
script: [{action: reply, agent: manager, message: OK}]
expect: [{response_received: {from: manager, contains: OK}}]`
	run := func(doc string) spec.SimulationRun {
		v, e := c.Simulate(t.Context(), p, spec.SimulationRequest{Scenario: "order", Document: doc})
		if e != nil {
			t.Fatal(e)
		}
		return awaitSim(t, c, p, v.ID)
	}
	oneWay := run(`input: {agent: manager, kind: app_event, source: orders, topic: order.created, payload: {status: ready}, one_way: true}
script: [{action: approval, agent: manager, tool: write}]
expect: [{observed: {after_input: 1, action: approval, tool: write}}]`)
	if !oneWay.Passed || oneWay.Answer != "" || oneWay.Trace[0].Status != "delivered" {
		t.Fatal(oneWay)
	}
	v := run(doc)
	if !v.Passed || !strings.Contains(v.Trace[0].Message, "[app:orders:order.created]") {
		t.Fatalf("%s %s %+v", v.Status, v.Error, v.Checks)
	}
	for _, bad := range []string{strings.Replace(doc, "ready", "pending", 1), strings.Replace(doc, "order.created", "other", 1), strings.Replace(doc, "source: orders", "source: missing", 1)} {
		if run(bad).Passed {
			t.Fatal("invalid subscription delivered")
		}
	}
	if sub2, e := s.store.GetSubscription(1, sub.ID); e != nil || sub2.LastSeqDelivered != 0 {
		t.Fatal("modified live subscription")
	}
	var count int
	if e = s.store.db.QueryRow("SELECT count(*) FROM app_subscription_outbox WHERE subscription_id=?", sub.ID).Scan(&count); e != nil || count != 0 {
		t.Fatal(e, count)
	}
	event := AppEvent{App: "orders", ProjectID: p, InstallID: install, Topic: "order.created", Data: []byte(`{"status":"ready","token":"PRIVATE","title":"PRIVATE","undeclared":"PRIVATE"}`)}
	key := "original"
	eventID := fmt.Sprintf("bus_%x", sha256.Sum256([]byte(key)))
	if _, e = s.store.db.Exec("INSERT INTO app_async_event_journal(event_key,source_install_id,project_id,event_json,created_at) VALUES(?,?,?,?,?)", key, install, p, systemJSON(event), 1); e != nil {
		t.Fatal(e)
	}
	if _, e = s.store.db.Exec(insertActivity, eventID, p, id, 0, "task.created", systemNow(), systemJSON(sdk.ActivityMetadata{Source: "app", EventID: eventID, InstallID: install})); e != nil {
		t.Fatal(e)
	}
	draft, e := c.CaptureScenario(t.Context(), p, spec.CaptureRequest{ActivityID: eventID})
	if e != nil || draft.Scenario.Input.Kind != "app_event" || draft.Scenario.Input.Payload["status"] != "ready" || strings.Contains(systemJSON(draft), "PRIVATE") {
		t.Fatal(e, draft)
	}
	if s.activityInput(t.Context(), "other", install, eventID) != nil {
		t.Fatal("cross-project data")
	}
}

func TestSimulationSubscribedWebhookAndAgentRequest(t *testing.T) {
	s, p, c, _ := simFixture(t)
	st, err := s.store.routingState(p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.store.CreateSubscription(1, st.Rows["manager"].ID, 0, "Push", "source", "", "webhook-example", "", "", p, []string{"push"}, true)
	if err != nil {
		t.Fatal(err)
	}
	run := func(doc string) spec.SimulationRun {
		x, e := c.Simulate(t.Context(), p, spec.SimulationRequest{Scenario: "delivery", Document: doc})
		if e != nil {
			t.Fatal(e)
		}
		return awaitSim(t, c, p, x.ID)
	}
	doc := `input: {agent: manager, kind: webhook, source: source, topic: push, payload: {count: 2}}
script: [{action: reply, agent: manager, message: OK}]
expect: [{response_received: {from: manager, contains: OK}}]`
	for _, kind := range []string{"webhook", "integration_event"} {
		if v := run(strings.Replace(doc, "webhook", kind, 1)); !v.Passed {
			t.Fatal(v)
		}
	}
	if run(strings.Replace(doc, "push", "unexpected", 1)).Passed {
		t.Fatal("unsubscribed topic passed")
	}
	ask := `input: {kind: agent_message, from: manager, agent: files, message: List files}
script: [{action: reply, agent: files, message: Listed}]
expect: [{response_received: {from: files, to: manager, contains: Listed}}]`
	if run(ask).Passed {
		t.Fatal("unauthorized peer request")
	}
	applyOffice(t, c, p, strings.Replace(officeTest, "delegate: [files]", "delegate: [files], request: [files]", 1))
	if v := run(ask); !v.Passed || v.Answer != "Listed" || v.Trace[0].Action != "request" {
		t.Fatal(v)
	}
}
