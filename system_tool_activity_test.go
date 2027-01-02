package main

import (
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestApprovalActivityIsDisplayOnly(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Review")
	input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Print labels", Key: "labels"})
	actor := interactionActor{agent: a, thread: talkThread(name)}
	ask := func(span, reason string, n int) (bool, error) {
		req := httptest.NewRequest("POST", "/mcp/printer", nil)
		req.Header.Set("X-Apteva-Tool-Activity", base64.RawURLEncoding.EncodeToString([]byte(systemJSON(operatorActivity{Span: span, Reason: reason}))))
		rules := toolRules{kind: policyConnection, id: 1, name: "Printer", activity: takeOperatorActivity(req)}
		if req.Header.Get("X-Apteva-Tool-Activity") != "" {
			t.Fatal("private metadata not consumed")
		}
		return s.requireApproval(t.Context(), pid, actor, rules, spec.Owner, "print", map[string]any{"labels": n, "_reason": "untrusted"})
	}
	if fresh, err := ask("held", "Printing\n  seven labels", 7); !fresh || err == nil {
		t.Fatal(fresh, err)
	}
	open, err := s.store.ownerRequests(t.Context(), pid, "", a.ID)
	if err != nil || len(open) != 1 {
		t.Fatal(open, err)
	}
	x := open[0]
	if x.Approval.SpanID != "held" || x.Message != "Printing seven labels" || x.Approval.Reason != x.Message || x.Approval.ReadOnly || systemJSON(x.Approval.Arguments) != `{"labels":7}` {
		t.Fatal(x)
	}
	if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: x.ID, Decision: "approve"}, false); err != nil {
		t.Fatal(err)
	}
	if fresh, err := ask("held", "Printing seven labels", 8); !fresh || err == nil {
		t.Fatal("display text changed scope", fresh, err)
	}
	if fresh, err := ask("retry", "Preparing seven labels", 7); fresh || err != nil {
		t.Fatal(fresh, err)
	}
	if fresh, err := ask("retry", "Preparing seven labels", 7); !fresh || err == nil {
		t.Fatal("replayed grant", fresh, err)
	}
	for _, id := range []string{input.ExecutionID, "other"} {
		if _, err := s.store.db.Exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES(?,?,?,?,?,?)", id, a.ID, "main", "tool.call", systemNow(), systemJSON(map[string]any{"execution_ids": []string{id}, "reason": "Printing labels", "reason_source": "model", "name": "print", "tool_span_id": "held", "args": "PRIVATE"})); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.store.filteredInteractionHistory(t.Context(), pid, "", "", a.ID, 1, name)
	if err != nil {
		t.Fatal(err)
	}
	steps := 0
	var found bool
	for _, row := range page.Interactions {
		if row.ID == x.ID {
			found = row.Approval.UsedSpanID == "retry" && row.Approval.Status == spec.ApprovalApproved
		}
		for _, step := range row.Steps {
			steps++
			if row.ID != input.ID || step.Reason != "Printing labels" || step.ReasonSource != "model" || step.SpanID != "held" {
				t.Fatal(row)
			}
		}
	}
	if !found || steps != 1 || strings.Contains(systemJSON(page), "PRIVATE") {
		t.Fatal(page)
	}
}

func TestChatTimingProjection(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Timing")
	input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Check labels", Key: "labels"})
	for _, kind := range []string{"llm.request.started", "llm.request.finished", "tool.execution.started", "tool.execution.finished"} {
		for _, id := range []string{input.ExecutionID, "foreign"} {
			data := map[string]any{"execution_ids": []string{id}, "request_id": "model", "tool_span_id": "tool", "reason": "PRIVATE", "args": "PRIVATE", "name": "PRIVATE"}
			if _, err := s.store.db.Exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES(?,?,?,?,?,?)", id+kind, a.ID, talkThread(name), kind, systemNow(), systemJSON(data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	page, err := s.store.filteredInteractionHistory(t.Context(), pid, "", "", a.ID, 1, name)
	if err != nil || len(page.Interactions) != 1 {
		t.Fatal(page, err)
	}
	steps := page.Interactions[0].Steps
	if len(steps) != 4 || strings.Contains(systemJSON(steps), "PRIVATE") {
		t.Fatal(steps)
	}
	for _, step := range steps {
		want := "tool"
		if strings.HasPrefix(step.Type, "llm.") {
			want = "model"
		}
		if step.Time == "" || step.SpanID != want {
			t.Fatal(step)
		}
	}
	expanded, err := s.store.interactionSteps(t.Context(), pid, input)
	if err != nil || len(expanded) != 0 {
		t.Fatal(expanded, err)
	}
}
