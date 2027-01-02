package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

type scriptedDelivery struct {
	mu    sync.Mutex
	calls []string
	fail  bool
	err   error
}

func (m *scriptedDelivery) Deliver(ctx context.Context, a *Agent, id, thread string, msg any) (*sdk.AgentEventReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, fmt.Sprintf("%d:%s:%s:%s", a.ID, thread, id, msg))
	if m.fail {
		return nil, errors.New("ambiguous response containing private details")
	}
	if m.err != nil {
		return nil, m.err
	}
	return &sdk.AgentEventReceipt{SourceEventID: id, Accepted: true, ExecutionID: "exe_" + id, ThreadID: thread}, nil
}

func runtimeFixture(t *testing.T) (*Server, string, spec.Client, *Agent, *Agent, *scriptedDelivery) {
	t.Helper()
	s, pid, c := systemFixture(t)
	doc := strings.Replace(officeTest, "communication: {delegate: [files]}", "communication: {delegate: [files], send: [files], request: [files]}", 1)
	applyOffice(t, c, pid, doc)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	s.appBus = NewAppEventBus()
	fake := &scriptedDelivery{}
	s.interactionDelivery = fake
	return s, pid, c, st.Rows["manager"], st.Rows["files"], fake
}
func oneInteraction(t *testing.T, s *Server, pid string, actor interactionActor, in spec.Input) spec.Interaction {
	t.Helper()
	rows, e := s.interact(t.Context(), pid, actor, in)
	if e != nil || len(rows) != 1 {
		t.Fatal(rows, e)
	}
	return rows[0]
}

func TestInteractionOffice(t *testing.T) {
	s, pid, c := systemFixture(t)
	install := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	if err := s.registerAppMCP(install); err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(officeTest, "proactivity: 0", "capabilities: [files]", 1) + "capabilities: {files: {}}\nbindings: {capabilities: {files: {type: app, name: storage}}}"
	applyOffice(t, c, pid, doc)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	manager, files := st.Rows["manager"], st.Rows["files"]
	if ok, e := s.store.agentAttachedToInstall(manager.ID, install); e != nil || ok {
		t.Fatal("manager should not have access", e)
	}
	if ok, e := s.store.agentAttachedToInstall(files.ID, install); e != nil || !ok {
		t.Fatal("file manager missing storage", e)
	}
	fake := &scriptedDelivery{}
	s.interactionDelivery = fake
	s.appBus = NewAppEventBus()
	ctx := t.Context()
	runtime, e := c.Runtime(ctx, pid)
	if e != nil || !runtime.Enabled || len(runtime.Relationships) != 1 || runtime.Agents["manager"] != "Manager" {
		t.Fatal(e, runtime)
	}
	lane, _, cancel := s.appBus.Subscribe("apteva-server", pid, 0)
	defer cancel()
	start, e := c.Receive(ctx, pid, "sample", "inbox", "Find the three largest files")
	if e != nil || start.Status != "pending" || start.RecipientID != manager.ID {
		t.Fatal(e, start)
	}
	delegation := spec.Input{Action: "delegate", To: "files", Parent: start.ID, Key: "task", Message: "List Storage privately"}
	managerActor := interactionActor{agent: manager, thread: "chat-original"}
	job := oneInteraction(t, s, pid, managerActor, delegation)
	if job.TraceID != start.TraceID || job.Status != "delivered" {
		t.Fatal(job)
	}
	dup := oneInteraction(t, s, pid, managerActor, delegation)
	if !dup.Duplicate || dup.ID != job.ID || len(fake.calls) != 2 {
		t.Fatal(dup, fake.calls)
	}
	// The Storage boundary is a local MCP fixture. Exercise the normal
	// project and caller headers, then record the same tool events as Core.
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc systemRPC
		if json.NewDecoder(r.Body).Decode(&rpc) != nil || rpc.Method != "tools/call" || rpc.Params.Name != "list" ||
			r.Header.Get("X-Apteva-Caller-Agent") != itoa64(files.ID) || r.Header.Get("X-Apteva-Project-ID") != pid {
			http.Error(w, "invalid Storage invocation", 403)
			return
		}
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]string{"files": "a,b,c"}})
	}))
	defer storage.Close()
	raw, e := callAppMCPToolScoped(ctx, storage.URL, "", pid, itoa64(files.ID), 0, "", "list", map[string]any{})
	var listing struct {
		Files string `json:"files"`
	}
	if e != nil || json.Unmarshal(raw, &listing) != nil || listing.Files != "a,b,c" {
		t.Fatal(e, string(raw))
	}
	for _, id := range []string{job.ExecutionID, "unrelated"} {
		if _, e := s.store.db.Exec("INSERT INTO telemetry(id,agent_id,thread_id,type,time,data) VALUES(?,?,?,?,?,?)", id, files.ID, "main", "tool.call", systemNow(), systemJSON(map[string]any{"name": "storage_list", "execution_ids": []string{id}, "args": "PRIVATE"})); e != nil {
			t.Fatal(e)
		}
	}
	rep := oneInteraction(t, s, pid, interactionActor{agent: files}, spec.Input{Action: "reply", Parent: job.ID, Key: "done", Message: listing.Files})
	if rep.To != "manager" || rep.TraceID != job.TraceID || !strings.Contains(fake.calls[2], ":chat-original:") {
		t.Fatal(rep, fake.calls)
	}
	final := oneInteraction(t, s, pid, managerActor, spec.Input{Action: "reply", Parent: start.ID, Key: "answer", Message: "Found three files"})
	if final.To != spec.User || len(fake.calls) != 3 {
		t.Fatal(final)
	}
	h, e := c.Interactions(ctx, pid, start.TraceID, "")
	if e != nil || len(h.Interactions) != 4 || h.Interactions[3].Status != "completed" || h.Interactions[2].Status != "delivered" || h.Interactions[2].WorkID != job.ID || len(h.Interactions[2].Steps) != 1 || h.Interactions[2].Steps[0].Name != "storage_list" || strings.Contains(systemJSON(h), "PRIVATE") {
		t.Fatal(e, h)
	}
	// Both feeds carry metadata only. The handoff and result change work too.
	messages, opened, finished := 0, false, false
	for len(lane) > 0 {
		ev := <-lane
		if strings.Contains(string(ev.Data), "privately") || strings.Contains(string(ev.Data), listing.Files) || strings.Contains(string(ev.Data), `"message"`) {
			t.Fatal(ev)
		}
		switch ev.Topic {
		case "system.interaction":
			messages++
		case spec.WorkTopic:
			var item spec.WorkItem
			if err := json.Unmarshal(ev.Data, &item); err != nil || item.ID != job.ID || item.TraceID != start.TraceID {
				t.Fatal(ev, err)
			}
			opened = opened || item.Status == spec.WorkOpen
			finished = finished || item.Status == spec.WorkDone
		default:
			t.Fatal(ev)
		}
	}
	if messages != 4 || !opened || !finished {
		t.Fatalf("messages=%d open=%t done=%t", messages, opened, finished)
	}
	var count int
	if e = s.store.db.QueryRow("SELECT COUNT(*) FROM project_activity WHERE project_id=? AND json_extract(data,'$.trace_id')=? AND data NOT LIKE '%privately%'", pid, start.TraceID).Scan(&count); e != nil || count != 4 {
		t.Fatal(e, count)
	}
}
func TestInteractionRoutingAndFailures(t *testing.T) {
	s, pid, c, m, f, fake := runtimeFixture(t)
	for _, in := range []spec.Input{
		{Action: "send", To: "manager"}, {Action: "request", To: "manager"}, {Action: "delegate", To: "manager"}, {Action: "publish", Group: "office"},
		{Action: "reply", Parent: "unknown"}, {Action: "receive"}, {Action: "send", To: "files"}, {Action: "other", To: "manager"},
	} {
		in.Message = "no"
		in.Key = in.Action
		if _, e := s.interact(t.Context(), pid, interactionActor{agent: f}, in); e == nil {
			t.Fatal("not denied", in)
		}
	}
	if len(fake.calls) != 0 {
		t.Fatal(fake.calls)
	}
	actor := interactionActor{agent: m}
	in := spec.Input{Action: "publish", Group: "office", Key: "group", Message: "FYI"}
	pub := oneInteraction(t, s, pid, actor, in)
	if pub.To != "files" || pub.Status != "delivered" {
		t.Fatal(pub)
	}
	in.Message = "changed"
	if _, e := s.interact(t.Context(), pid, actor, in); e == nil {
		t.Fatal("mutated retry")
	}
	fake.fail = true
	in = spec.Input{Action: "request", Key: "retry", To: "files", Message: "Which files?"}
	bad := oneInteraction(t, s, pid, actor, in)
	if bad.Status != "unknown" || strings.Contains(bad.Problem, "private") {
		t.Fatal(bad)
	}
	fake.fail = false
	good := oneInteraction(t, s, pid, actor, in)
	if good.ID != bad.ID || good.Status != "pending" {
		t.Fatal(good)
	}
	if _, e := s.interact(t.Context(), pid, actor, spec.Input{Action: "reply", Key: "self", Parent: good.ID, Message: "forged"}); e == nil {
		t.Fatal("forged reply")
	}
	oneInteraction(t, s, pid, interactionActor{agent: f}, spec.Input{Action: "reply", Key: "blocked", Parent: good.ID, Message: "Denied", Outcome: "failed"})
	if _, e := s.interact(t.Context(), pid, interactionActor{agent: f}, spec.Input{Action: "reply", Key: "again", Parent: good.ID, Message: "Done"}); e == nil {
		t.Fatal("duplicate response")
	}
	status, e := s.store.interaction(pid, good.ID)
	if e != nil || status.Status != "failed" {
		t.Fatal(e, status)
	}
	p, e := s.store.CreateProject(1, "Other", "", "")
	if e != nil {
		t.Fatal(e)
	}
	applyOffice(t, c, p.ID, officeTest)
	if _, e = s.interact(t.Context(), p.ID, actor, in); e == nil {
		t.Fatal("cross-project delivery")
	}
	h, e := c.Interactions(t.Context(), p.ID, good.TraceID, "")
	if e != nil || len(h.Interactions) != 0 {
		t.Fatal(e, h)
	}
}
func TestInteractionTrackedCoreLifecycle(t *testing.T) {
	s, pid, c, m, f, _ := runtimeFixture(t)
	s.interactionDelivery = nil
	send := spec.Input{Action: "delegate", Key: "core", Message: "Read a file", To: "files"}
	first := oneInteraction(t, s, pid, interactionActor{agent: m}, send)
	if first.Status != "delivering" || first.Problem != waitsForAgent {
		t.Fatal(first)
	}
	assigned, err := s.store.work(pid, first.ID)
	if err != nil || !isWorkThread(assigned.workerThread) {
		t.Fatal(err, assigned.workerThread)
	}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			writeJSON(w, map[string]any{})
			return
		case "/threads":
			writeJSON(w, []string{})
			return
		case "/threads/" + assigned.workerThread:
			writeJSON(w, map[string]string{"status": "created"})
			return
		}
		var in struct {
			Thread  string `json:"thread_id"`
			Event   string `json:"event_id"`
			Tracked bool   `json:"track_lifecycle"`
			Message string `json:"message"`
		}
		if r.URL.Path != "/event" || r.Header.Get("Authorization") != "Bearer core-key" || json.NewDecoder(r.Body).Decode(&in) != nil || in.Thread != assigned.workerThread || !in.Tracked || in.Event != agentEventCoreID(0, first.ID) || !strings.Contains(in.Message, "system_reply") {
			t.Error("wrong Core payload", in)
		}
		writeJSON(w, map[string]any{"events": map[string]any{"accepted": []string{in.Event}, "executions": map[string]string{in.Event: "exec_one"}}})
	}))
	defer core.Close()
	attachTestCore(t, s, f, core)
	job := oneInteraction(t, s, pid, interactionActor{agent: m}, send)
	if job.ID != first.ID || job.Status != "delivered" || job.ExecutionID != "exec_one" {
		t.Fatal(job)
	}
	for i, typ := range []string{sdk.AgentEventActive, sdk.AgentEventSettled, sdk.AgentEventError} {
		tr := coreEventLifecycleTransition{ID: fmt.Sprintf("tr%d", i), Type: typ, EventID: agentEventCoreID(0, job.ID), ExecutionID: job.ExecutionID, Sequence: uint64(i + 1), ThreadID: assigned.workerThread, Timestamp: time.Now()}
		for j := 0; j < 2; j++ {
			if _, e := s.store.persistAgentLifecycleTransition(f.ID, tr); e != nil {
				t.Fatal(e)
			}
			if e := s.reconcileInteraction(t.Context(), f.ID, tr); e != nil {
				t.Fatal(e)
			}
		}
		h, e := c.Interactions(t.Context(), pid, job.TraceID, "")
		if e != nil || len(h.Interactions) != 1 || h.Interactions[0].Lifecycle != typ || len(h.Interactions[0].Steps) != i+1 {
			t.Fatal(e, h)
		}
		if (h.Interactions[0].Status == "failed") != (i == 2) || i == 1 && h.Interactions[0].Status != "settled" {
			t.Fatal(h)
		}
	}
	pending, e := s.store.pendingAgentEventDeliveries(10)
	if e != nil || len(pending) != 0 {
		t.Fatal(e, pending)
	}
}

func TestInteractionSystemMCP(t *testing.T) {
	s, pid, _, m, _, fake := runtimeFixture(t)
	s.port = "5280"
	cfg := map[string]any{}
	if e := s.authorizeRuntimeMCPs(m, cfg); e != nil {
		t.Fatal(e)
	}
	servers := mcpMaps(cfg["mcp_servers"])
	if len(servers) != 1 || servers[0]["name"] != systemMCPName || platformMCPAttached(m) {
		t.Fatal(servers)
	}
	call := func(method, name, token string, args map[string]string) *httptest.ResponseRecorder {
		body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": map[string]any{"name": name, "arguments": args}})
		req := httptest.NewRequest("POST", systemMCPPath+"?mcp_token="+token, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Apteva-Caller-Agent", itoa64(m.ID))
		w := httptest.NewRecorder()
		s.handleSystemMCP(w, req)
		return w
	}
	token := s.systemToken(m)
	if w := call("tools/list", "", "wrong", nil); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := call("tools/list", "", token, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "system_delegate") || strings.Contains(w.Body.String(), "agents_create") {
		t.Fatal(w.Body.String())
	}
	args := map[string]string{"to": "files", "message": "List", "key": "one", "_apteva_caller_thread": "main"}
	if w := call("tools/call", "system_send", token, args); !strings.Contains(w.Body.String(), "delivered") {
		t.Fatal(w.Body.String())
	}
	args["sender"] = "files"
	if w := call("tools/call", "system_send", token, args); !strings.Contains(w.Body.String(), "isError") {
		t.Fatal(w.Body.String())
	}
	if len(fake.calls) != 1 {
		t.Fatal(fake.calls)
	}
	if !s.interceptRuntimeMCP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), m, pid, []byte(`{"method":"tools/call","params":{"name":"agents_send_event"}}`)) {
		t.Fatal("legacy bypass")
	}
}

func TestInteractionAppInterface(t *testing.T) {
	s, pid, _, m, _, fake := runtimeFixture(t)
	install := func(name string) int64 {
		id := seedInstallWithBindings(t, s, name, sdk.Manifest{Schema: sdk.SchemaCurrent, Name: name, Requires: sdk.Requires{Permissions: []sdk.Permission{sdk.PermInstancesWrite}}}, nil)
		if _, err := s.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", pid, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id, other := install("inbox"), install("other")
	call := func(install int64, body map[string]string, want int) string {
		req := httptest.NewRequest("POST", "/apps/callback/system", strings.NewReader(systemJSON(body)))
		req.Header.Set("X-Apteva-App-Install-ID", itoa64(install))
		req.Header.Set("X-User-ID", "1")
		w := httptest.NewRecorder()
		s.handleAppCallback(w, req)
		if w.Code != want {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	msg := map[string]string{"project_id": pid, "message": "From inbox", "key": "first", "interface": "inbox"}
	call(id, msg, 403)
	for _, i := range []int64{id, other} {
		if _, e := s.store.db.Exec("INSERT INTO app_agent_bindings(install_id,agent_id,enabled) VALUES(?,?,1)", i, m.ID); e != nil {
			t.Fatal(e)
		}
	}
	var in spec.Interaction
	if e := json.Unmarshal([]byte(call(id, msg, 200)), &in); e != nil || in.From != "@app" || in.InstallID != id {
		t.Fatal(e, in)
	}
	oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "delegate", Key: "child", Parent: in.ID, To: "files", Message: "private side conversation"})
	oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "reply", Key: "answer", Parent: in.ID, Message: "answer to inbox"})
	q := map[string]string{"project_id": pid, "id": in.ID}
	out := call(id, q, 200)
	if !strings.Contains(out, "answer to inbox") || strings.Contains(out, "private side conversation") {
		t.Fatal(out)
	}
	call(other, q, 403)
	msg["project_id"] = "forged"
	call(id, msg, 403)
	if _, e := s.store.db.Exec("UPDATE app_agent_bindings SET enabled=0 WHERE install_id=?", id); e != nil {
		t.Fatal(e)
	}
	call(id, q, 403)
	if len(fake.calls) != 2 {
		t.Fatal(fake.calls)
	}
}

func TestInteractionHelperBoundProject(t *testing.T) {
	s, pid, _, _, _, fake := runtimeFixture(t)
	helper, e := s.store.GetOrCreatePlatformHelper(1, platformHelperSystemPrompt)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.store.BindAgentThreadScope(helper.ID, "chat-mission", pid, 91); e != nil {
		t.Fatal(e)
	}
	s.platformGatewayExec = func(context.Context, int64, string, []byte) ([]byte, error) {
		return []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`), nil
	}
	req := httptest.NewRequest("POST", addQueryParam(platformMCPPath, "mcp_token", platformMCPToken(s.instanceSecret, helper)), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Apteva-Caller-Agent", itoa64(helper.ID))
	catalog := httptest.NewRecorder()
	s.handlePlatformMCP(catalog, req)
	if !strings.Contains(catalog.Body.String(), "system_receive") {
		t.Fatal(catalog.Body.String())
	}
	call := func(name string, args map[string]string) string {
		body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		req := httptest.NewRequest("POST", addQueryParam(platformMCPPath, "mcp_token", platformMCPToken(s.instanceSecret, helper)), strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Apteva-Caller-Agent", itoa64(helper.ID))
		w := httptest.NewRecorder()
		s.handlePlatformMCP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if v := call("system_receive", map[string]string{"key": "no", "message": "not authorized", "project_id": pid}); !strings.Contains(v, "isError") {
		t.Fatal(v)
	}
	args := map[string]string{"_apteva_caller_thread": "chat-mission", "project_id": "forged"}
	if v := call("system_relationships", args); !strings.Contains(v, "delegate") {
		t.Fatal(v)
	}
	args["agent"] = "manager"
	args["message"] = "Inbox question"
	args["key"] = "one"
	if v := call("system_receive", args); !strings.Contains(v, "pending") {
		t.Fatal(v)
	}
	if v := call("system_history", map[string]string{"_apteva_caller_thread": "chat-mission"}); !strings.Contains(v, "Inbox question") {
		t.Fatal(v)
	}
	if len(fake.calls) != 1 {
		t.Fatal(fake.calls)
	}
}

func TestInteractionConcurrentReplay(t *testing.T) {
	s, pid, _, m, f, fake := runtimeFixture(t)
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, e := s.interact(t.Context(), pid, interactionActor{agent: m}, spec.Input{Key: "once", Action: "request", To: "files", Message: "Count files"})
			if e != nil || len(v) != 1 {
				t.Error(e)
				return
			}
			ids <- v[0].ID
		}()
	}
	wg.Wait()
	close(ids)
	first := <-ids
	for id := range ids {
		if id != first {
			t.Fatal(id, first)
		}
	}
	if len(fake.calls) != 1 {
		t.Fatal(fake.calls)
	}
	failure := spec.Input{Key: "no", Action: "reply", Parent: first, Outcome: "failed", Message: "Storage unavailable"}
	oneInteraction(t, s, pid, interactionActor{agent: f}, failure)
	if x := oneInteraction(t, s, pid, interactionActor{agent: f}, failure); !x.Duplicate || len(fake.calls) != 2 {
		t.Fatal(x)
	}
}

func TestInteractionPublishValidatesAllRecipients(t *testing.T) {
	s, pid, c := systemFixture(t)
	doc := strings.Replace(officeTest, "groups:", "  review: {name: Reviewer, template: assistant}\ngroups:", 1)
	doc = strings.Replace(doc, "[manager, files]", "[manager, files, review]", 1)
	doc = strings.Replace(doc, "delegate: [files]", "send: [files]", 1)
	applyOffice(t, c, pid, doc)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	fake := &scriptedDelivery{}
	s.interactionDelivery = fake
	in := spec.Input{Key: "broadcast", Action: "publish", Group: "office", Message: "Hello"}
	actor := interactionActor{agent: st.Rows["manager"]}
	if _, e := s.interact(t.Context(), pid, actor, in); e == nil || len(fake.calls) != 0 {
		t.Fatal("partial unauthorized broadcast")
	}
	applyOffice(t, c, pid, strings.Replace(doc, "send: [files]", "send: [files, review]", 1))
	for range 2 {
		rows, e := s.interact(t.Context(), pid, actor, in)
		if e != nil || len(rows) != 2 || rows[0].TraceID != rows[1].TraceID || rows[0].To == rows[1].To || len(fake.calls) != 2 {
			t.Fatal(e, rows, fake.calls)
		}
	}
}

func TestInteractionLifecycleBeforeReceipt(t *testing.T) {
	s, pid, _, m, f, _ := runtimeFixture(t)
	s.interactionDelivery = nil
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Event string `json:"event_id"`
		}
		if e := json.NewDecoder(r.Body).Decode(&in); e != nil {
			t.Error(e)
			return
		}
		tr := coreEventLifecycleTransition{ID: "early", Type: sdk.AgentEventActive, EventID: in.Event, ExecutionID: "fast", Sequence: 1, ThreadID: "main", Timestamp: time.Now()}
		if _, e := s.store.persistAgentLifecycleTransition(f.ID, tr); e != nil {
			t.Error(e)
			return
		}
		if e := s.reconcileInteraction(t.Context(), f.ID, tr); e != nil {
			t.Error(e)
			return
		}
		writeJSON(w, map[string]any{"events": map[string]any{"accepted": []string{in.Event}, "executions": map[string]string{in.Event: "fast"}}})
	}))
	defer core.Close()
	attachTestCore(t, s, f, core)
	in := oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "request", Key: "early", To: "files", Message: "List files"})
	if in.ExecutionID != "fast" || in.Status != "pending" || in.Lifecycle != sdk.AgentEventActive {
		t.Fatal(in)
	}
	var count int
	if e := s.store.db.QueryRow("SELECT COUNT(*) FROM project_activity WHERE project_id=? AND json_extract(data,'$.trace_id')=?", pid, in.TraceID).Scan(&count); e != nil || count != 1 {
		t.Fatal(e, count)
	}
}

func TestInteractionHistoryScopeAndCursor(t *testing.T) {
	s, pid, c, m, f, _ := runtimeFixture(t)
	root, e := c.ReceiveTarget(t.Context(), pid, "secret", spec.SystemTarget{Agent: "manager"}, "Private operator input")
	if e != nil {
		t.Fatal(e)
	}
	for i := range 51 {
		oneInteraction(t, s, pid, interactionActor{agent: m}, spec.Input{Action: "send", Key: fmt.Sprintf("page-%02d", i), Parent: root.ID, To: "files", Message: "Notice"})
	}
	first, e := s.store.interactionHistory(t.Context(), pid, root.TraceID, "", f.ID)
	if e != nil || len(first.Interactions) != 50 || first.Next == "" {
		t.Fatal(e, len(first.Interactions))
	}
	last, e := s.store.interactionHistory(t.Context(), pid, root.TraceID, first.Next, f.ID)
	if e != nil || len(last.Interactions) != 1 || last.Next != "" || last.Interactions[0].ID == first.Interactions[49].ID || strings.Contains(systemJSON(last), "Private operator input") {
		t.Fatal(e, last)
	}
	if _, e = c.Interactions(t.Context(), pid, root.TraceID, "bad"); e == nil {
		t.Fatal("invalid cursor accepted")
	}
	if _, e = c.Receive(t.Context(), pid, "key", "not-declared", "no"); e == nil {
		t.Fatal("undeclared interface")
	}
}

func TestInteractionLegacyAndRevocation(t *testing.T) {
	s, pid, c := systemFixture(t)
	disabled := strings.Replace(officeTest, "    communication: {delegate: [files]}\n", "", 1)
	disabled = strings.Replace(disabled, "interfaces:\n  inbox: {agent: manager, type: conversation}\n", "", 1)
	disabled = strings.Replace(disabled, ", communication: deny", "", 1)
	applyOffice(t, c, pid, disabled)
	st, e := s.store.routingState(pid)
	if e != nil {
		t.Fatal(e)
	}
	manager := st.Rows["manager"]
	s.port = "5280"
	cfg := map[string]any{}
	if e = s.authorizeRuntimeMCPs(manager, cfg); e != nil || len(mcpMaps(cfg["mcp_servers"])) != 1 {
		t.Fatal(e, cfg)
	}
	if _, e = c.Receive(t.Context(), pid, "legacy", "", "No"); e == nil {
		t.Fatal("accepted implicit destination")
	}
	s.interactionDelivery = &scriptedDelivery{}
	root, err := c.ReceiveTarget(t.Context(), pid, "direct", spec.SystemTarget{Agent: "manager"}, "Hello")
	if err != nil || root.RecipientID != manager.ID || root.Status != "pending" {
		t.Fatal(root, err)
	}
	for _, in := range []spec.Input{{}, {Agent: "manager", Interface: "inbox"}, {Agent: "unknown"}, {To: "manager"}} {
		in.Action, in.Key, in.Message = "receive", "invalid", "Hello"
		if _, err = s.interact(t.Context(), pid, interactionActor{user: 1}, in); err == nil {
			t.Fatal("invalid selector", in)
		}
	}
	if _, err = s.interact(t.Context(), pid, interactionActor{agent: manager}, spec.Input{Action: "delegate", To: "files", Key: "denied", Message: "work"}); err == nil {
		t.Fatal("direct access granted delegation")
	}
	oneInteraction(t, s, pid, interactionActor{agent: manager}, spec.Input{Action: "reply", Parent: root.ID, Key: "reply", Message: "hello"})
	applyOffice(t, c, pid, officeTest)
	if e = s.authorizeRuntimeMCPs(manager, cfg); e != nil || len(mcpMaps(cfg["mcp_servers"])) != 1 {
		t.Fatal(e, cfg)
	}
	fake := &scriptedDelivery{fail: true}
	s.interactionDelivery = fake
	msg := spec.Input{Action: "delegate", To: "files", Key: "one", Message: "List"}
	oneInteraction(t, s, pid, interactionActor{agent: manager}, msg)
	applyOffice(t, c, pid, strings.Replace(officeTest, "delegate: [files]", "send: [files]", 1))
	if _, e := s.interact(t.Context(), pid, interactionActor{agent: manager}, msg); e == nil || len(fake.calls) != 1 {
		t.Fatal("stale authorization reused")
	}
	applyOffice(t, c, pid, disabled)
	if e = s.authorizeRuntimeMCPs(manager, cfg); e != nil || len(mcpMaps(cfg["mcp_servers"])) != 1 {
		t.Fatal(e, cfg)
	}
}

func TestInteractionDirectAfterDeletion(t *testing.T) {
	s, pid, c, manager, files, fake := runtimeFixture(t)
	if err := s.store.DeleteAgent(1, manager.ID); err != nil {
		t.Fatal(err)
	}
	rt, err := c.Runtime(t.Context(), pid)
	if err != nil || len(rt.Agents) != 1 || rt.Agents["files"] == "" || len(rt.Interfaces) != 0 {
		t.Fatal(rt, err)
	}
	for _, bad := range []spec.SystemTarget{{Agent: "manager"}, {Interface: "inbox"}} {
		if _, err := c.ReceiveTarget(t.Context(), pid, "old", bad, "Hello"); err == nil {
			t.Fatal("stale route accepted")
		}
	}
	msg, err := c.ReceiveTarget(t.Context(), pid, "new", spec.SystemTarget{Agent: "files"}, "Hello")
	if err != nil || msg.RecipientID != files.ID || len(fake.calls) != 1 {
		t.Fatal(msg, err)
	}
}

func TestInteractionLegacyProjectWithoutRevision(t *testing.T) {
	s, pid, c, manager, _, _ := runtimeFixture(t)
	for _, table := range []string{"system_revisions", "system_refs"} {
		if _, e := s.store.db.Exec("DELETE FROM "+table+" WHERE project_id=?", pid); e != nil {
			t.Fatal(e)
		}
	}
	st, e := s.store.routingState(pid)
	if e != nil || st.Revision != 0 {
		t.Fatal(st, e)
	}
	rt, e := c.Runtime(t.Context(), pid)
	if e != nil || rt.Revision != 1 || rt.Agents["manager"] == "" || len(rt.Relationships) > 0 {
		t.Fatal(rt, e)
	}
	x, err := c.ReceiveTarget(t.Context(), pid, "test", spec.SystemTarget{Agent: "manager"}, "hello")
	if err != nil || x.RecipientID != manager.ID {
		t.Fatal(x, err)
	}
}

func TestInteractionMessageWidget(t *testing.T) {
	s, pid, _, manager, files, transport := runtimeFixture(t)
	call := func(method, op, query, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleSystemRuntime(rec, httptest.NewRequest(method, "/"+op+query, strings.NewReader(body)), pid, 1, op)
		return rec
	}
	var runtime struct {
		IDs map[string]int64 `json:"agent_ids"`
	}
	if err := json.Unmarshal(call("GET", "system/runtime", "", "").Body.Bytes(), &runtime); err != nil || runtime.IDs["manager"] != manager.ID {
		t.Fatal(err, runtime)
	}
	op := "system/interactions"
	query := "?agent_id=" + itoa64(manager.ID)
	for _, bad := range []string{"?agent_id=bad", "?agent_id=0", "?mine=1", query + "&agent_id=1"} {
		if got := call("GET", op, bad, ""); got.Code != 400 {
			t.Fatal(bad, got.Code, got.Body)
		}
	}
	body := `{"action":"receive","agent":"manager","message":"Review purchase","key":"widget-send"}`
	if got := call("POST", op, "?agent_id="+itoa64(files.ID), body); got.Code != 403 || len(transport.calls) > 0 {
		t.Fatal(got.Code, got.Body)
	}
	var input spec.Interaction
	for range 2 {
		res := call("POST", op, query, body)
		if err := json.Unmarshal(res.Body.Bytes(), &input); err != nil || input.RecipientID != manager.ID {
			t.Fatal(err, res.Body)
		}
	}
	if len(transport.calls) != 1 {
		t.Fatal("duplicate send")
	}
	job := oneInteraction(t, s, pid, interactionActor{agent: manager}, spec.Input{Action: "delegate", Parent: input.ID, To: "files", Message: "Review", Key: "ask"})
	oneInteraction(t, s, pid, interactionActor{agent: files}, spec.Input{Action: "reply", Parent: job.ID, Message: "Checked", Key: "checked"})
	oneInteraction(t, s, pid, interactionActor{agent: manager}, spec.Input{Action: "reply", Parent: input.ID, Message: "Done", Key: "done"})
	oneInteraction(t, s, pid, interactionActor{user: 2}, spec.Input{Action: "receive", Agent: "manager", Message: "Other user", Key: "other"})
	oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "files", Message: "Other agent", Key: "different"})
	var h spec.History
	res := call("GET", op, query+"&mine=1", "")
	if err := json.Unmarshal(res.Body.Bytes(), &h); err != nil || len(h.Interactions) != 4 {
		t.Fatal(err, res.Body)
	}
	for _, x := range h.Interactions {
		if x.TraceID != input.TraceID {
			t.Fatal(x)
		}
	}
}

func TestChatInputGuidance(t *testing.T) {
	if strings.Contains(talkDirective, chatClarificationGuide) {
		t.Fatal("owner instructions must be scoped to the current sender")
	}
	if strings.Count(talkDirective, chatReminderGuide) != 1 {
		t.Fatal("conversation threads should get reminder guidance once")
	}
	s, pid, _, manager, _, transport := runtimeFixture(t)
	for _, tc := range []struct {
		key, title      string
		user            int64
		reminder, owner bool
	}{
		{"owner", "", 1, true, true},
		{"other-user", "", 2, true, false},
		{"work", "Timed work", 1, false, false},
	} {
		in := spec.Input{Agent: "manager", Action: "receive", Key: tc.key, Title: tc.title, Message: "Remind me in a minute"}
		oneInteraction(t, s, pid, interactionActor{user: tc.user, expectedTarget: manager.ID}, in)
		prompt := transport.calls[len(transport.calls)-1]
		if strings.Contains(prompt, chatReadGuide) != tc.reminder || strings.Contains(prompt, chatReminderGuide) != tc.reminder || strings.Contains(prompt, chatConfirmationGuide) != tc.owner || strings.Contains(prompt, chatClarificationGuide) != tc.owner {
			t.Errorf("%s: unexpected guidance: %s", tc.key, prompt)
		}
	}
}

func TestInteractionReplyGuidanceIsScopedToRequests(t *testing.T) {
	s, pid, _, manager, files, transport := runtimeFixture(t)
	for _, action := range []string{"receive", "request", "delegate", "send"} {
		in := spec.Input{Action: action, Key: "case-" + action, To: "files", Message: "Check cost"}
		actor := interactionActor{agent: manager}
		if action == "receive" {
			in.Agent, in.To = "files", ""
			actor = interactionActor{user: 1}
		}
		x := oneInteraction(t, s, pid, actor, in)
		prompt := transport.calls[len(transport.calls)-1]
		if strings.Contains(prompt, workAssignmentGuide(x.ID)) != (action == "delegate") {
			t.Fatalf("wrong work guidance for %s: %s", action, prompt)
		}
		if action != "receive" && (strings.Contains(prompt, chatReadGuide) || strings.Contains(prompt, chatReminderGuide) || strings.Contains(prompt, chatClarificationGuide)) {
			t.Fatal("chat guidance leaked into an agent handoff")
		}
		if action == "send" {
			if strings.Contains(prompt, systemReplyTool) || strings.Contains(prompt, "no approval") {
				t.Fatal("one-way message advertised a reply exception")
			}
			continue
		}
		if !strings.Contains(prompt, systemReplyTool+" with parent_id="+x.ID) || !strings.Contains(prompt, "original requester needs no approval") {
			t.Fatal(prompt)
		}
		if _, err := s.interact(t.Context(), pid, interactionActor{agent: files}, spec.Input{Action: "reply", Parent: x.ID, To: "manager", Key: "redirect-" + action, Message: "No"}); err == nil {
			t.Fatal("reply destination override accepted")
		}
	}
	for _, helper := range []bool{false, true} {
		for _, def := range append(runtimeTools(helper), proposalTools(helper)...) {
			// Reading the project, saving a draft, answering and handoffs that the
			// role itself calls for are pre-approved.
			handoff := def.Name == "system_request" || def.Name == "system_delegate"
			added := def.Name == addAgentTool || def.Name == removeAgentTool // Offered only where the definition allows them.
			exempt := handoff || added || def.Annotations["readOnlyHint"] == true || def.Name == "system_reply" || def.Name == "system_propose" || def.Name == "system_work_update" && !helper
			if handoff && !strings.Contains(def.Description, noApprovalNeeded+" when your role instructions call for this handoff") {
				t.Fatal("handoffs must stay limited to the role")
			}
			if strings.Contains(def.Description, noApprovalNeeded) != exempt {
				t.Fatal(def.Name)
			}
			if def.Name == "system_propose" && (def.Annotations["readOnlyHint"] == true || !strings.Contains(def.Description, "does not verify or deploy")) {
				t.Fatal("saving a draft is a scoped write")
			}
		}
	}
}
