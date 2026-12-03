package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

// audited gives a request the audit record authMiddleware writes the
// authenticated credential into, as the HTTP stack does in production.
func audited(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestAuditKey{}, &requestAudit{}))
}

type privateProxyFixture struct {
	s               *Server
	normal, private int64
}

func newPrivateProxyFixture(t *testing.T) *privateProxyFixture {
	t.Helper()
	s := newRuntimeAPITestServer(t)
	ensureTestAdmin(t, s)
	seedProject(t, s, "proj-1")
	manifest := sdk.Manifest{Name: "llm"}
	manifest.Provides.HTTPRoutes = []sdk.RouteSpec{{Prefix: "/v1/", NoAuth: true}}
	normal := seedRunningInstall(t, s, "llm", "proj-1", manifest, nil)
	private := addPrivateInstall(t, s, normal, "proj-1", "private")
	// Each installation has its own sidecar, so a test can tell which one
	// answered.
	serve := func(name string) string {
		sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "served by "+name) }))
		t.Cleanup(sidecar.Close)
		return sidecar.URL
	}
	s.installedApps.Add(&InstalledApp{InstallID: normal, AppName: "llm", ProjectID: "proj-1", SidecarURL: serve("ordinary"), Manifest: manifest})
	s.installedApps.Add(&InstalledApp{InstallID: private, AppName: "llm", ProjectID: "proj-1", SidecarURL: serve("private"), Manifest: manifest, Private: true})
	return &privateProxyFixture{s: s, normal: normal, private: private}
}

// viaKey sends a request through the real authentication with an API key.
func (f *privateProxyFixture) viaKey(key, method, path string) *httptest.ResponseRecorder {
	r := audited(httptest.NewRequest(method, path, strings.NewReader(`{}`)))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	f.s.authMiddleware(f.s.handleAppProxy)(w, r)
	return w
}

func (f *privateProxyFixture) newKey(t *testing.T, userID int64, name string, options ...APIKeyCreateOptions) (string, int64) {
	t.Helper()
	secret := "sk_" + name
	key, err := f.s.store.CreateAPIKey(userID, name, HashAPIKey(secret), "sk_"+name[:3], options...)
	if err != nil {
		t.Fatal(err)
	}
	return secret, key.ID
}

// An outside operator runs a hosted product with an API key. A private
// installation serves the keys an administrator lists, by id, and no other.
func TestPrivateInstallServesListedAPIKeys(t *testing.T) {
	f := newPrivateProxyFixture(t)
	operator, operatorID := f.newKey(t, 1, "operator")
	otherAdmin, _ := f.newKey(t, 1, "otheradmin")
	byID := fmt.Sprintf("/apps/llm/_install/%d/models", f.private)
	byQuery := fmt.Sprintf("/apps/llm/models?project_id=proj-1&install_id=%d", f.private)

	if w := f.viaKey(operator, "GET", byID); w.Code != http.StatusForbidden {
		t.Fatalf("a key that is not listed yet: %d %s", w.Code, w.Body.String())
	}
	if _, status, err := f.s.setPrivateInstallCallerKeys(f.private, []int64{operatorID}); err != nil {
		t.Fatal(status, err)
	}
	for _, path := range []string{byID, byQuery} {
		if w := f.viaKey(operator, "POST", path); w.Code != http.StatusOK || w.Body.String() != "served by private" {
			t.Fatalf("listed key on %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	// Another key of the same administrator is not a caller.
	if w := f.viaKey(otherAdmin, "GET", byID); w.Code != http.StatusForbidden {
		t.Fatalf("an unlisted admin key: %d", w.Code)
	}
	// Without the install id the name never resolves to the private one.
	if w := f.viaKey(operator, "GET", "/apps/llm/models?project_id=proj-1"); w.Code != http.StatusOK || w.Body.String() != "served by ordinary" {
		t.Fatalf("by name with a listed key: %d %s", w.Code, w.Body.String())
	}

	// A revoked key stops at once: the list holds an id, the check reads
	// the live key.
	if _, err := f.s.store.db.Exec(`UPDATE api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=?`, operatorID); err != nil {
		t.Fatal(err)
	}
	if w := f.viaKey(operator, "GET", byID); w.Code < 400 {
		t.Fatalf("a revoked listed key still works: %d", w.Code)
	}
}

func TestPrivateInstallCallerKeysMustBeOrdinaryReadWriteKeys(t *testing.T) {
	f := newPrivateProxyFixture(t)
	_, readOnlyID := f.newKey(t, 1, "readonly", APIKeyCreateOptions{Access: APIKeyReadOnly})
	_, revokedID := f.newKey(t, 1, "revoked")
	if _, err := f.s.store.db.Exec(`UPDATE api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=?`, revokedID); err != nil {
		t.Fatal(err)
	}
	_, delegatedID := f.newKey(t, 1, "delegated")
	if _, err := f.s.store.db.Exec(`UPDATE api_keys SET kind='public_client' WHERE id=?`, delegatedID); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]int64{"read-only": readOnlyID, "revoked": revokedID, "delegated": delegatedID, "unknown": 999999} {
		if _, status, err := f.s.setPrivateInstallCallerKeys(f.private, []int64{id}); err == nil || status != http.StatusBadRequest {
			t.Fatalf("%s key was accepted as a caller (status %d, err %v)", name, status, err)
		}
	}
	if _, status, err := f.s.setPrivateInstallCallerKeys(f.normal, []int64{}); err == nil || status != http.StatusConflict {
		t.Fatalf("caller keys on an ordinary installation: %d %v", status, err)
	}
}

// What authenticated the request decides: a listed key or an
// administrator's dashboard session passes; a project member's session, an
// agent, and anything unauthenticated do not.
func TestPrivateInstallProxyAdmitsOnlyAdminSessionsAndListedKeys(t *testing.T) {
	f := newPrivateProxyFixture(t)
	if _, err := f.s.store.db.Exec(`INSERT INTO users (id,email,password_hash,role) VALUES (2,'member@test.local','hash','user')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role) VALUES ('proj-1', 2, 'owner')`); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/apps/llm/_install/%d/models", f.private)
	send := func(userID, principal, credential string, header map[string]string) *httptest.ResponseRecorder {
		r := audited(httptest.NewRequest("GET", path, nil))
		if userID != "" {
			r.Header.Set("X-User-ID", userID)
		}
		for k, v := range header {
			r.Header.Set(k, v)
		}
		if principal != "" {
			noteAuditPrincipal(r, principal, userID, credential, 0)
		}
		w := httptest.NewRecorder()
		f.s.handleAppProxy(w, r)
		return w
	}
	session := credentialRef("session", "cookie-value")

	if w := send("1", "user", session, nil); w.Code != http.StatusOK {
		t.Fatalf("a platform administrator's session: %d %s", w.Code, w.Body.String())
	}
	if w := send("2", "user", session, nil); w.Code != http.StatusForbidden {
		t.Fatalf("a project owner's session: %d", w.Code)
	}
	// An administrator's API key is not a session: it must be listed.
	if w := send("1", "user", "api_key:77", nil); w.Code != http.StatusForbidden {
		t.Fatalf("an unlisted administrator key: %d", w.Code)
	}
	for name, principal := range map[string]string{"delegated key": "delegated_key", "app token": "app", "core key": "core"} {
		if w := send("1", principal, "api_key:1", nil); w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	if w := send("1", "", "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("a request with no recorded credential: %d", w.Code)
	}
	// An agent or the Helper is told the app is not there, administrator or not.
	gateway := map[string]string{"X-Apteva-MCP-User-ID": "1", "X-Agent-Secret": "secret"}
	if w := send("1", "user", session, gateway); w.Code != http.StatusNotFound {
		t.Fatalf("the agent gateway: %d", w.Code)
	}
	// Public routes are as public as before.
	r := httptest.NewRequest("POST", fmt.Sprintf("/apps/llm/_install/%d/v1/chat/completions", f.private), strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	f.s.handleAppProxy(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("public route: %d", w.Code)
	}
}

// Settings, bindings, upgrades and tools of a private installation are a
// platform administrator's alone.
func TestPrivateInstallRoutesNeedAPlatformAdministrator(t *testing.T) {
	f := newPrivateProxyFixture(t)
	if _, err := f.s.store.db.Exec(`INSERT INTO users (id,email,password_hash,role) VALUES (2,'member@test.local','hash','user')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role) VALUES ('proj-1', 2, 'owner')`); err != nil {
		t.Fatal(err)
	}
	guard := func(user string, install int64) (bool, int) {
		r := httptest.NewRequest("PUT", fmt.Sprintf("/apps/installs/%d/bindings", install), nil)
		r.Header.Set("X-User-ID", user)
		w := httptest.NewRecorder()
		return f.s.privateInstallAdminOnly(w, r, install), w.Code
	}
	if ok, code := guard("2", f.private); ok || code != http.StatusForbidden {
		t.Fatalf("a project owner reached a private installation's routes: ok=%v code=%d", ok, code)
	}
	if ok, _ := guard("1", f.private); !ok {
		t.Fatal("a platform administrator was refused")
	}
	if ok, _ := guard("2", f.normal); !ok {
		t.Fatal("an ordinary installation's routes changed")
	}
}

// A hosted backend uses shared apps. It may call the ordinary installations
// an administrator lists or binds to it, and nothing else; the call gives
// the target no way back.
func TestPrivateInstallCallsOnlyListedOrdinaryInstalls(t *testing.T) {
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	ensureTestAdmin(t, s)
	seedProject(t, s, "proj-1")
	if _, err := s.store.db.Exec(`INSERT OR IGNORE INTO project_members (project_id, user_id, role) VALUES ('proj-1', 1, 'owner')`); err != nil {
		t.Fatal(err)
	}
	gatewayManifest := dynamicCallerManifest("llm")
	gatewayManifest.Requires.Apps = []sdk.RequiredAppRef{{Name: "storage", Optional: true}}
	gateway := seedRunningInstall(t, s, "llm", "proj-1", gatewayManifest, nil)
	private := addPrivateInstall(t, s, gateway, "proj-1", "private")
	saas := seedRunningInstall(t, s, "saas", "proj-1", sdk.Manifest{Name: "saas"}, nil)
	storage := seedRunningInstall(t, s, "storage", "proj-1", sdk.Manifest{Name: "storage"}, nil)
	credits := seedRunningInstall(t, s, "credits", "proj-1", sdk.Manifest{Name: "credits"}, nil)
	elsewhere := seedRunningInstall(t, s, "domains", "proj-2", sdk.Manifest{Name: "domains"}, nil)
	for id, name := range map[int64]string{saas: "saas", storage: "storage", credits: "credits"} {
		s.installedApps.Add(&InstalledApp{InstallID: id, AppName: name, ProjectID: "proj-1", SidecarURL: "http://127.0.0.1:1"})
	}
	s.installedApps.Add(&InstalledApp{InstallID: private, AppName: "llm", ProjectID: "proj-1", SidecarURL: "http://127.0.0.1:1", Private: true})
	call := func(from int64, app string, selected ...int64) (*appCallTarget, *httptest.ResponseRecorder) {
		t.Helper()
		w := httptest.NewRecorder()
		target, _ := s.authorizeAppCallback(w, from, app, "proj-1", selected...)
		return target, w
	}

	if _, w := call(private, "saas", saas); w.Code != http.StatusForbidden {
		t.Fatalf("an unlisted ordinary installation was reachable: %d %s", w.Code, w.Body.String())
	}
	if _, status, err := s.setPrivateInstallTargets(private, []int64{saas}); err != nil {
		t.Fatal(status, err)
	}
	if target, w := call(private, "saas", saas); target == nil || target.targetInstallID != saas {
		t.Fatalf("a listed target, by id: %d %s", w.Code, w.Body.String())
	}
	if target, w := call(private, "saas"); target == nil || target.targetInstallID != saas {
		t.Fatalf("a listed target, by name: %d %s", w.Code, w.Body.String())
	}
	if _, w := call(private, "credits", credits); w.Code != http.StatusForbidden {
		t.Fatalf("another ordinary installation was reachable: %d", w.Code)
	}
	if err := s.privateAppCallError(private, saas); err != nil {
		t.Fatalf("event history and proxy share this check: %v", err)
	}
	// One way: the target cannot call the private installation.
	if err := s.privateAppCallError(saas, private); err == nil {
		t.Fatal("a listed target can call the private installation back")
	}

	// A binding is consent too, and it ends with the binding.
	if err := s.privateAppCallError(private, storage); err == nil {
		t.Fatal("storage reachable before it is bound")
	}
	setBindings := func(json string) {
		t.Helper()
		if _, err := s.store.db.Exec(`UPDATE app_installs SET integration_bindings=? WHERE id=?`, json, private); err != nil {
			t.Fatal(err)
		}
	}
	setBindings(fmt.Sprintf(`{"storage":%d}`, storage))
	if err := s.privateAppCallError(private, storage); err != nil {
		t.Fatalf("a bound installation: %v", err)
	}
	views, err := s.listPrivateInstalls(private)
	if err != nil || len(views) != 1 || len(views[0].Targets) != 2 {
		t.Fatalf("targets = %+v err=%v", views, err)
	}
	sources := map[int64]string{}
	for _, target := range views[0].Targets {
		sources[target.InstallID] = target.Source
	}
	if sources[saas] != "manual" || sources[storage] != "binding" {
		t.Fatalf("sources = %v", sources)
	}
	setBindings(`{}`)
	if err := s.privateAppCallError(private, storage); err == nil {
		t.Fatal("storage still reachable after it was unbound")
	}
	if err := s.privateAppCallError(private, saas); err != nil {
		t.Fatalf("unbinding removed a target an administrator listed: %v", err)
	}

	// What can be listed: ordinary installations of this project, or global.
	for name, bad := range map[string]int64{"itself": private, "another project": elsewhere, "unknown": 999999} {
		if _, status, err := s.setPrivateInstallTargets(private, []int64{bad}); err == nil || status != http.StatusBadRequest {
			t.Fatalf("%s was accepted as a target (status %d)", name, status)
		}
	}
	otherPrivate := addPrivateInstall(t, s, saas, "proj-1", "private")
	if _, status, err := s.setPrivateInstallTargets(private, []int64{otherPrivate}); err == nil || status != http.StatusBadRequest {
		t.Fatal("a private installation was accepted as a target")
	}
}

func TestPrivateInstallListsOverTheAPI(t *testing.T) {
	f := newPrivateProxyFixture(t)
	_, keyID := f.newKey(t, 1, "operator")
	saas := seedRunningInstall(t, f.s, "saas", "proj-1", sdk.Manifest{Name: "saas"}, nil)
	put := func(what, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PUT", fmt.Sprintf("/apps/private/%d/%s", f.private, what), strings.NewReader(body))
		r.Header.Set("X-User-ID", "1")
		w := httptest.NewRecorder()
		f.s.handlePrivateInstalls(w, r)
		return w
	}
	if w := put("callers", fmt.Sprintf(`{"caller_api_key_ids":[%d]}`, keyID)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"operator"`) || !strings.Contains(w.Body.String(), `"state":"active"`) {
		t.Fatalf("set caller keys: %d %s", w.Code, w.Body.String())
	}
	if w := put("targets", fmt.Sprintf(`{"target_install_ids":[%d]}`, saas)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source":"manual"`) {
		t.Fatalf("set targets: %d %s", w.Code, w.Body.String())
	}
	// A field that is left out keeps its value.
	if w := put("callers", `{"caller_install_ids":[]}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"operator"`) {
		t.Fatalf("setting installs dropped the keys: %d %s", w.Code, w.Body.String())
	}
	if w := put("callers", `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("an empty callers body: %d", w.Code)
	}
	// The key's secret never appears.
	if w := put("callers", fmt.Sprintf(`{"caller_api_key_ids":[%d]}`, keyID)); strings.Contains(w.Body.String(), "sk_operator") {
		t.Fatalf("the listing shows the key: %s", w.Body.String())
	}
}
