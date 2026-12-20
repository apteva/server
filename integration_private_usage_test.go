package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
)

func TestPrivateUsageErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		status int
		err    error
		want   string
	}{
		{401, nil, "auth_failed"}, {403, nil, "auth_failed"},
		{408, nil, "timeout"}, {504, nil, "timeout"}, {429, nil, "rate_limited"},
		{502, nil, "unavailable"}, {503, nil, "unavailable"},
		{422, nil, "invalid_request"}, {500, nil, "provider_error"},
		{200, nil, "unknown"}, {0, errors.New("private 401 timeout"), "unknown"},
		{0, fmt.Errorf("private: %w", context.Canceled), "cancelled"},
		{0, fmt.Errorf("private: %w", context.DeadlineExceeded), "timeout"},
		{0, &net.DNSError{Err: "private", IsTimeout: true}, "timeout"},
		{0, &net.OpError{Op: "private", Err: errors.New("private")}, "unavailable"},
	} {
		if got := usageErrorCode(tc.status, tc.err); got != tc.want {
			t.Errorf("status %d err %v: got %s, want %s", tc.status, tc.err, got, tc.want)
		}
	}
}

func TestPrivateUsageExecutionOptions(t *testing.T) {
	tool := &AppToolDef{TimeoutMS: 1500, MaxTimeoutMS: 2000}
	for _, opts := range []map[string]any{
		{}, {"private_usage": "true"}, {"private_usage": 1}, {"private_usage": nil},
		{"private_usage": true, "unknown": true}, {"private_usage": true, "timeout_ms": 2001},
	} {
		if _, _, _, err := integrationExecutionInput(map[string]any{"_apteva": opts}, tool, time.Second); err == nil {
			t.Errorf("accepted invalid options %v", opts)
		}
	}
	for _, private := range []bool{false, true} {
		input := map[string]any{"_apteva": map[string]any{"private_usage": private}}
		clean, timeout, overridden, err := integrationExecutionInput(input, tool, time.Second)
		if err != nil || overridden || timeout != 1500*time.Millisecond || len(clean) != 0 || input["_apteva"] == nil || isPrivateUsage(integrationUsageContext(t.Context(), input)) != private {
			t.Fatalf("private=%t: input=%v clean=%v timeout=%s overridden=%t err=%v", private, input, clean, timeout, overridden, err)
		}
	}
	schema := integrationMCPInputSchema(tool)["properties"].(map[string]any)["_apteva"].(map[string]any)
	if schema["required"] != nil || schema["properties"].(map[string]any)["private_usage"].(map[string]any)["type"] != "boolean" {
		t.Fatalf("MCP schema: %v", schema)
	}
}

func TestPrivateUsagePreservesMetrics(t *testing.T) {
	ctx := withPrivateUsage(t.Context())
	conn := &Connection{ID: 5, ProjectID: "project", AppSlug: "deepgram"}
	result := &ExecuteResult{Status: 400, Data: map[string]any{"duration": 2.4, "error": "private text"}}
	usage := func() integrationUsageEvent {
		return integrationUsageFromResult(ctx, conn, 7, "caller", "transcribe", nil, result, nil)
	}
	ev := usage()
	if ev.Error != "invalid_request" || ev.Metadata["http_status"] != 400 || ev.Metadata["duration_seconds"] != 3 ||
		ev.Quantity != 3 || ev.Unit != "second" || ev.ConnectionID != 5 || ev.ProjectID != "project" || ev.CallerInstallID != 7 {
		t.Fatalf("failure: %+v", ev)
	}
	result.Status = 200
	result.Success = true
	if ev := usage(); ev.Status != "success" || ev.Error != "" || ev.Metadata["http_status"] != nil || ev.Quantity != 3 {
		t.Fatalf("success: %+v", ev)
	}
	result.Success = false
	result.Data = ""
	if ev := usage(); ev.Error != "unknown" || ev.Metadata["http_status"] != 200 {
		t.Fatalf("empty failure: %+v", ev)
	}
}

func privateUsageFixture(t *testing.T, baseURL string) (*Server, int64, int64) {
	t.Helper()
	s := newTestServer(t)
	s.secret = []byte("0123456789abcdef0123456789abcdef")
	s.catalog = NewAppCatalog()
	s.catalog.Register(&AppTemplate{Slug: "test-private", BaseURL: baseURL,
		Auth:  AppAuthConfig{Types: []string{"none"}},
		Tools: []AppToolDef{{Name: "send", Method: "POST", Path: "/confidential-path"}}})
	manifest := sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "test-caller", Requires: sdk.Requires{Permissions: []sdk.Permission{sdk.PermConnectionsExecute}}}
	id := seedInstallWithBindings(t, s, "test-caller", manifest, map[string]any{})
	enc, err := Encrypt(s.secret, "{}")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.store.CreateConnectionExt(ConnectionInput{UserID: 1, AppSlug: "test-private", AppName: "Test", Name: "Test", ProjectID: "proj-1", CreatedVia: "integration", EncryptedCreds: enc})
	if err != nil {
		t.Fatal(err)
	}
	return s, id, conn.ID
}

func TestPrivateUsageProviderResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["prompt"] != "private text" {
			t.Errorf("upstream payload: %v err=%v", body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":"quoted private text"}`)
	}))
	defer upstream.Close()
	s, id, connID := privateUsageFixture(t, upstream.URL)
	for _, tc := range []struct {
		path, options string
		private       bool
	}{
		{"/apps/callback/integrations/" + itoa(connID) + "/execute", `,"_apteva":{"private_usage":true,"timeout_ms":2000}`, true},
		{"/apps/callback/integrations/public/test-private/execute", `,"_apteva":{"private_usage":true}`, true},
		{"/connections/" + itoa(connID) + "/execute", `,"_apteva":{"private_usage":true}`, true},
		{"/apps/callback/integrations/" + itoa(connID) + "/execute", "", false},
		{"/apps/callback/integrations/public/test-private/execute", `,"_apteva":{"private_usage":false}`, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"tool":"send","input":{"prompt":"private text"`+tc.options+`}}`))
			req.Header.Set("X-User-ID", "1")
			req.Header.Set("X-Apteva-App-Install-ID", itoa(id))
			rec := httptest.NewRecorder()
			if strings.HasPrefix(tc.path, "/connections/") {
				s.handleExecuteTool(rec, req)
			} else {
				s.handleAppCallback(rec, req)
			}
			var result ExecuteResult
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Success || result.Status != 429 || !strings.Contains(rec.Body.String(), "quoted private text") {
				t.Fatalf("caller got %d %s", rec.Code, rec.Body.String())
			}
			var status, detail, meta string
			if err := s.store.dbQueryRow("SELECT status,error,metadata_json FROM integration_usage_events ORDER BY id DESC LIMIT 1").Scan(&status, &detail, &meta); err != nil {
				t.Fatal(err)
			}
			if status != "error" || tc.private && (detail != "rate_limited" || meta != `{"http_status":429}`) || !tc.private && (!strings.Contains(detail, "quoted private text") || meta != "{}") {
				t.Fatalf("stored %s %s %s", status, detail, meta)
			}
		})
	}
}

func TestPrivateUsageMCP(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "provider echoed private text", http.StatusBadRequest)
	}))
	defer upstream.Close()
	s, _, id := privateUsageFixture(t, upstream.URL)
	conn, _, err := s.store.GetConnection(1, id)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send","arguments":{"_apteva":{"private_usage":true}}}}`))
	rec := httptest.NewRecorder()
	s.handleMCPPost(rec, req, s.catalog.Get(conn.AppSlug), conn, nil, 1, nil, "")
	if !strings.Contains(rec.Body.String(), "provider echoed private text") || !strings.Contains(rec.Body.String(), `"isError":true`) {
		t.Fatalf("caller got %s", rec.Body.String())
	}
	var detail, meta string
	if err := s.store.dbQueryRow("SELECT error,metadata_json FROM integration_usage_events WHERE caller_app_name='mcp-http'").Scan(&detail, &meta); err != nil || detail != "invalid_request" || meta != `{"http_status":400}` {
		t.Fatalf("detail=%s metadata=%s err=%v", detail, meta, err)
	}
}

func TestPrivateUsageTransportError(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	s, id, _ := privateUsageFixture(t, closed.URL)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	rec := publicExecuteRequest(t, s, id, "test-private", `{"tool":"send","input":{"_apteva":{"private_usage":true}}}`)
	log.SetOutput(old)
	if !strings.Contains(rec.Body.String(), "confidential-path") || strings.Contains(logs.String(), "confidential-path") || !strings.Contains(logs.String(), "error=unavailable") {
		t.Fatalf("response=%s log=%s", rec.Body.String(), logs.String())
	}
	var detail, meta string
	if err := s.store.dbQueryRow("SELECT error,metadata_json FROM integration_usage_events").Scan(&detail, &meta); err != nil || detail != "unavailable" || meta != "{}" {
		t.Fatalf("detail=%s metadata=%s err=%v", detail, meta, err)
	}
}

func TestPrivateUsageDelegated(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private text", http.StatusForbidden)
	}))
	defer upstream.Close()
	s, id, parent := privateUsageFixture(t, upstream.URL)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-User-ID", "1")
		s.handleAppCallback(w, r)
	}))
	defer controller.Close()
	grant := &delegatedProviderCredentials{GrantID: "grant", ParentConnectionID: parent, ControllerInstallID: itoa(id), ControllerExecuteURL: controller.URL + "/apps/callback/integrations/" + itoa(parent) + "/execute"}
	conn := &Connection{ID: 99, ProjectID: "child", AppSlug: "test-private"}
	options := map[string]any{"private_usage": false, "timeout_ms": 2000}
	result, err := s.executeDelegatedProviderToolContext(withPrivateUsage(t.Context()), id, conn.ID, conn, grant, "send", map[string]any{"_apteva": options})
	if options["private_usage"] != false {
		t.Fatal("mutated caller options")
	}
	if err != nil || result == nil || result.Status != 403 || !strings.Contains(string(result.Data.(json.RawMessage)), "private text") {
		t.Fatalf("caller got %+v err=%v", result, err)
	}
	for _, table := range []string{"integration_usage_events", "delegated_provider_usage"} {
		for _, direction := range []string{"child", "controller"} {
			var detail, status string
			if err := s.store.dbQueryRow("SELECT error,status FROM "+table+" WHERE direction=?", direction).Scan(&detail, &status); err != nil || detail != "auth_failed" || status != "error" {
				t.Fatalf("%s %s: detail=%q status=%s err=%v", table, direction, detail, status, err)
			}
		}
	}
	var count int
	if err := s.store.dbQueryRow(`SELECT COUNT(*) FROM integration_usage_events WHERE metadata_json='{"http_status":403}' AND child_connection_id=99 AND parent_connection_id=?`, parent).Scan(&count); err != nil || count != 2 {
		t.Fatalf("missing delegated attribution or status: count=%d err=%v", count, err)
	}
}

func TestPrivateUsageBackgroundAndManagedFailures(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	s, id, connID := privateUsageFixture(t, closed.URL)
	input := map[string]any{"_apteva": map[string]any{"private_usage": true}}
	checkStored := func(t *testing.T, caller string) {
		t.Helper()
		var detail string
		if err := s.store.dbQueryRow("SELECT error FROM integration_usage_events WHERE caller_app_name=?", caller).Scan(&detail); err != nil || detail != "unavailable" {
			t.Fatalf("caller=%s detail=%q err=%v", caller, detail, err)
		}
	}
	t.Run("imports", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/", nil)
		req.Header.Set("X-User-ID", "1")
		_, err := s.executeImportIntegrationTool(req, connID, "send", input)
		if err == nil || !strings.Contains(err.Error(), "confidential-path") {
			t.Fatalf("expected full error for caller, got %v", err)
		}
		checkStored(t, "imports")
	})
	t.Run("polling", func(t *testing.T) {
		config, err := json.Marshal(storedWebhookPollConfig{Tool: "send", Input: input})
		if err != nil {
			t.Fatal(err)
		}
		sub, err := s.store.CreatePollSubscriptionWithOptions(1, 1, connID, "test", "test-private", "", "", "proj-1", nil, string(config), time.Now(), false, subscriptionDeliveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		err = NewPollingSubscriptionDispatcher(s).run(sub)
		if err == nil || err.Error() != "execute send: unavailable" {
			t.Fatalf("polling diagnostic: %v", err)
		}
		stored, err := s.store.GetSubscription(1, sub.ID)
		if err != nil || stored.LastError != "execute send: unavailable" {
			t.Fatalf("stored poll failure=%+v err=%v", stored, err)
		}
		checkStored(t, "subscription-poller")
	})
	t.Run("managed grant", func(t *testing.T) {
		if _, err := s.store.db.Exec("UPDATE connections SET credential_management='app',credential_export_policy='never' WHERE id=?", connID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.db.Exec("INSERT INTO managed_tenants (tenant_id, owner_app_install_id) VALUES ('tenant',?)", id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.db.Exec(`INSERT INTO managed_connection_grants
			(grant_id,tenant_id,owner_app_install_id,connection_id,app_slug,token_hash,token_encrypted,allowed_tools_json)
			VALUES ('test','tenant',?,?,'test-private',?,'unused','["send"]')`, id, connID, managedTokenHash("test-token")); err != nil {
			t.Fatal(err)
		}
		rec := managedPublicRequest(t, s, http.MethodPost, "grants/test/execute", "test-token", map[string]any{"tool": "send", "input": input})
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "confidential-path") {
			t.Fatalf("caller got %d %s", rec.Code, rec.Body.String())
		}
		var detail string
		if err := s.store.dbQueryRow("SELECT detail FROM managed_tenant_audit WHERE action='grant.execute'").Scan(&detail); err != nil || detail != "unavailable" {
			t.Fatalf("audit detail=%q err=%v", detail, err)
		}
		checkStored(t, "managed-tenant")
	})
}
