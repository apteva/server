package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type ModelInfo struct {
	Methods                    []string                  `json:"methods,omitempty"`
	Purposes                   []string                  `json:"purposes,omitempty"`
	ID                         string                    `json:"id"`
	Name                       string                    `json:"name"`
	Description                string                    `json:"description,omitempty"`
	ContextSize                int                       `json:"context_size,omitempty"`
	Priority                   int                       `json:"priority,omitempty"`
	SupportedAPI               *bool                     `json:"supported_in_api,omitempty"`
	Capabilities               ProviderModelCapabilities `json:"capabilities,omitempty"`
	InputCost                  float64                   `json:"input_cost,omitempty"`        // per 1M tokens
	CachedInputCost            float64                   `json:"cached_input_cost,omitempty"` // per 1M tokens
	OutputCost                 float64                   `json:"output_cost,omitempty"`       // per 1M tokens
	LongContextThreshold       int                       `json:"long_context_threshold,omitempty"`
	LongContextInputCost       float64                   `json:"long_context_input_cost,omitempty"`        // per 1M tokens
	LongContextCachedInputCost float64                   `json:"long_context_cached_input_cost,omitempty"` // per 1M tokens
	LongContextOutputCost      float64                   `json:"long_context_output_cost,omitempty"`       // per 1M tokens
}

// modelCache stores fetched models with TTL.
type modelCache struct {
	mu      sync.RWMutex
	entries map[string]modelCacheEntry // key: provider type + full credential hash
}

type modelCacheEntry struct {
	models  []ModelInfo
	fetched time.Time
}

var modelCacheTTL = 1 * time.Hour
var globalModelCache = &modelCache{entries: make(map[string]modelCacheEntry)}

// FetchModels returns the model list for a provider, using cache if fresh.
func FetchModels(providerType, apiKey string, refresh ...bool) ([]ModelInfo, error) {
	return FetchModelsAt(providerType, apiKey, "", refresh...)
}

// FetchModelsAt is FetchModels for a provider whose address belongs to the
// connection. baseURL is ignored by providers with a fixed address.
func FetchModelsAt(providerType, apiKey, baseURL string, refresh ...bool) ([]ModelInfo, error) {
	cacheKey := fmt.Sprintf("%s:%x", providerType, sha256.Sum256([]byte(apiKey+"\x00"+baseURL)))

	if len(refresh) > 0 && refresh[0] {
		globalModelCache.mu.Lock()
		delete(globalModelCache.entries, cacheKey)
		globalModelCache.mu.Unlock()
	}
	globalModelCache.mu.RLock()
	if entry, ok := globalModelCache.entries[cacheKey]; ok && time.Since(entry.fetched) < modelCacheTTL {
		globalModelCache.mu.RUnlock()
		return entry.models, nil
	}
	globalModelCache.mu.RUnlock()

	var models []ModelInfo
	var err error

	switch providerType {
	case "fireworks":
		models, err = fetchFireworksModels(apiKey)
	case "openai":
		models, err = fetchOpenAIModels(apiKey)
	case "anthropic":
		models, err = fetchAnthropicModels(apiKey)
	case "google":
		models, err = fetchGoogleModels(apiKey)
	case "nvidia":
		models, err = fetchOpenAICompatModels("https://integrate.api.nvidia.com/v1/models", apiKey)
	case "opencode-go":
		models, err = fetchOpenCodeGoModels(apiKey)
		if err != nil {
			// OpenCode Go's model catalog is public but not critical to core
			// operation. Keep the picker usable if the endpoint is temporarily
			// unavailable or network egress is blocked.
			models = openCodeGoModels()
			err = nil
		}
	case "kimi-code":
		models, err = fetchKimiCodeModels(apiKey)
	case "venice":
		// Venice's /api/v1/models returns rich metadata (display name,
		// context_length, capabilities). Use the dedicated fetcher so
		// the picker can show "GLM 5.1 (200K)" rather than a bare slug.
		models, err = fetchVeniceModels(apiKey)
	case "xai":
		models, err = fetchXAIModels(apiKey)
	case aptevaModelsProviderKey:
		models, err = fetchAptevaModels(baseURL, apiKey)
	default:
		return nil, fmt.Errorf("unknown provider type: %s", providerType)
	}

	if err != nil {
		return nil, err
	}

	// Sort by ID
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })

	// Cache
	globalModelCache.mu.Lock()
	globalModelCache.entries[cacheKey] = modelCacheEntry{models: models, fetched: time.Now()}
	globalModelCache.mu.Unlock()

	return models, nil
}

var xAILanguageModelsURL = "https://api.x.ai/v1/language-models"

// fetchXAIModels uses the language-only catalog rather than /v1/models so
// image/video generation models never appear in an agent's LLM picker. xAI's
// price units are USD cents per 100 million tokens; ModelInfo uses USD per
// million tokens, hence the /10,000 conversion.
func fetchXAIModels(apiKey string) ([]ModelInfo, error) {
	data, err := apiGet(xAILanguageModelsURL, map[string]string{
		"Authorization": "Bearer " + apiKey,
	})
	if err != nil {
		return nil, err
	}
	return parseXAILanguageModels(data)
}

func parseXAILanguageModels(data []byte) ([]ModelInfo, error) {
	var response struct {
		Models []struct {
			ID                              string   `json:"id"`
			Aliases                         []string `json:"aliases"`
			ContextLength                   int      `json:"context_length"`
			InputModalities                 []string `json:"input_modalities"`
			OutputModalities                []string `json:"output_modalities"`
			PromptTextTokenPrice            int64    `json:"prompt_text_token_price"`
			CachedPromptTextTokenPrice      int64    `json:"cached_prompt_text_token_price"`
			CompletionTextTokenPrice        int64    `json:"completion_text_token_price"`
			LongContextThreshold            int      `json:"long_context_threshold"`
			PromptTextTokenPriceLongContext int64    `json:"prompt_text_token_price_long_context"`
			CompletionTokenPriceLongContext int64    `json:"completion_text_token_price_long_context"`
			CachedPromptPriceLongContext    int64    `json:"cached_prompt_text_token_price_long_context"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}

	parallel := true
	models := make([]ModelInfo, 0, len(response.Models))
	for _, model := range response.Models {
		id := strings.TrimSpace(model.ID)
		if id == "" || !containsStringFold(model.OutputModalities, "text") {
			continue
		}
		capabilities := ProviderModelCapabilities{
			ContextWindow:             model.ContextLength,
			MaxContextWindow:          model.ContextLength,
			InputModalities:           append([]string(nil), model.InputModalities...),
			SupportsParallelToolCalls: &parallel,
		}
		applyXAIReasoningCapabilities(id, &capabilities)

		description := ""
		if len(model.Aliases) > 0 {
			description = "Aliases: " + strings.Join(model.Aliases, ", ")
		}
		models = append(models, ModelInfo{
			ID:                         id,
			Name:                       id,
			Description:                description,
			ContextSize:                model.ContextLength,
			Capabilities:               capabilities,
			InputCost:                  xAIPricePerMillion(model.PromptTextTokenPrice),
			CachedInputCost:            xAIPricePerMillion(model.CachedPromptTextTokenPrice),
			OutputCost:                 xAIPricePerMillion(model.CompletionTextTokenPrice),
			LongContextThreshold:       model.LongContextThreshold,
			LongContextInputCost:       xAIPricePerMillion(model.PromptTextTokenPriceLongContext),
			LongContextCachedInputCost: xAIPricePerMillion(model.CachedPromptPriceLongContext),
			LongContextOutputCost:      xAIPricePerMillion(model.CompletionTokenPriceLongContext),
		})
	}
	sort.SliceStable(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})
	return models, nil
}

func xAIPricePerMillion(centsPerHundredMillion int64) float64 {
	return float64(centsPerHundredMillion) / 10_000
}

func containsStringFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

func applyXAIReasoningCapabilities(modelID string, capabilities *ProviderModelCapabilities) {
	if capabilities == nil {
		return
	}
	id := strings.ToLower(strings.TrimSpace(modelID))
	levels := func(values ...string) []ModelReasoningLevel {
		out := make([]ModelReasoningLevel, 0, len(values))
		for _, value := range values {
			out = append(out, ModelReasoningLevel{Effort: value})
		}
		return out
	}
	switch {
	case strings.Contains(id, "grok-4.5"):
		capabilities.DefaultReasoningLevel = "high"
		capabilities.SupportedReasoningLevels = levels("low", "medium", "high")
		reasoningSummaries := true
		capabilities.SupportsReasoningSummaries = &reasoningSummaries
	case strings.Contains(id, "multi-agent"):
		capabilities.SupportedReasoningLevels = levels("low", "medium", "high", "xhigh")
	case strings.Contains(id, "grok-4.3"):
		capabilities.SupportedReasoningLevels = levels("none", "low", "medium", "high")
	}
}

func apiGet(url string, headers map[string]string) ([]byte, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}
	return io.ReadAll(resp.Body)
}

// ── Fireworks ──

func fetchOpenCodeGoModels(apiKey string) ([]ModelInfo, error) {
	headers := map[string]string{}
	if strings.TrimSpace(apiKey) != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}
	data, err := apiGet("https://opencode.ai/zen/go/v1/models", headers)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	var models []ModelInfo
	for _, m := range resp.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		models = append(models, enrichOpenCodeGoModel(ModelInfo{ID: id, Name: openCodeGoDisplayName(id)}))
	}
	return models, nil
}

func enrichOpenCodeGoModel(model ModelInfo) ModelInfo {
	for _, fallback := range openCodeGoModels() {
		if fallback.ID == model.ID {
			if strings.TrimSpace(model.Name) == "" {
				model.Name = fallback.Name
			}
			if model.ContextSize == 0 {
				model.ContextSize = fallback.ContextSize
			}
			return model
		}
	}
	if strings.TrimSpace(model.Name) == "" {
		model.Name = openCodeGoDisplayName(model.ID)
	}
	return model
}

func openCodeGoDisplayName(id string) string {
	switch id {
	case "glm-5.2":
		return "GLM-5.2"
	case "glm-5.1":
		return "GLM-5.1"
	case "glm-5":
		return "GLM-5"
	case "hy3-preview":
		return "HY3 Preview"
	}
	parts := strings.FieldsFunc(id, func(r rune) bool {
		return r == '-' || r == '_'
	})
	for i, part := range parts {
		switch strings.ToLower(part) {
		case "glm", "kimi", "qwen", "mimo", "minimax", "deepseek":
			parts[i] = strings.Title(part)
		default:
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, " ")
}

// openCodeGoModels returns a fallback catalog for OpenCode Go. The live
// /v1/models endpoint is the source of truth; keep this list current enough
// for offline development and temporary endpoint failures.
//
// All prices are zero — OpenCode Go is subscription-priced, not
// per-token, so per-call $ figures don't apply. The dashboard's model
// picker still gets the IDs it needs.
func openCodeGoModels() []ModelInfo {
	return []ModelInfo{
		{ID: "glm-5.2", Name: "GLM-5.2", ContextSize: 128_000},
		{ID: "glm-5.1", Name: "GLM-5.1", ContextSize: 128_000},
		{ID: "glm-5", Name: "GLM-5", ContextSize: 128_000},
		{ID: "kimi-k2.7-code", Name: "Kimi K2.7 Code", ContextSize: 256_000},
		{ID: "kimi-k2.6", Name: "Kimi K2.6", ContextSize: 256_000},
		{ID: "kimi-k2.5", Name: "Kimi K2.5", ContextSize: 256_000},
		{ID: "qwen3.7-max", Name: "Qwen3.7 Max", ContextSize: 128_000},
		{ID: "qwen3.7-plus", Name: "Qwen3.7 Plus", ContextSize: 128_000},
		{ID: "qwen3.6-plus", Name: "Qwen3.6 Plus", ContextSize: 128_000},
		{ID: "qwen3.5-plus", Name: "Qwen3.5 Plus", ContextSize: 128_000},
		{ID: "mimo-v2.5-pro", Name: "MiMo V2.5 Pro", ContextSize: 256_000},
		{ID: "mimo-v2.5", Name: "MiMo V2.5", ContextSize: 256_000},
		{ID: "mimo-v2-pro", Name: "MiMo V2 Pro", ContextSize: 256_000},
		{ID: "mimo-v2-omni", Name: "MiMo V2 Omni", ContextSize: 256_000},
		{ID: "minimax-m3", Name: "MiniMax M3", ContextSize: 196_608},
		{ID: "minimax-m2.7", Name: "MiniMax M2.7", ContextSize: 196_608},
		{ID: "minimax-m2.5", Name: "MiniMax M2.5", ContextSize: 196_608},
		{ID: "deepseek-v4-pro", Name: "DeepSeek V4 Pro", ContextSize: 128_000},
		{ID: "deepseek-v4-flash", Name: "DeepSeek V4 Flash", ContextSize: 128_000},
		{ID: "hy3-preview", Name: "HY3 Preview"},
	}
}

var (
	fireworksInferenceModelsURL = "https://api.fireworks.ai/inference/v1/models"
	fireworksNativeModelsURL    = "https://api.fireworks.ai/v1/accounts/fireworks/models"
)

// fetchFireworksModels treats the OpenAI-compatible inference catalog as the
// source of truth. The much larger native catalog includes models that exist
// in Fireworks but are not available through serverless inference; using it as
// the eligibility source previously selected READY models that then returned
// 404 from /chat/completions. Native metadata is used only to enrich entries
// that the inference endpoint already admitted.
func fetchFireworksModels(apiKey string) ([]ModelInfo, error) {
	headers := map[string]string{"Authorization": "Bearer " + apiKey}
	data, err := apiGet(fireworksInferenceModelsURL, headers)
	if err != nil {
		return nil, err
	}
	models, err := parseFireworksInferenceModels(data)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]int, len(models))
	for i := range models {
		byID[models[i].ID] = i
	}

	pageToken := ""
	for page := 0; page < 20; page++ { // hard cap defensively; real catalog is ~1 page
		endpoint := fireworksNativeModelsURL + "?pageSize=200"
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		data, err := apiGet(endpoint, headers)
		if err != nil {
			// Metadata enrichment is optional. The inference endpoint above is
			// sufficient to safely select and use a model.
			break
		}
		var resp struct {
			Models []struct {
				Name          string `json:"name"`
				DisplayName   string `json:"displayName"`
				State         string `json:"state"`
				ContextLength int    `json:"contextLength"`
			} `json:"models"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			break
		}
		for _, m := range resp.Models {
			i, eligible := byID[strings.TrimSpace(m.Name)]
			if !eligible {
				continue
			}
			if display := strings.TrimSpace(m.DisplayName); display != "" {
				models[i].Name = display
			}
			if m.ContextLength > 0 {
				models[i].ContextSize = m.ContextLength
				models[i].Capabilities.ContextWindow = m.ContextLength
				models[i].Capabilities.MaxContextWindow = m.ContextLength
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return models, nil
}

func parseFireworksInferenceModels(data []byte) ([]ModelInfo, error) {
	var response struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	serverless := true
	seen := map[string]bool{}
	models := make([]ModelInfo, 0, len(response.Data))
	for _, entry := range response.Data {
		id := strings.TrimSpace(entry.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			name = id
			if parts := strings.Split(name, "/"); len(parts) > 1 {
				name = parts[len(parts)-1]
			}
		}
		models = append(models, ModelInfo{
			ID:           id,
			Name:         name,
			Methods:      []string{"chat_completion"},
			SupportedAPI: &serverless,
		})
	}
	return models, nil
}

// ── OpenAI ──

func fetchOpenAIModels(apiKey string) ([]ModelInfo, error) {
	data, err := apiGet("https://api.openai.com/v1/models", map[string]string{
		"Authorization": "Bearer " + apiKey,
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID      string `json:"id"`
			Created int64  `json:"created"`
		} `json:"data"`
	}
	json.Unmarshal(data, &resp)

	var models []ModelInfo
	for _, m := range resp.Data {
		models = append(models, ModelInfo{ID: m.ID, Name: m.ID})
	}
	return models, nil
}

// fetchOpenAICompatModels works for any provider with an OpenAI-compatible /models endpoint.
func fetchOpenAICompatModels(url, apiKey string) ([]ModelInfo, error) {
	data, err := apiGet(url, map[string]string{
		"Authorization": "Bearer " + apiKey,
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal(data, &resp)

	var models []ModelInfo
	for _, m := range resp.Data {
		models = append(models, ModelInfo{ID: m.ID, Name: m.ID})
	}
	return models, nil
}

// ── Anthropic ──

func fetchAnthropicModels(apiKey string) ([]ModelInfo, error) {
	data, err := apiGet("https://api.anthropic.com/v1/models?limit=100", map[string]string{
		"x-api-key":         apiKey,
		"anthropic-version": "2023-06-01",
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID             string `json:"id"`
			DisplayName    string `json:"display_name"`
			MaxInputTokens int    `json:"max_input_tokens"`
		} `json:"data"`
	}
	json.Unmarshal(data, &resp)

	var models []ModelInfo
	for _, m := range resp.Data {
		name := m.DisplayName
		if name == "" {
			name = m.ID
		}
		models = append(models, ModelInfo{
			ID:          m.ID,
			Name:        name,
			ContextSize: m.MaxInputTokens,
		})
	}
	return models, nil
}

// ── Google ──

func fetchGoogleModels(apiKey string) ([]ModelInfo, error) {
	var models []ModelInfo
	pageToken := ""
	seen := map[string]bool{}
	for {
		query := url.Values{"pageSize": {"1000"}}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		// Keep credentials out of URLs, including transport error messages.
		data, err := apiGet("https://generativelanguage.googleapis.com/v1beta/models?"+query.Encode(), map[string]string{"x-goog-api-key": apiKey})
		if err != nil {
			return nil, err
		}
		var resp struct {
			Models []struct {
				Name             string   `json:"name"`
				DisplayName      string   `json:"displayName"`
				Description      string   `json:"description"`
				InputTokenLimit  int      `json:"inputTokenLimit"`
				SupportedMethods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("invalid model catalog: %w", err)
		}
		for _, m := range resp.Models {
			// Discovery retains methods; integration policy decides runtime eligibility.
			models = append(models, ModelInfo{ID: strings.TrimPrefix(m.Name, "models/"), Name: m.DisplayName,
				Description: m.Description, ContextSize: m.InputTokenLimit, Methods: m.SupportedMethods})
		}
		if resp.NextPageToken == "" {
			return models, nil
		}
		if seen[resp.NextPageToken] || len(seen) >= 100 {
			return nil, fmt.Errorf("invalid model catalog pagination")
		}
		pageToken = resp.NextPageToken
		seen[pageToken] = true
	}
}

// ── Venice ──

// fetchVeniceModels queries Venice's /api/v1/models. The response is
// OpenAI-shaped at the top level (`data: [{id, ...}]`) but each entry
// carries a `model_spec` block with display name, context length, and
// capability flags. We surface the friendly display name so the picker
// reads "GLM 5.1" instead of "zai-org-glm-5-1", and limit to text
// models (Venice ships TTS, image, embeddings on the same endpoint).
func fetchVeniceModels(apiKey string) ([]ModelInfo, error) {
	data, err := apiGet("https://api.venice.ai/api/v1/models", map[string]string{
		"Authorization": "Bearer " + apiKey,
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID            string `json:"id"`
			Type          string `json:"type"`
			ContextLength int    `json:"context_length"`
			ModelSpec     struct {
				Name    string `json:"name"`
				Pricing struct {
					Input struct {
						USD float64 `json:"usd"`
					} `json:"input"`
					Output struct {
						USD float64 `json:"usd"`
					} `json:"output"`
				} `json:"pricing"`
			} `json:"model_spec"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	var models []ModelInfo
	for _, m := range resp.Data {
		if m.Type != "" && m.Type != "text" {
			continue
		}
		name := m.ModelSpec.Name
		if name == "" {
			name = m.ID
		}
		models = append(models, ModelInfo{
			ID:          m.ID,
			Name:        name,
			ContextSize: m.ContextLength,
			InputCost:   m.ModelSpec.Pricing.Input.USD,
			OutputCost:  m.ModelSpec.Pricing.Output.USD,
		})
	}
	return models, nil
}

// ── Pricing defaults ──

// modelPricing is input/cached/output per 1M tokens for a single model.
// Cached rate falls back to input when the model doesn't publish one
// (look up returns input/10 as a reasonable default only if nothing is
// stored — explicit entries win).
type modelPricing struct {
	input  float64
	cached float64
	output float64
}

// Canonical pricing table keyed by the model string we receive in
// llm.done telemetry. Rates are USD per 1M tokens for
// (uncached input, cached input, output). Adding a model anywhere else
// in the stack is a no-op for cost — this is the single source of truth.
//
// Provider pricing sources (verified via web search, April 2026):
//   - Fireworks:  https://fireworks.ai/pricing
//   - Anthropic:  https://platform.claude.com/docs/en/about-claude/pricing
//   - OpenAI:     https://openai.com/api/pricing/
//
// Bump the comment date when you refresh the table against the vendors.
var modelPricingTable = map[string]modelPricing{
	// Anthropic (https://platform.claude.com/docs/en/about-claude/pricing)
	"claude-opus-4-7":           {5.0, 0.5, 25.0},
	"claude-opus-4-6":           {5.0, 0.5, 25.0},
	"claude-sonnet-4-6":         {3.0, 0.3, 15.0},
	"claude-sonnet-4-20250514":  {3.0, 0.3, 15.0},
	"claude-haiku-4-5-20251001": {1.0, 0.10, 5.0},

	// OpenAI (https://openai.com/api/pricing/)
	"gpt-5.4":      {2.50, 0.25, 15.00},
	"gpt-5.4-mini": {0.75, 0.075, 4.50},
	"gpt-4.1":      {2.0, 0.5, 8.0},
	"gpt-4.1-mini": {0.40, 0.10, 1.60},
	"gpt-4.1-nano": {0.10, 0.025, 0.40},

	// Fireworks (https://fireworks.ai/pricing)
	"accounts/fireworks/models/kimi-k2p6":        {0.95, 0.16, 4.00},
	"accounts/fireworks/models/kimi-k2p5":        {0.60, 0.10, 3.00},
	"accounts/fireworks/routers/kimi-k2p5-turbo": {0.99, 0.16, 4.94},
	"accounts/fireworks/models/minimax-m2p7":     {0.30, 0.06, 1.20},
	"accounts/fireworks/models/minimax-m2p5":     {0.30, 0.03, 1.20},

	// xAI direct API (https://docs.x.ai/developers/pricing)
	"grok-4.5":                     {2.00, 0.50, 6.00},
	"grok-4.3":                     {1.25, 0.20, 2.50},
	"grok-build-0.1":               {1.00, 0.20, 2.00},
	"grok-4.20-0309-reasoning":     {1.25, 0.20, 2.50},
	"grok-4.20-0309-non-reasoning": {1.25, 0.20, 2.50},
	"grok-4.20-multi-agent-0309":   {1.25, 0.20, 2.50},

	// OpenCode Go (https://opencode.ai/docs/go/) — flat-rate
	// subscription, NOT per-token. Costs left at 0/0/0 so the
	// dashboard's per-call $ figure stays blank for these requests
	// rather than pretending each call has a tiny per-token cost
	// (the real cost is the monthly subscription divided by usage).
	// If we later want to surface "% of monthly cap consumed" we'd
	// add a separate gauge keyed by provider name, not pricing.
	"glm-5.2":           {0, 0, 0},
	"glm-5.1":           {0, 0, 0},
	"glm-5":             {0, 0, 0},
	"kimi-k2.7-code":    {0, 0, 0},
	"kimi-k2.6":         {0, 0, 0},
	"kimi-k2.5":         {0, 0, 0},
	"qwen3.7-max":       {0, 0, 0},
	"qwen3.7-plus":      {0, 0, 0},
	"qwen3.6-plus":      {0, 0, 0},
	"qwen3.5-plus":      {0, 0, 0},
	"mimo-v2.5-pro":     {0, 0, 0},
	"mimo-v2.5":         {0, 0, 0},
	"mimo-v2-pro":       {0, 0, 0},
	"mimo-v2-omni":      {0, 0, 0},
	"minimax-m3":        {0, 0, 0},
	"minimax-m2.7":      {0, 0, 0},
	"minimax-m2.5":      {0, 0, 0},
	"deepseek-v4-pro":   {0, 0, 0},
	"deepseek-v4-flash": {0, 0, 0},
	"hy3-preview":       {0, 0, 0},
}

// Flat rates per million tokens include cached input. Require both rates so
// a missing field cannot silently make part of a budgeted model free.
func configureModelPrices(table map[string]modelPricing, raw string) error {
	if raw == "" {
		return nil
	}
	var rates map[string]struct {
		Input  *float64 `json:"input"`
		Output *float64 `json:"output"`
	}
	if json.Unmarshal([]byte(raw), &rates) != nil || rates == nil {
		return fmt.Errorf("APTEVA_MODEL_PRICES must be a JSON object keyed by model ID")
	}
	for id, rate := range rates {
		if strings.TrimSpace(id) == "" || rate.Input == nil || rate.Output == nil || *rate.Input < 0 || *rate.Output < 0 {
			return fmt.Errorf("APTEVA_MODEL_PRICES requires a model ID and nonnegative input and output rates")
		}
	}
	for id, rate := range rates {
		table[id] = modelPricing{input: *rate.Input, cached: *rate.Input, output: *rate.Output}
	}
	return nil
}

// LookupModelPricing returns the per-1M pricing for a model, derived
// entirely from the event-supplied model string. Callers receive the
// three rates + ok=true when the model is known; ok=false means we
// can't price the event and it should be left un-enriched.
func LookupModelPricing(model string) (input, cached, output float64, ok bool) {
	if p, found := modelPricingTable[model]; found {
		return p.input, p.cached, p.output, true
	}
	return 0, 0, 0, false
}

// Legacy helper kept for the analytics panel that still queries by
// (providerType, model). Prefer LookupModelPricing for new code — it
// doesn't need the provider hint.
func GetModelPricing(_, modelID string) (input, output float64) {
	if p, ok := modelPricingTable[modelID]; ok {
		return p.input, p.output
	}
	return 0, 0
}
