package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestNativeCardReview(t *testing.T) {
	s, pid, _, _, _, _ := runtimeFixture(t)
	a, err := s.store.GetOrCreatePlatformHelper(1, "Chat")
	if err != nil {
		t.Fatal(err)
	}
	setPlatformHelperActivated(a, true)
	if err := s.store.UpdateAgent(a); err != nil {
		t.Fatal(err)
	}
	c := newTestChat(t, s, pid, a.ID, 1, "Private")
	a.ProjectID = pid
	actor := interactionActor{agent: a, thread: helperThread(pid, c), user: 1}
	draft := func(key, old string) spec.Interaction {
		root := oneInteraction(t, s, pid, interactionActor{user: 1, expectedTarget: a.ID}, spec.Input{Agent: helperAddress(a.ID), Action: "receive", Conversation: c, Message: "New assistant", Key: key})
		return oneInteraction(t, s, pid, actor, spec.Input{Action: "request", To: spec.Owner, Parent: root.ID, Key: "draft-" + key, Message: "Your draft", Data: map[string]any{"card": agentCard("Ada", "Write", old)}})
	}
	x := draft("first", "")
	get := func(uid int64) string { return chatRequest(t, s, pid, a.ID, uid, "requests", "&attention=1", "", 200) }
	if strings.Count(get(1), x.ID) != 1 || strings.Contains(get(2), x.ID) {
		t.Fatal("draft missing, repeated or leaked", get(1))
	}
	action := func(uid int64, op string, version, want int) {
		chatRequest(t, s, pid, a.ID, uid, "requests", "", systemJSON(map[string]any{"id": x.ID, "review": reviewChange{Action: op, Version: version, Values: map[string]string{"name": "Editor", "instructions": "Write"}}}), want)
	}
	action(2, "dismiss", 0, 403)
	action(1, "complete", 0, 403)
	action(1, "dismiss", 0, 200)
	action(1, "reopen", 0, 409)
	if body := get(1); !strings.Contains(body, "Editor") || !strings.Contains(body, "dismissed") {
		t.Fatal(body)
	}
	action(1, "execute", 1, 403)
	create := func(version int) error {
		_, e := s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: x.ID, Message: systemJSON(cardResponse{Action: "create_agent", Values: map[string]string{"name": "Ada revised", "instructions": "Write"}, Version: version})}, false)
		return e
	}
	if create(1) == nil {
		t.Fatal("dismissed draft created")
	}
	action(1, "reopen", 1, 200)
	if create(0) == nil {
		t.Fatal("stale draft created")
	}
	next := draft("second", x.ID)
	if body := get(1); strings.Contains(body, `"id":"`+x.ID+`"`) || !strings.Contains(body, next.ID) {
		t.Fatal(body)
	}
	action(1, "reopen", 3, 409)
	if create(3) == nil {
		t.Fatal("superseded draft created")
	}
	x = next
	if err := create(0); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(get(1), x.ID) {
		t.Fatal("completed draft still pending")
	}
	action(1, "dismiss", 0, 409)
	var call systemRPC
	call.Method = "tools/call"
	call.Params.Name = "agents_create"
	attempt := func(thread, name string, extra bool) error {
		args := map[string]any{"name": name, "directive": "Write", "idempotency_key": x.ID}
		if name == "wrong directive" {
			args["name"] = "Ada revised"
			args["directive"] = "Other instructions"
		}
		if extra {
			args["config"] = map[string]any{}
		}
		call.Params.Arguments, _ = json.Marshal(args)
		_, _, e := s.reviewedAgentCall(pid, thread, a, call)
		return e
	}
	if attempt(actor.thread, "wrong directive", false) == nil || attempt(actor.thread, "Ada", false) == nil || attempt("other", "Ada revised", false) == nil || attempt(actor.thread, "Ada revised", true) == nil {
		t.Fatal("unreviewed arguments accepted")
	}
	if e := attempt(actor.thread, "Ada revised", false); e != nil {
		t.Fatal(e)
	}
	var n int
	if e := s.store.dbQueryRow("SELECT count(*) FROM agents WHERE name='Ada revised'").Scan(&n); e != nil || n != 0 {
		t.Fatal("answer executed an action", e)
	}
	if e := s.claimReview(pid, x.ID); e != nil {
		t.Fatal(e)
	}
	if s.claimReview(pid, x.ID) == nil {
		t.Fatal("replayed decision")
	}
	root := oneInteraction(t, s, pid, interactionActor{user: 1, expectedTarget: a.ID}, spec.Input{Agent: helperAddress(a.ID), Action: "receive", Conversation: c, Message: "New work", Key: "new-work"})
	q := oneInteraction(t, s, pid, actor, spec.Input{Action: "request", To: spec.Owner, Parent: root.ID, Key: "draft-work", Message: "Review", Data: map[string]any{"card": workCard("Plan", "Schedule", "")}})
	invoke := func() string {
		var rpc systemRPC
		rpc.Method = "tools/call"
		rpc.Params.Name = "system_work_update"
		rpc.Params.Arguments, _ = json.Marshal(map[string]string{"action": "create", "key": q.ID})
		w := httptest.NewRecorder()
		s.callRuntimeTool(w, httptest.NewRequest("POST", "/", nil), []byte(systemJSON(rpc)), rpc, pid, interactionActor{agent: a, thread: actor.thread})
		return w.Body.String()
	}
	if got := invoke(); !strings.Contains(got, "isError") {
		t.Fatal("unreviewed work", got)
	}
	if _, e := s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: q.ID, Message: `{"action":"create_work","values":{"title":"Edited plan","instructions":"Schedule"}}`}, false); e != nil {
		t.Fatal(e)
	}
	if got := invoke(); !strings.Contains(got, "Edited plan") {
		t.Fatal(got)
	}
	if got := invoke(); !strings.Contains(got, "isError") {
		t.Fatal("duplicated work", got)
	}
}
func TestProposalCardRecovery(t *testing.T) {
	h := newDeliveryTest(t)
	q := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "request", To: spec.Owner, Key: "plan", Message: "Review plan", Data: map[string]any{"card": messageCard{Type: "proposal", Title: "Plan", Actions: []cardAction{{ID: "accept", Label: "Accept"}}}}})
	h.stopped[h.manager.ID] = true
	for i, op := range []string{"dismiss", "reopen"} {
		if _, e := h.s.commitReview(t.Context(), h.pid, 1, q.ID, reviewChange{Action: op, Version: i}); e != nil {
			t.Fatal(e)
		}
	}
	answer := spec.Answer{ID: q.ID, Message: `{"action":"accept","version":2}`}
	reply, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, answer, false)
	if e != nil {
		t.Fatal(e)
	}
	if again, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, answer, false); e != nil || again.ID != reply.ID {
		t.Fatal(again, e)
	}
	notices := h.rows("notice")
	if len(notices) != 2 || h.heard(reply.ID) != 0 {
		t.Fatal(notices, reply)
	}
	h.stopped[h.manager.ID] = false
	h.deliver(time.Now())
	h.deliver(time.Now())
	for _, id := range []string{notices[0].ID, notices[1].ID, reply.ID} {
		if h.heard(id) != 1 {
			t.Fatal("expected exactly one delivery", h.row(id), h.wire.calls)
		}
	}
}
func TestAppCardLifecycle(t *testing.T) {
	s, pid, _, _, _, wire := runtimeFixture(t)
	o := ownerAppTest{t, s, pid}
	install, token := o.app("contacts", pid, sdk.PermOwnerAsk, sdk.PermEventsSubscribe)
	owner, _ := o.session("contacts@test.local", ProjectOwner)
	card := messageCard{Type: "proposal", Title: "Review", Actions: []cardAction{{ID: "create_agent", Label: "Save contact"}}}
	q := o.ask(token, "contact-review", "Save?", map[string]any{"card": card, "notify": true})
	for i, op := range []string{"dismiss", "reopen"} {
		if _, e := s.reviewProposal(httptest.NewRequest("POST", "/", nil), pid, owner, q.ID, reviewChange{Action: op, Version: i}); e != nil {
			t.Fatal(e)
		}
	}
	r, e := s.answerOwner(t.Context(), pid, interactionActor{user: owner}, spec.Answer{ID: q.ID, Message: `{"action":"create_agent","version":2}`}, false)
	if e != nil || r.Decision != "" || r.RecipientID != 0 || len(wire.calls) > 0 {
		t.Fatal(r, e)
	}
	history := o.result(token, q.ID).Interactions
	if len(history) != 4 || history[1].Data["event"] != "dismissed" || history[2].Data["event"] != "reopened" || history[3].ID != r.ID {
		t.Fatal(history)
	}
	for _, x := range history[1:] {
		var raw string
		if e = s.store.dbQueryRow("SELECT event_json FROM app_event_target_outbox WHERE install_id=? AND json_extract(event_json,'$.data.event_id')=?", install, x.ID).Scan(&raw); e != nil {
			t.Fatal(e, x.ID)
		}
		var ev sdk.Event
		if e = json.Unmarshal([]byte(raw), &ev); e != nil {
			t.Fatal(e)
		}
		ev.DeliveryID = "delivery-" + x.ID
		if e = s.authorizeSystemReply(install, pid, ev); e != nil || s.authorizeSystemReply(install+1, pid, ev) == nil {
			t.Fatal(e)
		}
		if n, ok := sdk.DecodeSystemReply(ev); !ok || n.Parent != q.ID || n.Action != x.Action || len(n.Data) > 0 || n.Choice != "" {
			t.Fatal(n, ok)
		}
	}
}
func TestAppCardAnswer(t *testing.T) {
	s, pid, _, _, _, _ := runtimeFixture(t)
	o := ownerAppTest{t, s, pid}
	_, token := o.app("contacts", pid, sdk.PermOwnerAsk)
	owner, _ := o.session("contacts@test.local", ProjectOwner)
	card := map[string]any{"type": "proposal", "title": "Contact", "actions": []map[string]string{{"id": "save", "label": "Save"}}, "fields": []map[string]any{{"key": "email", "label": "Email", "type": "email", "required": true}}}
	question := o.ask(token, "contact", "Add?", map[string]any{"card": card})
	if _, err := parseCard(question.Data["card"], true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`UPDATE apps SET manifest_json=json_set(manifest_json,'$.provides.ui_components',json(?)) WHERE name='contacts'`, systemJSON([]sdk.UIComponent{
		{Name: "contact", Entry: "/ui/contact.mjs", Slots: []string{sdk.UIComponentSlotChatMessageAttachment}},
		{Name: "foreign", Entry: "/ui/other.mjs", Slots: []string{"dashboard.widget"}},
	})); err != nil {
		t.Fatal(err)
	}
	card["component"] = "contact"
	preview := o.ask(token, "preview", "Review", map[string]any{"card": card})
	if got, err := parseCard(preview.Data["card"], true); err != nil || got.Component != "contact" || preview.InstallID == 0 {
		t.Fatal(preview, err)
	}
	card["component"] = "foreign"
	o.want(403, token, "", map[string]any{"ask": map[string]any{"key": "wrong", "message": "Review", "card": card}})
	delete(card, "component")
	card["type"] = "approval"
	o.want(400, token, "", map[string]any{"ask": map[string]any{"key": "fake", "message": "Approve", "card": card}})
	answer := func(message string) (spec.Interaction, error) {
		return s.answerOwner(t.Context(), pid, interactionActor{user: owner}, spec.Answer{ID: question.ID, Message: message}, false)
	}
	for _, bad := range []string{"Yes", `{"action":"save"}`, `{"action":"approve"}`, `{"action":"save","values":{"email":"invalid"}}`, `{"action":"save","values":{"email":"a@example.org","role":"admin"}}`} {
		if _, e := answer(bad); e == nil {
			t.Fatal(bad)
		}
	}
	good := `{"action":"save","values":{"email":"a@example.org"}}`
	r, e := answer(good)
	if e != nil || r.Choice != "save" || r.Decision != "" || r.Parent != question.ID {
		t.Fatal(e, r)
	}
	if _, e = answer(strings.Replace(good, "a@", "b@", 1)); e == nil {
		t.Fatal("changed replay accepted")
	}
	out, _ := json.Marshal(o.result(token, question.ID))
	if strings.Count(string(out), "a@example.org") != 1 {
		t.Fatal(string(out))
	}
}

func TestInboxResourceRecovery(t *testing.T) {
	s, pid, _, _, _, _ := runtimeFixture(t)
	result, err := s.store.db.Exec(`INSERT INTO connections(user_id,project_id,app_slug,app_name,name,auth_type,encrypted_credentials,status)
 VALUES(1,?,'test','Test','Private integration','oauth2','x','expired')`, pid)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	check := func(project string, user int64, want bool) {
		t.Helper()
		rows, e := s.store.attentionAlerts(t.Context(), project, user)
		if e != nil {
			t.Fatal(e)
		}
		count := 0
		for _, v := range rows {
			if v.Kind == "connection" && v.ID == id {
				count++
			}
		}
		if (count == 1) != want || count > 1 {
			t.Fatal(rows)
		}
	}
	check(pid, 1, true)
	check(pid, 2, false)
	check("another", 1, false)
	if _, err = s.store.db.Exec(`UPDATE connections SET status='active' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	check(pid, 1, false)
}

func TestAlertSeverityValidation(t *testing.T) {
	for _, value := range []any{"critical", "warning", "", "WARN", true, 1, []string{"info"}} {
		if _, err := parseCard(map[string]any{"type": "alert", "title": "Incident", "severity": value}, false); err == nil {
			t.Errorf("accepted severity %v", value)
		}
	}
	for _, kind := range []string{"report", "resource", "proposal", "confirmation", "form", "alert"} {
		request := kind == "proposal" || kind == "confirmation" || kind == "form"
		card := map[string]any{"type": kind, "title": "Test", "severity": "error"}
		if request || kind == "alert" {
			card["actions"] = []cardAction{{ID: "save", Label: "Save"}}
		}
		if _, err := parseCard(card, request); err == nil {
			t.Errorf("accepted severity on %s or allowed alert actions", kind)
		}
	}
}
