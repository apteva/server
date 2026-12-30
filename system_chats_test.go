package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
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
	check(2, "Tuesday", 0)
	if v := check(1, "tuesday", 1)[0]; v.Unread != 1 || v.Title != "Memo" {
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
	requireRealLLMTests(t)
	core := findCoreBinary(t)
	token, account := proactivityCodexCredentials(t)
	model := os.Getenv("APTEVA_CHAT_MODEL")
	if model == "" {
		model = "gpt-6.2-sol"
	}
	state := map[string]any{"auth": map[string]any{"type": providerAuthTypeDeviceCode, "provider": openAICodexAuthProvider, "mode": "chatgpt", "source": "env"}, "credentials": map[string]any{"access_token": token}, "account": map[string]any{"chatgpt_account_id": account}, "runtime": map[string]any{"base_url": openAICodexBackendAPIBaseURL}, "model_large": model, "model_medium": model, "model_small": model}
	s, u, a := setupRealServerWithProviderState(t, core, "Planner", "Prepare short memos. When a date is missing use system_request to ask @owner which day, wait for their reply and then use system_reply on the original receive with the chosen day. Never take external actions.", 15, "llm", "OpenAI Codex", state)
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
	name := newTestChat(t, s, pid, a.ID, u, "Memo")
	root := oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: "live", Agent: alias, Conversation: name, Message: "Draft a two word memo for the meeting. Ask me which day first using system_request to @owner. Include the chosen day in the final memo."})
	other := newTestChat(t, s, pid, a.ID, u, "Independent")
	var question, second string
	var firstOK, secondOK bool
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Second)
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
				second = oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: "parallel", Agent: alias, Conversation: other, Message: "Meeting day is Friday. Reply now to this request with exactly Friday using system_reply. No question needed."}).ID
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
			t.Log(model, "question answered and both replies received in their original conversations")
			return
		}
	}
	t.Fatal("missing response", question != "", firstOK, secondOK)
}

func TestNativeInboxAnswerAndHistory(t *testing.T) {
	s, pid, _, a, _, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Plan")
	input := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Draft", Key: "memo"})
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
	oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Check labels", Key: "labels"})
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
	if fresh, err := ask(); fresh || err == nil {
		t.Fatal("reading must leave the approval pending")
	}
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
