package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

type systemAppFixture struct {
	*Server
	pid            string
	manager, files *Agent
	transport      *scriptedDelivery
	install        int64
}

func systemApp(t *testing.T) *systemAppFixture {
	t.Helper()
	s, pid, _, m, f, transport := runtimeFixture(t)
	a := &systemAppFixture{s, pid, m, f, transport, 0}
	a.install = a.attach(t, "bridge", sdk.PermThreadsWrite, sdk.PermEventsSubscribe)
	return a
}
func (a *systemAppFixture) attach(t *testing.T, name string, extra ...sdk.Permission) int64 {
	t.Helper()
	id := seedInstallWithBindings(t, a.Server, name, sdk.Manifest{Schema: sdk.SchemaCurrent, Name: name, Requires: sdk.Requires{Permissions: append([]sdk.Permission{sdk.PermInstancesWrite}, extra...)}}, nil)
	if _, err := a.store.db.Exec("UPDATE app_installs SET project_id=? WHERE id=?", a.pid, id); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []*Agent{a.manager, a.files} {
		if _, err := a.store.db.Exec("INSERT INTO app_agent_bindings(install_id,agent_id,enabled) VALUES(?,?,1)", id, agent.ID); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

type systemBody map[string]any

func (a *systemAppFixture) request(id int64, b systemBody) *httptest.ResponseRecorder {
	b["project_id"] = a.pid
	r := httptest.NewRequest("POST", "/apps/callback/system", strings.NewReader(systemJSON(b)))
	r.Header.Set("X-Apteva-App-Install-ID", itoa64(id))
	r.Header.Set("X-User-ID", "1")
	w := httptest.NewRecorder()
	a.handleAppCallback(w, r)
	return w
}
func (a *systemAppFixture) call(t *testing.T, id int64, b systemBody, want int) string {
	t.Helper()
	w := a.request(id, b)
	if w.Code != want {
		t.Fatalf("expected %d, received %d %s", want, w.Code, w.Body.String())
	}
	return w.Body.String()
}
func (a *systemAppFixture) send(t *testing.T, b systemBody) spec.Interaction {
	t.Helper()
	var x spec.Interaction
	if err := json.Unmarshal([]byte(a.call(t, a.install, b, 200)), &x); err != nil || x.ID == "" {
		t.Fatal(err, x)
	}
	return x
}

func TestSystemAppThreadRoutingAndRevocation(t *testing.T) {
	a := systemApp(t)
	other := a.attach(t, "other", sdk.PermThreadsWrite, sdk.PermEventsSubscribe)
	low := a.attach(t, "low")
	b := systemBody{"interface": "inbox", "key": "chat:3", "message": "hi", "thread_id": "conversation-7", "notify": true}
	a.call(t, a.install, b, 403)
	if _, err := a.store.BindAgentThreadScope(a.manager.ID, "conversation-7", a.pid, a.install); err != nil {
		t.Fatal(err)
	}
	if created, err := a.store.BindAgentThreadScope(a.manager.ID, "conversation-7", a.pid, other); err != nil || created {
		t.Fatal(created, err)
	}
	a.call(t, other, b, 403)
	a.call(t, low, systemBody{"interface": "inbox", "key": "x", "message": "x", "notify": true}, 403)
	a.call(t, a.install, systemBody{"id": "no", "interface": "inbox", "key": "x", "message": "x"}, 403)
	a.call(t, a.install, systemBody{"interface": "inbox", "key": "x", "message": "x", "sender_id": 1}, 400)
	a.transport.fail = true
	x := a.send(t, b)
	if x.Status != "unknown" {
		t.Fatal(x)
	}
	a.transport.fail = false
	y := a.send(t, b)
	if !y.Duplicate || y.ID != x.ID || y.Status != "pending" || len(a.transport.calls) != 2 || !strings.Contains(a.transport.calls[1], ":conversation-7:"+x.ID+":") {
		t.Fatal(y, a.transport.calls)
	}
	b["thread_id"] = "main"
	a.call(t, a.install, b, 409)
	b["thread_id"] = "conversation-7"
	b["notify"] = false
	a.call(t, a.install, b, 409)
	b["notify"] = true
	reply := spec.Input{Action: "reply", Parent: x.ID, Message: "private text", Key: "answer"}
	if _, err := a.interact(t.Context(), a.pid, interactionActor{agent: a.manager}, reply); err == nil {
		t.Fatal("cross-thread reply")
	}
	oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.manager, thread: "conversation-7"}, reply)
	if err := a.store.DeleteAgentThreadScope(a.manager.ID, "conversation-7"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.BindAgentThreadScope(a.manager.ID, "conversation-7", a.pid, a.install); err != nil {
		t.Fatal(err)
	}
	a.call(t, a.install, b, 409)
	a.call(t, a.install, systemBody{"id": x.ID}, 403)
	NewAppEventDispatcher(a.Server).drainAppEventTargets(t.Context())
	var status string
	if err := a.store.db.QueryRow("SELECT status FROM app_event_target_outbox").Scan(&status); err != nil || status != "canceled" {
		t.Fatal(status, err)
	}
}

func TestSystemAppReplyRetryAndRestart(t *testing.T) {
	a := systemApp(t)
	b := systemBody{"interface": "inbox", "key": "chat:42", "message": "top secret request", "notify": true}
	x := a.send(t, b)
	reply := spec.Input{Action: "reply", Parent: x.ID, Message: "private response", Key: "answer", Outcome: "failed"}
	y := oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.manager}, reply)
	if z := oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.manager}, reply); !z.Duplicate || z.ID != y.ID {
		t.Fatal(z)
	}
	if dup := a.send(t, b); !dup.Duplicate || dup.Status != "failed" || len(a.transport.calls) != 1 {
		t.Fatal(dup)
	}
	var count int
	var raw string
	if err := a.store.db.QueryRow("SELECT count(*),event_json FROM app_event_target_outbox").Scan(&count, &raw); err != nil || count != 1 || strings.Contains(raw, "private response") || strings.Contains(raw, "top secret") || strings.Contains(raw, "chat:42") {
		t.Fatal(err, count, raw)
	}
	a.installedApps = NewInstalledAppsRegistry()
	NewAppEventDispatcher(a.Server).drainAppEventTargets(t.Context())
	var attempts int
	if err := a.store.db.QueryRow("SELECT attempts FROM app_event_target_outbox").Scan(&attempts); err != nil || attempts != 1 {
		t.Fatal(err, attempts)
	}
	var requests atomic.Int32
	deliveries := make(chan sdk.Event, 4)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" || r.Header.Get("Authorization") != "Bearer app-token" {
			t.Error("wrong target")
		}
		var ev sdk.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Error(err)
		}
		deliveries <- ev
		if requests.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer sidecar.Close()
	a.installedApps.Add(&InstalledApp{InstallID: a.install, AppName: "bridge", ProjectID: a.pid, SidecarURL: sidecar.URL, Token: "app-token"})
	if _, err := a.store.db.Exec("UPDATE app_event_target_outbox SET next_attempt=0"); err != nil {
		t.Fatal(err)
	}
	NewAppEventDispatcher(a.Server).drainAppEventTargets(t.Context())
	if _, err := a.store.db.Exec("UPDATE app_event_target_outbox SET next_attempt=0,status='sending'"); err != nil {
		t.Fatal(err)
	}
	d := NewAppEventDispatcher(a.Server)
	d.Start()
	defer d.Stop()
	d.drainAppEventTargets(t.Context())
	var first string
	for i := 0; i < 2; i++ {
		select {
		case ev := <-deliveries:
			got, ok := sdk.DecodeSystemReply(ev)
			if !ok || got.ID != y.ID || got.Parent != x.ID || got.TraceID != x.TraceID || got.Outcome != "failed" || ev.ProjectID != a.pid || (i == 1 && first != ev.DeliveryID) {
				t.Fatal(ev)
			}
			first = ev.DeliveryID
		case <-time.After(3 * time.Second):
			t.Fatal("missing reply")
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		var status string
		if err := a.store.db.QueryRow("SELECT status FROM app_event_target_outbox").Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "delivered" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("delivery acknowledgement missing", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.drainAppEventTargets(t.Context())
	if requests.Load() != 2 {
		t.Fatal("unexpected duplicate after acknowledgement")
	}
	if !strings.Contains(a.call(t, a.install, systemBody{"id": x.ID}, 200), "private response") {
		t.Fatal("missing result")
	}
}

func TestSystemAppDelegation(t *testing.T) {
	a := systemApp(t)
	if _, err := a.store.BindAgentThreadScope(a.manager.ID, "caller-room", a.pid, a.install); err != nil {
		t.Fatal(err)
	}
	root := a.send(t, systemBody{"interface": "inbox", "key": "incoming", "message": "help", "thread_id": "caller-room"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	token := a.beginSystemCall(ctx, a.install, a.pid, a.manager.ID, "caller-room")
	other := a.attach(t, "other", sdk.PermEventsSubscribe)
	b := systemBody{"parent_id": root.ID, "key": "job", "message": "file task", "delegate": "files", "notify": true, "caller": "bogus"}
	a.call(t, a.install, b, 403)
	b["caller"] = token
	a.call(t, other, b, 403)
	b["delegate"] = "manager"
	a.call(t, a.install, b, 403)
	b["delegate"] = "files"
	x := a.send(t, b)
	if x.Parent != root.ID || x.TraceID != root.TraceID || x.SenderID != a.manager.ID || x.RecipientID != a.files.ID || x.InstallID != a.install || x.Action != "delegate" {
		t.Fatal(x)
	}
	if dup := a.send(t, b); !dup.Duplicate {
		t.Fatal(dup)
	}
	b["key"] = "second"
	a.call(t, a.install, b, 403)
	b["key"] = "job"
	cancel()
	a.call(t, a.install, b, 403)
	oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.files}, spec.Input{Action: "reply", Parent: x.ID, Message: "private", Key: "done"})
	if len(a.transport.calls) != 3 || !strings.Contains(a.transport.calls[2], ":caller-room:") {
		t.Fatal(a.transport.calls)
	}
	a.call(t, other, systemBody{"id": x.ID}, 403)
	if !strings.Contains(a.call(t, a.install, systemBody{"id": x.ID}, 200), "private") {
		t.Fatal("no reply")
	}
	if _, err := a.store.db.Exec("UPDATE app_agent_bindings SET enabled=0 WHERE install_id=? AND agent_id=?", a.install, a.manager.ID); err != nil {
		t.Fatal(err)
	}
	a.call(t, a.install, systemBody{"id": x.ID}, 403)
	b["caller"] = a.beginSystemCall(t.Context(), a.install, a.pid, a.manager.ID, "caller-room")
	a.call(t, a.install, b, 403)
	NewAppEventDispatcher(a.Server).drainAppEventTargets(t.Context())
	var status string
	if err := a.store.db.QueryRow("SELECT status FROM app_event_target_outbox").Scan(&status); err != nil || status != "canceled" {
		t.Fatal(status, err)
	}
}

func TestSystemAppMigrationAndConcurrentOwnership(t *testing.T) {
	a := systemApp(t)
	legacy := func(k string) error {
		_, _, err := a.store.prepareAgentEventExecution(a.manager.ID, a.pid, "bridge", a.install, k, "old:"+k, "main", "hash")
		return err
	}
	msg := func(k string) systemBody { return systemBody{"interface": "inbox", "key": k, "message": "work"} }
	lookup := func(k string) sdk.Exchange {
		var out sdk.Exchange
		if err := json.Unmarshal([]byte(a.call(t, a.install, systemBody{"lookup": k}, 200)), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if lookup("fresh").Owner != "" {
		t.Fatal("unexpected owner")
	}
	if err := legacy("old"); err != nil {
		t.Fatal(err)
	}
	if lookup("old").Owner != sdk.LegacyExchange {
		t.Fatal("no legacy owner")
	}
	a.call(t, a.install, msg("old"), 409)
	x := a.send(t, msg("native"))
	if got := lookup("native"); got.ID != x.ID || got.Owner != sdk.SystemExchange {
		t.Fatal(got)
	}
	if err := legacy("native"); !errors.Is(err, errAgentEventConflict) {
		t.Fatal(err)
	}
	// Original pre-upgrade rows have only the public interaction envelope.
	if _, err := a.store.db.Exec("UPDATE system_interactions SET envelope=? WHERE id=?", systemJSON(x), x.ID); err != nil {
		t.Fatal(err)
	}
	if !a.send(t, msg("native")).Duplicate || len(a.transport.calls) != 1 {
		t.Fatal("replayed existing exchange")
	}
	oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.manager}, spec.Input{Action: "reply", Parent: x.ID, Message: "done", Key: "oldreply"})
	var n int
	if err := a.store.db.QueryRow("SELECT count(*) FROM app_event_target_outbox").Scan(&n); err != nil || n != 0 {
		t.Fatal(err, n)
	}
	for i := int64(0); i < 6; i++ {
		key := "race:" + itoa64(i)
		done := make(chan error, 1)
		go func() { done <- legacy(key) }()
		w := a.request(a.install, msg(key))
		err := <-done
		if !(err == nil && w.Code == 409 || errors.Is(err, errAgentEventConflict) && w.Code == 200) {
			t.Fatalf("owners %v %d %s", err, w.Code, w.Body.String())
		}
	}
}

func TestSystemAppLateReceiptAndCapabilities(t *testing.T) {
	a := systemApp(t)
	w := httptest.NewRecorder()
	a.handleCallbackPlatformInfo(w, httptest.NewRequest("GET", "/apps/callback/platform-info", nil))
	var p sdk.PlatformInfo
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.System == nil || !p.System.DirectAgents {
		t.Fatal("missing direct target capability")
	}
	if owner, err := p.SelectExchangeOwner("", false); err != nil || owner != sdk.SystemExchange {
		t.Fatal(owner, err)
	}
	token := a.beginSystemCall(t.Context(), a.install, a.pid, a.manager.ID, "main")
	x := a.send(t, systemBody{"delegate": "files", "caller": token, "key": "job", "message": "check", "notify": true})
	a.transport.fail = true
	y := oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.files}, spec.Input{Action: "reply", Parent: x.ID, Message: "done", Key: "reply"})
	if y.Status != "unknown" {
		t.Fatal(y)
	}
	coreID := agentEventCoreID(0, y.ID)
	if _, _, err := a.store.prepareAgentEventExecution(a.manager.ID, a.pid, "apteva-server", 0, y.ID, coreID, "main", "hash"); err != nil {
		t.Fatal(err)
	}
	for i, typ := range []string{sdk.AgentEventActive, sdk.AgentEventSettled, sdk.AgentEventSettled} {
		transition := coreEventLifecycleTransition{ID: itoa64(int64(i + 1)), Type: typ, EventID: coreID, ExecutionID: "accepted", Sequence: uint64(i + 1), ThreadID: "main", Timestamp: time.Now()}
		if err := a.reconcileInteraction(t.Context(), a.manager.ID, transition); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := a.store.db.QueryRow("SELECT count(*) FROM app_event_target_outbox").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
	if !strings.Contains(a.call(t, a.install, systemBody{"id": x.ID}, 200), "done") {
		t.Fatal("late receipt missing")
	}
}

func TestSystemAppSignedProxyCall(t *testing.T) {
	a := systemApp(t)
	a.instanceSecret = "signed-bridge-test"
	a.installedApps = NewInstalledAppsRegistry()
	tokens := make(chan string, 3)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proof := r.Header.Get(sdk.HeaderSystemCaller)
		tokens <- proof
		if proof != "" {
			result := a.request(a.install, systemBody{"delegate": "files", "caller": proof, "key": "handoff", "message": "work"})
			if result.Code != 200 {
				t.Error(result.Body.String())
			}
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`))
	}))
	defer sidecar.Close()
	a.installedApps.Add(&InstalledApp{InstallID: a.install, AppName: "bridge", ProjectID: a.pid, SidecarURL: sidecar.URL, Token: "app-token"})
	f := grantFixture{s: a.Server, agent: a.manager, home: a.pid}
	for _, tc := range []struct {
		signed     bool
		method     string
		authorized bool
	}{{false, "tools/call", false}, {true, "tools/list", false}, {true, "tools/call", true}} {
		w := f.callApp(t, "bridge", a.install, tc.signed, tc.method, "handoff", map[string]any{"_apteva_caller_thread": "origin"})
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		select {
		case proof := <-tokens:
			if (proof != "") != tc.authorized {
				t.Fatal("unexpected authorization", tc)
			}
			if proof != "" {
				a.call(t, a.install, systemBody{"delegate": "files", "caller": proof, "key": "handoff", "message": "work"}, 403)
			}
		default:
			t.Fatal("proxy request did not reach sidecar")
		}
	}
	if len(a.transport.calls) != 1 {
		t.Fatal(a.transport.calls)
	}
}

func TestSystemAppReplyBeatsMissingReceipt(t *testing.T) {
	a := systemApp(t)
	a.transport.fail = true
	msg := systemBody{"interface": "inbox", "key": "lost", "message": "help", "notify": true}
	root := a.send(t, msg)
	if root.Status != "unknown" {
		t.Fatal(root)
	}
	oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.manager}, spec.Input{Action: "reply", Parent: root.ID, Key: "answer", Message: "declined", Outcome: "failed"})
	if dup := a.send(t, msg); dup.ID != root.ID || dup.Status != "failed" || dup.Problem != "" || !dup.Duplicate || len(a.transport.calls) != 1 {
		t.Fatal(dup, a.transport.calls)
	}
	var count int
	if err := a.store.db.QueryRow("SELECT count(*) FROM app_event_target_outbox").Scan(&count); err != nil || count != 1 {
		t.Fatal(err, count)
	}
}

func TestSystemAppStaleCallerAndLateError(t *testing.T) {
	a := systemApp(t)
	token := a.beginSystemCall(t.Context(), a.install, a.pid, a.manager.ID, "old")
	if err := a.store.DeleteAgentThreadScope(a.manager.ID, "old"); err != nil {
		t.Fatal(err)
	}
	b := systemBody{"delegate": "files", "caller": token, "key": "job", "message": "request", "notify": true}
	a.call(t, a.install, b, 403)
	b["caller"] = a.beginSystemCall(t.Context(), a.install, a.pid, a.manager.ID, "new")
	root := a.send(t, b)
	reply := oneInteraction(t, a.Server, a.pid, interactionActor{agent: a.files}, spec.Input{Action: "reply", Parent: root.ID, Key: "answer", Message: "returned result"})
	coreID := agentEventCoreID(0, reply.ID)
	if _, _, err := a.store.prepareAgentEventExecution(a.manager.ID, a.pid, "apteva-server", 0, reply.ID, coreID, "new", "hash"); err != nil {
		t.Fatal(err)
	}
	tr := coreEventLifecycleTransition{ID: "last", Type: sdk.AgentEventError, EventID: coreID, ExecutionID: reply.ExecutionID, Sequence: 1, ThreadID: "new", Timestamp: time.Now()}
	if err := a.reconcileInteraction(t.Context(), a.manager.ID, tr); err != nil {
		t.Fatal(err)
	}
	out := a.call(t, a.install, systemBody{"id": root.ID}, 200)
	if !strings.Contains(out, "returned result") || !strings.Contains(out, "event.error") {
		t.Fatal(out)
	}
}

func TestSystemAppDirectDestination(t *testing.T) {
	a := systemApp(t)
	b := systemBody{"agent": "manager", "key": "direct", "message": "hi", "thread_id": "room"}
	a.call(t, a.install, b, 403)
	if _, err := a.store.BindAgentThreadScope(a.manager.ID, "room", a.pid, a.install); err != nil {
		t.Fatal(err)
	}
	b["interface"] = "inbox"
	a.call(t, a.install, b, 403)
	delete(b, "interface")
	other := a.attach(t, "second", sdk.PermThreadsWrite)
	a.call(t, other, b, 403)
	x := a.send(t, b)
	if x.To != "manager" || x.RecipientID != a.manager.ID || len(a.transport.calls) != 1 || !strings.Contains(a.transport.calls[0], ":room:") {
		t.Fatal(x, a.transport.calls)
	}
	if y := a.send(t, b); !y.Duplicate || x.ID != y.ID || len(a.transport.calls) != 1 {
		t.Fatal(y)
	}
	delete(b, "thread_id")
	b["agent"] = "files"
	a.call(t, a.install, b, 409)
	b["key"] = "other"
	if _, err := a.store.db.Exec("UPDATE app_agent_bindings SET enabled=0 WHERE install_id=? AND agent_id=?", a.install, a.files.ID); err != nil {
		t.Fatal(err)
	}
	a.call(t, a.install, b, 403)
	if len(a.transport.calls) != 1 {
		t.Fatal(a.transport.calls)
	}
}
