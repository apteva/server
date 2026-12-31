package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func chatRequest(t *testing.T, s *Server, pid string, agent, user int64, path, query, body string, want int) string {
	t.Helper()
	verb := "GET"
	if body != "" {
		verb = "POST"
	}
	rec := httptest.NewRecorder()
	op := "system/" + path
	s.handleSystemRuntime(rec, httptest.NewRequest(verb, "/"+op+"?agent_id="+itoa64(agent)+query, strings.NewReader(body)), pid, user, op)
	if rec.Code != want {
		t.Fatalf("%s %s got %d: %s", verb, path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func newTestChat(t *testing.T, s *Server, pid string, a, u int64, title string) string {
	t.Helper()
	var out chatSummary
	body := chatRequest(t, s, pid, a, u, "conversations", "", systemJSON(map[string]string{"action": "create", "title": title}), 200)
	if json.Unmarshal([]byte(body), &out) != nil || !strings.HasPrefix(out.Conversation, chatPrefix) {
		t.Fatal(body)
	}
	return out.Conversation
}

func TestNativeChatScope(t *testing.T) {
	s, pid, _, a, b, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Memo")
	other := newTestChat(t, s, pid, a.ID, 1, "Travel")
	input := spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Tuesday", Key: "memo"}
	for _, v := range []struct{ id, user int64 }{{a.ID, 2}, {b.ID, 1}} {
		chatRequest(t, s, pid, v.id, v.user, "interactions", "", systemJSON(input), 403)
	}
	x := oneInteraction(t, s, pid, interactionActor{user: 1}, input)
	y := oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{Action: "reply", Parent: x.ID, Message: "ready", Key: "reply"})
	check := func(user int64, search string, want int) []chatSummary {
		var chats []chatSummary
		raw := chatRequest(t, s, pid, a.ID, user, "conversations", "&q="+search, "", 200)
		if json.Unmarshal([]byte(raw), &chats) != nil || len(chats) != want {
			t.Fatal(raw)
		}
		return chats
	}
	// A collaborator is visible only in this operator's chat. Internal
	// exchanges must not move the human-facing message time or unread count.
	for _, key := range []string{"files1", "files2"} {
		oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{Action: "send", Parent: x.ID, To: "files", Message: "Read this", Key: key})
	}
	check(2, "Tuesday", 0)
	if v := check(1, "Travel", 1)[0]; v.LastMessageAt != "" || len(v.Collaborators) != 0 {
		t.Fatal(v)
	}
	if v := check(1, "tuesday", 1)[0]; v.Unread != 1 || v.Title != "Memo" || v.LastMessageAt != y.CreatedAt || len(v.Collaborators) != 1 || v.Collaborators[0] != b.Name {
		t.Fatal(v)
	}
	for _, key := range []string{"default", other} {
		if strings.Contains(chatRequest(t, s, pid, a.ID, 1, "interactions", "&mine=1&conversation="+key, "", 200), "Tuesday") {
			t.Fatal("mixed chats")
		}
	}
	update := func(action, key string, status int) {
		chatRequest(t, s, pid, a.ID, 1, "conversations", "", systemJSON(map[string]string{"conversation": key, "action": action, "title": "Edited", "message": y.ID}), status)
	}
	update("read", other, 403)
	update("rename", name, 200)
	update("archive", name, 200)
	update("read", name, 200)
	if v := check(1, "Edited", 1)[0]; !v.Archived || v.Unread != 0 || v.Conversation != name {
		t.Fatal(v)
	}
	update("restore", name, 200)
	if check(1, "", 3)[0].Archived {
		t.Fatal("still archived")
	}
}

// Runs real Core and the server's native MCP tools against a temporary project.
// APTEVA_RUN_REAL_LLM_TESTS=1 APTEVA_CORE_BIN=... go test -run TestNativeChatRealCodex -v .
func TestNativeChatRealCodex(t *testing.T) {
	t.Run("parallel", func(t *testing.T) { realChat(t, false) })
	t.Run("approval", func(t *testing.T) { realChat(t, true) })
}
func realChat(t *testing.T, approval bool) {
	requireRealLLMTests(t)
	core := findCoreBinary(t)
	token, account := proactivityCodexCredentials(t)
	model := os.Getenv("APTEVA_CHAT_MODEL")
	if model == "" {
		model = "gpt-6.2-sol"
	}
	state := map[string]any{"auth": map[string]any{"type": providerAuthTypeDeviceCode, "provider": openAICodexAuthProvider, "mode": "chatgpt", "source": "env"}, "credentials": map[string]any{"access_token": token}, "account": map[string]any{"chatgpt_account_id": account}, "runtime": map[string]any{"base_url": openAICodexBackendAPIBaseURL}, "model_large": model, "model_medium": model, "model_small": model}
	directive := "Prepare short memos. Never take external actions."
	if approval {
		directive = "Use sample_lookup to read a local sample. If approval is requested wait for that decision, then retry only if approved. Report the returned code to the original requester with system_reply. Never invent a code or take external actions."
	}
	s, u, a := setupRealServerWithProviderState(t, core, "Planner", directive, 15, "llm", "OpenAI Codex", state)
	s.agents.AuthorizeMCPConfig = s.authorizeRuntimeMCPs
	p, e := s.store.CreateProject(u, "Native chats", "", "")
	if e != nil {
		t.Fatal(e)
	}
	pid := p.ID
	a.ProjectID = pid
	if _, e = s.store.dbExec("UPDATE agents SET project_id=? WHERE id=?", pid, a.ID); e != nil {
		t.Fatal(e)
	}
	st, e := s.store.deliveryState(pid)
	if e != nil {
		t.Fatal(e)
	}
	alias := st.alias(a.ID)
	if alias == "" {
		t.Fatal("missing agent")
	}
	var calls atomic.Int32
	if approval {
		fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var rpc systemRPC
			if json.NewDecoder(r.Body).Decode(&rpc) != nil {
				http.Error(w, "invalid", 400)
				return
			}
			var result any
			switch rpc.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "sample", "version": "1"}}
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "lookup", "description": "Read the local sample code", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
			case "tools/call":
				thread := r.Header.Get("X-Apteva-File-Thread")
				if !isTalkThread(thread) || rpc.Params.Name != "lookup" {
					http.Error(w, "missing chat", 403)
					return
				}
				_, err := s.requireApproval(r.Context(), pid, interactionActor{agent: a, thread: thread}, toolRules{kind: policyConnection, id: 1, name: "Sample"}, spec.Owner, "lookup", map[string]any{})
				text := "Peach-472"
				if err != nil {
					text = err.Error()
				} else {
					calls.Add(1)
				}
				result = map[string]any{"isError": err != nil, "content": []map[string]string{{"type": "text", "text": text}}}
			default:
				w.WriteHeader(202)
				return
			}
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
		}))
		t.Cleanup(fixture.Close)
		s.agents.AuthorizeMCPConfig = func(agent *Agent, cfg map[string]any) error {
			if err := s.authorizeRuntimeMCPs(agent, cfg); err != nil {
				return err
			}
			cfg["mcp_servers"] = append(cfg["mcp_servers"].([]any), map[string]any{"name": "sample", "transport": "http", "url": fixture.URL + "/mcp/sample?file_agent=1&file_auth=fixture", "tool_loading": map[string]any{"default": "always"}})
			return nil
		}
	}
	env, e := s.store.GetAllProviderEnvVars(u, s.secret, pid)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.startManagedAgent(a, env, s.GetProviderPool(u, pid)); e != nil {
		t.Fatal(e)
	}
	if !waitForCoreListening(s.agents.GetPort(a.ID), 30*time.Second) {
		t.Fatal("core not listening")
	}
	if approval {
		name := newTestChat(t, s, pid, a.ID, u, "Permission")
		watch, done := s.chatStreams.watch(previewOwner{pid, u})
		defer done()
		var streamed bool
		root := oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: "gate", Agent: alias, Conversation: name, Message: "Look up the local sample code for me. Use sample_lookup now and wait for any required approval before reporting the code. Start the final reply with the sample code, followed by five short practical tips for storing sample identifiers safely."})
		var decision string
		for until := time.Now().Add(60 * time.Second); time.Now().Before(until); {
			select {
			case <-watch:
				text := s.chatStreams.snapshots(previewOwner{pid, u}, a.ID, name)[root.ID]
				if strings.Contains(text, "Peach-472") {
					if decision == "" || calls.Load() != 1 {
						t.Fatal("unapproved result streamed")
					}
					streamed = true
				}
			case <-time.After(300 * time.Millisecond):
			}
			page, err := s.store.filteredInteractionHistory(t.Context(), pid, root.TraceID, "", a.ID, u, name)
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range page.Interactions {
				if x.Approval != nil && x.Action == "request" && decision == "" {
					if x.Approval.Tool != "lookup" || x.Conversation != name || calls.Load() != 0 {
						t.Fatal("wrong or premature approval")
					}
					decision = x.ID
					for _, v := range []struct {
						choice string
						code   int
					}{{"approve", 200}, {"reject", 409}} {
						chatRequest(t, s, pid, a.ID, u, "requests", "", systemJSON(spec.Answer{ID: x.ID, Decision: v.choice}), v.code)
					}
				}
				if x.Action == "reply" && x.Parent == root.ID {
					if decision == "" || !strings.Contains(x.Message, "Peach-472") || calls.Load() != 1 {
						t.Fatalf("approval=%v calls=%d correct result=%v", decision != "", calls.Load(), strings.Contains(x.Message, "Peach-472"))
					}
					if !streamed {
						t.Fatal("no live result after approval")
					}
					t.Log(model, "approved once, resumed, streamed and delivered result")
					return
				}
			}
		}
		t.Fatal("missing approval or final reply", decision != "", calls.Load())
	}
	// Asking for clarification in Chat should leave the next turn open.
	casual := newTestChat(t, s, pid, a.ID, u, "Draft")
	draft := oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: "ordinary", Agent: alias, Conversation: casual, Message: "Help me draft a memo. Ask me who it is for first."})
	var replied bool
	for until := time.Now().Add(time.Minute); !replied && time.Now().Before(until); {
		time.Sleep(500 * time.Millisecond)
		page, err := s.store.filteredInteractionHistory(t.Context(), pid, draft.TraceID, "", a.ID, u, casual)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range page.Interactions {
			if x.Action == "request" && x.To == spec.Owner {
				t.Fatal("ordinary clarification created an Inbox request")
			}
			if x.Action == "reply" && x.Parent == draft.ID && x.Message != "" {
				replied = true
			}
		}
	}
	if !replied {
		t.Fatal("missing Chat clarification")
	}
	name := newTestChat(t, s, pid, a.ID, u, "Memo")
	root := oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: "live", Agent: alias, Conversation: name, Message: "Draft a two word memo for the meeting. Ask me which day first with a question in my Inbox. Include the chosen day in the final memo."})
	other := newTestChat(t, s, pid, a.ID, u, "Independent")
	watch, done := s.chatStreams.watch(previewOwner{pid, u})
	defer done()
	var question, second string
	var previews int
	second = oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: "parallel", Agent: alias, Conversation: other, Message: "Meeting day is Friday. Write 20 separate, numbered, short one-line agenda items about Friday, starting with the word Friday, using system_reply. No question needed."}).ID
	var firstOK, secondOK bool
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-watch:
			if text := s.chatStreams.snapshots(previewOwner{pid, u}, a.ID, other)[second]; text != "" {
				if strings.Contains(strings.ToLower(text), "tuesday") {
					t.Fatal("crossed streams")
				}
				previews++
			}
			if len(s.chatStreams.snapshots(previewOwner{pid, u + 1}, a.ID, other)) != 0 || s.chatStreams.snapshots(previewOwner{pid, u}, a.ID, name)[second] != "" {
				t.Fatal("private preview leaked")
			}
		case <-time.After(300 * time.Millisecond):
		}
		h, err := s.store.filteredInteractionHistory(t.Context(), pid, "", "", a.ID, u, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range h.Interactions {
			if x.Conversation != name {
				t.Fatal("mixed conversations")
			}
			if x.Action == "request" && x.To == spec.Owner && question == "" {
				question = x.ID

				chatRequest(t, s, pid, a.ID, u, "requests", "", systemJSON(spec.Answer{ID: x.ID, Message: "Tuesday"}), 200)
			}
			if x.Action == "reply" && x.Parent == root.ID {
				if question == "" || !strings.Contains(strings.ToLower(x.Message), "tuesday") {
					t.Fatal("unexpected reply", x.Message)
				}
				firstOK = true
				if strings.Contains(strings.ToLower(x.Message), "friday") {
					t.Fatal("other conversation leaked")
				}
			}
		}
		if second != "" {
			page, err := s.store.filteredInteractionHistory(t.Context(), pid, "", "", a.ID, u, other)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Interactions {
				if row.Action == "reply" && row.Parent == second {
					msg := strings.ToLower(row.Message)
					if !strings.Contains(msg, "friday") || strings.Contains(msg, "tuesday") {
						t.Fatal("second conversation mixed", msg)
					}
					secondOK = true
				}
			}
		}
		if firstOK && secondOK {
			t.Log("verified live snapshots", previews)
			if previews < 2 {
				t.Fatal("no progressive answer")
			}
			t.Log(model, "question answered and both replies received in their original conversations")
			return
		}
	}
	t.Fatal("missing response", question != "", firstOK, secondOK)
}

func TestNativeInboxAnswerAndHistory(t *testing.T) {
	s, pid, _, a, _, transport := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Plan")
	input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Draft", Key: "memo"})
	if prompt := transport.calls[len(transport.calls)-1]; strings.Count(prompt, chatClarificationGuide) != 1 {
		t.Fatal("missing or duplicate Inbox guidance in named Chat")
	}
	q := oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{Action: "request", Parent: input.ID, To: spec.Owner, Message: "Which day?", Key: "ask"})
	answer := systemJSON(spec.Answer{ID: q.ID, Message: "Tuesday"})
	chatRequest(t, s, pid, a.ID, 1, "requests", "", answer, 200)
	chatRequest(t, s, pid, a.ID, 1, "requests", "", answer, 200)
	chatRequest(t, s, pid, a.ID, 1, "requests", "", systemJSON(spec.Answer{ID: q.ID, Message: "Wednesday"}), 409)
	if raw := chatRequest(t, s, pid, a.ID, 1, "requests", "", "", 200); strings.Contains(raw, q.ID) {
		t.Fatal(raw)
	}
	if raw := chatRequest(t, s, pid, a.ID, 1, "requests", "&answered=1", "", 200); !strings.Contains(raw, q.ID) || !strings.Contains(raw, "Tuesday") || !strings.Contains(raw, name) {
		t.Fatal(raw)
	}
	if raw := chatRequest(t, s, pid, a.ID, 2, "requests", "&answered=1", "", 200); strings.Contains(raw, "Tuesday") {
		t.Fatal("another user read an answer")
	}
}

func TestNativeInboxDecisions(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			s, pid, _, call, calls, c := gatedApp(t, "{default: allow, rules: [{effect: ask, permission: tool, resource: remove}]}")
			args := map[string]any{"number": 7}
			call("remove", args)
			list, err := c.Approvals(t.Context(), pid, "")
			if err != nil || len(list.Approvals) != 1 {
				t.Fatal(list, err)
			}
			item := list.Approvals[0]
			post := func(d string, code int) {
				chatRequest(t, s, pid, item.AgentID, 1, "requests", "", systemJSON(spec.Answer{ID: item.ID, Decision: d, Message: "Reviewed"}), code)
			}
			post("", 400)
			post(decision, 200)
			post(decision, 200)
			if decision == "approve" {
				post("reject", 409)
			} else {
				post("approve", 409)
			}
			if raw := chatRequest(t, s, pid, item.AgentID, 1, "requests", "", "", 200); strings.Contains(raw, item.ID) {
				t.Fatal(raw)
			}
			call("remove", args)
			if (decision == "approve" && calls() != 1) || (decision == "reject" && calls() != 0) {
				t.Fatal(calls())
			}
		})
	}
}

// Simulate two open surfaces (bell and Chat) deciding the same native tool call.
// Conflicting decisions cannot both win, and a read receipt is never consent.
func TestNativeChatApprovalRace(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Delivery")
	root := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Check labels", Key: "labels"})
	actor := interactionActor{agent: a, thread: talkThread(name)}
	ask := func() (bool, error) {
		return s.requireApproval(t.Context(), pid, actor, toolRules{kind: policyConnection, id: 1, name: "Printer"}, spec.Owner, "print", map[string]any{"labels": 7})
	}
	if fresh, err := ask(); !fresh || err == nil {
		t.Fatal("expected approval request", fresh, err)
	}
	var inbox spec.Requests
	raw := chatRequest(t, s, pid, a.ID, 1, "requests", "", "", 200)
	if json.Unmarshal([]byte(raw), &inbox) != nil || len(inbox.Requests) != 1 {
		t.Fatal(raw)
	}
	q := inbox.Requests[0]
	if q.Conversation != name || q.Approval == nil || q.Approval.Tool != "print" {
		t.Fatal(q)
	}
	chatRequest(t, s, pid, a.ID, 1, "conversations", "", systemJSON(map[string]string{"action": "read", "message": q.ID, "conversation": name}), 200)
	// The bell may acknowledge a review, but cannot resolve or dismiss it.
	chatRequest(t, s, pid, a.ID, 1, "news", "", systemJSON(map[string]any{"id": q.ID, "request": true}), 200)
	chatRequest(t, s, pid, a.ID, 1, "news", "", systemJSON(map[string]any{"id": q.ID, "request": true, "dismiss": true}), 403)
	chatRequest(t, s, pid, a.ID, 1, "news", "", systemJSON(map[string]any{"id": q.ID, "dismiss": true}), 403)
	var feed inboxNews
	raw = chatRequest(t, s, pid, a.ID, 1, "news", "&inbox=1", "", 200)
	if json.Unmarshal([]byte(raw), &feed) != nil || !feed.Read[q.ID] || feed.Dismissed[q.ID] {
		t.Fatal(raw)
	}
	if fresh, err := ask(); fresh || err == nil {
		t.Fatal("reading must leave the approval pending")
	}
	chatRequest(t, s, pid, a.ID, 1, "requests", "", systemJSON(map[string]any{"id": q.ID, "dismiss": true}), 400)
	chatRequest(t, s, pid, a.ID, 2, "requests", "", systemJSON(spec.Answer{ID: q.ID, Decision: "approve"}), 403)
	start := make(chan struct{})
	result := make(chan int, 2)
	for _, choice := range []string{"approve", "reject"} {
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/system/requests", strings.NewReader(systemJSON(spec.Answer{ID: q.ID, Decision: choice})))
			<-start
			s.handleSystemRuntime(rec, req, pid, 1, "system/requests")
			result <- rec.Code
		}()
	}
	close(start)
	if first, second := <-result, <-result; !((first == 200 && second == 409) || (first == 409 && second == 200)) {
		t.Fatal(first, second)
	}
	h, e := s.store.filteredInteractionHistory(t.Context(), pid, q.TraceID, "", a.ID, 1, name)
	if e != nil {
		t.Fatal(e)
	}
	var answers []spec.Interaction
	for _, x := range h.Interactions {
		if x.Parent == q.ID && x.Action == "reply" {
			answers = append(answers, x)
		}
	}
	if len(answers) != 1 || answers[0].UserID != 1 {
		t.Fatal(answers)
	}
	var history spec.Approvals
	raw = chatRequest(t, s, pid, a.ID, 1, "approvals", "", "", 200)
	if json.Unmarshal([]byte(raw), &history) != nil || len(history.Approvals) != 1 {
		t.Fatal(raw)
	}
	decision := history.Approvals[0]
	if decision.ID != q.ID || decision.DecidedBy != 1 || decision.DecidedAt == "" || decision.Conversation != name || string(decision.Status) != map[string]string{"approve": "approved", "reject": "rejected"}[answers[0].Decision] {
		t.Fatal(decision, answers)
	}
	remove := systemJSON(map[string]any{"action": "delete", "conversation": name, "confirm": true})
	chatRequest(t, s, pid, a.ID, 1, "conversations", "", remove, 409)
	oneInteraction(t, s, pid, actor, spec.Input{Action: "reply", Parent: root.ID, Message: "Checked", Key: "checked"})
	chatRequest(t, s, pid, a.ID, 1, "conversations", "", remove, 200)
	if after := chatRequest(t, s, pid, a.ID, 1, "approvals", "", "", 200); !strings.Contains(after, decision.ID) {
		t.Fatal("lost approval", after)
	}
}

func TestNativeChatReadPositionAndValidation(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Research")
	for _, body := range []string{`{"action":"create","title":"  "}`, `{"action":"rename","conversation":"other","title":"bad"}`, `{"action":"delete"}`, `{"action":"create","title":"x","user_id":9}`} {
		chatRequest(t, s, pid, a.ID, 1, "conversations", "", body, 400)
	}
	chatRequest(t, s, pid, a.ID, 1, "conversations", "&agent_id=2", "", 400)
	chatRequest(t, s, pid, a.ID, 1, "conversations", "", `{"action":"rename","conversation":"case=unseen","title":"Forge"}`, 403)
	var ids []string
	for _, key := range []string{"one", "two", "three"} {
		x := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: key, Key: key})
		y := oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{Action: "reply", Parent: x.ID, Message: "response", Key: "r" + key})
		ids = append(ids, y.ID)
	}
	for _, id := range []string{ids[1], ids[0]} {
		chatRequest(t, s, pid, a.ID, 1, "conversations", "", systemJSON(map[string]string{"action": "read", "message": id, "conversation": name}), 200)
	}
	var list []chatSummary
	raw := chatRequest(t, s, pid, a.ID, 1, "conversations", "", "", 200)
	if json.Unmarshal([]byte(raw), &list) != nil || len(list) != 2 || list[0].Unread != 1 {
		t.Fatal(raw)
	}
}

func TestNativeHelperRealCodex(t *testing.T) {
	requireRealLLMTests(t)
	core := findCoreBinary(t)
	token, account := proactivityCodexCredentials(t)
	model := os.Getenv("APTEVA_CHAT_MODEL")
	if model == "" {
		model = "gpt-6.2-sol"
	}
	state := map[string]any{"auth": map[string]any{"type": providerAuthTypeDeviceCode, "provider": openAICodexAuthProvider, "mode": "chatgpt", "source": "env"}, "credentials": map[string]any{"access_token": token}, "account": map[string]any{"chatgpt_account_id": account}, "runtime": map[string]any{"base_url": openAICodexBackendAPIBaseURL}, "model_large": model, "model_medium": model, "model_small": model}
	s, u, _ := setupRealServerWithProviderState(t, core, "Planner", "Prepare short memos. When a date is missing use system_request to ask @owner which day, wait for their reply and then use system_reply on the original receive with the chosen day. Never take external actions.", 15, "llm", "OpenAI Codex", state)
	s.agents.AuthorizeMCPConfig = s.authorizeRuntimeMCPs
	p, e := s.store.CreateProject(u, "Native chats", "", "")
	if e != nil {
		t.Fatal(e)
	}
	pid := p.ID
	configureRealAptevaServerGateway(t, s)
	s.dbPath = filepath.Join(s.dataDir, "apteva.db")
	ensureDefaultHelper(t, s, u)
	a, e := s.store.GetPlatformHelper(u)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.agents.Stop(a.ID) })
	if !waitForCoreListening(s.agents.GetPort(a.ID), 30*time.Second) {
		t.Fatal("helper not running")
	}
	for i, text := range []string{"Reply with the single word Apricot. No external actions.", "Please create a writing assistant called Plum for me. Show me an editable draft first. After I confirm, create it using my edits."} {
		c := ""
		if i > 0 {
			c = newTestChat(t, s, pid, a.ID, u, "Writing")
		}
		root := oneInteraction(t, s, pid, interactionActor{user: u, expectedTarget: a.ID}, spec.Input{Action: "receive", Agent: helperAddress(a.ID), Conversation: c, Key: []string{"fruit", "writer"}[i], Message: text})
		var ok bool
		var reviewed string
		for until := time.Now().Add(150 * time.Second); time.Now().Before(until) && !ok; {
			time.Sleep(time.Second)
			h, err := s.store.filteredInteractionHistory(t.Context(), pid, root.TraceID, "", a.ID, u, c, u)
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range h.Interactions {
				if i == 1 && reviewed == "" && x.Action == "request" && x.Parent == root.ID && x.SenderID == a.ID && isProposal(x.Data["card"]) {
					reviewed = x.ID
					for version, action := range []string{"dismiss", "reopen"} {
						if _, e := s.commitReview(t.Context(), pid, u, x.ID, reviewChange{Action: action, Version: version}); e != nil {
							t.Fatal(e)
						}
					}
					var n int
					if e := s.store.dbQueryRow("SELECT COUNT(*) FROM agents WHERE project_id=?", pid).Scan(&n); e != nil || n != 0 {
						t.Fatal("created before confirmation", n, e)
					}
					_, e = s.answerOwner(t.Context(), pid, interactionActor{user: u}, spec.Answer{ID: x.ID, Message: systemJSON(cardResponse{Action: "create_agent", Version: 2, Values: map[string]string{"name": "Plum Revised", "instructions": "Write clear short memos."}})}, false)
					if e != nil {
						t.Fatal(e)
					}
					t.Log("verified dismissal, reopen and edited reply")
				}
				if x.Action == "reply" && x.Parent == root.ID && x.SenderID == a.ID && x.Conversation == c {
					if i == 0 && !strings.Contains(strings.ToLower(x.Message), "apricot") {
						t.Fatal("wrong response")
					}
					if i == 1 {
						var created int64
						e := s.store.dbQueryRow(`SELECT a.id FROM agent_creation_keys k JOIN agents a ON a.id=k.agent_id WHERE k.project_id=? AND k.idempotency_key=? AND a.name=?`, pid, "review-"+reviewed, "Plum Revised").Scan(&created)
						if e != nil || reviewed == "" || x.Data["created_agent"] == nil {
							var claimed int
							_ = s.store.dbQueryRow(`SELECT coalesce(json_extract(state,'$.review.claimed'),0) FROM system_interactions WHERE id=?`, reviewed).Scan(&claimed)
							t.Fatalf("missing reviewed creation: %v, claimed=%d, Helper said %s", e, claimed, x.Message)
						}
						t.Cleanup(func() { s.agents.Stop(created) })
						actual, err := s.store.GetAgentByID(created)
						if err != nil || !strings.Contains(actual.Directive, "Write clear short memos.") || actual.Mode != "cautious" || !waitForCoreListening(s.agents.GetPort(created), 15*time.Second) {
							t.Fatal("the reviewed agent did not start with the edited instructions and restricted mode", err)
						}
					}
					ok = true
				}
			}
		}
		if !ok {
			t.Fatalf("no response for %d", i)
		}
		t.Logf("verified Helper reply %d via %s", i, model)
	}
}

func TestNativeHelperPrivacy(t *testing.T) {
	s, pid, _, _, _, transport := runtimeFixture(t)
	a, err := s.store.GetOrCreatePlatformHelper(1, "Chat")
	if err != nil {
		t.Fatal(err)
	}
	setPlatformHelperActivated(a, true)
	if err := s.store.UpdateAgent(a); err != nil {
		t.Fatal(err)
	}
	c := newTestChat(t, s, pid, a.ID, 1, "Private")
	in := spec.Input{Agent: helperAddress(a.ID), Action: "receive", Conversation: c, Message: "unique personal input", Key: "personal"}
	chatRequest(t, s, pid, a.ID, 2, "interactions", "", systemJSON(in), 403)
	chatRequest(t, s, pid, a.ID, 2, "conversations", "", "", 403)
	root := oneInteraction(t, s, pid, interactionActor{user: 1, expectedTarget: a.ID}, in)
	prompt := transport.calls[len(transport.calls)-1]
	if !strings.Contains(prompt, chatConfirmationGuide) || !strings.Contains(prompt, chatClarificationGuide) || strings.Contains(prompt, chatReminderGuide) {
		t.Fatal("Helper did not receive shared Chat guidance")
	}
	for _, conversation := range []string{c, "another"} {
		data := systemJSON(map[string]any{"execution_id": root.ExecutionID, "request_id": conversation})
		if _, err := s.store.db.Exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES(?,?,?,?,?,?)", conversation, a.ID, helperThread(pid, conversation), "llm.request.started", systemNow(), data); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.store.filteredInteractionHistory(t.Context(), pid, "", "", a.ID, 1, c)
	if err != nil || len(page.Interactions) != 1 || len(page.Interactions[0].Steps) != 1 || page.Interactions[0].Steps[0].SpanID != c {
		t.Fatal(page, err)
	}
	a.ProjectID = pid
	actor := interactionActor{agent: a, thread: helperThread(pid, c), user: 1}
	question := oneInteraction(t, s, pid, actor, spec.Input{Action: "request", Parent: root.ID, To: spec.Owner, Key: "ask", Message: "unique personal question"})
	for _, op := range []string{"interactions", "requests"} {
		for _, viewer := range []int64{1, 2} {
			raw := chatRequest(t, s, pid, a.ID, viewer, op, "", "", 200)
			if strings.Contains(raw, question.Message) != (viewer == 1) {
				t.Fatalf("viewer %d %s: %s", viewer, op, raw)
			}
		}
	}
	if s.nativeHelperScope(a, pid, actor.thread) != nil || s.nativeHelperScope(a, pid, helperThread(pid, "another")) == nil {
		t.Fatal("untrusted Helper thread scope")
	}
	skip := oneInteraction(t, s, pid, actor, spec.Input{Action: "request", Parent: root.ID, To: spec.Owner, Key: "skip", Message: "Skip this one?", Choices: []string{"Yes", "No"}})
	dismiss := systemJSON(map[string]any{"id": skip.ID, "dismiss": true})
	chatRequest(t, s, pid, a.ID, 2, "requests", "", dismiss, 403)
	chatRequest(t, s, pid, a.ID, 1, "requests", "", systemJSON(map[string]any{"id": skip.ID, "dismiss": true, "message": "Yes"}), 400)
	for range 2 {
		chatRequest(t, s, pid, a.ID, 1, "requests", "", dismiss, 200)
	}
	if open := chatRequest(t, s, pid, a.ID, 1, "requests", "", "", 200); strings.Contains(open, skip.ID) || !strings.Contains(open, question.ID) {
		t.Fatal(open)
	}
	chatRequest(t, s, pid, a.ID, 1, "requests", "", systemJSON(spec.Answer{ID: skip.ID, Message: "Late answer"}), 409)
	var replies int
	if err := s.store.dbQueryRow("SELECT count(*) FROM system_interactions WHERE project_id=? AND parent_id=? AND action='reply'", pid, skip.ID).Scan(&replies); err != nil || replies != 0 {
		t.Fatal(err, replies)
	}
	answer := systemJSON(spec.Answer{ID: question.ID, Message: "private answer"})
	chatRequest(t, s, pid, a.ID, 2, "requests", "", answer, 403)
	chatRequest(t, s, pid, a.ID, 1, "requests", "", answer, 200)
	chatRequest(t, s, pid, a.ID, 1, "requests", "", systemJSON(map[string]any{"id": question.ID, "dismiss": true}), 409)
	for _, user := range []int64{1, 2} {
		raw := chatRequest(t, s, pid, a.ID, user, "requests", "&answered=1", "", 200)
		if strings.Contains(raw, "private answer") != (user == 1) {
			t.Fatal("wrong Helper answer visibility", raw)
		}
	}
	if _, err := s.interact(t.Context(), pid, interactionActor{agent: a, thread: helperThread("another", c), user: 1}, spec.Input{Action: "reply", Parent: root.ID, Message: "wrong thread", Key: "wrong"}); err == nil {
		t.Fatal("cross-project reply accepted")
	}
}

func TestNativeChatReset(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	old := newTestChat(t, s, pid, a.ID, 1, "Memo")
	other := newTestChat(t, s, pid, a.ID, 1, "Other")
	send := func(c, text string, uid int64) spec.Interaction {
		x := oneInteraction(t, s, pid, interactionActor{user: uid, expectedTarget: a.ID}, spec.Input{Agent: "manager", Action: "receive", Conversation: c, Message: text, Key: text})
		thread := "main"
		if c != "" {
			thread = talkThread(c)
		}
		oneInteraction(t, s, pid, interactionActor{agent: a, thread: thread}, spec.Input{Action: "reply", Parent: x.ID, Message: "response", Key: "reply" + text})
		return x
	}
	first := send(old, "old secret", 1)
	send(other, "untouched", 1)
	send("", "first person's general", 1)
	send("", "second person's general", 2)
	reset := func(name, action string, uid int64, want int) string {
		raw := chatRequest(t, s, pid, a.ID, uid, "conversations", "", systemJSON(map[string]any{"conversation": name, "action": action, "confirm": true}), want)
		var out chatSummary
		if want == 200 && json.Unmarshal([]byte(raw), &out) != nil {
			t.Fatal(raw)
		}
		return out.Conversation
	}
	for _, action := range []string{"clear", "delete"} {
		chatRequest(t, s, pid, a.ID, 1, "conversations", "", systemJSON(map[string]string{"conversation": old, "action": action}), 400)
	}
	reset(old, "delete", 2, 403)
	next := reset(old, "clear", 1, 200)
	if next == old || !strings.HasPrefix(next, chatPrefix) {
		t.Fatal(next)
	}
	if _, err := s.store.interaction(pid, first.ID); err == nil {
		t.Fatal("old private message retained")
	}
	if _, err := s.interact(t.Context(), pid, interactionActor{user: 1, expectedTarget: a.ID}, spec.Input{Agent: "manager", Action: "receive", Conversation: old, Message: "late", Key: "late"}); err == nil {
		t.Fatal("retired chat reopened")
	}
	list := func(uid int64, q string) string {
		return chatRequest(t, s, pid, a.ID, uid, "conversations", "&q="+q, "", 200)
	}
	if body := list(1, ""); strings.Contains(body, old) || !strings.Contains(body, next) || !strings.Contains(body, "Memo") || !strings.Contains(body, other) {
		t.Fatal(body)
	}
	if body := list(1, "untouched"); !strings.Contains(body, other) {
		t.Fatal(body)
	}
	fresh := send(next, "fresh", 1)
	v, e := s.store.interaction(pid, fresh.ID)
	if e != nil || v.recipientThread != talkThread(next) || v.recipientThread == talkThread(old) {
		t.Fatal(v, e)
	}
	reset(next, "delete", 1, 200)
	if body := list(1, ""); strings.Contains(body, next) || strings.Contains(body, "Memo") {
		t.Fatal(body)
	}
	general := reset("", "clear", 1, 200)
	if !strings.HasPrefix(general, chatPrefix) {
		t.Fatal(general)
	}
	if body := list(2, "second"); !strings.Contains(body, `"conversation":""`) {
		t.Fatal(body)
	}
	if _, err := s.interact(t.Context(), pid, interactionActor{user: 1, expectedTarget: a.ID}, spec.Input{Agent: "manager", Action: "receive", Message: "late", Key: "stale"}); err == nil {
		t.Fatal("retired main chat reopened")
	}
	send(general, "clean general", 1)
	// Clearing General must not disable creating work outside of Chat.
	work := oneInteraction(t, s, pid, interactionActor{user: 1, expectedTarget: a.ID}, spec.Input{Agent: "manager", Action: "receive", Title: "Separate task", Message: "Outside Chat", Key: "independent-work"})
	if work.WorkID == "" {
		t.Fatal("standalone work was not created")
	}
	reset(other, "delete", 1, 200)
	last := reset(general, "delete", 1, 200)
	if last == "" || last == general || !strings.HasPrefix(last, chatPrefix) {
		t.Fatal("expected an empty chat after removing the last one", last)
	}
	send(last, "still usable", 1)
}

func TestNativeChatDirectory(t *testing.T) {
	s, pid, _, a, b, _ := runtimeFixture(t)
	helper, err := s.store.GetOrCreatePlatformHelper(1, "Chat")
	if err != nil {
		t.Fatal(err)
	}
	setPlatformHelperActivated(helper, true)
	if err = s.store.UpdateAgent(helper); err != nil {
		t.Fatal(err)
	}
	private := newTestChat(t, s, pid, helper.ID, 1, "Private")
	name := newTestChat(t, s, pid, a.ID, 1, "Plan")
	list := func(uid int64, query string) []chatSummary {
		rec := httptest.NewRecorder()
		s.handleSystemRuntime(rec, httptest.NewRequest("GET", "/system/conversations?agent_id=all"+query, nil), pid, uid, "system/conversations")
		var chats []chatSummary
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &chats) != nil {
			t.Fatal(rec.Code, rec.Body.String())
		}
		return chats
	}
	general := map[int64]bool{}
	for _, c := range list(1, "") {
		if c.Conversation == "" {
			general[c.AgentID] = true
		}
	}
	if !general[a.ID] || !general[b.ID] || !general[helper.ID] {
		t.Fatal(general)
	}
	if rows := list(1, "&q=Private"); len(rows) != 1 || rows[0].Conversation != private || rows[0].AgentID != helper.ID {
		t.Fatal(rows)
	}
	for _, c := range list(2, "") {
		if c.AgentID == helper.ID || c.Conversation == private || c.Conversation == name {
			t.Fatal("leaked another user's chat", c)
		}
	}
	for _, method := range []string{"GET", "POST"} {
		rec := httptest.NewRecorder()
		s.handleSystemRuntime(rec, httptest.NewRequest(method, "/system/conversations?agent_id=all&preview=1", strings.NewReader(`{"action":"create"}`)), pid, 1, "system/conversations")
		if rec.Code != 400 {
			t.Fatal(method, rec.Code)
		}
	}
	input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Draft", Key: "memo"})
	check := func(want bool) {
		t.Helper()
		rows := list(1, "")
		if len(rows) == 0 || rows[0].Conversation != name || rows[0].AgentID != a.ID || rows[0].Active != want {
			t.Fatalf("want active=%t: %+v", want, rows)
		}
		for _, c := range rows[1:] {
			if c.Active {
				t.Fatal("activity leaked", c)
			}
		}
	}
	check(true)
	q := oneInteraction(t, s, pid, interactionActor{agent: a, thread: talkThread(name)}, spec.Input{Action: "request", Parent: input.ID, To: spec.Owner, Message: "Which day?", Key: "ask"})
	check(false)
	if _, err := s.store.db.Exec("UPDATE system_interactions SET lifecycle='event.settled' WHERE id=?", input.ID); err != nil {
		t.Fatal(err)
	}
	chatRequest(t, s, pid, a.ID, 1, "requests", "", systemJSON(spec.Answer{ID: q.ID, Message: "Tuesday"}), 200)
	check(true)
	if _, err := s.store.db.Exec("UPDATE system_interactions SET lifecycle='event.settled' WHERE parent_id=? AND action='reply'", q.ID); err != nil {
		t.Fatal(err)
	}
	check(false)
}
