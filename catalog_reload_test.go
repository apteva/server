package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func callCatalogAPI(s *Server, handler http.HandlerFunc, path, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	s.authMiddleware(handler)(rec, req)
	return rec
}

// A server that booted from the built-in catalog has no catalog directory.
// Reload used to read "*.json" from the working directory and leave the
// server with no integrations.
func TestCatalogReloadWithoutDirectoryKeepsTheBuiltInCatalog(t *testing.T) {
	s := newTestServer(t)
	adminKey := testPrivateAPIKey(t, s)
	s.catalog = NewAppCatalog()
	if _, err := s.catalog.LoadFromFS(integrationsCatalogEmbeddedFS); err != nil {
		t.Fatal(err)
	}
	before := s.catalog.Count()
	if before == 0 {
		t.Skip("this build embeds no catalog")
	}
	s.appsDir = ""
	t.Chdir(t.TempDir()) // a working directory with no JSON in it

	rec := callCatalogAPI(s, s.handleCatalogReload, "/integrations/catalog/reload", adminKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := s.catalog.Count(); got != before {
		t.Fatalf("catalog has %d integrations after reload, want %d", got, before)
	}
}

// A reload that finds nothing leaves the running catalog alone.
func TestCatalogReloadNeverEmptiesTheCatalog(t *testing.T) {
	c := NewAppCatalog()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one.json"), []byte(`{"slug":"one","name":"One"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if source, err := loadCatalog(c, dir); err != nil || source != dir || c.Count() != 1 {
		t.Fatalf("source=%q count=%d err=%v", source, c.Count(), err)
	}
	// An empty directory falls back to the built-in copy instead of nothing.
	empty := NewAppCatalog()
	source, err := loadCatalog(empty, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	embedded := NewAppCatalog()
	n, _ := embedded.LoadFromFS(integrationsCatalogEmbeddedFS)
	if empty.Count() != n || (n > 0 && source == "") {
		t.Fatalf("empty directory loaded %d from %q, want the %d built-in entries", empty.Count(), source, n)
	}
}

// The stdio helper processes get APPS_DIR= (empty) from a server that runs
// on the built-in catalog. They must load that same catalog.
func TestSubprocessCatalogFallsBackToTheBuiltInCopy(t *testing.T) {
	embedded := NewAppCatalog()
	n, _ := embedded.LoadFromFS(integrationsCatalogEmbeddedFS)
	if n == 0 {
		t.Skip("this build embeds no catalog")
	}
	t.Setenv("APPS_DIR", "")
	t.Setenv("DATA_DIR", filepath.Join(t.TempDir(), "data"))
	t.Chdir(t.TempDir())
	if got := loadCatalogForSubprocess().Count(); got != n {
		t.Fatalf("helper process loaded %d integrations, want the %d built-in ones", got, n)
	}
}

func TestCatalogReloadAndDownloadRequirePlatformAdmin(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	userID := mkUser(t, s, "catalog-user@test.local")
	userKey := "sk_non_admin_catalog"
	if _, err := s.store.CreateAPIKey(userID, "test", HashAPIKey(userKey), "sk_non_adm"); err != nil {
		t.Fatal(err)
	}
	s.catalog = NewAppCatalog()
	s.catalog.Register(&AppTemplate{Slug: "kept", Name: "Kept"})

	for path, handler := range map[string]http.HandlerFunc{
		"/integrations/catalog/reload":   s.handleCatalogReload,
		"/integrations/catalog/download": s.handleCatalogDownload,
	} {
		rec := callCatalogAPI(s, handler, path, userKey)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s as a non-admin: status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	if s.catalog.Get("kept") == nil {
		t.Fatal("a refused request changed the catalog")
	}
}

// An OAuth state is good for one callback.
func TestOAuthStateIsConsumedOnce(t *testing.T) {
	store := newTestStore(t)
	state, err := store.mintOAuthState(1, 0, "github", "", 10*time.Minute, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if row, err := store.consumeOAuthState(state); err != nil || row == nil || row.AppSlug != "github" {
		t.Fatalf("first use: row=%+v err=%v", row, err)
	}
	if row, err := store.consumeOAuthState(state); err == nil {
		t.Fatalf("second use succeeded: %+v", row)
	}
}

// A refresh answer without an access token can still hold other tokens. The
// error is logged, so it names the fields and nothing else.
func TestRefreshErrorDoesNotRepeatTheTokenResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"refresh_token":"rt-secret-value","id_token":"id-secret-value"}`))
	}))
	defer upstream.Close()
	app := &AppTemplate{Slug: "leaky"}
	app.Auth.OAuth2 = &OAuthConfig{TokenURL: upstream.URL}
	creds := map[string]string{"refresh_token": "old", "client_id": "id", "client_secret": "secret"}
	err := refreshOAuthAccessToken(app, creds)
	if err == nil {
		t.Fatal("want an error for a response without access_token")
	}
	if strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("the error repeats token values: %v", err)
	}
	if !strings.Contains(err.Error(), "refresh_token") {
		t.Fatalf("the error should name the fields it got: %v", err)
	}
}
