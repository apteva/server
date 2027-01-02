package main

import (
	"encoding/json"
	spec "github.com/apteva/app-sdk/agentsystem"
	"testing"
)

func TestInboxNews(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Memo")
	input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Tuesday", Key: "memo"})
	reply := oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{Action: "reply", Parent: input.ID, Message: "Ready", Key: "answer"})
	load := func() inboxNews {
		var v inboxNews
		raw := chatRequest(t, s, pid, a.ID, 1, "news", "&inbox=1", "", 200)
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := load(); len(v.Interactions) != 0 || v.Unread[a.ID] != 1 || v.Titles[a.ID][name] != "Memo" {
		t.Fatalf("reply belongs only in chat: %+v", v)
	}
	chatRequest(t, s, pid, a.ID, 1, "news", "", systemJSON(map[string]any{"id": reply.ID, "dismiss": true}), 403)
	chatRequest(t, s, pid, a.ID, 1, "conversations", "", systemJSON(map[string]any{"action": "read", "message": reply.ID, "conversation": name}), 200)
	if v := load(); v.Unread[a.ID] != 0 {
		t.Fatal(v)
	}
	report := oneInteraction(t, s, pid, interactionActor{agent: a}, spec.Input{Action: "send", To: "@owner", Message: "Summary", Key: "report", Data: map[string]any{"card": map[string]any{"type": "report", "title": "Weekly"}}})
	if v := load(); len(v.Interactions) != 1 || v.Read[report.ID] {
		t.Fatal(v)
	}
	chatRequest(t, s, pid, a.ID, 1, "news", "", systemJSON(map[string]any{"id": report.ID}), 200)
	if v := load(); len(v.Interactions) != 1 || !v.Read[report.ID] || v.Dismissed[report.ID] {
		t.Fatal(v)
	}
	chatRequest(t, s, pid, a.ID, 1, "news", "", systemJSON(map[string]any{"id": report.ID, "dismiss": true}), 200)
	if v := load(); !v.Dismissed[report.ID] {
		t.Fatal(v)
	}
	for i := range 22 {
		oneInteraction(t, s, pid, interactionActor{agent: a}, spec.Input{Action: "send", To: "@owner", Message: "Reminder", Key: "ping" + itoa(int64(i))})
	}
	if v := load(); !v.Dismissed[report.ID] || len(v.Interactions) != 23 {
		t.Fatal("notice lost behind recent messages", len(v.Interactions))
	}
	var count int
	if err := s.store.dbQueryRow("SELECT count(*) FROM system_notice_reads WHERE user_id<>1").Scan(&count); err != nil || count != 0 {
		t.Fatal(err, count)
	}
}

func TestAlertSeverityInbox(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Incidents")
	root := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{
		Action: "receive", Key: "ask", Agent: "manager", Conversation: name, Message: "Any issues?",
	})
	want := map[string]string{}
	for _, severity := range []string{"info", "warn", "error", ""} {
		card := map[string]any{"type": "alert", "title": "Projector"}
		if severity != "" {
			card["severity"] = severity
		}
		in := spec.Input{Action: "send", To: spec.Owner, Key: "alert-" + severity, Message: "Drill", Data: map[string]any{"card": card}}
		actor := interactionActor{agent: a}
		if severity == "warn" {
			in.Action, in.Parent, in.To = "reply", root.ID, ""
			actor.thread = talkThread(name)
		}
		x := oneInteraction(t, s, pid, actor, in)
		want[x.ID] = severity
		if x.Urgent || x.Approval != nil {
			t.Fatal("alert severity changed delivery or permissions")
		}
	}
	var v inboxNews
	raw := chatRequest(t, s, pid, a.ID, 1, "news", "&inbox=1", "", 200)
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	for _, x := range v.Interactions {
		card, ok := x.Data["card"].(map[string]any)
		severity, exists := want[x.ID]
		if !ok || !exists || card["type"] != "alert" || (severity != "" && card["severity"] != severity) || (severity == "" && card["severity"] != nil) {
			t.Fatalf("unexpected or duplicate card %v", card)
		}
		delete(want, x.ID)
	}
	if len(want) != 0 {
		t.Fatal("missing alerts", want)
	}
}

func TestChatReadArchivesOnlySeenNotices(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Project")
	reply := func(key, kind string) string {
		input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: key, Key: "ask-" + key})
		x := oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{
			Action: "reply", Parent: input.ID, Key: key, Message: key,
			Data: map[string]any{"card": map[string]any{"type": kind, "title": key}},
		})
		return x.ID
	}
	report := reply("weekly", "report")
	alert := reply("warning", "alert")
	later := reply("later", "report")
	other := oneInteraction(t, s, pid, interactionActor{agent: a}, spec.Input{Action: "send", To: "@owner", Key: "other", Message: "Room", Data: map[string]any{"card": map[string]any{"type": "alert", "title": "Room"}}})
	read := func(id string) {
		chatRequest(t, s, pid, a.ID, 1, "conversations", "", systemJSON(map[string]any{"action": "read", "message": id, "conversation": name}), 200)
	}
	read(alert)
	read(report) // Out-of-order reads must not reopen an alert.
	var v inboxNews
	raw := chatRequest(t, s, pid, a.ID, 1, "news", "&inbox=1", "", 200)
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Interactions) != 4 || !v.Dismissed[report] || !v.Dismissed[alert] || !v.Read[report] || !v.Read[alert] || v.Read[later] || v.Read[other.ID] || len(v.Dismissed) != 2 {
		t.Fatalf("wrong chat read boundary: read=%v archived=%v", v.Read, v.Dismissed)
	}
}
