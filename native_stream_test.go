package main

import (
	"encoding/json"
	spec "github.com/apteva/app-sdk/agentsystem"
	"strings"
	"testing"
)

func TestNativeReplyPrefix(t *testing.T) {
	raw := `{"parent_id":"first","data":{"message":"secret"},"message":"Here: \"test\" \uD83C\uDF4B done","key":"hidden"}`
	want := "Here: \"test\" 🍋 done"
	for i := range len(raw) + 1 {
		id, text, end := replyPrefix([]byte(raw[:i]))
		if text != "" && (id != "first" || !strings.HasPrefix(want, text)) || end && text != want || i == len(raw) && !end {
			t.Fatalf("byte %d: %s %q %v", i, id, text, end)
		}
	}
	for _, raw := range []string{`{"data":{"parent_id":"x"},"message":"hidden`, `{"parent_id":"x","parent_id":"y","message":"hidden`, `{"parent_id":"x","message":{"text":"hidden"}}`, `{"parent_id":"x","message":"bad\g`} {
		if _, text, _ := replyPrefix([]byte(raw)); text != "" {
			t.Fatal(text)
		}
	}
}

func TestNativePrivatePreview(t *testing.T) {
	s, pid, _, a, b, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "")
	x := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Action: "receive", Key: "memo", Agent: "manager", Conversation: name, Message: "Plan my week"})
	if !strings.Contains(chatRequest(t, s, pid, a.ID, 1, "conversations", "", "", 200), "Plan my week") {
		t.Fatal("no automatic title")
	}
	o := previewOwner{pid, 1}
	ch, done := s.chatStreams.watch(o)
	defer done()
	other, closeOther := s.chatStreams.watch(previewOwner{pid, 2})
	defer closeOther()
	push := func(agent int64, thread, execution, tool, call, chunk string, offset int) {
		data, _ := json.Marshal(replyChunk{Tool: tool, Request: "run", Executions: []string{execution}, ID: call, Chunk: chunk, Offset: &offset})
		s.ingestChat([]TelemetryEvent{{AgentID: agent, ThreadID: thread, Type: "llm.tool_chunk", Data: data}})
	}
	thread := talkThread(name)
	chunk := `{"parent_id":"` + x.ID + `","message":"Hello`
	push(a.ID, thread, "unrelated", systemReplyTool, "bad", chunk, 0)
	push(a.ID, "main", x.ExecutionID, systemReplyTool, "bad", chunk, 0)
	push(b.ID, thread, x.ExecutionID, systemReplyTool, "bad", chunk, 0)
	push(a.ID, thread, x.ExecutionID, "system_request", "bad", chunk, 0)
	if len(ch) != 0 || len(other) != 0 {
		t.Fatal("wrong preview recipient")
	}
	push(a.ID, thread, x.ExecutionID, systemReplyTool, "ok", chunk, 0)
	push(a.ID, thread, x.ExecutionID, systemReplyTool, "ok", "dropped", len(chunk)+1)
	push(a.ID, thread, x.ExecutionID, systemReplyTool, "ok", chunk, 0)
	if len(ch) != 1 || len(other) != 0 || s.chatStreams.snapshots(o, a.ID, name)[x.ID] != "Hello" {
		t.Fatal("bad snapshot")
	}
	for _, q := range []previewOwner{{pid, 2}, {"wrong", 1}} {
		if len(s.chatStreams.snapshots(q, a.ID, name)) != 0 {
			t.Fatal("preview exposed")
		}
	}
	if len(s.chatStreams.snapshots(o, a.ID, "")) != 0 {
		t.Fatal("wrong conversation")
	}
	chatRequest(t, s, pid, a.ID, 2, "conversations", "", systemJSON(map[string]string{"action": "stop", "message": x.ID, "conversation": name}), 403)
	oneInteraction(t, s, pid, interactionActor{agent: a, thread: thread}, spec.Input{Action: "reply", Parent: x.ID, Message: "Final", Key: "r"})
	push(a.ID, thread, x.ExecutionID, systemReplyTool, "late", chunk, 0)
	if len(s.chatStreams.snapshots(o, a.ID, name)) != 0 {
		t.Fatal("stale live bubble")
	}
}
