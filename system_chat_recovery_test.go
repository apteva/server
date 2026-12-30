package main

import (
	"bytes"
	"encoding/json"
	"io"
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

func TestNativeChatDeliveryReceiptScope(t *testing.T) {
	s, pid, _, a, b, _ := runtimeFixture(t)
	name := newTestChat(t, s, pid, a.ID, 1, "Delivery")
	thread := talkThread(name)
	receipt := strings.Repeat("12", 32)
	root := oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Agent: "manager", Action: "receive", Conversation: name, Message: "Hello", Key: "first"})
	probe := func(agent *Agent, token, topic, op, key string) bool {
		t.Helper()
		data := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "io.apteva/toolReceipt", "params": map[string]string{"name": op, "thread": topic, "receipt": key}})
		r := httptest.NewRequest("POST", systemMCPPath+"?mcp_token="+token, strings.NewReader(data))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("X-Apteva-Caller-Agent", itoa64(agent.ID))
		w := httptest.NewRecorder()
		s.handleSystemMCP(w, r)
		if strings.Contains(w.Body.String(), "private text") {
			t.Fatal("receipt exposed the message")
		}
		return w.Code == 200 && strings.Contains(w.Body.String(), `"confirmed":true`)
	}
	token := s.systemToken(a)
	if probe(a, token, thread, "system_reply", receipt) {
		t.Fatal("confirmed an absent delivery")
	}
	oneInteraction(t, s, pid, interactionActor{agent: a, thread: thread, state: rowState{ToolReceipt: receipt}}, spec.Input{Action: "reply", Parent: root.ID, Message: "private text", Key: "reply"})
	if !probe(a, token, thread, "system_reply", receipt) {
		t.Fatal("missing delivery receipt")
	}
	if probe(a, "invalid", thread, "system_reply", receipt) || probe(b, s.systemToken(b), thread, "system_reply", receipt) ||
		probe(a, token, talkThread("other"), "system_reply", receipt) || probe(a, token, thread, "system_request", receipt) ||
		probe(a, token, thread, "system_reply", strings.Repeat("ab", 32)) || probe(a, token, thread, "system_reply", "") {
		t.Fatal("receipt escaped its scope")
	}
}

// Exercise the actual Core process, Codex and server. Only the test stamp
// service is synthetic. Killing Core while the response is held distinguishes
// a missing HTTP acknowledgement from a missing side-effect receipt.
func TestNativeChatRecoveryRealCodex(t *testing.T) {
	var hold atomic.Bool
	var probes, replies, stamps atomic.Int32
	committed := make(chan struct{}, 1)
	wrap := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var rpc systemRPC
			_ = json.Unmarshal(body, &rpc)
			if rpc.Method == "io.apteva/toolReceipt" {
				probes.Add(1)
			}
			if rpc.Method == "tools/call" && rpc.Params.Name == "system_reply" {
				replies.Add(1)
				if hold.CompareAndSwap(true, false) {
					next(httptest.NewRecorder(), r)
					committed <- struct{}{}
					<-r.Context().Done()
					return
				}
			}
			next(w, r)
		}
	}
	requireRealLLMTests(t)
	core := findCoreBinary(t)
	token, account := proactivityCodexCredentials(t)
	model := os.Getenv("APTEVA_CHAT_MODEL")
	if model == "" {
		model = "gpt-6.2-sol"
	}
	state := map[string]any{"auth": map[string]any{"type": providerAuthTypeDeviceCode, "provider": openAICodexAuthProvider, "mode": "chatgpt", "source": "env"}, "credentials": map[string]any{"access_token": token}, "account": map[string]any{"chatgpt_account_id": account}, "runtime": map[string]any{"base_url": openAICodexBackendAPIBaseURL}, "model_large": model, "model_medium": model, "model_small": model}
	s, u, a := setupRealServerWithProviderState(t, core, "Tester", "Answer briefly. Never retry an interrupted operation. Report unknown outcomes to the user.", 15, "llm", "OpenAI Codex", state, wrap)
	s.agents.AuthorizeMCPConfig = s.authorizeRuntimeMCPs
	p, err := s.store.CreateProject(u, "Recovery", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pid := p.ID
	a.ProjectID = pid
	if _, err = s.store.dbExec("UPDATE agents SET project_id=? WHERE id=?", pid, a.ID); err != nil {
		t.Fatal(err)
	}
	st, err := s.store.deliveryState(pid)
	if err != nil {
		t.Fatal(err)
	}
	configureRealAptevaServerGateway(t, s)
	s.dbPath = filepath.Join(s.dataDir, "apteva.db")

	stamped := make(chan struct{}, 1)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc systemRPC
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		var result any
		switch rpc.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "sample", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "stamp", "description": "Add one irreversible stamp to the local test ledger", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
		case "tools/call":
			if rpc.Params.Name != "stamp" {
				http.Error(w, "bad tool", 400)
				return
			}
			if stamps.Add(1) == 1 {
				stamped <- struct{}{}
			}
			<-r.Context().Done()
			return
		default:
			w.WriteHeader(202)
			return
		}
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}))
	t.Cleanup(fixture.Close)
	t.Cleanup(func() { s.agents.Stop(a.ID) })
	s.agents.AuthorizeMCPConfig = func(agent *Agent, cfg map[string]any) error {
		if e := s.authorizeRuntimeMCPs(agent, cfg); e != nil {
			return e
		}
		for _, item := range cfg["mcp_servers"].([]any) {
			if m, ok := item.(map[string]any); ok && m["name"] == "sample" {
				return nil
			}
		}
		cfg["mcp_servers"] = append(cfg["mcp_servers"].([]any), map[string]any{"name": "sample", "transport": "http", "url": fixture.URL + "/mcp/sample", "tool_loading": map[string]any{"default": "always"}})
		return nil
	}
	start := func() {
		env, e := s.store.GetAllProviderEnvVars(u, s.secret, pid)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.startManagedAgent(a, env, s.GetProviderPool(u, pid)); e != nil {
			t.Fatal(e)
		}
		if !waitForCoreListening(s.agents.GetPort(a.ID), 30*time.Second) {
			t.Fatal("Core did not start")
		}
	}
	crash := func() {
		s.agents.mu.RLock()
		proc := s.agents.processes[a.ID]
		s.agents.mu.RUnlock()
		if proc == nil || proc.process().Kill() != nil {
			t.Fatal("could not kill test Core")
		}
		s.agents.Stop(a.ID)
	}
	start()
	name := newTestChat(t, s, pid, a.ID, u, "Restart")
	path := filepath.Join(s.agents.instanceDir(a.ID), "history", talkThread(name)+".jsonl")
	history := func() string { b, _ := os.ReadFile(path); return string(b) }
	send := func(key, text string) string {
		root := oneInteraction(t, s, pid, interactionActor{user: u}, spec.Input{Action: "receive", Key: key, Agent: st.alias(a.ID), Conversation: name, Message: text})
		return root.ID
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for until := time.Now().Add(65 * time.Second); time.Now().Before(until); {
			if ok() {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (history bytes=%d replies=%d probes=%d stamps=%d)", what, len(history()), replies.Load(), probes.Load(), stamps.Load())
	}
	delivered := func(parent string) string {
		var msg string
		_ = s.store.dbQueryRowContext(t.Context(), `SELECT json_extract(envelope,'$.message') FROM system_interactions WHERE project_id=? AND parent_id=? AND action='reply' AND status='delivered'`, pid, parent).Scan(&msg)
		return msg
	}
	checkQuiet := func(want int32) {
		time.Sleep(4 * time.Second)
		var count int
		if err := s.store.dbQueryRowContext(t.Context(), `SELECT count(*) FROM system_interactions WHERE project_id=? AND sender_id=?`, pid, a.ID).Scan(&count); err != nil || count != int(want) || replies.Load() != want || strings.Count(history(), `"silent":true`) != count || strings.Contains(history(), "result is unknown") {
			t.Fatalf("unexpected recovery: messages=%d calls=%d probes=%d silent=%d", count, replies.Load(), probes.Load(), strings.Count(history(), `"silent":true`))
		}
	}
	id := send("clean", "Reply with just the word peach.")
	wait("durable success", func() bool { return delivered(id) != "" && strings.Contains(history(), `"silent":true`) })
	s.agents.Stop(a.ID)
	start()
	checkQuiet(1)
	if probes.Load() != 0 {
		t.Fatal("looked up an already journaled result")
	}
	t.Log("normal restart preserved a silent reply")
	hold.Store(true)
	id = send("lost-ack", "Reply with just the word lime.")
	wait("withheld acknowledgment", func() bool { return len(committed) > 0 })
	if delivered(id) == "" {
		t.Fatal("reply did not commit")
	}
	crash()
	start()
	wait("receipt reconciliation", func() bool { return probes.Load() > 0 && strings.Contains(history(), "tool server confirmed") })
	checkQuiet(2)
	t.Log("server receipt recovered a committed reply after SIGKILL")
	id = send("stamp", "Call sample_stamp exactly once to stamp the test ledger. Tell me the outcome. If the result is unknown, reply UNKNOWN and never retry.")
	wait("stamp", func() bool { return len(stamped) > 0 })
	crash()
	start()
	wait("interrupted operation report", func() bool { return strings.Contains(strings.ToLower(delivered(id)), "unknown") })
	if stamps.Load() != 1 || !strings.Contains(history(), "result is unknown") {
		t.Fatal("interrupted stamp was repeated or lost")
	}
	t.Log("Codex reported the interrupted tool as unknown with one execution")
}
