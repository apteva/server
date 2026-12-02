package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

func importingManifest(name, display string) sdk.Manifest {
	return sdk.Manifest{
		Name: name, DisplayName: display, Version: "1.0.0",
		Requires: sdk.Requires{
			Permissions:  []sdk.Permission{sdk.PermConnectionsExecute},
			Integrations: []sdk.IntegrationDep{{Role: "notion_source", CompatibleSlugs: []string{"notion"}}},
		},
		Provides: sdk.Provides{Imports: []sdk.ImportDecl{{Source: "notion", Role: "notion_source", Label: "Import pages from Notion", Description: "Pages become notes."}}},
	}
}

func getImportSources(t *testing.T, s *Server, key, query string) (int, []importSourceEntry) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/imports/sources?"+query, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	s.authMiddleware(s.handleImportSources)(rec, req)
	var body struct {
		Sources []importSourceEntry `json:"sources"`
	}
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v: %s", err, rec.Body.String())
		}
	}
	return rec.Code, body.Sources
}

func TestImportSourcesJoinDeclarationsWithConnections(t *testing.T) {
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	ownerID := mkUser(t, s, "imports-owner@test.local")
	key := "sk_imports_owner"
	if _, err := s.store.CreateAPIKey(ownerID, "test", HashAPIKey(key), "sk_imports"); err != nil {
		t.Fatal(err)
	}
	project, err := s.store.CreateProject(ownerID, "Studio", "", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.store.CreateProject(ownerID, "Other", "", "")
	if err != nil {
		t.Fatal(err)
	}

	notes := seedRunningInstall(t, s, "notes", project.ID, importingManifest("notes", "Notes"), nil)
	// An app with nothing to import, and an importing app in another project.
	seedRunningInstall(t, s, "plain", project.ID, sdk.Manifest{Name: "plain", Version: "1"}, nil)
	seedRunningInstall(t, s, "wiki", other.ID, importingManifest("wiki", "Wiki"), nil)
	s.LoadInstalledApps()

	// No connection yet: the source is listed, with nothing to import from.
	code, sources := getImportSources(t, s, key, "project_id="+project.ID)
	if code != http.StatusOK || len(sources) != 1 {
		t.Fatalf("status=%d sources=%+v", code, sources)
	}
	got := sources[0]
	if got.InstallID != notes || got.App != "notes" || got.AppDisplayName != "Notes" || got.Source != "notion" ||
		got.Role != "notion_source" || got.Label != "Import pages from Notion" || got.BoundConnectionID != 0 || len(got.Connections) != 0 {
		t.Fatalf("entry: %+v", got)
	}

	encrypted, _ := Encrypt(s.secret, `{"token":"x"}`)
	notion, err := s.store.CreateConnection(ownerID, "notion", "Notion", "Team Notion", "bearer", encrypted, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.CreateConnection(ownerID, "mailchimp", "Mailchimp", "Lists", "basic", encrypted, project.ID); err != nil {
		t.Fatal(err)
	}
	elsewhere, err := s.store.CreateConnection(ownerID, "notion", "Notion", "Other Notion", "bearer", encrypted, other.ID)
	if err != nil {
		t.Fatal(err)
	}

	_, sources = getImportSources(t, s, key, "project_id="+project.ID)
	if len(sources) != 1 || len(sources[0].Connections) != 1 || sources[0].Connections[0].ID != notion.ID || sources[0].Connections[0].Name != "Team Notion" {
		t.Fatalf("with a connection: %+v", sources)
	}
	// A connection of another project is not offered here.
	for _, c := range sources[0].Connections {
		if c.ID == elsewhere.ID {
			t.Fatal("another project's connection was offered")
		}
	}

	// Filters: the connection that was just made, and one install.
	if _, byConn := getImportSources(t, s, key, "project_id="+project.ID+"&connection_id="+strconv.FormatInt(notion.ID, 10)); len(byConn) != 1 {
		t.Fatalf("by connection: %+v", byConn)
	}
	if _, none := getImportSources(t, s, key, "project_id="+project.ID+"&connection_id=999999"); len(none) != 0 {
		t.Fatalf("an unrelated connection listed sources: %+v", none)
	}
	if _, byInstall := getImportSources(t, s, key, "project_id="+project.ID+"&install_id="+strconv.FormatInt(notes, 10)); len(byInstall) != 1 {
		t.Fatalf("by install: %+v", byInstall)
	}

	// Once bound, the entry says which connection the import reads.
	if _, err := s.store.db.Exec(`UPDATE app_installs SET integration_bindings=? WHERE id=?`, `{"notion_source":`+strconv.FormatInt(notion.ID, 10)+`}`, notes); err != nil {
		t.Fatal(err)
	}
	s.LoadInstalledApps()
	if _, bound := getImportSources(t, s, key, "project_id="+project.ID); len(bound) != 1 || bound[0].BoundConnectionID != notion.ID {
		t.Fatalf("bound: %+v", bound)
	}
}

func TestImportSourcesNeedProjectAccess(t *testing.T) {
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	ensureTestAdmin(t, s)
	ownerID := mkUser(t, s, "imports-owner2@test.local")
	project, err := s.store.CreateProject(ownerID, "Private", "", "")
	if err != nil {
		t.Fatal(err)
	}
	strangerID := mkUser(t, s, "imports-stranger@test.local")
	key := "sk_imports_stranger"
	if _, err := s.store.CreateAPIKey(strangerID, "test", HashAPIKey(key), "sk_imports"); err != nil {
		t.Fatal(err)
	}
	if code, _ := getImportSources(t, s, key, "project_id="+project.ID); code != http.StatusForbidden {
		t.Fatalf("a non-member got status %d", code)
	}
	if code, _ := getImportSources(t, s, key, ""); code != http.StatusBadRequest {
		t.Fatalf("no project: status %d", code)
	}
}
