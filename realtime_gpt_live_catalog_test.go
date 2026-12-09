package main

import (
	"encoding/json"
	"testing"
)

// The shipped OpenAI catalog lets an agent pick GPT-Live 1.1; before it was
// listed, the selection failed with "is not listed for openai-realtime".
func TestEmbeddedOpenAICatalogAllowsGPTLive11(t *testing.T) {
	raw, err := integrationsCatalogFS.ReadFile("integrations-catalog/openai-api.json")
	if err != nil {
		t.Fatal(err)
	}
	var app AppTemplate
	if err := json.Unmarshal(raw, &app); err != nil {
		t.Fatal(err)
	}
	if app.Runtime == nil || app.Runtime.Realtime == nil {
		t.Fatal("embedded OpenAI catalog has no realtime section")
	}
	pool := []ProviderInfo{{Type: "openai-realtime", ModelLarge: "gpt-realtime-2.1", ModelMedium: "gpt-realtime-2.1", ModelSmall: "gpt-realtime-2.1", Realtime: app.Runtime.Realtime}}
	provider, model, err := resolveRealtimeSelection(pool, "openai-realtime", "gpt-live-1.1")
	if err != nil || model != "gpt-live-1.1" {
		t.Fatalf("select gpt-live-1.1: provider=%q model=%q err=%v", provider, model, err)
	}
	if err := validateRealtimeModelVoice(pool, provider, "gpt-live-1.1", "brise"); err != nil {
		t.Fatalf("brise on gpt-live-1.1: %v", err)
	}
	if err := validateRealtimeModelVoice(pool, provider, "gpt-live-1.1", "marin"); err == nil {
		t.Fatal("gpt-live-1.1 accepted a voice it does not list")
	}
}
