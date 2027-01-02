package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const officeSchedule = `triggers:
  weekly:
    agent: files
    title: Weekly report
    message: Prepare the weekly report.
    schedule: {every: week, on: [friday, monday], at: "09:00", timezone: Europe/Paris}
`

type scheduleTest struct {
	*handoffTest
	c spec.Client
}

func newScheduleTest(t *testing.T) *scheduleTest {
	h, c, _, _ := budgetFixture(t, "{tokens: 1000000, period: day}")
	return &scheduleTest{h, c}
}
func (h *scheduleTest) apply(triggers string) spec.System {
	h.Helper()
	return applyOffice(h.T, h.c, h.pid, strings.Replace(officeTest, "proactivity: 0", "proactivity: 0\n    budget: {tokens: 1000000, period: day}", 1)+triggers).Definition
}
func (h *scheduleTest) row() agentSchedule {
	h.Helper()
	list, e := readSchedules(h.s.store.dbQuery, "project_id=?", h.pid)
	if e != nil || len(list) != 1 {
		h.Fatal(list, e)
	}
	return list[0]
}
func (h *scheduleTest) at(now time.Time) {
	h.Helper()
	if e := h.s.followSchedules(h.Context(), h.scope, now); e != nil {
		h.Fatal(e)
	}
}

func TestTimeTriggerRoundTrip(t *testing.T) {
	h := newScheduleTest(t)
	doc := h.apply(officeSchedule)
	if x := doc.Triggers["weekly"]; x.Agent != "files" || x.Title != "Weekly report" || strings.Join(x.Schedule.On, " ") != "monday friday" {
		t.Fatalf("%+v", x)
	}
	first := h.row()
	if want := first.trigger.Schedule.Next(time.Now()).Unix(); first.next != want {
		t.Fatal(first.next, want)
	}
	// Leaving the field out, a restore and an unchanged definition keep it.
	h.apply("")
	h.apply(officeSchedule)
	// Another text keeps the row and its next time.
	h.exec("UPDATE agent_schedules SET next_at=next_at-60")
	h.apply(strings.Replace(officeSchedule, "Prepare the", "Write the", 1))
	if x := h.row(); x.id != first.id || x.next != first.next-60 || x.trigger.Message != "Write the weekly report." {
		t.Fatalf("%+v", x)
	}
	// What came due during a pause is not sent later.
	h.apply(officeSchedule + "    paused: true\n")
	h.exec("UPDATE agent_schedules SET next_at=1")
	h.at(time.Now())
	h.apply(officeSchedule)
	h.at(time.Now())
	if x := h.row(); x.next != first.next || x.trigger.Paused || len(h.rows("receive")) != 0 {
		t.Fatalf("%+v", x)
	}
	// An event trigger next to it does not disturb it, and another agent can get it.
	h.apply(strings.Replace(officeSchedule, "agent: files", "agent: manager", 1))
	if x := h.row(); x.agent != h.manager.ID || x.id != first.id {
		t.Fatalf("%+v", x)
	}
	if doc = h.apply("triggers: {}\n"); len(doc.Triggers) != 0 {
		t.Fatal(doc.Triggers)
	}
	var n int
	if e := h.s.store.db.QueryRow("SELECT count(*) FROM agent_schedules").Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

func TestTimeTriggerDelivery(t *testing.T) {
	h := newScheduleTest(t)
	h.apply(officeSchedule)
	first := h.row()
	due := time.Unix(first.next, 0)
	h.at(due.Add(-time.Second))
	if len(h.rows("receive")) != 0 {
		t.Fatal("sent early")
	}
	// Nothing is lost or repeated while the agent is stopped for two weeks.
	h.stopped[h.files.ID] = true
	h.at(due.Add(14 * 24 * time.Hour))
	if len(h.rows("receive")) != 0 || h.row().next != first.next {
		t.Fatal("sent to a stopped agent")
	}
	h.stopped[h.files.ID] = false
	now := due.Add(14*24*time.Hour + time.Hour)
	h.at(now)
	h.at(now)
	got := h.rows("receive")
	if len(got) != 1 || got[0].From != spec.Scheduler || got[0].Trigger != "weekly" || got[0].RecipientID != h.files.ID || got[0].Status != "delivered" {
		t.Fatalf("%+v", got)
	}
	second := h.row()
	if second.next <= now.Unix() || second.last != now.Unix() {
		t.Fatalf("%+v", second)
	}
	if w := h.work(got[0].ID); w.Title != "Weekly report" || w.Requester != spec.Scheduler {
		t.Fatalf("%+v", w)
	}
	// A crash between the message and the next time sends no second message.
	h.exec("UPDATE agent_schedules SET next_at=?,last_at=0", first.next)
	h.at(now)
	if x := h.row(); len(h.rows("receive")) != 1 || x.last != now.Unix() || x.skippedAt != 0 {
		t.Fatalf("%+v", x)
	}
	// The next time is skipped while the work is open, and sent once it is done.
	now = time.Unix(second.next, 0)
	h.at(now)
	third := h.row()
	if len(h.rows("receive")) != 1 || third.skippedAt != now.Unix() || third.next <= now.Unix() {
		t.Fatalf("%+v", third)
	}
	oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: got[0].ID, Key: "done", Message: "The report"})
	if w := h.work(got[0].ID); w.Status != spec.WorkDone || w.Result != "The report" {
		t.Fatalf("%+v", w)
	}
	h.at(time.Unix(third.next, 0))
	if len(h.rows("receive")) != 2 {
		t.Fatal("not sent after the work was done")
	}
	// Removing the agent removes its schedule.
	h.exec("DELETE FROM agents WHERE id=?", h.files.ID)
	h.at(now.Add(365 * 24 * time.Hour))
	var n int
	if e := h.s.store.db.QueryRow("SELECT count(*) FROM agent_schedules").Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

func TestTimeTriggerNowAndStatus(t *testing.T) {
	h := newScheduleTest(t)
	h.apply(strings.Replace(officeSchedule, "    title: Weekly report\n", "", 1))
	v, e := h.c.Schedules(t.Context(), h.pid)
	if e != nil || len(v.Schedules) != 1 || v.Schedules[0].Agent != "files" || v.Schedules[0].NextAt != unixTime(h.row().next) || v.Schedules[0].LastAt != "" {
		t.Fatal(v, e)
	}
	if _, e = h.c.RunTrigger(t.Context(), h.pid, spec.RunTrigger{Trigger: "other"}); e == nil || !strings.Contains(e.Error(), "unknown time trigger") {
		t.Fatal(e)
	}
	// Without a title it is a plain message, so a slow agent still gets the next one.
	for range 2 {
		h.at(time.Unix(h.row().next, 0))
	}
	if got := h.rows("receive"); len(got) != 2 || got[0].handsOver() {
		t.Fatalf("%+v", got)
	}
	if _, e = h.c.RunTrigger(t.Context(), h.pid, spec.RunTrigger{Trigger: "weekly"}); e != nil || len(h.rows("receive")) != 3 {
		t.Fatal(e)
	}
	// An agent cannot pretend to be the schedule.
	if _, e = h.s.interact(t.Context(), h.pid, interactionActor{agent: h.files}, spec.Input{Action: "send", To: spec.Scheduler, Key: "x", Message: "Hi"}); e == nil {
		t.Fatal("sent to the schedule")
	}
	for _, role := range []string{http.MethodPut, http.MethodDelete} {
		if _, ok := systemHTTPRoute(role, "system/schedules"); ok {
			t.Fatal(role)
		}
	}
}

func TestTimeTriggerNeedsPermissionOfTheServer(t *testing.T) {
	h := newScheduleTest(t)
	p, e := h.s.loadAccessPolicy()
	if e != nil {
		t.Fatal(e)
	}
	p.Capabilities.AutonomousScheduling = false
	if e = h.s.store.SetSetting(accessPolicySettingKey, systemJSON(p)); e != nil {
		t.Fatal(e)
	}
	h.exec("UPDATE users SET role='user'")
	st, e := h.s.store.systemCheckpoint(h.pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	target, e := spec.Parse([]byte(officeTest + officeSchedule))
	if e != nil {
		t.Fatal(e)
	}
	if plan := h.s.planSystem(t.Context(), h.pid, 1, st, target); !strings.Contains(strings.Join(plan.Problems, "\n"), "does not allow scheduled messages") {
		t.Fatal(plan.Problems)
	}
}

func TestOwnerGetsMessages(t *testing.T) {
	h := newHandoffTest(t)
	x := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "send", To: spec.Owner, Key: "tell", Message: "The report is ready."})
	if x.To != spec.Owner || x.RecipientID != 0 || x.Status != "delivered" {
		t.Fatalf("%+v", x)
	}
	// It is not a question, so nothing waits for the owner.
	if open, e := h.s.store.ownerRequests(t.Context(), h.pid, "", 0); e != nil || len(open) != 0 {
		t.Fatal(open, e)
	}
	history, e := h.s.store.interactionHistory(t.Context(), h.pid, "", "", h.manager.ID)
	if e != nil || len(history.Interactions) != 1 {
		t.Fatal(history, e)
	}
	h.age(time.Hour)
	h.check()
	h.want(0, 0, x, "delivered")
	// It belongs to the conversation of every operator with this agent only.
	oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "one", Message: "Mine"})
	oneInteraction(t, h.s, h.pid, interactionActor{user: 2}, spec.Input{Action: "receive", Agent: "manager", Key: "two", Message: "Theirs"})
	for agent, want := range map[int64]int{h.manager.ID: 2, h.files.ID: 0} {
		if v, e := h.s.store.filteredInteractionHistory(t.Context(), h.pid, "", "", agent, 1, ""); e != nil || len(v.Interactions) != want {
			t.Fatal(agent, v, e)
		}
	}
	if v, e := h.s.store.ownerNews(t.Context(), h.pid, nil); e != nil || len(v.Interactions) != 1 || v.Interactions[0].ID != x.ID {
		t.Fatal(v, e)
	}
}

func TestScheduledAlertSeverity(t *testing.T) {
	h := newScheduleTest(t)
	h.apply(officeSchedule)
	h.at(time.Unix(h.row().next, 0))
	root := h.rows("receive")[0]
	card := map[string]any{"type": "alert", "title": "Projector", "severity": "critical"}
	reply := spec.Input{Action: "reply", Parent: root.ID, Key: "alert", Message: "Drill", Data: map[string]any{"card": card}}
	agent := interactionActor{agent: h.files}
	if _, err := h.s.interact(t.Context(), h.pid, agent, reply); err == nil || !strings.Contains(err.Error(), "severity") {
		t.Fatalf("invalid alert error = %v", err)
	}
	card["severity"] = "warn"
	sent := oneInteraction(t, h.s, h.pid, agent, reply)
	scope, args := newsScope(h.pid, nil, 1, true)
	v, err := h.s.store.inboxNews(t.Context(), h.pid, 1, true, scope, args)
	if err != nil || len(v.Interactions) != 1 || v.Interactions[0].ID != sent.ID {
		t.Fatalf("scheduled alert should appear once: %v, %v", v.Interactions, err)
	}
}

func oneTimeOffice(start time.Time) string {
	return "triggers:\n  venue:\n    agent: files\n    title: Venue\n    message: Draft an invitation.\n    due: \"" + unixTime(start.Add(time.Hour).Unix()) + "\"\n    schedule: {once: \"" + unixTime(start.Unix()) + "\"}\n"
}

func TestOneTimeTriggerReservation(t *testing.T) {
	h := newScheduleTest(t)
	start := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	def := oneTimeOffice(start)
	h.apply(def)
	original := h.row()
	if w := h.work(original.id); w.Status != spec.WorkScheduled || w.Due != unixTime(start.Add(time.Hour).Unix()) {
		t.Fatal(w)
	}
	h.at(start.Add(-time.Second))
	if len(h.rows("receive")) != 0 {
		t.Fatal("early")
	}
	h.stopped[h.files.ID] = true
	h.at(start)
	if len(h.rows("receive")) != 0 {
		t.Fatal("sent to stopped agent")
	}
	h.stopped[h.files.ID] = false
	h.at(start.Add(time.Second))
	h.at(start.Add(time.Hour))
	h.apply(def)
	x := h.row()
	got := h.rows("receive")
	if x.next != 0 || len(got) != 1 || got[0].ID != original.id || got[0].WorkID != original.id {
		t.Fatal(x, got)
	}
	if w := h.work(x.id); w.Status != spec.WorkOpen || len(w.Events) < 2 || w.TraceID != got[0].TraceID {
		t.Fatal(w)
	}
	oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: x.id, Key: "done", Message: "Invitation"})
	if w := h.work(x.id); w.Status != spec.WorkDone || w.Result != "Invitation" {
		t.Fatal(w)
	}
	if _, err := h.c.RunTrigger(h.Context(), h.pid, spec.RunTrigger{Trigger: "venue"}); err == nil {
		t.Fatal("ran twice")
	}
	v, err := h.c.Schedules(h.Context(), h.pid)
	if err != nil || v.Schedules[0].NextAt != "" || v.Schedules[0].WorkID != x.id {
		t.Fatal(v, err)
	}
}

func TestOneTimeEditAndCancel(t *testing.T) {
	h := newScheduleTest(t)
	start := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	h.apply(oneTimeOffice(start))
	first := h.row()
	h.apply(strings.ReplaceAll(oneTimeOffice(start.Add(time.Hour)), "agent: files", "agent: manager"))
	if w := h.work(first.id); w.Owner != "manager" || w.Due != unixTime(start.Add(2*time.Hour).Unix()) {
		t.Fatal(w)
	}
	if err := h.s.followSchedule(h.Context(), h.scope, first, start); err == nil || len(h.rows("receive")) != 0 {
		t.Fatal("stale dispatch", err)
	}
	h.at(start)
	if len(h.rows("receive")) != 0 {
		t.Fatal("early")
	}
	h.apply("triggers: {}\n")
	h.at(start.Add(3 * time.Hour))
	if w := h.work(first.id); w.Status != spec.WorkCancelled || len(h.rows("receive")) != 0 {
		t.Fatal(w)
	}
}
func TestOneTimeRunNowConsumesStart(t *testing.T) {
	h := newScheduleTest(t)
	start := time.Now().UTC().Add(time.Hour)
	h.apply(oneTimeOffice(start))
	v, err := h.c.RunTrigger(h.Context(), h.pid, spec.RunTrigger{Trigger: "venue"})
	if err != nil || v.WorkID != h.row().id {
		t.Fatal(v, err)
	}
	h.at(start.Add(time.Hour))
	if len(h.rows("receive")) != 1 || h.row().next != 0 {
		t.Fatal(h.rows("receive"))
	}
}

func TestTimeTriggerPauseRejectsStaleDispatch(t *testing.T) {
	for _, def := range []string{officeSchedule, oneTimeOffice(time.Now().Add(time.Hour))} {
		h := newScheduleTest(t)
		h.apply(def)
		stale := h.row()
		paused := strings.Replace(def, "    agent:", "    paused: true\n    agent:", 1)
		h.apply(paused)
		if _, err := h.c.RunTrigger(h.Context(), h.pid, spec.RunTrigger{Trigger: stale.name}); err == nil {
			t.Fatal("manual dispatch while paused")
		}
		if err := h.s.followSchedule(h.Context(), h.scope, stale, time.Unix(stale.next, 0)); err == nil || len(h.rows("receive")) != 0 {
			t.Fatal("stale dispatch", err)
		}
		h.apply(def)
		h.at(time.Unix(h.row().next, 0))
		if len(h.rows("receive")) != 1 {
			t.Fatal("expected one run after resuming")
		}
	}
}
