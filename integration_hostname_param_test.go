package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
)

func TestApplyIntegrationHostnameParam(t *testing.T) {
	input := map[string]any{"endpointId": "chat-test", "messages": []any{"hi"}}
	got, rest, err := applyIntegrationHostnameParam("https://{endpointId}.api.runpod.ai", "endpointId", input)
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://chat-test.api.runpod.ai" {
		t.Fatalf("base = %q", got)
	}
	if _, sent := rest["endpointId"]; sent || rest["messages"] == nil {
		t.Fatalf("rest = %v, want messages without endpointId", rest)
	}
	if input["endpointId"] != "chat-test" {
		t.Fatal("the caller's input was changed; a retry would lose the host")
	}

	for _, bad := range []any{nil, "", "two.labels", "a b", "-lead", "trail-", "x:443", "user@host", strings.Repeat("a", 64), 42} {
		if _, _, err := applyIntegrationHostnameParam("https://{endpointId}.api.runpod.ai", "endpointId", map[string]any{"endpointId": bad}); err == nil || !strings.Contains(err.Error(), "DNS label") {
			t.Fatalf("endpointId %#v: err = %v, want a DNS label refusal", bad, err)
		}
	}

	for _, tmpl := range []string{
		"http://{id}.example.com",             // not https
		"https://api.example.com/{id}",        // in the path, not the host
		"https://{id}.example.com/{id}",       // also in the path
		"https://{id}.{id}.example.com",       // twice in the host
		"https://{{region}}.{id}.example.com", // host also from credentials
		"https://user@{id}.example.com",       // userinfo
		"https://example.com",                 // not named at all
	} {
		if _, _, err := applyIntegrationHostnameParam(tmpl, "id", map[string]any{"id": "ok"}); err == nil || !strings.Contains(err.Error(), "integration catalog") {
			t.Fatalf("%s: err = %v, want a catalog refusal", tmpl, err)
		}
	}
	if got, _, err := applyIntegrationHostnameParam("https://{id}.example.com:8443/v1", "id", map[string]any{"id": "ok"}); err != nil || got != "https://ok.example.com:8443/v1" {
		t.Fatalf("fixed port in the catalog: got %q, %v", got, err)
	}
}

// The substituted host is the one dialed, and it goes through the private
// address guard like any other user-chosen host.
func TestHostnameParamToolDialsTheGuardedHost(t *testing.T) {
	t.Setenv(allowPrivateIntegrationHostsEnv, "")
	var mu sync.Mutex
	var looked []string
	prev := integrationHostLookup
	integrationHostLookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		mu.Lock()
		looked = append(looked, host)
		mu.Unlock()
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	t.Cleanup(func() { integrationHostLookup = prev })

	tool := AppToolDef{Name: "chat", Method: "POST", BaseURL: "https://{endpointId}.hostparam.example.test", Path: "/v1/chat/completions", HostnameParam: "endpointId"}
	app := &AppTemplate{Slug: "hostname-param-test", Name: "Hostname param", Tools: []AppToolDef{tool}}
	_, err := executeIntegrationTool(app, &app.Tools[0], nil, map[string]any{"endpointId": "chat-test", "messages": []any{}}, "")
	if !errors.Is(err, errNonPublicIntegrationHost) {
		t.Fatalf("err = %v, want the dial guard to refuse a host that resolves to loopback", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(looked) == 0 || looked[0] != "chat-test.hostparam.example.test" {
		t.Fatalf("looked up %v, want chat-test.hostparam.example.test", looked)
	}

	looked = nil
	if _, err := executeIntegrationTool(app, &app.Tools[0], nil, map[string]any{"endpointId": "evil.example.com"}, ""); err == nil || !strings.Contains(err.Error(), "DNS label") {
		t.Fatalf("err = %v, want a DNS label refusal", err)
	}
	if len(looked) != 0 {
		t.Fatalf("a refused label was still looked up: %v", looked)
	}
}

// The shipped RunPod catalog declares hostname_param, so its direct chat
// reaches <endpointId>.api.runpod.ai and nothing else.
func TestEmbeddedRunPodChatUsesHostnameParam(t *testing.T) {
	t.Setenv(allowPrivateIntegrationHostsEnv, "")
	app, tool := embeddedIntegrationTool(t, "runpod", "chat_completion")
	if tool.HostnameParam != "endpointId" {
		t.Fatalf("hostname_param = %q, want endpointId", tool.HostnameParam)
	}
	var host string
	prev := integrationHostLookup
	integrationHostLookup = func(ctx context.Context, h string) ([]net.IPAddr, error) {
		host = h
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
	}
	t.Cleanup(func() { integrationHostLookup = prev })
	creds := map[string]string{"api_key": "fixture"}
	if _, err := executeIntegrationTool(app, tool, creds, map[string]any{"endpointId": "abc123", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}, ""); !errors.Is(err, errNonPublicIntegrationHost) {
		t.Fatalf("err = %v, want the guarded dial", err)
	}
	if host != "abc123.api.runpod.ai" {
		t.Fatalf("dialed %q, want abc123.api.runpod.ai", host)
	}
	if _, err := executeIntegrationTool(app, tool, creds, map[string]any{"endpointId": "abc.evil.com"}, ""); err == nil || !strings.Contains(err.Error(), "DNS label") {
		t.Fatalf("err = %v, want a DNS label refusal", err)
	}
}

func embeddedIntegrationTool(t *testing.T, slug, name string) (*AppTemplate, *AppToolDef) {
	t.Helper()
	raw, err := integrationsCatalogFS.ReadFile("integrations-catalog/" + slug + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var app AppTemplate
	if err := json.Unmarshal(raw, &app); err != nil {
		t.Fatal(err)
	}
	for i := range app.Tools {
		if app.Tools[i].Name == name {
			return &app, &app.Tools[i]
		}
	}
	t.Fatalf("embedded %s catalog has no %s tool", slug, name)
	return nil, nil
}
