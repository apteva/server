package main

import (
	"encoding/json"
	"os"
	"strings"
)

// Apteva Models is Apteva's own model service: an OpenAI-compatible endpoint
// serving public model names (apteva-fast), paid per call from the account's
// Apteva plan. One catalog entry serves two uses:
//
//   - a key a person connects for their own agents: an ordinary provider,
//     named "apteva-models", whose key goes to the agent's process;
//   - a key the platform holds for a locked-down instance: a protected
//     connection (runtimeConnection.protected) that agents reach only through
//     the managed gateway.
const (
	aptevaModelsProviderKey    = "apteva-models"
	aptevaModelsDefaultBaseURL = "https://services.apteva.ai/models/v1"
	aptevaModelsDefaultModel   = "apteva-fast"

	// The variables an agent's process reads.
	aptevaModelsKeyEnv     = "APTEVA_MODELS_API_KEY"
	aptevaModelsBaseURLEnv = "APTEVA_MODELS_BASE_URL"
)

// aptevaModelsBaseURL is where a connection's calls go. The first that is
// set wins:
//
//  1. the connection's own address: its "API URL" field, or base_url in its
//     runtime config
//  2. APTEVA_MODELS_BASE_URL in the server's environment, which moves every
//     connection that names no address of its own
//  3. Apteva's hosted service
//
// So the address of the service can change for one connection or for a
// whole install without a new build.
func aptevaModelsBaseURL(src runtimeTemplateSources) string {
	for _, candidate := range []string{
		stringValue(src.config["base_url"]),
		stringValue(src.credentials["base_url"]),
		os.Getenv(aptevaModelsBaseURLEnv),
		aptevaModelsDefaultBaseURL,
	} {
		if base := strings.TrimRight(strings.TrimSpace(candidate), "/"); base != "" {
			return base
		}
	}
	return aptevaModelsDefaultBaseURL
}

// runtimeModelsBaseURL is the address a provider's model list is read from,
// for the providers whose address belongs to the connection. Empty for the
// rest, whose address is fixed.
func runtimeModelsBaseURL(runtime *AppRuntimeConfig, src runtimeTemplateSources) string {
	if runtime != nil && runtime.ProviderKey == aptevaModelsProviderKey {
		return aptevaModelsBaseURL(src)
	}
	return ""
}

// applyRuntimeEnvAddress makes the agent's process call the same address
// the server resolved for the connection.
func applyRuntimeEnvAddress(runtime *AppRuntimeConfig, src runtimeTemplateSources, env map[string]string) {
	if runtime != nil && runtime.ProviderKey == aptevaModelsProviderKey && env[aptevaModelsKeyEnv] != "" {
		env[aptevaModelsBaseURLEnv] = aptevaModelsBaseURL(src)
	}
}

// fetchAptevaModels lists the public models the key can use. The service
// answers in OpenAI's shape; a context size is read when it gives one. When
// the list cannot be read, the default model is offered, so a connection is
// usable before the service's address is reachable from the server.
func fetchAptevaModels(baseURL, apiKey string) ([]ModelInfo, error) {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = aptevaModelsDefaultBaseURL
	}
	fallback := []ModelInfo{{ID: aptevaModelsDefaultModel, Name: aptevaModelsDefaultModel}}
	data, err := apiGet(strings.TrimRight(baseURL, "/")+"/models", map[string]string{"Authorization": "Bearer " + apiKey})
	if err != nil {
		return fallback, nil
	}
	var resp struct {
		Data []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Description   string `json:"description"`
			ContextWindow int    `json:"context_window"`
			ContextLength int    `json:"context_length"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &resp) != nil || len(resp.Data) == 0 {
		return fallback, nil
	}
	models := make([]ModelInfo, 0, len(resp.Data))
	for _, m := range resp.Data {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		info := ModelInfo{ID: m.ID, Name: m.ID, Description: m.Description, ContextSize: m.ContextWindow}
		if strings.TrimSpace(m.Name) != "" {
			info.Name = m.Name
		}
		if info.ContextSize == 0 {
			info.ContextSize = m.ContextLength
		}
		models = append(models, info)
	}
	if len(models) == 0 {
		return fallback, nil
	}
	return models, nil
}
