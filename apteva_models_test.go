package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
)

func registerAptevaModels(s *Server) {
	registerRuntimeApp(s, "apteva-models", aptevaModelsProviderKey, map[string]string{
		aptevaModelsKeyEnv:     "{{credentials.api_key}}",
		aptevaModelsBaseURLEnv: "{{credentials.base_url}}",
	})
}

// The address can be changed for one connection or for the whole install.
func TestAptevaModelsBaseURLPrecedence(t *testing.T) {
	t.Setenv(aptevaModelsBaseURLEnv, "")
	src := func(config, credential string) runtimeTemplateSources {
		return runtimeTemplateSources{config: map[string]any{"base_url": config}, credentials: map[string]any{"base_url": credential}}
	}
	if got := aptevaModelsBaseURL(runtimeTemplateSources{}); got != aptevaModelsDefaultBaseURL {
		t.Fatalf("nothing set: %q", got)
	}
	t.Setenv(aptevaModelsBaseURLEnv, "https://install.example.test/v1/")
	if got := aptevaModelsBaseURL(runtimeTemplateSources{}); got != "https://install.example.test/v1" {
		t.Fatalf("install-wide address: %q", got)
	}
	if got := aptevaModelsBaseURL(src("", "https://connection.example.test/v1/")); got != "https://connection.example.test/v1" {
		t.Fatalf("the connection's field should win over the install: %q", got)
	}
	if got := aptevaModelsBaseURL(src("https://config.example.test/v1", "https://connection.example.test/v1")); got != "https://config.example.test/v1" {
		t.Fatalf("runtime config should win over the field: %q", got)
	}
}

// Connecting Apteva Models with a key makes it a provider like any other,
// next to the ones already connected.
func TestAptevaModelsIsAnOrdinaryProviderWithAPersonsOwnKey(t *testing.T) {
	t.Setenv(aptevaModelsBaseURLEnv, "")
	s := runtimeTestServer(t)
	registerAptevaModels(s)
	registerRuntimeApp(s, "anthropic-api", "anthropic", map[string]string{"ANTHROPIC_API_KEY": "{{credentials.api_key}}"})
	addConnection(t, s, "apteva-models", "Apteva Models", "", map[string]string{"api_key": "apm_my_key"})
	addConnection(t, s, "anthropic-api", "Anthropic", "", map[string]string{"api_key": "sk-ant-1"})

	env, err := s.runtimeEnvFromConnections(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if env[aptevaModelsKeyEnv] != "apm_my_key" || env["ANTHROPIC_API_KEY"] != "sk-ant-1" {
		t.Fatalf("env = %v", env)
	}
	// With no address on the connection the agent is told the hosted one.
	if env[aptevaModelsBaseURLEnv] != aptevaModelsDefaultBaseURL {
		t.Fatalf("%s = %q", aptevaModelsBaseURLEnv, env[aptevaModelsBaseURLEnv])
	}
	pool, _, claimed, _ := s.runtimePoolFromConnections(1, nil)
	if !claimed[aptevaModelsProviderKey] || !claimed["anthropic"] || len(pool) != 2 {
		t.Fatalf("pool=%v claimed=%v", pool, claimed)
	}
}

func TestAptevaModelsAddressReachesTheAgent(t *testing.T) {
	s := runtimeTestServer(t)
	registerAptevaModels(s)
	conn := addConnection(t, s, "apteva-models", "Apteva Models", "", map[string]string{"api_key": "apm_my_key", "base_url": "https://staging.example.test/models/v1/"})

	env, _ := s.runtimeEnvFromConnections(1, nil)
	if env[aptevaModelsBaseURLEnv] != "https://staging.example.test/models/v1" {
		t.Fatalf("the connection's address did not reach the agent: %q", env[aptevaModelsBaseURLEnv])
	}

	// An install-wide address moves connections that name none of their own.
	if _, err := s.store.db.Exec(`DELETE FROM connections WHERE id = ?`, conn.ID); err != nil {
		t.Fatal(err)
	}
	addConnection(t, s, "apteva-models", "No address", "", map[string]string{"api_key": "apm_my_key"})
	t.Setenv(aptevaModelsBaseURLEnv, "https://install.example.test/v1")
	env, _ = s.runtimeEnvFromConnections(1, nil)
	if env[aptevaModelsBaseURLEnv] != "https://install.example.test/v1" {
		t.Fatalf("the install-wide address did not reach the agent: %q", env[aptevaModelsBaseURLEnv])
	}
}

// The platform's own Apteva Models key (Apteva Go) uses the same catalog
// entry and must not become an agent's provider.
func TestProtectedAptevaModelsKeyStaysInTheServer(t *testing.T) {
	s := runtimeTestServer(t)
	registerAptevaModels(s)
	conn := addConnection(t, s, "apteva-models", "Workspace key", "", map[string]string{"api_key": "apm_platform_secret"})
	protectConnection(t, s, conn.ID, "platform", "never")

	env, _ := s.runtimeEnvFromConnections(1, nil)
	if len(env) != 0 {
		t.Fatalf("the platform's key reached the agent environment: %v", env)
	}
	if pool, _, claimed, _ := s.runtimePoolFromConnections(1, nil); len(pool) != 0 || claimed[aptevaModelsProviderKey] {
		t.Fatalf("the platform's connection became a provider: %v", pool)
	}
}

func TestAptevaModelsListIsReadFromTheConnectionsAddress(t *testing.T) {
	var auth string
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/v1/models" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "apteva-fast", "context_window": 200000},
			{"id": "apteva-smart", "name": "Apteva Smart"},
		}})
	}))
	defer service.Close()

	models, err := FetchModelsAt(aptevaModelsProviderKey, "apm_list_key", service.URL+"/models/v1", true)
	if err != nil || len(models) != 2 {
		t.Fatalf("models=%v err=%v", models, err)
	}
	if auth != "Bearer apm_list_key" {
		t.Fatalf("authorization = %q", auth)
	}
	if models[0].ID != "apteva-fast" || models[0].ContextSize != 200000 || models[1].Name != "Apteva Smart" {
		t.Fatalf("models = %+v", models)
	}

	// Another address with the same key is its own list, and an address
	// that cannot be read offers the default model.
	other, err := FetchModelsAt(aptevaModelsProviderKey, "apm_list_key", "http://127.0.0.1:1/v1", true)
	if err != nil || len(other) != 1 || other[0].ID != aptevaModelsDefaultModel {
		t.Fatalf("unreachable address: models=%v err=%v", other, err)
	}
}

// The entry the server ships with names the provider and both variables.
func TestEmbeddedAptevaModelsEntry(t *testing.T) {
	raw, err := fs.ReadFile(integrationsCatalogEmbeddedFS, "apteva-models.json")
	if err != nil {
		t.Skip("this build embeds no catalog")
	}
	var app AppTemplate
	if err := json.Unmarshal(raw, &app); err != nil {
		t.Fatal(err)
	}
	if app.Slug != "apteva-models" || app.Runtime == nil || app.Runtime.ProviderKey != aptevaModelsProviderKey || !runtimeSupported(app.Runtime) {
		t.Fatalf("runtime = %+v", app.Runtime)
	}
	if app.Runtime.Env[aptevaModelsKeyEnv] != "{{credentials.api_key}}" || app.Runtime.Env[aptevaModelsBaseURLEnv] != "{{credentials.base_url}}" {
		t.Fatalf("env = %v", app.Runtime.Env)
	}
	if !isLLMKey(aptevaModelsProviderKey) {
		t.Fatal("the provider is not allowed to reach an agent")
	}
	flat := false
	for _, key := range flatRateProviders {
		flat = flat || key == aptevaModelsProviderKey
	}
	if !flat {
		t.Fatal("a per-token cost would be shown for a service billed per call")
	}
}
