package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestWorkQuestionGuidanceFollowsAssignment(t *testing.T) {
	h := newHandoffTest(t)
	user := interactionActor{user: 1}
	item := h.update(user, spec.WorkUpdate{Action: "create", Title: "Invitation", Message: "Ask me where we’re meeting before you write it."}, spec.WorkOpen)
	h.update(user, spec.WorkUpdate{Action: "assign", ID: item.ID, Agent: "files"}, spec.WorkOpen)
	x := h.rows("receive")[0]
	if x.ID == item.ID || x.WorkID != item.ID || !x.state.WorkGuide {
		t.Fatalf("assignment %s lost work ID %s or its delivery format", x.ID, item.ID)
	}
	prompt := h.wire.calls[0]
	if !strings.Contains(prompt, systemRequestTool+" with parent_id="+item.ID) ||
		!strings.Contains(prompt, systemReplyTool+" with parent_id="+item.ID) ||
		strings.Contains(prompt, chatClarificationGuide) {
		t.Fatal(prompt)
	}

	worker := interactionActor{agent: h.files, thread: x.recipientThread}
	q := oneInteraction(t, h.s, h.pid, worker, spec.Input{Action: "request", To: spec.Owner, Parent: item.ID, Key: "where", Message: "Where are we meeting?"})
	if w := h.work(item.ID); q.WorkID != item.ID || w.BlockedBy != "question" || w.Result != "" {
		t.Fatal(q, w)
	}
	if _, err := h.s.answerOwner(t.Context(), h.pid, user, spec.Answer{ID: q.ID, Message: "Cedar Hall"}, false); err != nil {
		t.Fatal(err)
	}
	answer := h.wire.calls[len(h.wire.calls)-1]
	if !strings.Contains(answer, "Continue the original work item "+item.ID) || strings.Contains(answer, workAssignmentGuide(item.ID)) {
		t.Fatal(answer)
	}
	oneInteraction(t, h.s, h.pid, worker, spec.Input{Action: "reply", Parent: item.ID, Key: "finished", Message: "See you at Cedar Hall!"})
	if w := h.work(item.ID); w.Status != spec.WorkDone || w.Result != "See you at Cedar Hall!" {
		t.Fatal(w)
	}
}

func TestQuestionAndWorkHaveIndependentResults(t *testing.T) {
	h := newHandoffTest(t)
	_, x := h.delegate("report")
	files := interactionActor{agent: h.files}
	q := oneInteraction(t, h.s, h.pid, files, spec.Input{Action: "request", To: spec.Owner, Parent: x.ID, Key: "month", Message: "Which month?"})
	if q.WorkID != x.ID || h.work(x.ID).Status != spec.WorkWaiting {
		t.Fatal(q, h.work(x.ID))
	}
	if _, err := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: q.ID, Message: "April"}, false); err != nil {
		t.Fatal(err)
	}
	if w := h.work(x.ID); spec.WorkFinal(w.Status) || w.Waiting != "" || w.Result != "" {
		t.Fatal(w)
	}
	w := h.update(files, spec.WorkUpdate{ID: x.ID, Action: "finish", Reason: "Filed"}, spec.WorkDone)
	if w.Result != "Filed" {
		t.Fatal(w)
	}
	for id, status := range map[string]string{x.ID: "delivered", q.ID: "completed"} {
		got, err := h.s.store.interaction(h.pid, id)
		if err != nil || got.Status != status || got.WorkID != x.ID {
			t.Fatal(got, err)
		}
	}
}

func TestWorkAssignmentAndReopening(t *testing.T) {
	h := newHandoffTest(t)
	user, files, manager := interactionActor{user: 1}, interactionActor{agent: h.files}, interactionActor{agent: h.manager}
	w := h.update(user, spec.WorkUpdate{Action: "create", Title: "Review", Message: "Check totals"}, spec.WorkOpen)
	if w.Owner != "" || len(h.wire.calls) != 0 {
		t.Fatal(w)
	}
	events, _, cancel := h.s.appBus.Subscribe("apteva-server", h.pid, 0)
	defer cancel()
	h.refuse(files, spec.WorkUpdate{ID: w.ID, Action: "assign", Agent: "files"}, "only")
	w = h.update(user, spec.WorkUpdate{ID: w.ID, Action: "assign", Agent: "files"}, spec.WorkOpen)
	announced := false
	for len(events) > 0 {
		e := <-events
		if e.Topic == spec.WorkTopic && strings.Contains(string(e.Data), `"owner":"files"`) {
			announced = true
		}
	}
	if !announced || w.Owner != "files" || len(h.wire.calls) != 1 {
		t.Fatal(w)
	}
	w = h.update(user, spec.WorkUpdate{ID: w.ID, Action: "assign", Agent: "manager"}, spec.WorkOpen)
	if w.Owner != "manager" {
		t.Fatal(w)
	}
	h.refuse(files, spec.WorkUpdate{ID: w.ID, Action: "finish", Reason: "Late"}, "only")
	h.update(manager, spec.WorkUpdate{ID: w.ID, Action: "finish", Reason: "Checked"}, spec.WorkDone)
	h.refuse(user, spec.WorkUpdate{ID: w.ID, Action: "reopen"}, "why")
	w = h.update(user, spec.WorkUpdate{ID: w.ID, Action: "reopen", Reason: "New data"}, spec.WorkOpen)
	if w.Owner != "manager" || w.Result != "" {
		t.Fatal(w)
	}
	w = h.update(manager, spec.WorkUpdate{ID: w.ID, Action: "finish", Reason: "Updated"}, spec.WorkDone)
	var actions []string
	for _, e := range w.Events {
		actions = append(actions, e.Action)
	}
	if w.Result != "Updated" || strings.Join(actions, ",") != "created,assigned,assigned,done,reopened,done" || w.Events[1].Note != "files" || w.Events[3].Note != "Checked" || w.Events[4].Note != "New data" {
		t.Fatal(w)
	}
}

func TestLostMessageReminders(t *testing.T) {
	for _, kind := range []string{"user", "schedule", "chat"} {
		t.Run(kind, func(t *testing.T) {
			h := newScheduleTest(t)
			var id string
			switch kind {
			case "user":
				x := oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "files", Key: "total", Message: "How much?"})
				if x.WorkID != "" {
					t.Fatal(x)
				}
				id = x.ID
			case "schedule":
				h.apply(officeSchedule)
				h.at(time.Unix(h.row().next, 0))
				id = h.rows("receive")[0].WorkID
			case "chat":
				w := h.update(interactionActor{agent: h.files}, spec.WorkUpdate{Action: "accept", Title: "Send the report"}, spec.WorkWorking)
				id = w.ID
				if len(h.rows("receive")) != 0 {
					t.Fatal("acceptance invented an input")
				}
			}
			h.settle(h.files)
			h.age(5 * time.Minute)
			h.check()
			h.check()
			r := h.rows("remind")
			if id == "" || len(r) != 1 || r[0].To != "files" || !strings.Contains(r[0].Message, id) {
				t.Fatal(id, r)
			}
			oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: id, Key: "answer", Message: "Done"})
			h.age(10 * time.Minute)
			h.check()
			if len(h.rows("remind")) != 1 {
				t.Fatal("reminded after reply")
			}
		})
	}
}

func TestApprovalConsumedOnceAcrossConcurrentRetries(t *testing.T) {
	s, pid, _, call, calls, c := gatedApp(t, "{default: allow, rules: [{effect: ask, permission: tool, resource: remove}]}")
	args := map[string]any{"number": 7}
	call("remove", args)
	list, err := c.Approvals(t.Context(), pid, "")
	if err != nil || len(list.Approvals) != 1 || list.Approvals[0].Status != spec.ApprovalWaiting {
		t.Fatal(list, err)
	}
	id := list.Approvals[0].ID
	if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: id, Decision: "approve"}, false); err != nil {
		t.Fatal(err)
	}
	start, done := make(chan struct{}), make(chan struct{}, 2)
	for range 2 {
		go func() { <-start; call("remove", args); done <- struct{}{} }()
	}
	close(start)
	<-done
	<-done
	list, err = c.Approvals(t.Context(), pid, "")
	if err != nil || calls() != 1 || len(list.Approvals) != 2 {
		t.Fatal(list, calls(), err)
	}
	next, used := list.Approvals[0], list.Approvals[1]
	if next.Status != spec.ApprovalWaiting || next.ID == id || used.ID != id || used.Status != spec.ApprovalApproved || used.UsedAt == "" || used.DecidedBy != 1 {
		t.Fatal(list)
	}
}

func TestWorkAssignmentApprovalScope(t *testing.T) {
	h := newHandoffTest(t)
	user := interactionActor{user: 1}
	create := func(title string) workRow {
		item := h.update(user, spec.WorkUpdate{Action: "create", Agent: "manager", Title: title, Key: title}, spec.WorkOpen)
		w, e := h.s.store.work(h.pid, item.ID)
		if e != nil || !isWorkThread(w.workerThread) || w.Conversation != "" {
			t.Fatal(e, w)
		}
		return w
	}
	a, b := create("first"), create("second")
	if a.workerThread == b.workerThread {
		t.Fatal("assigned to same thread")
	}
	ask := func(w workRow) (bool, error) {
		return h.s.requireApproval(t.Context(), h.pid, interactionActor{agent: h.manager, thread: w.workerThread}, toolRules{kind: policyConnection, id: 1, name: "Printer"}, spec.Owner, "print", map[string]any{"labels": 7})
	}
	for _, w := range []workRow{a, b} {
		if fresh, err := ask(w); !fresh || err == nil {
			t.Fatal(fresh, err)
		}
		if item := h.work(w.ID); item.Status != spec.WorkWaiting || item.BlockedBy != "approval" {
			t.Fatal(item)
		}
	}
	requests, e := h.s.store.ownerRequests(t.Context(), h.pid, "", h.manager.ID)
	if e != nil || len(requests) != 2 {
		t.Fatal(e, requests)
	}
	ids := map[string]string{}
	for _, r := range requests {
		if !r.WorkOnly || r.WorkID == "" || r.Parent != r.WorkID {
			t.Fatal(r)
		}
		ids[r.WorkID] = r.ID
	}
	count := func(status string, want int) {
		list, e := h.s.store.listWork(t.Context(), h.pid, workFilter{status: status, owner: h.manager.ID})
		if e != nil || len(list.Items) != want {
			t.Fatal(status, list, e)
		}
	}
	count("waiting", 2)
	count("open", 0)
	count("active", 2)
	scope, args := newsScope(h.pid, nil, 1, true)
	news, err := h.s.store.inboxNews(t.Context(), h.pid, 1, true, scope, args)
	if err != nil || news.Unread[h.manager.ID] != 0 {
		t.Fatal("work requests counted as unread chat", news.Unread, err)
	}
	actor := interactionActor{agent: h.manager, thread: a.workerThread}
	if _, err := h.s.updateWork(t.Context(), h.pid, actor, spec.WorkUpdate{ID: b.ID, Action: "progress", Reason: "invalid"}); err == nil {
		t.Fatal("cross-item progress")
	}
	if _, err := h.s.interact(t.Context(), h.pid, actor, spec.Input{Action: "reply", Parent: a.ID, Key: "early", Message: "done"}); err == nil {
		t.Fatal("premature completion")
	}
	decide := func(w workRow) {
		reply, err := h.s.answerOwner(t.Context(), h.pid, user, spec.Answer{ID: ids[w.ID], Decision: "approve"}, false)
		if err != nil || reply.WorkID != w.ID {
			t.Fatal(reply, err)
		}
	}
	decide(a)
	if fresh, err := ask(b); fresh || err == nil {
		t.Fatal("other item consumed decision", fresh, err)
	}
	if fresh, err := ask(a); fresh || err != nil {
		t.Fatal("approved action denied", fresh, err)
	}
	if fresh, err := ask(a); !fresh || err == nil {
		t.Fatal("replayed approval", fresh, err)
	}
	decide(b)
	h.update(user, spec.WorkUpdate{ID: b.ID, Action: "assign", Agent: "files"}, spec.WorkOpen)
	if _, err := ask(b); err == nil {
		t.Fatal("reassigned thread allowed")
	}
	h.update(user, spec.WorkUpdate{ID: a.ID, Action: "cancel", Reason: "stop"}, spec.WorkCancelled)
	if _, err := ask(a); err == nil {
		t.Fatal("cancelled thread allowed")
	}
	count("history", 1)
	requests, e = h.s.store.ownerRequests(t.Context(), h.pid, "", h.manager.ID)
	if e != nil || len(requests) > 0 {
		t.Fatal(requests, e)
	}
	h.update(user, spec.WorkUpdate{ID: a.ID, Action: "reopen", Reason: "resume"}, spec.WorkOpen)
	reopened, err := h.s.store.work(h.pid, a.ID)
	if err != nil || reopened.workerThread == a.workerThread {
		t.Fatal(reopened, err)
	}
	if fresh, err := ask(reopened); !fresh || err == nil {
		t.Fatal("did not require new approval", fresh, err)
	}
	chat, e := h.s.store.filteredInteractionHistory(t.Context(), h.pid, "", "", h.manager.ID, 1, "default")
	if e != nil || len(chat.Interactions) != 0 {
		t.Fatal("work leaked into chat", chat, e)
	}
}

func TestWorkEditBeforeAssignment(t *testing.T) {
	h := newHandoffTest(t)
	user := interactionActor{user: 1}
	create := spec.WorkUpdate{Action: "create", Title: "Invite", Message: "Old instructions", Due: "2035-01-03T14:06:00Z", Key: "invite"}
	item := h.update(user, create, spec.WorkOpen)
	draft, err := h.s.store.work(h.pid, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	edit := spec.WorkUpdate{Action: "edit", ID: item.ID, Title: " Venue ", Message: " Ask me for the venue. "}
	if _, err = h.s.editWork(t.Context(), h.pid, 0, edit, item.UpdatedAt); err == nil {
		t.Fatal("missing user")
	}
	if _, err = h.s.updateWork(t.Context(), h.pid, interactionActor{agent: h.files}, edit); err == nil {
		t.Fatal("agent could edit draft")
	}
	updated, err := h.s.editWork(t.Context(), h.pid, 1, edit, item.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title != "Venue" || updated.Instructions != "Ask me for the venue." || updated.ID != item.ID || updated.Due != item.Due || updated.UpdatedAt == item.UpdatedAt || updated.OwnerID != 0 || len(updated.Events) != 2 || updated.Events[1].Action != workEdited || updated.Events[1].UserID != 1 {
		t.Fatal(updated)
	}
	edit.Message = "Overwrite"
	if _, err = h.s.editWork(t.Context(), h.pid, 1, edit, item.UpdatedAt); err == nil {
		t.Fatal("stale edit won")
	}
	if got := h.update(user, create, spec.WorkOpen); got.Title != updated.Title || got.ID != item.ID {
		t.Fatal("create retry changed work", got)
	}
	assign := spec.WorkUpdate{Action: "assign", ID: item.ID, Agent: "files"}
	if err = h.s.handOver(t.Context(), h.pid, user, draft, workEvent{who: spec.Owner, user: 1}, assign); err == nil || len(h.wire.calls) != 0 || len(h.rows("receive")) != 0 {
		t.Fatal("delivered stale version", err)
	}
	assigned := h.update(user, assign, spec.WorkOpen)
	if _, err = h.s.editWork(t.Context(), h.pid, 1, edit, assigned.UpdatedAt); err == nil {
		t.Fatal("changed assigned work")
	}
	if len(h.wire.calls) != 1 || !strings.Contains(h.wire.calls[0], updated.Instructions) || strings.Contains(h.wire.calls[0], item.Instructions) {
		t.Fatal(h.wire.calls)
	}
}

func TestWorkCallDetailsBoundToAssignment(t *testing.T) {
	h := newHandoffTest(t)
	user := interactionActor{user: 1}
	one := h.update(user, spec.WorkUpdate{Action: "create", Agent: "files", Title: "Check rates"}, spec.WorkOpen)
	two := h.update(user, spec.WorkUpdate{Action: "create", Agent: "files", Title: "Other task"}, spec.WorkOpen)
	row, err := h.s.store.work(h.pid, one.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.s.store.dbExec("UPDATE system_interactions SET execution_id='exec-a' WHERE work_id=?", one.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err = h.s.store.InsertTelemetry([]TelemetryEvent{
		activityTestEvent("call", h.files.ID, row.workerThread, "tool.call", now, `{"name":"fetch","tool_span_id":"read","execution_ids":["exec-a"],"args":{"city":"Paris"}}`),
		activityTestEvent("result", h.files.ID, row.workerThread, "tool.result", now.Add(time.Second), `{"name":"fetch","tool_span_id":"read","execution_id":"exec-a","result":"Sunny"}`),
		activityTestEvent("wrong", h.files.ID, "other", "tool.result", now, `{"tool_span_id":"read","execution_id":"exec-a","result":"Other"}`),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := h.s.store.workCall(t.Context(), row, "read")
	if err != nil || got["result"] != "Sunny" || systemJSON(got["arguments"]) != `{"city":"Paris"}` {
		t.Fatal(got, err)
	}
	other, err := h.s.store.work(h.pid, two.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err = h.s.store.workCall(t.Context(), other, "read"); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}

func TestWorkRecentSearchCursor(t *testing.T) {
	h := newHandoffTest(t)
	actor := interactionActor{user: 1}
	var oldest spec.WorkItem
	for i := 0; i <= workPerPage; i++ {
		title := "Task " + strconv.Itoa(i)
		x := h.update(actor, spec.WorkUpdate{Action: "create", Title: title, Key: "work-" + strconv.Itoa(i), Message: "Plan for Cedar Hall"}, spec.WorkOpen)
		if i == 0 {
			oldest = x
		}
	}
	h.update(actor, spec.WorkUpdate{Action: "create", Title: "Other", Key: "other"}, spec.WorkOpen)
	edit := spec.WorkUpdate{Action: "edit", ID: oldest.ID, Title: "Updated task", Message: "Plan for Cedar Hall"}
	if _, err := h.s.editWork(t.Context(), h.pid, actor.user, edit, oldest.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	f := workFilter{recent: true, search: "cedar", status: "active"}
	page, err := h.s.store.listWork(t.Context(), h.pid, f)
	if err != nil || len(page.Items) != workPerPage || page.Items[0].ID != oldest.ID || page.Next == "" {
		t.Fatalf("unexpected first page: %d items, cursor %q, err %v", len(page.Items), page.Next, err)
	}
	f.before = page.Next
	last, err := h.s.store.listWork(t.Context(), h.pid, f)
	if err != nil || len(last.Items) != 1 || last.Items[0].Title != "Task 1" || last.Next != "" {
		t.Fatalf("unexpected second page: %+v, %v", last, err)
	}
	f.before = "1|bad"
	if _, err := h.s.store.listWork(t.Context(), h.pid, f); err == nil {
		t.Fatal("invalid recent cursor accepted")
	}
}
