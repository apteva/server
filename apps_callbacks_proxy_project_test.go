package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

type proxyProjectFixture struct {
	s          *Server
	callerID   int64
	gotProject string
	gotQuery   string
	hasQuery   bool
	gotUserID  string
	hits       int
}

// newProxyProjectFixture seeds a "backup-like" caller bound to a "database"
// target. An empty project makes that install platform-wide.
func newProxyProjectFixture(t *testing.T, callerProject, targetProject string) *proxyProjectFixture {
	t.Helper()
	f := &proxyProjectFixture{s: newTestServer(t)}
	s := f.s
	s.installedApps = NewInstalledAppsRegistry()
	ensureTestAdmin(t, s)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits++
		f.gotProject = r.Header.Get("X-Apteva-Project-ID")
		f.gotQuery = r.URL.Query().Get("project_id")
		f.hasQuery = r.URL.Query().Has("project_id")
		f.gotUserID = r.Header.Get("X-User-ID")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	targetManifest := sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "database"}
	targetID := seedInstallWithBindings(t, s, "database", targetManifest, nil)
	callerManifest := sdk.Manifest{
		Schema: sdk.SchemaCurrent, Name: "reader",
		Requires: sdk.Requires{
			Permissions: []sdk.Permission{sdk.PermAppsCall},
			Apps:        []sdk.RequiredAppRef{{Name: "database"}},
		},
	}
	f.callerID = seedInstallWithBindings(t, s, "reader", callerManifest, map[string]any{"database": targetID})
	for id, project := range map[int64]string{targetID: targetProject, f.callerID: callerProject} {
		if _, err := s.store.db.Exec(`UPDATE app_installs SET project_id=? WHERE id=?`, project, id); err != nil {
			t.Fatal(err)
		}
	}
	s.installedApps.Add(&InstalledApp{
		InstallID: targetID, AppName: "database", ProjectID: targetProject,
		Manifest: targetManifest, SidecarURL: upstream.URL, Token: "database-token",
	})
	return f
}

func (f *proxyProjectFixture) call(query string, sessionUser int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/apps/callback/apps/database/proxy/mcp"+query, strings.NewReader(`{"method":"tools/list"}`))
	req.Header.Set("X-Apteva-App-Install-ID", itoa(f.callerID))
	if sessionUser != 0 {
		req = req.WithContext(context.WithValue(req.Context(), appCallbackPrincipalKey{}, appCallbackPrincipal{
			installID: f.callerID, userID: sessionUser, userSession: true,
		}))
	}
	rec := httptest.NewRecorder()
	f.s.handleAppCallback(rec, req)
	return rec
}

func TestCallback_AppProxy_GlobalCallerAdoptsTargetProject(t *testing.T) {
	f := newProxyProjectFixture(t, "", "proj-1")
	rec := f.call("", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if f.gotProject != "proj-1" || f.gotQuery != "proj-1" || f.gotUserID != "1" {
		t.Fatalf("forwarded project header=%q query=%q user=%q", f.gotProject, f.gotQuery, f.gotUserID)
	}
}

func TestCallback_AppProxy_GlobalCallerOtherProjectRefused(t *testing.T) {
	f := newProxyProjectFixture(t, "", "proj-1")
	rec := f.call("?project_id=proj-2", 0)
	if rec.Code != http.StatusForbidden || f.hits != 0 {
		t.Fatalf("status = %d hits=%d: %s", rec.Code, f.hits, rec.Body.String())
	}
}

func TestCallback_AppProxy_ProjectCallerToGlobalTargetUnchanged(t *testing.T) {
	f := newProxyProjectFixture(t, "proj-1", "")
	rec := f.call("", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if f.gotProject != "proj-1" || f.gotQuery != "proj-1" {
		t.Fatalf("forwarded project header=%q query=%q", f.gotProject, f.gotQuery)
	}
	if rec := f.call("?project_id=proj-2", 0); rec.Code != http.StatusForbidden {
		t.Fatalf("other project: status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCallback_AppProxy_BothGlobalSendNoProject(t *testing.T) {
	f := newProxyProjectFixture(t, "", "")
	rec := f.call("", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if f.gotProject != "" || f.hasQuery || f.gotUserID != "1" {
		t.Fatalf("forwarded project header=%q query present=%v user=%q", f.gotProject, f.hasQuery, f.gotUserID)
	}
}

// The adopted project is authorized for the signed-in user, not only for the
// install owner: a user with no role on the target's project stays out.
func TestCallback_AppProxy_AdoptedProjectChecksSessionUser(t *testing.T) {
	f := newProxyProjectFixture(t, "", "proj-1")
	if _, err := f.s.store.db.Exec(`INSERT OR IGNORE INTO users (id, email, password_hash) VALUES (2, 'other@test.local', 'x')`); err != nil {
		t.Fatal(err)
	}
	rec := f.call("", 2)
	if rec.Code != http.StatusForbidden || f.hits != 0 {
		t.Fatalf("status = %d hits=%d: %s", rec.Code, f.hits, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "insufficient role") {
		t.Fatalf("unexpected refusal: %s", rec.Body.String())
	}
}
