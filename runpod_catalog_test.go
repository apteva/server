package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

func TestRunPodDirectCatalogValidatesEndpoint(t *testing.T) {
	raw, err := integrationsCatalogFS.ReadFile("integrations-catalog/runpod.json")
	if err != nil {
		t.Fatal(err)
	}
	var app AppTemplate
	if err := json.Unmarshal(raw, &app); err != nil {
		t.Fatal(err)
	}
	var tool *AppToolDef
	for i := range app.Tools {
		if app.Tools[i].Name == runPodChatOperation {
			tool = &app.Tools[i]
			break
		}
	}
	if tool == nil {
		t.Fatal("embedded RunPod catalog is missing chat_completion")
	}
	if tool.Method != http.MethodPost || tool.BaseURL != runPodChatOriginTemplate || tool.Path != "/v1/chat/completions" || tool.TimeoutMS != 450000 {
		t.Fatalf("unexpected direct RunPod route: %+v", tool)
	}
	for _, endpoint := range []any{nil, "two labels", "a.b"} {
		_, err := executeIntegrationTool(&app, tool, nil, map[string]any{"endpointId": endpoint}, "")
		if err == nil || !strings.Contains(err.Error(), "DNS label") {
			t.Fatalf("expected endpoint validation for %v, got %v", endpoint, err)
		}
	}
	_, err = executeIntegrationTool(&app, tool, nil, map[string]any{"endpointId": "test-endpoint", "stream": true}, "")
	if err == nil || !strings.Contains(err.Error(), "non-streaming") {
		t.Fatalf("expected streaming to be refused, got %v", err)
	}

	s := newRuntimeAPITestServer(t)
	s.catalog = NewAppCatalog()
	s.catalog.Register(&app)
	install := seedRuntimeAPIInstall(t, s, "compute", sdk.PermRuntimeCatalogRead)
	rec := runtimeAPIRequest(t, s, install, http.MethodGet, "/apps/callback/runtimes/catalog/integrations/runpod/tools", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	var tools []sdk.RuntimeCatalogIntegrationTool
	if err := json.Unmarshal(rec.Body.Bytes(), &tools); err != nil {
		t.Fatal(err)
	}
	for _, entry := range tools {
		if entry.Name == runPodChatOperation {
			if entry.InputSchema["x-apteva-runpod-direct"] != true {
				t.Fatal("the runtime did not advertise support for direct chat")
			}
			return
		}
	}
	t.Fatal("the runtime did not expose the RunPod chat operation")
}
