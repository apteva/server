package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

type eventHistoryFixture struct {
	s              *Server
	source, reader int64
	calls          int
	got            sdk.EventHistoryRequest
	gotAuth        string
	gotCaller      string
	// reply answers the producer's history route; nil serves one event.
	reply func(w http.ResponseWriter)
}

func newEventHistoryFixture(t *testing.T) *eventHistoryFixture {
	t.Helper()
	s := newBusServer(t)
	seedProject(t, s, "project-a")
	f := &eventHistoryFixture{s: s}
	f.source = seedInstall(t, s, "billing", "project-a")
	f.reader = seedInstall(t, s, "analytics", "project-a")
	if _, err := s.store.db.Exec(`UPDATE app_installs SET installed_by=1 WHERE id IN (?,?)`, f.source, f.reader); err != nil {
		t.Fatal(err)
	}
	f.grant(t, f.reader, sdk.PermEventsHistory)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sdk.InternalEventHistoryPath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		f.calls++
		f.gotAuth = r.Header.Get("Authorization")
		f.gotCaller = r.Header.Get(sdk.HeaderBoundCallerInstallID)
		raw, _ := io.ReadAll(r.Body)
		f.got = sdk.EventHistoryRequest{}
		_ = json.Unmarshal(raw, &f.got)
		if f.reply != nil {
			f.reply(w)
			return
		}
		writeJSON(w, map[string]any{
			"events":      []any{map[string]any{"event_id": "invoice-41-paid", "topic": "invoice.paid", "recorded_at": "2026-11-01T09:00:00Z", "data": map[string]any{"id": 41}}},
			"next_cursor": "after-41",
		})
	}))
	t.Cleanup(sidecar.Close)
	s.installedApps = NewInstalledAppsRegistry()
	s.installedApps.Add(&InstalledApp{
		InstallID: f.source, AppName: "billing", ProjectID: "project-a", SidecarURL: sidecar.URL, Token: "billing-token",
		Manifest: sdk.Manifest{Name: "billing", Provides: sdk.Provides{Publishes: []sdk.EventDecl{
			{Name: "invoice.paid", History: true},
			{Name: "invoice.updated"},
		}}},
	})
	return f
}

func (f *eventHistoryFixture) grant(t *testing.T, install int64, permissions ...sdk.Permission) {
	t.Helper()
	raw, _ := json.Marshal(permissions)
	if _, err := f.s.store.db.Exec(`UPDATE app_installs SET permissions_json=? WHERE id=?`, string(raw), install); err != nil {
		t.Fatal(err)
	}
}

func (f *eventHistoryFixture) read(reader int64, params map[string]string) *httptest.ResponseRecorder {
	values := url.Values{"project_id": {"project-a"}, "source_install_id": {fmt.Sprint(f.source)}, "topic": {"invoice.paid"}}
	for key, value := range params {
		if value == "" {
			values.Del(key)
		} else {
			values.Set(key, value)
		}
	}
	return targetRequest(f.s, reader, http.MethodGet, "/history?"+values.Encode(), "")
}

func TestEventHistoryReturnsTheProducersPage(t *testing.T) {
	f := newEventHistoryFixture(t)
	rec := f.read(f.reader, map[string]string{"cursor": "c0", "limit": "50", "since": "2026-10-01T00:00:00Z", "until": "2026-11-30T00:00:00Z"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var page sdk.EventHistoryPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 || page.Events[0].EventID != "invoice-41-paid" || page.Events[0].Topic != "invoice.paid" || page.NextCursor != "after-41" {
		t.Fatalf("page = %+v", page)
	}
	if f.got.Topic != "invoice.paid" || f.got.ProjectID != "project-a" || f.got.Cursor != "c0" || f.got.Limit != 50 || f.got.Since.IsZero() || f.got.Until.IsZero() {
		t.Fatalf("request the producer saw = %+v", f.got)
	}
	if f.gotAuth != "Bearer billing-token" || f.gotCaller != fmt.Sprint(f.reader) {
		t.Fatalf("auth=%q caller=%q", f.gotAuth, f.gotCaller)
	}
	// The page size is capped whatever the reader asks for.
	for limit, want := range map[string]int{"100000": sdk.EventHistoryMaxLimit, "": sdk.EventHistoryMaxLimit, "5": 5} {
		if rec := f.read(f.reader, map[string]string{"limit": limit}); rec.Code != http.StatusOK || f.got.Limit != want {
			t.Fatalf("limit %q: status=%d producer saw %d, want %d", limit, rec.Code, f.got.Limit, want)
		}
	}
}

func TestEventHistoryNeedsItsOwnPermission(t *testing.T) {
	f := newEventHistoryFixture(t)
	// Being able to subscribe is not being able to read the past.
	f.grant(t, f.reader, sdk.PermEventsSubscribe)
	if rec := f.read(f.reader, nil); rec.Code != http.StatusForbidden || f.calls != 0 {
		t.Fatalf("subscribe-only reader: status=%d calls=%d", rec.Code, f.calls)
	}
	// And the history permission does not let an app subscribe.
	f.grant(t, f.reader, sdk.PermEventsHistory)
	raw, _ := json.Marshal(sdk.AppEventSubscription{Key: "k", ProjectID: "project-a", SourceInstallID: f.source, Topic: "invoice.paid", Revision: 1, Enabled: true})
	if rec := targetRequest(f.s, f.reader, http.MethodPost, "", string(raw)); rec.Code != http.StatusForbidden {
		t.Fatalf("history-only subscriber: status=%d", rec.Code)
	}
	if rec := targetRequest(f.s, f.reader, http.MethodPost, "/history", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST history: status=%d", rec.Code)
	}
}

// The reader sees exactly the sources it could subscribe to.
func TestEventHistoryFollowsSubscriptionAccess(t *testing.T) {
	f := newEventHistoryFixture(t)
	seedProject(t, f.s, "project-b")
	elsewhere := seedInstall(t, f.s, "analytics-b", "project-b")
	if _, err := f.s.store.db.Exec(`UPDATE app_installs SET installed_by=1 WHERE id=?`, elsewhere); err != nil {
		t.Fatal(err)
	}
	f.grant(t, elsewhere, sdk.PermEventsHistory)
	if rec := targetRequest(f.s, elsewhere, http.MethodGet, "/history?project_id=project-b&topic=invoice.paid&source_install_id="+fmt.Sprint(f.source), ""); rec.Code != http.StatusForbidden {
		t.Fatalf("reader in another project: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A source installed by someone else is out of reach too.
	if _, err := f.s.store.db.Exec(`INSERT OR IGNORE INTO users (id, email, password_hash) VALUES (2, 'other@test.local', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.store.db.Exec(`UPDATE app_installs SET installed_by=2 WHERE id=?`, f.source); err != nil {
		t.Fatal(err)
	}
	if rec := f.read(f.reader, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("source of another installer: status=%d", rec.Code)
	}
	if f.calls != 0 {
		t.Fatalf("producer was asked %d times", f.calls)
	}
}

func TestEventHistoryOnlyForTopicsThatOfferIt(t *testing.T) {
	f := newEventHistoryFixture(t)
	unsupported := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusNotImplemented || rec.Header().Get(sdk.HeaderErrorCode) != sdk.ErrorCodeEventHistoryUnsupported {
			t.Fatalf("%s: status=%d code=%q body=%s", name, rec.Code, rec.Header().Get(sdk.HeaderErrorCode), rec.Body.String())
		}
	}
	unsupported("topic without history", f.read(f.reader, map[string]string{"topic": "invoice.updated"}))
	unsupported("undeclared topic", f.read(f.reader, map[string]string{"topic": "invoice.voided"}))
	if f.calls != 0 {
		t.Fatalf("producer was asked %d times for topics it does not offer", f.calls)
	}
	// A producer built with an SDK that has no history route.
	f.reply = func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) }
	unsupported("producer without the route", f.read(f.reader, nil))
	// A producer that declines the topic itself.
	f.reply = func(w http.ResponseWriter) {
		w.Header().Set(sdk.HeaderErrorCode, sdk.ErrorCodeEventHistoryUnsupported)
		http.Error(w, "no", http.StatusNotImplemented)
	}
	unsupported("producer declines", f.read(f.reader, nil))

	for name, params := range map[string]map[string]string{
		"wildcard topic": {"topic": "invoice.*"},
		"own install":    {"source_install_id": fmt.Sprint(f.reader)},
		"no source":      {"source_install_id": ""},
		"bad since":      {"since": "yesterday"},
		"bad limit":      {"limit": "-3"},
	} {
		if rec := f.read(f.reader, params); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status=%d, want 400", name, rec.Code)
		}
	}
}

// What the producer sends back is checked before it reaches the reader.
func TestEventHistoryRejectsABadPage(t *testing.T) {
	f := newEventHistoryFixture(t)
	event := func(id, topic string) map[string]any {
		return map[string]any{"event_id": id, "topic": topic, "recorded_at": "2026-11-01T09:00:00Z", "data": map[string]any{}}
	}
	for name, page := range map[string]map[string]any{
		"event of another topic": {"events": []any{event("e1", "customer.created")}},
		"event without an id":    {"events": []any{event("", "invoice.paid")}},
		"more than the limit":    {"events": []any{event("e1", "invoice.paid"), event("e2", "invoice.paid"), event("e3", "invoice.paid")}},
	} {
		f.reply = func(w http.ResponseWriter) { writeJSON(w, page) }
		if rec := f.read(f.reader, map[string]string{"limit": "2"}); rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status=%d body=%s, want 502", name, rec.Code, rec.Body.String())
		}
	}
	f.reply = func(w http.ResponseWriter) { http.Error(w, "database is locked", http.StatusInternalServerError) }
	if rec := f.read(f.reader, nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("producer error: status=%d", rec.Code)
	}
	// An empty page is an empty list.
	f.reply = func(w http.ResponseWriter) { writeJSON(w, map[string]any{}) }
	if rec := f.read(f.reader, nil); rec.Code != http.StatusOK || rec.Body.String() == "" || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("empty page: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A source that is not running cannot be asked.
	f.s.installedApps = NewInstalledAppsRegistry()
	if rec := f.read(f.reader, nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("source not running: status=%d", rec.Code)
	}
}
