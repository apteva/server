package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func listAgents(t *testing.T, s *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := authedRequest(t, http.MethodGet, path, "", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.handleListInstances(rec, req)
	return rec
}

// A caller that only needs names and states asks the agent list to leave the
// directives out; everyone else gets the list as it always was.
func TestAgentListOmitsFieldsOnRequest(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.CreateAgent(1, "writer", strings.Repeat("long directive ", 500), "autonomous", "{}", "proj-1"); err != nil {
		t.Fatal(err)
	}

	full := listAgents(t, s, "/instances?project_id=proj-1", nil)
	var rows []map[string]any
	if err := json.Unmarshal(full.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("full list: %v %s", err, full.Body.String())
	}
	if d, _ := rows[0]["directive"].(string); !strings.HasPrefix(d, "long directive") {
		t.Fatalf("the plain list lost the directive: %#v", rows[0]["directive"])
	}

	slim := listAgents(t, s, "/instances?project_id=proj-1&omit=directive,no_such_field", nil)
	rows = nil
	if err := json.Unmarshal(slim.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("slim list: %v %s", err, slim.Body.String())
	}
	if _, has := rows[0]["directive"]; has {
		t.Fatal("omit=directive left the directive in")
	}
	if rows[0]["name"] != "writer" || rows[0]["status"] != "stopped" {
		t.Fatalf("slim row lost other fields: %#v", rows[0])
	}
	if slim.Body.Len()*10 > full.Body.Len() {
		t.Fatalf("slim list is %d bytes of %d", slim.Body.Len(), full.Body.Len())
	}
}

// An unchanged list answers a repeat request with 304 and no body, and a
// changed one with the new list.
func TestAgentListAnswersNotModifiedWhileUnchanged(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.CreateAgent(1, "one", "d", "autonomous", "{}", "proj-1"); err != nil {
		t.Fatal(err)
	}
	first := listAgents(t, s, "/instances?project_id=proj-1", nil)
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" || first.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("first: code=%d headers=%v", first.Code, first.Header())
	}
	again := listAgents(t, s, "/instances?project_id=proj-1", map[string]string{"If-None-Match": etag})
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Fatalf("unchanged list: code=%d body=%q", again.Code, again.Body.String())
	}
	if _, err := s.store.CreateAgent(1, "two", "d", "autonomous", "{}", "proj-1"); err != nil {
		t.Fatal(err)
	}
	changed := listAgents(t, s, "/instances?project_id=proj-1", map[string]string{"If-None-Match": etag})
	if changed.Code != http.StatusOK || changed.Header().Get("ETag") == etag || !strings.Contains(changed.Body.String(), `"two"`) {
		t.Fatalf("changed list: code=%d etag=%q", changed.Code, changed.Header().Get("ETag"))
	}
}

func TestOmitListFieldsLeavesOtherShapesAlone(t *testing.T) {
	if _, ok := omitListFields([]byte(`{"a":1}`), map[string]bool{"a": true}); ok {
		t.Fatal("an object was treated as a list")
	}
	out, ok := omitListFields([]byte(`[{"a":1,"b":{"c":[1,2]}}]`), map[string]bool{"a": true})
	if !ok || string(out) != `[{"b":{"c":[1,2]}}]` {
		t.Fatalf("out=%s ok=%v", out, ok)
	}
	out, ok = omitListFields([]byte(`null`), map[string]bool{"a": true})
	if !ok || string(out) != `[]` {
		t.Fatalf("null list: out=%s ok=%v", out, ok)
	}
}

// The change stream names the list that changed, to every subscriber of that
// project and to nobody else, and stops watching when the last one leaves.
func TestProjectChangeStreamNamesTheChangedList(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.CreateAgent(1, "one", "d", "autonomous", "{}", "proj-1"); err != nil {
		t.Fatal(err)
	}
	a, cancelA := s.projectChanges.subscribe(s, "proj-1")
	b, cancelB := s.projectChanges.subscribe(s, "proj-1")
	other, cancelOther := s.projectChanges.subscribe(s, "proj-2")
	defer cancelOther()

	// Let the watchers take their first reading.
	time.Sleep(projectChangeInterval + 300*time.Millisecond)
	select {
	case c := <-a:
		t.Fatalf("a change was announced with nothing changed: %+v", c)
	default:
	}

	if _, err := s.store.CreateAgent(1, "two", "d", "autonomous", "{}", "proj-1"); err != nil {
		t.Fatal(err)
	}
	for name, ch := range map[string]<-chan projectChange{"a": a, "b": b} {
		select {
		case c := <-ch:
			if c.Topic != projectChangeAgents {
				t.Fatalf("%s got %+v", name, c)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s was not told the agent list changed", name)
		}
	}
	select {
	case c := <-other:
		t.Fatalf("another project was told: %+v", c)
	case <-time.After(projectChangeInterval + 300*time.Millisecond):
	}

	// A rename and an app change are seen too.
	if _, err := s.store.db.Exec(`UPDATE agents SET name='renamed' WHERE name='two'`); err != nil {
		t.Fatal(err)
	}
	if c := waitProjectChange(t, a); c.Topic != projectChangeAgents {
		t.Fatalf("rename: %+v", c)
	}
	installID := seedAppWithTools(t, s, "notes", "proj-1", []string{"read"})
	if c := waitProjectChange(t, a); c.Topic != projectChangeApps {
		t.Fatalf("install: %+v", c)
	}
	if _, err := s.store.db.Exec(`UPDATE app_installs SET status='error' WHERE id=?`, installID); err != nil {
		t.Fatal(err)
	}
	if c := waitProjectChange(t, a); c.Topic != projectChangeApps {
		t.Fatalf("status change: %+v", c)
	}

	cancelA()
	cancelB()
	s.projectChanges.mu.Lock()
	_, watching := s.projectChanges.watchers["proj-1"]
	s.projectChanges.mu.Unlock()
	if watching {
		t.Fatal("the project is still watched with no subscriber")
	}
}

func waitProjectChange(t *testing.T, ch <-chan projectChange) projectChange {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("no change announced")
		return projectChange{}
	}
}

// Over HTTP the stream is server-sent events, and it needs project access.
func TestProjectChangeStreamOverHTTP(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	srv := httptest.NewServer(http.HandlerFunc(s.handleProjectChangeStream))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/changes/stream?project_id=proj-1", nil)
	req.Header.Set("X-User-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	time.Sleep(projectChangeInterval + 300*time.Millisecond)
	if _, err := s.store.CreateAgent(1, "one", "d", "autonomous", "{}", "proj-1"); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("stream closed before the change")
			}
			if line == `data: {"topic":"agents"}` {
				return
			}
		case <-ctx.Done():
			t.Fatal("no change event on the stream")
		}
	}
}

func TestProjectChangeStreamNeedsASignedInUser(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleProjectChangeStream(rec, httptest.NewRequest(http.MethodGet, "/changes/stream?project_id=proj-1", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d", rec.Code)
	}
}

// Profiles are for platform admins only.
func TestAdminProfileIsAdminOnly(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	if _, err := s.store.db.Exec(`INSERT INTO users (id,email,password_hash,role) VALUES (2,'member@test.local','hash','user')`); err != nil {
		t.Fatal(err)
	}
	get := func(user, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if user != "" {
			req.Header.Set("X-User-ID", user)
		}
		rec := httptest.NewRecorder()
		s.handleAdminProfile(rec, req)
		return rec
	}
	if rec := get("", "/admin/profile/heap"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", rec.Code)
	}
	if rec := get("2", "/admin/profile/heap"); rec.Code != http.StatusForbidden {
		t.Fatalf("member: %d", rec.Code)
	}
	if rec := get("1", "/admin/profile/heap"); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("admin heap: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if rec := get("1", "/admin/profile/cpu?seconds=1"); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("admin cpu: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if rec := get("1", "/admin/profile/cpu?seconds=600"); rec.Code != http.StatusBadRequest {
		t.Fatalf("too long: %d", rec.Code)
	}
	if rec := get("1", "/admin/profile/secrets"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown profile: %d", rec.Code)
	}
}

// Agents with work in flight are asked for transitions on every pass; idle
// ones only every agentLifecycleIdleInterval.
func TestLifecycleRelayAsksIdleAgentsLessOften(t *testing.T) {
	r := &AgentEventLifecycleService{lastAsked: map[int64]time.Time{}, lastActive: map[int64]time.Time{}}
	now := time.Now()
	if !r.relayDue(1, false, now) {
		t.Fatal("an agent never asked before must be asked")
	}
	r.lastAsked[1] = now
	if r.relayDue(1, false, now.Add(time.Second)) {
		t.Fatal("an idle agent was asked again after one second")
	}
	if !r.relayDue(1, true, now.Add(time.Second)) {
		t.Fatal("an agent with an event in flight was not asked")
	}
	if !r.relayDue(1, false, now.Add(agentLifecycleIdleInterval)) {
		t.Fatal("an idle agent was not asked after the idle interval")
	}
	r.lastActive[1] = now
	if !r.relayDue(1, false, now.Add(time.Second)) {
		t.Fatal("an agent that just produced a transition was not asked")
	}
	r.lastAsked[1] = now.Add(agentLifecycleBusyWindow)
	if r.relayDue(1, false, now.Add(agentLifecycleBusyWindow+time.Second)) {
		t.Fatal("an agent stayed busy after the busy window")
	}
}

func TestAgentsWithOpenEventExecutions(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	busy, _ := s.store.CreateAgent(1, "busy", "d", "autonomous", "{}", "proj-1")
	done, _ := s.store.CreateAgent(1, "done", "d", "autonomous", "{}", "proj-1")
	stale, _ := s.store.CreateAgent(1, "stale", "d", "autonomous", "{}", "proj-1")
	for _, row := range []struct {
		agent        int64
		state, event string
		age          string
	}{
		{busy.ID, "event.active", "e1", "-1 minute"},
		{done.ID, "event.settled", "e2", "-1 minute"},
		{stale.ID, "event.claimed", "e3", "-3 days"},
	} {
		if _, err := s.store.db.Exec(`INSERT INTO agent_event_executions
			(agent_id, source_app, source_install_id, source_event_id, core_event_id, payload_hash, state, updated_at)
			VALUES (?, 'app', 1, ?, ?, 'h', ?, datetime('now', ?))`, row.agent, row.event, row.event, row.state, row.age); err != nil {
			t.Fatal(err)
		}
	}
	open, err := s.store.agentsWithOpenEventExecutions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || !open[busy.ID] {
		t.Fatalf("open = %v, want only agent %d", open, busy.ID)
	}
}

// The notification mark moves when a notification is read, and not otherwise.
func TestNotificationMarkMovesWithChanges(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	before, err := s.notificationMark(1)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := s.notificationMark(1)
	if before != again {
		t.Fatalf("mark moved with nothing changed: %q -> %q", before, again)
	}
	if _, err := s.store.db.Exec(`INSERT INTO user_notification_preferences(user_id, channels) VALUES (1, '{"in_app":false}')`); err != nil {
		t.Fatal(err)
	}
	after, err := s.notificationMark(1)
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatal("mark did not move when preferences changed")
	}
}
