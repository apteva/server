package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

type callerAgentFixture struct {
	s         *Server
	mux       *http.ServeMux
	calls     int
	seenAgent string
}

func newCallerAgentFixture(t *testing.T) *callerAgentFixture {
	t.Helper()
	s, _, projectID := newAppProxyProjectUser(t, ProjectViewer)
	s.instanceSecret = "test-instance-secret-0123456789"
	f := &callerAgentFixture{s: s, mux: http.NewServeMux()}
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls++
		f.seenAgent = r.Header.Get(callerAgentHeader)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(sidecar.Close)
	s.installedApps.Add(&InstalledApp{
		InstallID: 708, AppName: "notes", ProjectID: projectID, SidecarURL: sidecar.URL,
		Manifest: sdk.Manifest{Provides: sdk.Provides{HTTPRoutes: []sdk.RouteSpec{{Prefix: "/open/", NoAuth: true}}}},
	})
	s.registerAppRuntimeRoutes(f.mux)
	return f
}

const callerAgentPath = "/apps/notes/_install/708/open/ping"

func (f *callerAgentFixture) get(query url.Values, agentHeader string) *httptest.ResponseRecorder {
	target := callerAgentPath
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if agentHeader != "" {
		req.Header.Set(callerAgentHeader, agentHeader)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

func (f *callerAgentFixture) signed(agentID int64) url.Values {
	return url.Values{
		"file_agent": {itoa64(agentID)},
		"file_auth":  {fileCallerSignature(f.s.instanceSecret, agentID, "/api"+callerAgentPath, "")},
	}
}

func TestAppProxyRefusesUnsignedCallerAgent(t *testing.T) {
	f := newCallerAgentFixture(t)
	rec := f.get(nil, "42")
	if rec.Code != http.StatusForbidden || f.calls != 0 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, f.calls, rec.Body.String())
	}
}

func TestAppProxyWithoutCallerAgentIsUnchanged(t *testing.T) {
	f := newCallerAgentFixture(t)
	rec := f.get(nil, "")
	if rec.Code != http.StatusNoContent || f.calls != 1 || f.seenAgent != "" {
		t.Fatalf("status=%d calls=%d agent=%q body=%s", rec.Code, f.calls, f.seenAgent, rec.Body.String())
	}
}

func TestAppProxyUsesSignedCallerAgentNotTheHeader(t *testing.T) {
	f := newCallerAgentFixture(t)
	// Agent 7 holds a URL signed for agent 7 and claims to be agent 9.
	rec := f.get(f.signed(7), "9")
	if rec.Code != http.StatusNoContent || f.seenAgent != "7" {
		t.Fatalf("status=%d agent=%q body=%s", rec.Code, f.seenAgent, rec.Body.String())
	}
}

func TestAppProxyRefusesCallerAgentWithTamperedSignature(t *testing.T) {
	f := newCallerAgentFixture(t)
	query := f.signed(7)
	// Reuse agent 7's signature for agent 9.
	query.Set("file_agent", "9")
	rec := f.get(query, "9")
	if rec.Code != http.StatusForbidden || f.calls != 0 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, f.calls, rec.Body.String())
	}
}
