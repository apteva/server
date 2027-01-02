package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

type ownerAppTest struct {
	*testing.T
	s   *Server
	pid string
}

func (o ownerAppTest) app(name string, project any, permissions ...sdk.Permission) (int64, string) {
	o.Helper()
	id := seedInstallWithBindings(o.T, o.s, name, sdk.Manifest{Schema: sdk.SchemaCurrent, Name: name, DisplayName: "The " + name, Requires: sdk.Requires{Permissions: permissions}}, nil)
	if _, err := o.s.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", project, id); err != nil {
		o.Fatal(err)
	}
	token, err := o.s.appInstallToken(id)
	if err != nil {
		o.Fatal(err)
	}
	return id, token
}

// post sends a callback through the same authentication as a live app.
func (o ownerAppTest) post(token, session, path string, body map[string]any) (int, string) {
	if body["project_id"] == nil {
		body["project_id"] = o.pid
	}
	r := httptest.NewRequest("POST", "/apps/callback/"+path, strings.NewReader(systemJSON(body)))
	r.Header.Set("Authorization", "Bearer "+token)
	if session != "" {
		r.Header.Set("X-Apteva-User-Session", session)
	}
	w := httptest.NewRecorder()
	o.s.authMiddleware(o.s.handleAppCallback)(w, r)
	return w.Code, w.Body.String()
}
func (o ownerAppTest) want(status int, token, session string, body map[string]any) string {
	o.Helper()
	code, out := o.post(token, session, "system/owner", body)
	if code != status {
		o.Fatalf("status %d, want %d: %s", code, status, out)
	}
	return out
}
func (o ownerAppTest) ask(token, key, message string, more map[string]any) spec.Interaction {
	o.Helper()
	q := map[string]any{"key": key, "message": message}
	for k, v := range more {
		q[k] = v
	}
	var x spec.Interaction
	if err := json.Unmarshal([]byte(o.want(200, token, "", map[string]any{"ask": q})), &x); err != nil || x.ID == "" {
		o.Fatal(err, x)
	}
	return x
}
func (o ownerAppTest) result(token, id string) spec.History {
	o.Helper()
	code, out := o.post(token, "", "system", map[string]any{"id": id})
	var h spec.History
	if code != 200 || json.Unmarshal([]byte(out), &h) != nil {
		o.Fatal(code, out)
	}
	return h
}
func (o ownerAppTest) inbox(token string) spec.OwnerInbox {
	o.Helper()
	var v spec.OwnerInbox
	if err := json.Unmarshal([]byte(o.want(200, token, "", map[string]any{"inbox": true})), &v); err != nil {
		o.Fatal(err)
	}
	return v
}
func (o ownerAppTest) session(email string, role ProjectRole) (int64, string) {
	o.Helper()
	u, err := o.s.store.CreateUser(email, "hash")
	if err != nil {
		o.Fatal(err)
	}
	if role != "" {
		if _, err = o.s.store.db.Exec("INSERT INTO project_members(project_id,user_id,role) VALUES(?,?,?)", o.pid, u.ID, role); err != nil {
			o.Fatal(err)
		}
	}
	if err = o.s.store.CreateSession(email, u.ID, time.Now().Add(time.Hour)); err != nil {
		o.Fatal(err)
	}
	return u.ID, email
}

func TestAppAsksOwner(t *testing.T) {
	s, pid, _, _, _, wire := runtimeFixture(t)
	o := ownerAppTest{t, s, pid}
	install, wallet := o.app("wallet", pid, sdk.PermOwnerAsk, sdk.PermEventsSubscribe)
	_, plain := o.app("plain", pid, sdk.PermInstancesWrite)
	_, quiet := o.app("quiet", pid, sdk.PermOwnerAsk)
	_, elsewhere := o.app("elsewhere", "another-project", sdk.PermOwnerAsk)
	owner, ownerSession := o.session("owner@test.local", ProjectOwner)
	viewer, _ := o.session("viewer@test.local", ProjectViewer)

	question := map[string]any{"key": "transfer-1", "message": "Send $200 to Ada?\nInvoice 7", "choices": []string{"Approve", "Reject"}}
	o.want(403, plain, "", map[string]any{"ask": question})
	o.want(403, elsewhere, "", map[string]any{"ask": question})
	o.want(400, wallet, "", map[string]any{"ask": question, "inbox": true})
	o.want(400, wallet, "", map[string]any{"ask": map[string]any{"key": "x", "message": " "}})
	o.want(400, wallet, "", map[string]any{"ask": map[string]any{"key": "x", "message": "x", "choices": []string{""}}})
	o.want(403, quiet, "", map[string]any{"ask": map[string]any{"key": "x", "message": "x", "notify": true}})

	x := o.ask(wallet, "transfer-1", "Send $200 to Ada?\nInvoice 7", map[string]any{"choices": []string{"Approve", "Reject"}, "notify": true})
	if x.Status != "pending" || x.To != spec.Owner || x.App != "The wallet" || x.SenderID != 0 {
		t.Fatal(x)
	}
	// A retry returns the same question. The same key with other text is refused.
	if again := o.ask(wallet, "transfer-1", "Send $200 to Ada?\nInvoice 7", map[string]any{"choices": []string{"Approve", "Reject"}, "notify": true}); again.ID != x.ID || !again.Duplicate {
		t.Fatal(again)
	}
	o.want(409, wallet, "", map[string]any{"ask": map[string]any{"key": "transfer-1", "message": "Send $900 to Eve?"}})
	// The Inbox lists it, and only people who can answer get a notification.
	open, err := s.store.ownerRequests(t.Context(), pid, "", 0)
	if err != nil || len(open) != 1 || open[0].ID != x.ID {
		t.Fatal(open, err)
	}
	bell := func(uid int64) []userNotification {
		items, err := s.readUserNotifications(uid, 0, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	if got := bell(owner); len(got) != 1 || got[0].Read || got[0].Title != "The wallet asks" || got[0].Body != "Send $200 to Ada?" || got[0].URL != "/inbox?project="+pid {
		t.Fatal(got)
	}
	if got := bell(viewer); len(got) != 0 {
		t.Fatal(got)
	}
	// Another app cannot read, withdraw or answer the question.
	if code, _ := o.post(quiet, "", "system", map[string]any{"id": x.ID}); code != 403 {
		t.Fatal(code)
	}
	o.want(404, quiet, "", map[string]any{"withdraw": map[string]string{"id": x.ID, "reason": "x"}})
	answer := map[string]any{"answer": map[string]string{"id": x.ID, "message": "Approve"}}
	o.want(403, wallet, ownerSession, answer)

	reply, err := s.answerOwner(t.Context(), pid, interactionActor{user: owner}, spec.Answer{ID: x.ID, Message: "Approve\nFrom the main account"}, false)
	if err != nil || reply.Choice != "Approve" || reply.To != "@app" {
		t.Fatal(reply, err)
	}
	h := o.result(wallet, x.ID)
	if len(h.Interactions) != 2 || h.Interactions[0].Status != "completed" || h.Interactions[1].Choice != "Approve" || h.Interactions[1].UserID != owner || !strings.Contains(h.Interactions[1].Message, "main account") {
		t.Fatal(h)
	}
	if got := bell(owner); len(got) != 0 {
		t.Fatal("an answered question reappeared as a notification", got)
	}
	if len(wire.calls) != 0 {
		t.Fatal("an app question reached an agent", wire.calls)
	}
	if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: owner}, spec.Answer{ID: x.ID, Message: "Reject"}, false); err == nil {
		t.Fatal("answered twice")
	}
	// The app gets one event without the private text.
	var raw string
	var target int64
	if err = s.store.db.QueryRow("SELECT event_json,install_id FROM app_event_target_outbox").Scan(&raw, &target); err != nil || target != install || strings.Contains(raw, "main account") || strings.Contains(raw, "Approve") {
		t.Fatal(err, target, raw)
	}
	events := make(chan sdk.Event, 1)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev sdk.Event
		_ = json.NewDecoder(r.Body).Decode(&ev)
		events <- ev
		w.WriteHeader(204)
	}))
	defer sidecar.Close()
	s.installedApps = NewInstalledAppsRegistry()
	s.installedApps.Add(&InstalledApp{InstallID: install, AppName: "wallet", ProjectID: pid, SidecarURL: sidecar.URL, Token: "app-token"})
	NewAppEventDispatcher(s).drainAppEventTargets(t.Context())
	select {
	case ev := <-events:
		if got, ok := sdk.DecodeSystemReply(ev); !ok || got.Parent != x.ID {
			t.Fatal(ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the app got no event")
	}

	// A withdrawn question leaves the page and the bell, and takes no answer.
	y := o.ask(wallet, "transfer-2", "Send $5?", nil)
	o.want(400, wallet, "", map[string]any{"withdraw": map[string]string{"id": y.ID}})
	for range 2 {
		o.want(200, wallet, "", map[string]any{"withdraw": map[string]string{"id": y.ID, "reason": "Decided in the app"}})
	}
	if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: owner}, spec.Answer{ID: y.ID, Message: "ok"}, false); err == nil {
		t.Fatal("answered a withdrawn question")
	}
	if open, _ = s.store.ownerRequests(t.Context(), pid, "", 0); len(open) != 0 || len(bell(owner)) != 0 {
		t.Fatal(open)
	}
	o.want(409, wallet, "", map[string]any{"withdraw": map[string]string{"id": x.ID, "reason": "late"}})
	// One app cannot flood the owner, and a removed app leaves no questions.
	for i := range maxAppQuestions {
		o.ask(quiet, "q"+strconv.Itoa(i), "Question", nil)
	}
	o.want(429, quiet, "", map[string]any{"ask": map[string]any{"key": "more", "message": "Question"}})
	o.ask(quiet, "q1", "Question", nil)
	o.ask(wallet, "other", "Still works", nil)
	if _, err = s.store.db.Exec("DELETE FROM app_installs WHERE id<>?", install); err != nil {
		t.Fatal(err)
	}
	if open, _ = s.store.ownerRequests(t.Context(), pid, "", 0); len(open) != 1 || open[0].Message != "Still works" {
		t.Fatal(len(open))
	}
	// An app in a test run never reaches the real owner.
	if _, err = s.store.db.Exec("UPDATE app_installs SET source='environment'"); err != nil {
		t.Fatal(err)
	}
	o.want(403, wallet, "", map[string]any{"ask": map[string]any{"key": "sandbox", "message": "x"}})
}

func TestAppAsksInProjectWithoutAgents(t *testing.T) {
	s, _, _ := systemFixture(t)
	p, err := s.store.CreateProject(1, "Empty", "", "")
	if err != nil {
		t.Fatal(err)
	}
	o := ownerAppTest{t, s, p.ID}
	_, app := o.app("wallet", "", sdk.PermOwnerAsk)
	x := o.ask(app, "first", "Which colour?", nil)
	if _, err = s.answerOwner(t.Context(), p.ID, interactionActor{user: 1}, spec.Answer{ID: x.ID, Message: "Blue"}, false); err != nil {
		t.Fatal(err)
	}
	if h := o.result(app, x.ID); len(h.Interactions) != 2 || h.Interactions[1].Message != "Blue" || h.Interactions[1].Choice != "" {
		t.Fatal(h)
	}
}

func TestInboxAppShowsAndAnswers(t *testing.T) {
	s, pid, _, manager, _, wire := runtimeFixture(t)
	o := ownerAppTest{t, s, pid}
	_, inbox := o.app("inbox", "", sdk.PermOwnerInbox)
	_, wallet := o.app("wallet", pid, sdk.PermOwnerAsk)
	_, owner := o.session("owner@test.local", ProjectOwner)
	_, editor := o.session("editor@test.local", ProjectEditor)
	_, stranger := o.session("stranger@test.local", "")

	agent := interactionActor{agent: manager}
	asked := oneInteraction(t, s, pid, agent, spec.Input{Action: "request", To: spec.Owner, Key: "q", Message: "Which month?"})
	oneInteraction(t, s, pid, agent, spec.Input{Action: "send", To: spec.Owner, Key: "n", Message: "The report is ready"})
	fromApp := o.ask(wallet, "t", "Send $5?", map[string]any{"choices": []string{"Yes", "No"}})

	o.want(403, wallet, "", map[string]any{"inbox": true})
	o.want(403, inbox, stranger, map[string]any{"inbox": true})
	v := o.inbox(inbox)
	if len(v.Requests) != 2 || v.Requests[0].ID != asked.ID || v.Requests[1].App != "The wallet" || len(v.Messages) != 1 || v.Messages[0].Message != "The report is ready" {
		t.Fatal(v)
	}
	// Neither the app nor someone who does not own the project can answer.
	answer := func(id, message string) map[string]any {
		return map[string]any{"answer": map[string]string{"id": id, "message": message}}
	}
	o.want(403, inbox, "", answer(asked.ID, "March"))
	o.want(403, inbox, editor, answer(asked.ID, "March"))
	o.want(401, inbox, "expired", answer(asked.ID, "March"))
	if len(wire.calls) != 0 {
		t.Fatal(wire.calls)
	}
	o.want(200, inbox, owner, answer(asked.ID, "March"))
	if len(wire.calls) != 1 || !strings.Contains(wire.calls[0], "March") {
		t.Fatal(wire.calls)
	}
	o.want(200, inbox, owner, answer(fromApp.ID, "No"))
	if h := o.result(wallet, fromApp.ID); h.Interactions[1].Choice != "No" {
		t.Fatal(h)
	}
	if v = o.inbox(inbox); len(v.Requests) != 0 {
		t.Fatal(v)
	}
}

func TestWorkProgress(t *testing.T) {
	h := newHandoffTest(t)
	manager, files := interactionActor{agent: h.manager}, interactionActor{agent: h.files}
	x := oneInteraction(t, h.s, h.pid, manager, spec.Input{Action: "delegate", To: "files", Key: "a", Title: "Check pages", Message: "Check them"})
	h.refuse(manager, spec.WorkUpdate{ID: x.ID, Action: "progress", Reason: "no"}, "only the agent")
	h.refuse(interactionActor{user: 1}, spec.WorkUpdate{ID: x.ID, Action: "progress", Reason: "no"}, "only the agent")
	h.refuse(interactionActor{install: 9}, spec.WorkUpdate{ID: x.ID, Action: "progress", Reason: "no"}, "only the agent")
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "progress"}, "say what is done")
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "progress", Done: 4, Total: 3}, "say what is done")
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "wait", Reason: "x", Done: 1}, "belong to progress")
	w := h.update(files, spec.WorkUpdate{ID: x.ID, Action: "progress", Reason: "Home page checked", Done: 3, Total: 10}, spec.WorkWorking)
	if len(w.Progress) != 1 || w.Progress[0].Done != 3 || w.Progress[0].Total != 10 || w.Progress[0].Message != "Home page checked" || w.Progress[0].CreatedAt == "" {
		t.Fatal(w.Progress)
	}
	// Reported progress counts as activity, so nobody chases the agent.
	h.settle(h.files)
	h.age(time.Hour)
	h.update(files, spec.WorkUpdate{ID: x.ID, Action: "progress", Done: 4, Total: 10}, spec.WorkWorking)
	h.check()
	h.want(0, 0, x, "pending")
	for i := range spec.MaxProgress + 5 {
		w = h.update(files, spec.WorkUpdate{ID: x.ID, Action: "progress", Reason: "Step " + strconv.Itoa(i)}, spec.WorkWorking)
	}
	if len(w.Progress) != spec.MaxProgress || w.Progress[spec.MaxProgress-1].Message != "Step 24" {
		t.Fatal(w.Progress)
	}
	oneInteraction(t, h.s, h.pid, files, spec.Input{Action: "reply", Parent: x.ID, Key: "done", Message: "All checked"})
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "progress", Reason: "late"}, "finished")
	if w = h.work(x.ID); w.Status != spec.WorkDone || len(w.Progress) != spec.MaxProgress {
		t.Fatal(w)
	}
}

func TestAppReportsProgressOnItsWork(t *testing.T) {
	a := systemApp(t)
	other := a.attach(t, "other")
	x := a.send(t, systemBody{"interface": "inbox", "key": "step", "message": "Do it", "title": "Step 1"})
	update := func() systemBody {
		return systemBody{"work_update": map[string]any{"id": x.ID, "action": "progress", "reason": "Halfway", "done": 1, "total": 2}}
	}
	a.call(t, other, update(), 403)
	if out := a.call(t, a.install, update(), 200); !strings.Contains(out, "Halfway") {
		t.Fatal(out)
	}
	if out := a.call(t, a.install, systemBody{"work": map[string]bool{"open": true}}, 200); !strings.Contains(out, `"total":2`) {
		t.Fatal(out)
	}
}
