package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestIntegrationRepairPreservesSelectionAcrossRestarts(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "bunny-monika"
		if legacy {
			name = "bunny-stream"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "restart.db")
			secret := bytes.Repeat([]byte{0x51}, 32)
			for boot := 0; boot < 3; boot++ {
				store, err := NewStore(path)
				if err != nil {
					t.Fatal(err)
				}
				if boot == 0 {
					seedMCPRouteTestData(t, store, secret)
					if _, err := store.db.Exec("UPDATE connections SET auto_mcp=0 WHERE id=71"); err != nil {
						t.Fatal(err)
					}
					if _, err := store.db.Exec(`UPDATE mcp_servers SET name=?,allowed_tools='["bunny-monika_list_videos"]' WHERE id=71`, name); err != nil {
						t.Fatal(err)
					}
				}
				s := &Server{store: store, secret: secret, catalog: routeTestCatalog()}
				s.BackfillMissingMCPServers()
				rec, err := store.GetMCPServerByIDUnscoped(71)
				if err != nil || rec == nil || rec.Name != name || rec.Description != "Bunny Stream Monika" || !slices.Equal(rec.AllowedTools, []string{"list_videos"}) {
					t.Fatalf("boot %d: unexpected route %+v (%v)", boot, rec, err)
				}
				if m, err := store.FindCanonicalMCPServerByConnection(71); err != nil || m != nil {
					t.Fatalf("boot %d: disabled exposure was restored", boot)
				}
				if tools := toolNamesFromMCPResponse(t, callMCPToolsList(t, s, "/mcp/71")); !slices.Equal(tools, rec.AllowedTools) {
					t.Fatalf("boot %d: discovery: %v", boot, tools)
				}
				// A caller can skip discovery. It must still be unable to execute a hidden tool.
				for _, tool := range []string{"create_video", "bunny-stream_create_video"} {
					req := httptest.NewRequest(http.MethodPost, "/mcp/71", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{}}}`))
					w := httptest.NewRecorder()
					s.handleMCPPost(w, req, s.catalog.Get("bunny-stream"), &Connection{ID: 42}, nil, 1, rec.AllowedTools, rec.Name)
					if !strings.Contains(w.Body.String(), "filtered by allowed_tools") {
						t.Fatalf("boot %d: %s", boot, w.Body.String())
					}
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestIntegrationToolNamesOnlyMatchCatalogAndKnownPrefixes(t *testing.T) {
	app := &AppTemplate{Slug: "service", Tools: []AppToolDef{{Name: "list"}, {Name: "service_list"}, {Name: "edit"}}}
	names := toolNamesForIntegration(app, "personal", "scoped")
	got, err := names.selection([]string{"service_list", "scoped_edit", "personal_edit", "service_edit"})
	if err != nil || !slices.Equal(got, []string{"service_list", "edit"}) {
		t.Fatalf("got %v: %v", got, err)
	}
	for _, name := range []string{"other_edit", "scoped_personal_edit", "*", ""} {
		if _, err := names.selection([]string{name}); err == nil {
			t.Errorf("accepted unknown tool %q", name)
		}
	}
}

func TestIntegrationToolFilterUnresolvedSelectionsStayRestricted(t *testing.T) {
	store := newTestStore(t)
	secret := bytes.Repeat([]byte{0x53}, 32)
	seedMCPRouteTestData(t, store, secret)
	s := &Server{store: store, secret: secret, catalog: routeTestCatalog()}
	if err := store.UpdateMCPServerAllowedTools(1, 71, []string{"unrelated_list_videos"}); err != nil {
		t.Fatal(err)
	}
	s.repairIntegrationToolSelections()
	if tools := toolNamesFromMCPResponse(t, callMCPToolsList(t, s, "/mcp/71")); len(tools) != 0 {
		t.Fatalf("unexpected tools: %v", tools)
	}
	row, err := store.GetMCPServerByIDUnscoped(71)
	if err != nil {
		t.Fatal(err)
	}
	if defs, err := s.connectionToolDefinitions(1, row); err != nil || len(defs) != 0 {
		t.Fatalf("simulation: %v %v", defs, err)
	}
	if _, err := store.db.Exec(`UPDATE mcp_servers SET allowed_tools='broken' WHERE id=71`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMCPServerByIDUnscoped(71); err == nil {
		t.Fatal("unreadable selection became an unrestricted route")
	}
}

func TestIntegrationToolPickerRoundTrip(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	s.catalog = routeTestCatalog()
	encrypted, err := Encrypt(s.secret, "{}")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.store.CreateConnection(1, "bunny-stream", "Bunny Stream", "My Media", "api_key", encrypted, "")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.store.CreateMCPServerFromConnection(1, conn, 2)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "/mcp-servers/" + itoa64(id) + "/tools"
	update := func(body string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, endpoint, strings.NewReader(body))
		req.Header.Set("X-User-ID", "1")
		rec := httptest.NewRecorder()
		s.handleUpdateMCPServerAllowedTools(rec, req)
		if rec.Code != status {
			t.Fatalf("update %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	update(`{"allowed_tools":["my-media_list_videos","list_videos"]}`, http.StatusOK)
	for _, invalid := range []string{`{}`, `{"allowed_tools":null}`, `{"allowed_tools":[" "]}`, `{"allowed_tools":["unknown_list_videos"]}`} {
		update(invalid, http.StatusBadRequest)
	}
	row, err := s.store.GetMCPServerByIDUnscoped(id)
	if err != nil || row == nil || !slices.Equal(row.AllowedTools, []string{"list_videos"}) {
		t.Fatalf("invalid update changed the selection: %+v %v", row, err)
	}
	req := httptest.NewRequest(http.MethodGet, endpoint, nil)
	req.Header.Set("X-User-ID", "1")
	rec := httptest.NewRecorder()
	s.handleMCPServerTools(rec, req)
	var response struct {
		Tools   []mcpToolDef `json:"tools"`
		Allowed []string     `json:"allowed_tools"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || len(response.Tools) != 2 || response.Tools[0].Name != "list_videos" || !slices.Equal(response.Allowed, row.AllowedTools) {
		t.Fatalf("picker disagrees with stored selection: %s", rec.Body.String())
	}
	update(`{"allowed_tools":[]}`, http.StatusOK)
	if got := toolNamesFromMCPResponse(t, callMCPToolsList(t, s, "/mcp/"+itoa64(id))); len(got) != 2 {
		t.Fatalf("expected unrestricted tools after explicit reset: %v", got)
	}
}

func TestIntegrationToolGatewayRequiresExplicitReset(t *testing.T) {
	for _, raw := range []any{nil, []any{" "}, []any{123}, ""} {
		if _, err := gatewayToolSelection(map[string]any{"allowed_tools": raw}, false); err == nil {
			t.Errorf("%v cleared tools", raw)
		}
	}
	if _, err := gatewayToolSelection(nil, false); err == nil {
		t.Error("missing update cleared tools")
	}
	if _, err := gatewayToolSelection(map[string]any{"allowed_tools": []any{}}, false); err != nil {
		t.Error(err)
	}
}
