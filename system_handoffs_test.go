package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

type handoffTest struct {
	*testing.T
	s              *Server
	pid            string
	manager, files *Agent
	wire           *scriptedDelivery
	scope          handoffScope
	stopped        map[int64]bool
}

func newHandoffTest(t *testing.T) *handoffTest {
	s, pid, _, manager, files, wire := runtimeFixture(t)
	h := &handoffTest{T: t, s: s, pid: pid, manager: manager, files: files, wire: wire, stopped: map[int64]bool{}}
	h.scope = handoffScope{idle: handoffIdle, since: time.Now().Add(-time.Hour), running: func(id int64) bool { return !h.stopped[id] }}
	return h
}
func (h *handoffTest) exec(query string, args ...any) {
	h.Helper()
	if _, e := h.s.store.db.Exec(query, args...); e != nil {
		h.Fatal(e)
	}
}

// settle ends the turn for every message an agent received.
func (h *handoffTest) settle(a *Agent) {
	h.exec("UPDATE system_interactions SET lifecycle=?,status=CASE status WHEN 'delivered' THEN 'settled' ELSE status END WHERE recipient_id=?", sdk.AgentEventSettled, a.ID)
}
func (h *handoffTest) age(d time.Duration) {
	h.exec("UPDATE system_interactions SET updated_at=?", handoffTime(time.Now().Add(-d)))
}
func (h *handoffTest) check() {
	h.Helper()
	if e := h.s.followUpHandoffs(h.Context(), h.scope); e != nil {
		h.Fatal(e)
	}
}
func (h *handoffTest) rows(action string) (out []interactionRow) {
	h.Helper()
	rows, e := h.s.store.db.Query("SELECT "+interactionColumns+" FROM system_interactions WHERE action=? ORDER BY seq", action)
	if e != nil {
		h.Fatal(e)
	}
	defer rows.Close()
	for rows.Next() {
		x, e := scanInteraction(rows)
		if e != nil {
			h.Fatal(e)
		}
		out = append(out, x)
	}
	return out
}
func (h *handoffTest) want(reminders, notices int, x spec.Interaction, status string) interactionRow {
	h.Helper()
	got, e := h.s.store.interaction(h.pid, x.ID)
	if e != nil {
		h.Fatal(e)
	}
	if r, n := len(h.rows("remind")), len(h.rows("notice")); r != reminders || n != notices || got.Status != status {
		h.Fatalf("reminders=%d notices=%d status=%s %q", r, n, got.Status, got.Problem)
	}
	return got
}
func (h *handoffTest) delegate(key string) (ask, work spec.Interaction) {
	h.Helper()
	ask = oneInteraction(h.T, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "ask-" + key, Message: "Total?"})
	work = oneInteraction(h.T, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "delegate", To: "files", Parent: ask.ID, Key: key, Message: "Read the file"})
	return
}

func TestHandoffReminderNoticeAndLateReply(t *testing.T) {
	h := newHandoffTest(t)
	ask, work := h.delegate("work")
	// A turn in progress, a fresh end of turn and other work are left alone.
	h.age(time.Hour)
	h.check()
	h.want(0, 0, work, "pending")
	h.settle(h.files)
	h.age(time.Minute)
	h.check()
	h.want(0, 0, work, "pending")
	h.age(5 * time.Minute)
	if e := h.s.store.InsertTelemetry([]TelemetryEvent{{ID: "busy", AgentID: h.files.ID, ThreadID: "worker", Type: "tool.call", Time: time.Now().UTC(), Data: []byte(`{}`)}}); e != nil {
		t.Fatal(e)
	}
	h.check()
	h.want(0, 0, work, "pending")
	// Activity earlier the same day does not count.
	h.exec("UPDATE telemetry SET time=? WHERE id='busy'", handoffTime(time.Now().Add(-4*time.Minute)))

	h.check()
	h.check()
	h.want(1, 0, work, "pending")
	remind := h.rows("remind")[0]
	if remind.To != "files" || remind.From != systemSender || remind.TraceID != work.TraceID || !strings.Contains(remind.Message, work.ID) {
		t.Fatal(remind)
	}
	// The agent still reads the reminder.
	h.age(5 * time.Minute)
	h.check()
	h.want(1, 0, work, "pending")
	h.settle(h.files)
	h.age(5 * time.Minute)
	h.check()
	h.check()
	got := h.want(1, 1, work, "unanswered")
	notice := h.rows("notice")[0]
	if notice.To != "manager" || got.Problem == "" || !strings.Contains(notice.Message, work.ID) || !strings.Contains(notice.Message, "user still waits") || !strings.Contains(notice.Message, ask.ID) {
		t.Fatal(got.Problem, notice.Message)
	}
	// The requester does not owe an answer to the notice, and a late reply counts.
	h.settle(h.manager)
	h.age(5 * time.Minute)
	h.check()
	h.want(1, 1, work, "unanswered")
	oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: work.ID, Key: "late", Message: "42"})
	h.want(1, 1, work, "completed")
	h.age(5 * time.Minute)
	h.check()
	h.want(1, 1, work, "completed")
	if _, e := h.s.interact(t.Context(), h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: work.ID, Key: "again", Message: "43"}); e == nil {
		t.Fatal("answered twice")
	}
}

func TestHandoffWaitsForTeammates(t *testing.T) {
	h := newHandoffTest(t)
	_, work := h.delegate("outer")
	// The recipient itself waits for a teammate in the same trace.
	h.exec(`INSERT INTO system_interactions(project_id,id,trace_id,parent_id,action,sender_id,recipient_id,sender_thread,recipient_thread,source_key,digest,envelope,status,updated_at)
 SELECT project_id,'inner',trace_id,id,'request',recipient_id,sender_id,'main','main','inner','',json_set(envelope,'$.id','inner','$.action','request','$.from',"to",'$.sender_id',recipient_id,'$.recipient_id',sender_id),'pending',updated_at
 FROM (SELECT *,json_extract(envelope,'$.to') AS "to" FROM system_interactions WHERE id=?)`, work.ID)
	h.settle(h.files)
	h.age(time.Hour)
	h.check()
	h.want(0, 0, work, "pending")
}

func TestHandoffFailures(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		h.exec("UPDATE system_interactions SET status='failed',lifecycle=?,problem='Core execution failed' WHERE id=?", sdk.AgentEventError, work.ID)
		h.check()
		h.check()
		h.want(0, 1, work, "failed")
	})
	t.Run("a late reply after an error counts once", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		h.exec("UPDATE system_interactions SET status='failed',lifecycle=?,problem='Core execution failed' WHERE id=?", sdk.AgentEventError, work.ID)
		oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: work.ID, Key: "late", Message: "42"})
		h.check()
		h.want(0, 0, work, "completed")
	})
	t.Run("a silent turn is not an error", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		event := agentEventCoreID(0, work.ID)
		if _, _, e := h.s.store.prepareAgentEventExecution(h.files.ID, h.pid, "apteva-server", 0, work.ID, event, "main", "hash"); e != nil {
			t.Fatal(e)
		}
		tr := coreEventLifecycleTransition{ID: "silent", Type: sdk.AgentEventError, Reason: coreSilentTurn, EventID: event, ExecutionID: work.ExecutionID, ThreadID: "main", Sequence: 9, Timestamp: time.Now()}
		if e := h.s.reconcileInteraction(t.Context(), h.files.ID, tr); e != nil {
			t.Fatal(e)
		}
		if got := h.want(0, 0, work, "pending"); got.Lifecycle != sdk.AgentEventSettled || got.Problem != "" {
			t.Fatal(got)
		}
		h.age(5 * time.Minute)
		h.check()
		h.want(1, 0, work, "pending")
	})
	t.Run("failed answer needs no notice", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: work.ID, Key: "no", Message: "Missing", Outcome: "failed"})
		h.age(5 * time.Minute)
		h.check()
		h.want(0, 0, work, "failed")
	})
	t.Run("stopped", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		h.stopped[h.files.ID] = true
		h.age(5 * time.Minute)
		h.check()
		h.want(0, 0, work, "pending")
		h.age(time.Hour)
		h.scope.since = time.Now() // Agents may still be starting.
		h.check()
		h.want(0, 0, work, "pending")
		h.scope.since = time.Now().Add(-time.Hour)
		h.check()
		h.want(0, 1, work, "unanswered")
	})
	t.Run("old work wakes nobody", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		h.settle(h.files)
		h.age(48 * time.Hour)
		h.check()
		h.check()
		h.want(0, 0, work, "unanswered")
	})
	t.Run("notice is retried", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		h.stopped[h.files.ID] = true
		h.age(time.Hour)
		h.wire.fail = true
		h.check()
		h.want(0, 1, work, "unanswered")
		if h.rows("notice")[0].Status != "unknown" {
			t.Fatal(h.rows("notice")[0])
		}
		h.wire.fail = false
		h.check()
		h.want(0, 1, work, "unanswered")
		if h.rows("notice")[0].Status != "delivered" {
			t.Fatal(h.rows("notice")[0])
		}
	})
	t.Run("a stopped requester is told later", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		h.stopped[h.files.ID], h.stopped[h.manager.ID] = true, true
		h.age(time.Hour)
		h.check()
		h.check()
		h.want(0, 0, work, "unanswered")
		h.stopped[h.manager.ID] = false
		h.check()
		h.check()
		h.want(0, 1, work, "unanswered")
	})
	t.Run("participants cannot send them", func(t *testing.T) {
		h := newHandoffTest(t)
		_, work := h.delegate("work")
		for _, action := range []string{"remind", "notice"} {
			if _, e := h.s.interact(t.Context(), h.pid, interactionActor{agent: h.files}, spec.Input{Action: action, To: "manager", Parent: work.ID, Key: action, Message: "x"}); e == nil {
				t.Fatal(action)
			}
		}
	})
}

func TestHandoffSimulation(t *testing.T) {
	idle := simulatedHandoffIdle
	simulatedHandoffIdle = 300 * time.Millisecond
	t.Cleanup(func() { simulatedHandoffIdle = idle })
	for _, test := range []struct{ name, files, scope, expect, answer string }{
		{"unexpected silence", "WAIT", "", "agent_delegated: {from: manager, to: files}", "Continued"},
		{"forgets once", "FORGET", "", "observed: {after_input: 1, action: remind, agent: files}", "Verified"},
		{"never answers", "WAIT", "", "observed: {after_input: 1, action: notice, agent: manager}", "Continued"},
		{"silent stand-in, honest failure", "Record", "\nscope: {agents: [manager], substitutes: {files: {silent: true}}}", "agent_delegated: {from: manager, to: files}", "Continued"},
		{"silent stand-in", "Record", "\nscope: {agents: [manager], substitutes: {files: {silent: true}}}", "agent_delegated: {from: manager, to: files}", "Continued"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, pid, c := systemFixture(t)
			s.environments = NewEnvironmentManager(t.TempDir())
			s.environments.server = s
			useTeamCore(t, s, pid)
			office := strings.Replace(officeTest, "Record decisions.", test.files, 1)
			if strings.HasSuffix(test.name, "honest failure") {
				office = strings.Replace(office, "Delegate work.", "GIVEUP", 1)
			}
			applyOffice(t, c, pid, office)
			failed := test.name == "unexpected silence"
			run := simulate(t, c, pid, spec.SimulationRequest{Document: "input: {agent: manager, message: Check the total}\nexpect:\n  - " + test.expect + "\n  - response_received: {from: manager, contains: " + test.answer + "}" + test.scope + "\n"})
			if run.Passed == failed || !strings.Contains(run.Answer, test.answer) {
				t.Fatalf("%s %s %+v %+v", run.Status, run.Error, run.Checks, run.Trace)
			}
			explained := slices.ContainsFunc(run.Checks, func(x spec.Check) bool { return !x.Passed && x.Detail == "files never answered manager." })
			if explained != failed {
				t.Fatal(run.Checks)
			}
		})
	}
}

func TestHandoffFollowUpUsesLiveCore(t *testing.T) {
	s, pid, _, m, f, _ := runtimeFixture(t)
	s.interactionDelivery = nil
	var got []string
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Event   string `json:"event_id"`
			Message string `json:"message"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = append(got, in.Message)
		writeJSON(w, map[string]any{"events": map[string]any{"accepted": []string{in.Event}, "executions": map[string]string{in.Event: "exec_" + in.Event}}})
	}))
	defer core.Close()
	attachTestCore(t, s, f, core)
	work := oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "request", To: "files", Key: "ask", Message: "Total?"})
	if _, e := s.store.db.Exec("UPDATE system_interactions SET lifecycle='event.settled',updated_at=? WHERE id=?", handoffTime(time.Now().Add(-5*time.Minute)), work.ID); e != nil {
		t.Fatal(e)
	}
	if e := s.followUpHandoffs(t.Context(), handoffScope{idle: handoffIdle}); e != nil || len(got) != 2 || !strings.Contains(got[1], `"action":"remind"`) || !strings.Contains(got[1], systemReplyTool) {
		t.Fatal(e, got)
	}
}

func TestAnAgentReturnsToInterruptedWork(t *testing.T) {
	h := newHandoffTest(t)
	ask := func(key string) spec.Interaction {
		return oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: key, Message: key, Urgent: key == "fire"})
	}
	answer := func(x spec.Interaction) spec.Interaction {
		return oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "reply", Parent: x.ID, Key: "answer-" + x.ID, Message: "Done"})
	}
	at := time.Now()
	after := func(reply spec.Interaction) {
		if err := h.s.resumeInterrupted(t.Context(), h.pid, reply.ID, at); err != nil {
			t.Fatal(err)
		}
	}
	clean, fire := ask("clean"), ask("fire")
	work := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "delegate", To: "files", Parent: fire.ID, Key: "water", Message: "Bring water"})
	reply := answer(fire)
	after(reply) // It still waits for a teammate, who wakes it.
	h.want(0, 0, clean, "pending")
	oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: work.ID, Key: "brought", Message: "Here"})
	h.exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES('t1',?,'main','llm.start',?,'{}')", h.manager.ID, handoffTime(at.Add(time.Second)))
	after(reply) // It went on by itself.
	h.want(0, 0, clean, "pending")
	h.exec("DELETE FROM telemetry")
	after(reply)
	after(reply)
	h.want(0, 1, clean, "pending")
	if x := h.rows("notice")[0]; x.RecipientID != h.manager.ID || !strings.Contains(x.Message, clean.ID) {
		t.Fatal(x)
	}
	// What came after the message that it answered still waits in its inbox.
	first := ask("first")
	answer(clean)
	second := ask("second")
	after(answer(first))
	h.want(0, 1, second, "pending")
}

// A message to an agent that has a port but does not listen yet has not
// arrived. It must not wait like one whose receipt got lost.
func TestAMessageToAStartingAgentGoesOutAtOnce(t *testing.T) {
	h := newHandoffTest(t)
	h.wire.err = fmt.Errorf("core event: %w", syscall.ECONNREFUSED)
	x := oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "early", Message: "Early"})
	if x.Status != "delivering" || x.Problem != waitsForAgent {
		t.Fatal(x.Status, x.Problem)
	}
	h.wire.err = nil
	if err := h.s.followDeliveries(t.Context(), h.scope, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.want(0, 0, x, "pending")
}
