package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// --- App catalog types (matches apteva JSON definitions) ---

type AppTemplate struct {
	Slug        string            `json:"slug"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Logo        *string           `json:"logo"`
	Categories  []string          `json:"categories"`
	BaseURL     string            `json:"base_url"`
	Auth        AppAuthConfig     `json:"auth"`
	Tools       []AppToolDef      `json:"tools"`
	Webhooks    *AppWebhookConfig `json:"webhooks,omitempty"`
	// Suite membership + per-scope credential variants. Opt-in; legacy
	// apps leave both nil. See types.ts for the canonical description.
	CredentialGroup *CredentialGroup `json:"credential_group,omitempty"`
	Scopes          *AppScopes       `json:"scopes,omitempty"`
	// Integration kind. Empty / "rest" = legacy default (tools defined
	// in `Tools` and proxied via the per-connection generated stdio
	// MCP). "remote_mcp" = vendor hosts the MCP server; we proxy tool
	// calls through to the URL declared in `MCP`. Tools is allowed to
	// be empty for remote_mcp templates because the upstream's
	// tools/list response is the source of truth.
	Kind string           `json:"kind,omitempty"`
	MCP  *RemoteMcpConfig `json:"mcp,omitempty"`
	// UIComponents — optional React cards the agent can attach to chat
	// replies via respond(components=[…]). Same shape as apps'
	// provides.ui_components. Each entry's Entry path resolves under
	// /api/integrations/<slug>/<entry> at runtime.
	UIComponents []IntegrationUIComponent `json:"ui_components,omitempty"`
	// Explorer — optional declarative resource browser for the dashboard.
	// It maps navigation/actions onto existing tools; it does not add any
	// new server-side integration capability.
	Explorer *IntegrationExplorerConfig `json:"explorer,omitempty"`
	// HealthCheck — cheap probe used by `apteva connection test` /
	// the dashboard's "Test" button. Optional. When set, the runner
	// builds a synthetic AppToolDef from these fields and reuses
	// executeIntegrationTool so credential templating, AWS-SigV4
	// signing, header building, and base_url resolution all behave
	// identically to a real tool call. The probe should be
	// read-only and zero-arg (e.g. /me, /whoami, S3 list_buckets,
	// Slack auth.test). Apps without a health_check fall back to
	// "no validation possible" — the test endpoint replies with
	// `skipped: true`. See integrations/src/types.ts AppHealthCheck.
	HealthCheck   *AppHealthCheck          `json:"health_check,omitempty"`
	URLProperties []IntegrationURLProperty `json:"url_properties,omitempty"`
	// Runtime — marks this app as an agent-runtime backend whose
	// credentials get injected into apteva-core's environment, not just
	// called over HTTP by the server. Presence of this block is the only
	// thing that makes a connection eligible for env injection; without
	// it a connection is a plain integration and never reaches a core.
	//
	// This replaces the provider_types table: `role` supersedes its
	// `type` column, `provider_key` supersedes the legacy
	// `type == "llm" ? name : type` normalization, and `env` supersedes
	// storing env var names as literal keys in the credential blob.
	// See integrations/src/types.ts AppRuntimeConfig.
	Runtime *AppRuntimeConfig `json:"runtime,omitempty"`
	// Mock is the provider simulation used only by fake runtime connections
	// bound with simulate=true. See integration_mock_spec.go.
	Mock *AppMockConfig `json:"mock,omitempty"`
}

// AppRuntimeConfig declares how a connection's credentials become an
// agent runtime backend. See runtime_env.go for the template renderer.
type AppRuntimeConfig struct {
	ServiceTiers []string `json:"service_tiers,omitempty"`
	// Role — which runtime pool this app feeds. Text and realtime entries
	// register Core providers. Other roles only export environment variables.
	Role string `json:"role"`
	// ProviderKey — the concrete name apteva-core expects in
	// config.json ("anthropic", "openai-codex", ...). Must be a member
	// of the runtime pool's allow-list or the entry is skipped.
	ProviderKey string `json:"provider_key"`
	// Env — ENV_NAME -> template. Templates resolve against three
	// namespaces: credentials.* (decrypted, post-refresh),
	// config.* (the connection's runtime_config JSON), and
	// connection.* (row metadata). A template that resolves empty is
	// omitted from the map rather than injected as an empty string.
	Env map[string]string `json:"env"`
	// Capabilities — optional runtime feature flags, e.g.
	// "subscription_usage" for providers exposing a quota endpoint.
	Capabilities []string `json:"capabilities,omitempty"`
	// Optional integration-owned eligibility and live-catalog tier preferences.
	ModelPolicy *RuntimeModelPolicy     `json:"model_policy,omitempty"`
	Realtime    *RuntimeRealtimeCatalog `json:"realtime,omitempty"`
}

// RuntimeRealtimeCatalog describes voice models independently of the text
// model policy. Unavailable entries are visible to the dashboard but cannot
// be selected until their Core protocol support lands.
type RuntimeRealtimeCatalog struct {
	ProviderKey  string                 `json:"provider_key"`
	DefaultModel string                 `json:"default_model"`
	Models       []RuntimeRealtimeModel `json:"models"`
	Voices       []string               `json:"voices"`
}

type RuntimeRealtimeModel struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Available    bool     `json:"available"`
	Voices       []string `json:"voices,omitempty"`
	DefaultVoice string   `json:"default_voice,omitempty"`
}

type IntegrationURLProperty struct {
	ID                  string   `json:"id"`
	Label               string   `json:"label"`
	Purpose             string   `json:"purpose,omitempty"`
	Types               []string `json:"types"`
	VerificationMethods []string `json:"verification_methods"`
	SetupURL            string   `json:"setup_url,omitempty"`
}

type ExternalFetchInput struct {
	Path             string                  `json:"path"`
	Property         string                  `json:"property"`
	Relay            string                  `json:"relay,omitempty"`
	HTTPSRequired    bool                    `json:"https_required,omitempty"`
	RedirectsAllowed bool                    `json:"redirects_allowed,omitempty"`
	TTLSeconds       int                     `json:"ttl_seconds,omitempty"`
	MaxBytes         int64                   `json:"max_bytes,omitempty"`
	MIMETypes        []string                `json:"mime_types,omitempty"`
	When             *ExternalFetchCondition `json:"when,omitempty"`
}

type ExternalFetchCondition struct {
	Path   string `json:"path"`
	Equals any    `json:"equals"`
}

// AppHealthCheck is the catalog-side shape of a per-app probe.
// Pre-v0.13 connections were never validated; an operator could
// type a wrong API key, click save, and only learn it was bogus
// when an agent failed three days later. The probe runs the same
// pipeline as a real tool call so a failing health check predicts
// a failing tool call (modulo upstream rate limits).
//
// Two forms — pick whichever fits the app:
//
//  1. Reference an existing tool by name. The runner looks the
//     tool up in app.Tools[] and reuses its method, path,
//     query_params, etc. DRY: a fix to the tool propagates to
//     the probe automatically. Use this when there's a natural
//     read-only zero-arg tool (S3 list_buckets, GitHub /user,
//     Slack auth.test).
//
//     "health_check": { "tool": "list_buckets" }
//
//     Pass `input` if the tool needs parameters:
//     "health_check": { "tool": "me", "input": { "scope": "read" } }
//
//  2. Synthetic HTTP request. Use when the probe URL doesn't
//     correspond to any exposed tool (a dedicated /healthz, a
//     different host, etc.):
//
//     "health_check": { "method": "GET", "path": "/healthz" }
//
// ExpectStatus defaults to [200] when empty. BaseURL overrides
// app.BaseURL for this single probe — useful when the auth-
// introspection endpoint lives on a different host than the
// data-plane (e.g. AWS STS sts.amazonaws.com vs. the per-service
// S3 host).
type AppHealthCheck struct {
	// Form 1 fields — reference an existing tool.
	Tool  string         `json:"tool,omitempty"`
	Input map[string]any `json:"input,omitempty"`

	// Form 2 fields — synthetic HTTP request.
	Method  string `json:"method,omitempty"`
	Path    string `json:"path,omitempty"`
	BaseURL string `json:"base_url,omitempty"`

	// Expected upstream status. Empty = [200]. Applies to both forms.
	ExpectStatus []int `json:"expect_status,omitempty"`

	// AuthOKWhenBodyContains lets a probe treat a 4xx response as
	// "auth valid, permission denied" rather than "auth invalid",
	// so long as the response body contains one of the listed
	// substrings. Designed for S3-compatible APIs where
	// bucket-scoped tokens (the production-best-practice setup)
	// cannot ListBuckets at account level — R2 returns
	// `403 <Code>AccessDenied</Code>` for valid bucket-only tokens
	// while still returning `403 <Code>InvalidAccessKeyId</Code>`
	// for typo'd ones. Listing "AccessDenied" here lets us pass
	// the former and fail the latter from the same probe.
	//
	// Semantics: if status ∈ expect_status → OK. Else if status is
	// 401 or 403 AND body contains any listed substring → OK.
	// Otherwise fail. Empty list = strict (only expect_status).
	AuthOKWhenBodyContains []string `json:"auth_ok_when_body_contains,omitempty"`
}

// IntegrationUIComponent mirrors @apteva/integrations/src/types.ts
// UIComponent. We keep the Go side as map[string]any for the schema
// to preserve the portable schema shape. Widget settings use the shared SDK
// primitive validator; component props remain owned by the renderer.
type IntegrationUIComponent struct {
	Name             string                `json:"name"`
	Entry            string                `json:"entry"`
	Slots            []string              `json:"slots,omitempty"`
	SupportedSizes   []string              `json:"supported_sizes,omitempty"`
	DefaultSize      string                `json:"default_size,omitempty"`
	Visibility       string                `json:"visibility,omitempty"`
	DashboardScopes  []string              `json:"dashboard_scopes,omitempty"`
	RecommendedViews []string              `json:"recommended_views,omitempty"`
	RefreshTopics    []string              `json:"refresh_topics,omitempty"`
	PropsSchema      map[string]any        `json:"props_schema,omitempty"`
	SettingsUI       *sdk.WidgetSettingsUI `json:"settings_ui,omitempty"`
	SettingsSchema   map[string]any        `json:"settings_schema,omitempty"`
	PreviewProps     map[string]any        `json:"preview_props,omitempty"`
}

// IntegrationExplorerConfig mirrors @apteva/integrations/src/types.ts.
// The dashboard consumes it from GET /integrations/catalog/:slug and
// invokes the named tools through /connections/:id/execute.
type IntegrationExplorerConfig struct {
	Resources []IntegrationExplorerResource `json:"resources"`
}

type IntegrationExplorerResource struct {
	ID               string                      `json:"id"`
	Label            string                      `json:"label"`
	Description      string                      `json:"description,omitempty"`
	ListTool         string                      `json:"list_tool"`
	ListInput        map[string]any              `json:"list_input,omitempty"`
	ResponsePath     string                      `json:"response_path,omitempty"`
	ItemIDPath       string                      `json:"item_id_path,omitempty"`
	ItemLabelPath    string                      `json:"item_label_path,omitempty"`
	ItemSubtitlePath string                      `json:"item_subtitle_path,omitempty"`
	DetailTool       string                      `json:"detail_tool,omitempty"`
	DetailInput      map[string]any              `json:"detail_input,omitempty"`
	Actions          []IntegrationExplorerAction `json:"actions,omitempty"`
}

type IntegrationExplorerAction struct {
	Label       string         `json:"label"`
	Tool        string         `json:"tool"`
	Input       map[string]any `json:"input,omitempty"`
	Destructive bool           `json:"destructive,omitempty"`
	Description string         `json:"description,omitempty"`
}

// RemoteMcpConfig describes how to reach a vendor-hosted MCP server.
// Mirrors @apteva/integrations/src/types.ts RemoteMcpConfig.
type RemoteMcpConfig struct {
	Transport  string             `json:"transport"` // "http" | "sse"
	URL        string             `json:"url"`
	AuthHeader *McpAuthHeaderTmpl `json:"auth_header,omitempty"`
}

type McpAuthHeaderTmpl struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// --- Credential groups (suites) ---

type CredentialGroup struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Logo        *string               `json:"logo,omitempty"`
	Description string                `json:"description,omitempty"`
	Discovery   *GroupDiscoveryConfig `json:"discovery,omitempty"`
}

type GroupDiscoveryConfig struct {
	ListProjects DiscoveryCall `json:"list_projects"`
	// ApiLookup — optional, run once before ProvisionProjectKey to
	// resolve a fact about the upstream account that the provision
	// body needs (e.g. the OmniKit API UUID matching base_path=omnikit).
	// Result is cached on the master under credKeyAPILookupID.
	ApiLookup *LookupCall `json:"api_lookup,omitempty"`
	// ProvisionProjectKey — when set, the suite-enable flow uses the
	// master credentials to MINT a project-scoped key and stores it on
	// the child connection. Without this, children fall back to the
	// classic master+project_binding share. See server/suites.go:
	// provisionProjectKey for the runtime.
	ProvisionProjectKey *ProvisionKeyCall `json:"provision_project_key,omitempty"`
}

type DiscoveryCall struct {
	Method       string `json:"method"`
	Path         string `json:"path"`
	BaseURL      string `json:"base_url,omitempty"`
	ResponsePath string `json:"response_path,omitempty"`
	IDField      string `json:"id_field"`
	LabelField   string `json:"label_field"`
}

// LookupCall — like DiscoveryCall but resolves to a single id rather
// than a list. Walks ResponsePath to an array, finds the first entry
// where MatchField == MatchValue, returns IDField. Used for upstream
// "find me the api/workspace/account record matching X" queries that
// have to run before ProvisionProjectKey can build its body.
type LookupCall struct {
	Method       string `json:"method"`
	Path         string `json:"path"`
	BaseURL      string `json:"base_url,omitempty"`
	ResponsePath string `json:"response_path,omitempty"`
	MatchField   string `json:"match_field,omitempty"`
	MatchValue   string `json:"match_value,omitempty"`
	IDField      string `json:"id_field"`
}

// ProvisionKeyCall — declarative spec for "mint a project-scoped key
// using the master's credentials". Body values may include {{label}},
// {{external_project_id}}, and {{api_lookup_id}} placeholders; the
// server templates them at request time. ResponseKeyPath points at
// the minted plaintext key (returned once); IDResponsePath points at
// the upstream id of the new key so we can revoke it on disconnect.
type ProvisionKeyCall struct {
	Method          string         `json:"method"`
	Path            string         `json:"path"`
	BaseURL         string         `json:"base_url,omitempty"`
	Body            map[string]any `json:"body,omitempty"`
	ResponseKeyPath string         `json:"response_key_path"`
	IDResponsePath  string         `json:"id_response_path,omitempty"`
	// CredentialField — the connection-credential key under which the
	// minted plaintext key is stored on the child (e.g. "api_key" so
	// the existing AuthHeaders template `X-API-Key: {{api_key}}` keeps
	// working without further wiring).
	CredentialField string `json:"credential_field"`
}

type AppScopes struct {
	Account *AppScope `json:"account,omitempty"`
	Project *AppScope `json:"project,omitempty"`
}

type AppScope struct {
	CredentialFields []CredentialField `json:"credential_fields"`
	AuthHeaders      map[string]string `json:"auth_headers,omitempty"`
	AuthQuery        map[string]string `json:"auth_query,omitempty"`
	ProjectBinding   *ProjectBinding   `json:"project_binding,omitempty"`
}

type ProjectBinding struct {
	Type  string `json:"type"` // "header" | "path_prefix" | "path_param"
	Name  string `json:"name"`
	Value string `json:"value"`
}

type AppWebhookConfig struct {
	SignatureHeader string            `json:"signature_header"`
	Events          []AppWebhookEvent `json:"events"`
	Registration    *WebhookRegConfig `json:"registration,omitempty"`
}

type AppWebhookEvent struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Delivery    string             `json:"delivery,omitempty"`
	Poll        *WebhookPollConfig `json:"poll,omitempty"`
}

func (e *AppWebhookEvent) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		e.Name = name
		e.Description = name
		return nil
	}
	type appWebhookEvent AppWebhookEvent
	var event appWebhookEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return err
	}
	*e = AppWebhookEvent(event)
	return nil
}

type WebhookPollConfig struct {
	Tool                   string         `json:"tool"`
	DefaultIntervalSeconds int            `json:"default_interval_seconds,omitempty"`
	MinIntervalSeconds     int            `json:"min_interval_seconds,omitempty"`
	Input                  map[string]any `json:"input,omitempty"`
	ItemsPath              string         `json:"items_path,omitempty"`
	IDFields               []string       `json:"id_fields"`
	TimestampField         string         `json:"timestamp_field,omitempty"`
	Mode                   string         `json:"mode,omitempty"`
	EmitInitial            bool           `json:"emit_initial,omitempty"`
	MaxSeen                int            `json:"max_seen,omitempty"`
}

type WebhookRegConfig struct {
	Method              string                 `json:"method"`
	Path                string                 `json:"path"`
	URLField            string                 `json:"url_field"`
	EventsField         string                 `json:"events_field,omitempty"`
	SecretField         string                 `json:"secret_field,omitempty"`
	ResponseSecretField string                 `json:"response_secret_field,omitempty"`
	Extra               map[string]interface{} `json:"extra,omitempty"`
	IDField             string                 `json:"id_field,omitempty"`
	DeletePath          string                 `json:"delete_path,omitempty"`
	DeleteMethod        string                 `json:"delete_method,omitempty"`
	ListPath            string                 `json:"list_path,omitempty"`
	ListField           string                 `json:"list_field,omitempty"`
	ContentType         string                 `json:"content_type,omitempty"`
	ManualSetup         string                 `json:"manual_setup,omitempty"`
}

type AppAuthConfig struct {
	Types            []string                       `json:"types"`
	Headers          map[string]string              `json:"headers,omitempty"`
	QueryParams      map[string]string              `json:"query_params,omitempty"`
	BodyParams       map[string]string              `json:"body_params,omitempty"`
	CredentialFields []CredentialField              `json:"credential_fields,omitempty"`
	OAuth1           *OAuth1Config                  `json:"oauth1,omitempty"`
	OAuth2           *OAuthConfig                   `json:"oauth2,omitempty"`
	TokenExchange    *CredentialTokenExchangeConfig `json:"token_exchange,omitempty"`
	MTLS             *MutualTLSConfig               `json:"mtls,omitempty"`
	// AwsSigV4 configures AWS Signature V4 request signing (SES, S3,
	// anything else that lives behind aws_sigv4). Service is required
	// when types includes "aws_sigv4" — region comes from the
	// connection's credentials. Credentials must include
	// access_key_id + secret_access_key + region (and optionally
	// session_token for STS-issued temporary creds).
	//
	// Legacy field: kept for backwards compatibility with existing
	// catalog entries. New entries should declare auth.signers[] with
	// {name: "aws_sigv4", params: {service: "ses"}} instead. The
	// integration runner translates the legacy form via
	// effectiveSigners().
	AwsSigV4 *AwsSigV4Config `json:"aws_sigv4,omitempty"`
	// Signers — request-signer chain applied to every outbound call
	// for this integration unless overridden per-tool. Each entry
	// references a name in the server's signer registry (signer.go).
	// Order matters: body-mutating signers (EIP-712) must run before
	// header-only signers (HMAC/AWS) that sign over the final body.
	Signers []SignerSpec `json:"signers,omitempty"`
}

type OAuth1Config struct {
	RequestTokenURL  string   `json:"request_token_url"`
	AuthorizeURL     string   `json:"authorize_url"`
	AccessTokenURL   string   `json:"access_token_url"`
	ClientIDRequired bool     `json:"client_id_required"`
	SignatureMethod  string   `json:"signature_method,omitempty"`
	SetupURL         string   `json:"setup_url,omitempty"`
	SetupSteps       []string `json:"setup_steps,omitempty"`
}

type CredentialTokenExchangeConfig struct {
	URL               string                      `json:"url"`
	URLSelector       *CredentialTokenURLSelector `json:"url_selector,omitempty"`
	Method            string                      `json:"method,omitempty"`
	ContentType       string                      `json:"content_type,omitempty"`
	Headers           map[string]string           `json:"headers,omitempty"`
	BodyParams        map[string]string           `json:"body_params"`
	AccessTokenPath   string                      `json:"access_token_path,omitempty"`
	ExpiresAtPath     string                      `json:"expires_at_path,omitempty"`
	ExpiresInPath     string                      `json:"expires_in_path,omitempty"`
	ExpirySkewSeconds int                         `json:"expiry_skew_seconds,omitempty"`
}

type CredentialTokenURLSelector struct {
	CredentialField string            `json:"credential_field"`
	Values          map[string]string `json:"values"`
}

type MutualTLSConfig struct {
	CertField string `json:"cert_field,omitempty"`
	KeyField  string `json:"key_field,omitempty"`
}

type AwsSigV4Config struct {
	Service string `json:"service"`
}

type CredentialField struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Description string   `json:"description,omitempty"`
	Required    *bool    `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Type        string   `json:"type,omitempty"` // "password", "text", "multiline_password", or "select"
	Options     []string `json:"options,omitempty"`
	Source      string   `json:"source,omitempty"` // "user", "oauth", or "generated"
	Hidden      bool     `json:"hidden,omitempty"`
	Exposure    string   `json:"exposure,omitempty"` // "secret" (default) or "public"
}

type OAuthConfig struct {
	AuthorizeURL         string   `json:"authorize_url"`
	TokenURL             string   `json:"token_url"`
	Scopes               []string `json:"scopes"`
	ClientIDRequired     bool     `json:"client_id_required"`
	PKCE                 bool     `json:"pkce"`
	ClientSecretRequired bool     `json:"client_secret_required,omitempty"`
	// ClientIDParamName overrides the parameter name carrying the client
	// id on both the authorize-URL build and the token-exchange POST
	// body. Defaults to "client_id" (the OAuth 2.0 standard). TikTok is
	// the notable outlier here — it demands "client_key" instead, and
	// rejects the standard name with errCode=10003 / error_type=client_key.
	// Set per-integration in the catalog when an upstream diverges from
	// the spec; leave empty for the 99% case.
	ClientIDParamName string `json:"client_id_param_name,omitempty"`
	// TokenAuthBasicOnly means confidential clients should authenticate
	// token/refresh requests through HTTP Basic auth only when a client
	// secret is available, without also echoing client_id/client_secret
	// in the form body. X/Twitter documents this behavior for OAuth 2.0
	// confidential clients.
	TokenAuthBasicOnly bool `json:"token_auth_basic_only,omitempty"`
	// ScopeSeparator overrides the character used to join the scopes
	// list in the authorize URL's `scope` query param. Defaults to a
	// single space (the OAuth 2.0 standard, RFC 6749 §3.3). TikTok
	// diverges and demands a comma; their docs are explicit ("A comma
	// (,) separated string of authorization scope(s)"). Set this to
	// "," in the catalog when an upstream rejects space-joined scopes
	// with invalid_scope / error_type=scope.
	ScopeSeparator string `json:"scope_separator,omitempty"`
	// Extra static query parameters merged into the authorize URL after
	// the standard ones (response_type, client_id, redirect_uri, scope,
	// state, code_challenge). Required by some providers to actually
	// hand out a refresh_token. Examples:
	//   Google: { "access_type": "offline", "prompt": "consent",
	//             "include_granted_scopes": "true" }
	//   Microsoft: { "prompt": "consent" }
	// Without access_type=offline + prompt=consent on Google, the FIRST
	// authorization yields both access + refresh tokens but every
	// SUBSEQUENT one (after revocation/re-link) yields only an access
	// token — you only ever get the refresh_token on the very first
	// consent, and Google skips the consent screen by default for
	// already-authorized apps.
	ExtraAuthorizeParams map[string]string `json:"extra_authorize_params,omitempty"`
	// TokenResponsePath addresses the token object when a provider wraps
	// it instead of returning it at the top level. Segments are dot
	// separated and numeric segments index arrays, so Instagram's
	// {"data":[{"access_token":…}]} is "data.0". Empty = top level,
	// which is the RFC 6749 shape and what every other catalog entry
	// uses.
	TokenResponsePath string `json:"token_response_path,omitempty"`
	// LongLivedExchange upgrades the short-lived token the code grant
	// returns into a durable one, when a provider makes that a separate
	// call. Instagram's authorization_code yields a 1-hour token and
	// requires GET graph.instagram.com/access_token?grant_type=
	// ig_exchange_token to reach 60 days.
	//
	// A failure here is fatal to the connect: storing the short-lived
	// token would produce a connection that reads "active" and stops
	// working within the hour, which is worse than a visible failure at
	// the moment the operator is standing at the consent screen.
	LongLivedExchange *OAuthTokenCall `json:"long_lived_exchange,omitempty"`
	// Refresh replaces the standard POST grant_type=refresh_token when a
	// provider refreshes differently. Instagram has no refresh_token at
	// all — it re-presents the current access token to
	// GET graph.instagram.com/refresh_access_token?grant_type=
	// ig_refresh_token. When set, the engine skips its usual
	// "no refresh_token means we cannot refresh" guard.
	Refresh *OAuthTokenCall `json:"refresh,omitempty"`
	// TokenRequest replaces the RFC 6749 form POST of the code exchange
	// when a provider wants a different request. TikTok's advertiser login
	// takes a JSON body of exactly {app_id, secret, auth_code}, with no
	// grant_type, redirect_uri or Basic auth. Its Fields are the whole
	// body and nothing standard is added, so a provider that has not
	// opted in keeps the standard exchange.
	TokenRequest *OAuthTokenRequest `json:"token_request,omitempty"`
	// TokenError detects a failed token request that arrives as HTTP 2xx,
	// with the same json_status contract a tool's response_error uses.
	// TikTok answers a bad or reused auth_code with HTTP 200 and a
	// non-zero code; without this the failure reads "no access_token"
	// and hides the provider's own message.
	TokenError *ResponseErrorDef `json:"token_error,omitempty"`
}

// OAuthTokenRequest describes a code exchange that is not the standard
// form POST. Field values are templates resolved against {{client_id}},
// {{client_secret}}, {{code}}, {{redirect_uri}}, {{code_verifier}} and
// the connection's credentials. A field whose template cannot be filled
// fails the exchange rather than sending a literal placeholder.
type OAuthTokenRequest struct {
	// BodyFormat is "json" or "form" (the default).
	BodyFormat string `json:"body_format,omitempty"`
	// Fields is the complete request body.
	Fields map[string]string `json:"fields"`
	// BasicAuth also sends client_id:client_secret as HTTP Basic auth.
	BasicAuth bool `json:"basic_auth,omitempty"`
}

// OAuthTokenCall describes a vendor-specific token request that isn't
// the RFC 6749 form POST — a follow-up exchange or a non-standard
// refresh. Declarative rather than per-slug Go: Threads needs byte-
// identical handling to Instagram, and the provider-auth file already
// shows where per-slug special-casing leads.
type OAuthTokenCall struct {
	// URL is the full endpoint. Required.
	URL string `json:"url"`
	// Method defaults to GET — both Instagram calls are GETs, unlike the
	// standard grant.
	Method string `json:"method,omitempty"`
	// Params are extra query/form values, typically the vendor's
	// grant_type (ig_exchange_token, ig_refresh_token, th_refresh_token).
	Params map[string]string `json:"params,omitempty"`
	// SendClientSecret must be per-call, not per-app: Instagram's
	// long-lived exchange requires client_secret and its refresh call
	// rejects it.
	SendClientSecret bool `json:"send_client_secret,omitempty"`
	// Credential names the credential sent as access_token. Defaults to
	// "access_token" — the refresh call re-presents the current token
	// rather than a separate refresh_token.
	Credential string `json:"credential,omitempty"`
}

type AppToolDef struct {
	PublicRead  bool              `json:"public_read,omitempty"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Method      string            `json:"method"`
	BaseURL     string            `json:"base_url,omitempty"`
	Path        string            `json:"path"`
	Headers     map[string]string `json:"headers,omitempty"`
	// MCPTool names a tool on a stateless MCP endpoint. Auth body params become tool arguments.
	MCPTool string `json:"mcp_tool,omitempty"`
	// OmitAuthHeaders removes selected app-level auth headers for this tool.
	// Presigned upload URLs authenticate in their query string and reject a
	// forwarded provider Authorization header.
	OmitAuthHeaders []string       `json:"omit_auth_headers,omitempty"`
	InputSchema     map[string]any `json:"input_schema"`
	// BodyNone suppresses request body construction, including auth body fields,
	// for zero-byte probes and signed endpoints. URL and header handling remain
	// unchanged. Mirrors AppToolTemplate.body_none in the TypeScript runner.
	BodyNone bool `json:"body_none,omitempty"`
	// Names of input fields that should be sent as URL query string
	// parameters instead of being folded into the request body. Required
	// for APIs that mix query+body on POST/PUT/PATCH (e.g. Google Sheets'
	// values:append puts valueInputOption in the URL but the ValueRange
	// object in the body). Without this, executeIntegrationTool sends
	// every non-path field as body content and the API rejects the
	// request — google-sheets.write_range / append_rows were broken
	// before this field existed on the Go side. Mirrors the same field
	// in @apteva/integrations/src/types.ts AppToolTemplate.
	QueryParams []string `json:"query_params,omitempty"`
	// QueryParamAliases maps a friendly input field name to a different
	// provider query-string key. Use this when the agent-facing schema should
	// stay consistent but the upstream API uses an odd name, e.g. Bunny Stream
	// list_videos accepts input collectionId but requires query key collection.
	QueryParamAliases map[string]string `json:"query_param_aliases,omitempty"`
	// Optional per-input array encoding; omitted fields retain repeated keys.
	QueryParamSerialization map[string]string `json:"query_param_serialization,omitempty"`
	// RateLimit optionally paces requests per app/tool/credential and retries
	// only explicitly declared transport statuses or provider error codes.
	RateLimit *ToolRateLimitDef `json:"rate_limit,omitempty"`
	// ContinuationURLParam names an input field containing an opaque absolute
	// next-page URL returned by the provider. The executor requires the same
	// scheme and host as the resolved tool base URL before following it.
	ContinuationURLParam string `json:"continuation_url_param,omitempty"`
	// HostnameParam names an input that becomes one DNS label in the host of
	// an https base_url written as "https://{name}.example.com" (RunPod's
	// per-endpoint hosts). The value is validated, kept out of the request
	// body and query, and the call neither follows redirects nor skips the
	// dial guard for user-chosen hosts.
	HostnameParam string `json:"hostname_param,omitempty"`
	// HeaderParams maps agent-facing input names to upstream HTTP header
	// names. Values are copied from the input and excluded from the normal
	// request body/query. Fish Audio uses this for its required model header.
	HeaderParams map[string]string `json:"header_params,omitempty"`
	// HeaderTransforms builds request headers from multiple agent-facing
	// inputs and keeps those inputs out of the normal query/body. The
	// byte_range transform emits an RFC 7233 Range header.
	HeaderTransforms []HeaderTransformDef `json:"header_transforms,omitempty"`
	ResponsePath     *string              `json:"response_path,omitempty"`
	// ResponseError detects provider-level failures carried inside an HTTP
	// success response. GraphQL is the first supported envelope: a non-empty
	// configured errors/userErrors array makes ExecuteResult.Success false
	// before response_path extracts the success payload.
	ResponseError *ResponseErrorDef `json:"response_error,omitempty"`

	// MockResponse is the curated, real-shaped reply returned for this tool
	// when it runs inside a test Environment and no per-environment fixture/cassette
	// matches — so the agent gets a faithful response and the real API is
	// never hit. Shipped in the catalog JSON (`mock_response`). Consumed by
	// the environment branch of executeIntegrationTool.
	MockResponse json.RawMessage `json:"mock_response,omitempty"`

	// ResponseOmit declares JSON paths in the tool's response that
	// should be stripped before the agent sees them. Use `.` to
	// descend into objects and `[]` to step into every element of an
	// array. Intended for upstream APIs that return huge redundant
	// metadata (per-word timestamps, full re-serialisations of the
	// same text, model info, etc) that would otherwise blow the
	// agent's context window. Unmatched paths are silent no-ops.
	//
	// Examples:
	//   "metadata.model_info"
	//   "results.channels[].alternatives[].words"
	//   "results.utterances"
	ResponseOmit []string `json:"response_omit,omitempty"`

	// TimeoutMS overrides the default 30s HTTP client timeout for this
	// tool's upstream call. Set on tools that legitimately take longer
	// than 30s on the wire — image generation (gpt-image-2 medium ~30–60s,
	// hd ~90s+), video generation, transcription of long audio, etc.
	// Capped at 600s server-side to keep a single tool call from holding
	// a connection open indefinitely. Zero / unset → 30s default.
	TimeoutMS int `json:"timeout_ms,omitempty"`
	// MaxTimeoutMS is the upper bound for a caller's optional
	// _apteva.timeout_ms override. The platform hard cap is 600s.
	MaxTimeoutMS int `json:"max_timeout_ms,omitempty"`
	// Public marks a read that needs no credentials on an integration
	// whose other tools do. Apps may run it by slug, without a
	// connection (integration_public_execute.go). Integrations whose
	// auth types include "none" are public as a whole.
	Public bool `json:"public,omitempty"`

	// BodyInput names a single input field whose value carries the raw
	// request body. Required for endpoints that take binary content
	// (S3 PutObject, Cloudinary upload, R2 PutObject, etc.) — without
	// this the runner JSON-marshals every input into a single body map
	// and the upstream rejects the request.
	//
	// When set, the named field's value is sent as the request body
	// verbatim (string → bytes; []byte passed through; numbers/bool
	// stringified). Other inputs follow the normal rules: path-template
	// substitution for path fields, query string for tool-declared
	// query_params, request headers via header_input (future). Any
	// remaining inputs are silently dropped — they have nowhere to go
	// once the body slot is taken by binary content.
	//
	// The integration JSON should also declare a Content-Type header
	// (often application/octet-stream) since the runner's "default
	// json" content-type assumption is bypassed.
	BodyInput string `json:"body_input,omitempty"`

	// BodyBinaryParam names an input field carrying a runtime binary envelope:
	// { "_binary": true, "base64": "...", "mimeType": "image/png" }.
	// The decoded bytes are sent as the entire request body, and the
	// envelope's mimeType becomes Content-Type. This mirrors
	// @apteva/integrations/src/types.ts AppToolTemplate.body_binary_param
	// and is used by catalog tools such as YouTube thumbnails.set.
	BodyBinaryParam string `json:"body_binary_param,omitempty"`

	// BodyRoot names a single input field whose value becomes the ENTIRE
	// JSON request body, verbatim, instead of the default "marshal all
	// remaining input fields into a flat JSON object". Use for endpoints
	// whose body is a top-level JSON array (or any non-object JSON value)
	// rather than an object — e.g. IONOS DNS create-records
	// (POST /zones/{id}/records) takes a bare array of record objects.
	//
	// When set and the named field is present in input, the field's value
	// is json.Marshal'd and sent as the body with Content-Type
	// application/json; path-template fields and tool-declared query_params
	// are still peeled off the URL first, and any other remaining inputs
	// are dropped (the body slot is taken). Differs from BodyInput, which
	// sends raw/binary bytes; BodyRoot sends structured JSON. Mirrors the
	// same field in @apteva/integrations/src/types.ts AppToolTemplate.
	BodyRoot string `json:"body_root_param,omitempty"`

	// MultipartForm declares a multipart/form-data request. FileFields maps
	// input field names to upstream form field names, and FieldNames lists
	// scalar inputs to send as ordinary form fields. File values may be raw
	// strings, base64 strings, or data URLs.
	MultipartForm *MultipartFormDef `json:"multipart_form,omitempty"`

	// RequestTransform rewrites friendly tool inputs into provider-specific
	// request bodies before the default JSON/form body path runs. It keeps
	// agent-facing schemas simple for APIs that need encoded MIME, nested
	// JSON wrappers, or encoded payload fields.
	RequestTransform *RequestTransformDef `json:"request_transform,omitempty"`

	// ResponseTransform rewrites provider-specific responses into
	// agent-friendly output after response_path and before response_omit.
	ResponseTransform *ResponseTransformDef `json:"response_transform,omitempty"`
	// ResponseHeaderFields maps only catalog-declared upstream headers into JSON,
	// including async operation handles returned with an empty HTTP 202 body.
	ResponseHeaderFields map[string]string `json:"response_header_fields,omitempty"`
	// Preserve successful downloads as binary envelopes regardless of their MIME type.
	ResponseType string `json:"response_type,omitempty"`

	// Signing overrides the app-level auth.signers[] chain for this
	// specific tool. Use when most endpoints share one auth flavor but
	// a handful need extra work — e.g. Polymarket's CLOB reads with
	// just L2 HMAC vs create_order which additionally needs EIP-712
	// typed-data signing of the order body.
	//
	// Set Signing.Signers to an empty slice (not nil) to suppress all
	// signing for this tool — useful for public endpoints inside an
	// otherwise-authenticated app catalog entry.
	Signing *ToolSigningConfig `json:"signing,omitempty"`

	ExternalFetchInputs []ExternalFetchInput `json:"external_fetch_inputs,omitempty"`
}

// ResponseErrorDef describes semantic errors embedded in a successful HTTP
// response. Paths use the same dot notation as response_path. For GraphQL,
// Paths defaults to ["errors"] when omitted.
type ResponseErrorDef struct {
	Type             string   `json:"type"`
	Paths            []string `json:"paths,omitempty"`
	CodePath         string   `json:"code_path,omitempty"`
	SuccessCodes     []any    `json:"success_codes,omitempty"`
	FailureFlagPaths []string `json:"failure_flag_paths,omitempty"`
	MessagePath      string   `json:"message_path,omitempty"`
}

type ToolRateLimitDef struct {
	MinIntervalMS   int   `json:"min_interval_ms"`
	MaxRetries      int   `json:"max_retries,omitempty"`
	RetryStatuses   []int `json:"retry_statuses,omitempty"`
	RetryErrorCodes []any `json:"retry_error_codes,omitempty"`
}

type MultipartFormDef struct {
	FileFields map[string]string `json:"file_fields,omitempty"`
	FieldNames []string          `json:"field_names,omitempty"`
	// RepeatFields lists text fields whose array values should be emitted as
	// repeated multipart parts instead of one JSON-encoded value.
	RepeatFields []string `json:"repeat_fields,omitempty"`
}

type HeaderTransformDef struct {
	Type       string `json:"type"`
	Header     string `json:"header,omitempty"`
	StartParam string `json:"start_param"`
	EndParam   string `json:"end_param,omitempty"`
}

type RequestTransformDef struct {
	Type          string                         `json:"type"`
	Output        string                         `json:"output,omitempty"`
	Target        string                         `json:"target,omitempty"`
	Encoding      string                         `json:"encoding,omitempty"`
	Source        string                         `json:"source,omitempty"`
	Fields        []string                       `json:"fields,omitempty"`
	Constants     map[string]any                 `json:"constants,omitempty"`
	AsArray       bool                           `json:"as_array,omitempty"`
	IncludeFields map[string]string              `json:"include_fields,omitempty"`
	ResourceType  string                         `json:"resource_type,omitempty"`
	IDField       string                         `json:"id_field,omitempty"`
	Attributes    []string                       `json:"attributes,omitempty"`
	Relationships map[string]JSONAPIRelationship `json:"relationships,omitempty"`
}

type JSONAPIRelationship struct {
	Source       string `json:"source"`
	ResourceType string `json:"resource_type"`
	Many         bool   `json:"many,omitempty"`
}

type ResponseTransformDef struct {
	Type            string            `json:"type"`
	Source          string            `json:"source,omitempty"`
	Target          string            `json:"target,omitempty"`
	Encoding        string            `json:"encoding,omitempty"`
	MimeType        string            `json:"mime_type,omitempty"`
	MimeTypeParam   string            `json:"mime_type_param,omitempty"`
	Fields          map[string]string `json:"fields,omitempty"`
	BodyModeParam   string            `json:"body_mode_param,omitempty"`
	MaxCharsParam   string            `json:"max_chars_param,omitempty"`
	DefaultBodyMode string            `json:"default_body_mode,omitempty"`
	DefaultMaxChars int               `json:"default_max_chars,omitempty"`
	MaxCharsLimit   int               `json:"max_chars_limit,omitempty"`
}

// ToolSigningConfig — per-tool override of the app-level signer chain.
// When present, replaces auth.signers[] for this tool (does not merge).
type ToolSigningConfig struct {
	Signers []SignerSpec `json:"signers"`
}

// AppSummary is a lightweight version for catalog listing
type AppSummary struct {
	Slug          string            `json:"slug"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Logo          *string           `json:"logo"`
	Categories    []string          `json:"categories"`
	AuthTypes     []string          `json:"auth_types"`
	ToolCount     int               `json:"tool_count"`
	HasWebhooks   bool              `json:"has_webhooks"`
	WebhookEvents []AppWebhookEvent `json:"webhook_events,omitempty"`
	// Kind = "rest" (default) or "remote_mcp". Surfaced so the catalog
	// UI can render a "hosted MCP" badge alongside a REST entry with
	// the same brand (e.g. `hubspot` and `hubspot-mcp`). Empty for
	// legacy entries — UI should treat empty as "rest".
	Kind string `json:"kind,omitempty"`
}

// --- App Catalog ---

type AppCatalog struct {
	mu   sync.RWMutex
	apps map[string]*AppTemplate
	// Aggregated by credential_group.id → metadata + member app slugs.
	// Rebuilt on every LoadFromDir/Register call. Empty when no app in
	// the catalog declares `credential_group`.
	groups map[string]*catalogGroup

	// Set only by LoadFromFSOnDemand (the catalog built into the binary):
	// entries in index are parsed from source when Get asks for them and
	// kept in cache. apps then holds only the entries kept whole. A slug is
	// in apps or in index, never both.
	source fs.FS
	index  map[string]*catalogIndexEntry
	cache  *catalogDefinitionCache

	// A deferred catalog loads on first use; see newDeferredCatalog.
	deferred     func() *AppCatalog
	deferredOnce sync.Once
}

type catalogGroup struct {
	Meta    CredentialGroup
	Members []string // app slugs participating in the group
}

// GroupSummary is the catalog-surface view of a suite (for the UI).
type GroupSummary struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	Logo            *string              `json:"logo,omitempty"`
	Description     string               `json:"description,omitempty"`
	Members         []GroupMemberSummary `json:"members"`
	HasAccountScope bool                 `json:"has_account_scope"`
	HasProjectScope bool                 `json:"has_project_scope"`
}

type GroupMemberSummary struct {
	Slug      string  `json:"slug"`
	Name      string  `json:"name"`
	ToolCount int     `json:"tool_count"`
	Logo      *string `json:"logo,omitempty"`
}

func NewAppCatalog() *AppCatalog {
	return &AppCatalog{apps: make(map[string]*AppTemplate), groups: make(map[string]*catalogGroup)}
}

// loadCatalog fills the catalog the way a running server and its helper
// processes must agree on: from dir when one is given and holds entries,
// otherwise from the copy built into the binary. A server that booted from
// the built-in copy has no directory, and an empty path must never be read
// as "the current directory".
func loadCatalog(c *AppCatalog, dir string) (source string, err error) {
	if strings.TrimSpace(dir) != "" {
		if err := c.LoadFromDir(dir); err != nil {
			return "", err
		}
		if c.Count() > 0 {
			return dir, nil
		}
	}
	if _, err := c.LoadFromFSOnDemand(integrationsCatalogEmbeddedFS); err != nil {
		return "", err
	}
	return "embedded (binary)", nil
}

// loadCatalogForSubprocess is loadCatalog for the stdio helper processes,
// which get the directory from APPS_DIR and, in a source checkout, fall
// back to the sibling integrations repo before the built-in copy.
func loadCatalogForSubprocess() *AppCatalog {
	c := NewAppCatalog()
	dir := strings.TrimSpace(os.Getenv("APPS_DIR"))
	if dir == "" {
		dataDir := os.Getenv("DATA_DIR")
		if dataDir == "" {
			dataDir = "data"
		}
		dev := filepath.Join(dataDir, "..", "..", "integrations", "src", "apps")
		if info, err := os.Stat(dev); err == nil && info.IsDir() {
			dir = dev
		}
	}
	if _, err := loadCatalog(c, dir); err != nil {
		log.Printf("[CATALOG] load failed: %v", err)
	}
	return c
}

// loadCatalogEntryForSubprocess returns one definition for a helper process
// that serves a single integration. When the catalog is the built-in copy and
// the entry sits in the file named after its slug (true of every entry
// today), only that file is read. Anything else falls back to the full
// catalog lookup, so the answer is always the one Get would give.
func loadCatalogEntryForSubprocess(slug string) *AppTemplate {
	if strings.TrimSpace(os.Getenv("APPS_DIR")) == "" && slug != "" && !strings.ContainsAny(slug, `/\`) {
		dataDir := os.Getenv("DATA_DIR")
		if dataDir == "" {
			dataDir = "data"
		}
		dev := filepath.Join(dataDir, "..", "..", "integrations", "src", "apps")
		if info, err := os.Stat(dev); err != nil || !info.IsDir() {
			if data, err := fs.ReadFile(integrationsCatalogEmbeddedFS, slug+".json"); err == nil {
				var app AppTemplate
				if json.Unmarshal(data, &app) == nil && app.Slug == slug {
					return &app
				}
			}
		}
	}
	return loadCatalogForSubprocess().Get(slug)
}

// replaceWith swaps in the entries of a catalog loaded elsewhere.
func (c *AppCatalog) replaceWith(next *AppCatalog) {
	// Entries, groups, index, source and cache move together: a definition
	// cached from the old source must never answer for the new one.
	next.mu.RLock()
	apps, groups := next.apps, next.groups
	source, index, cache := next.source, next.index, next.cache
	next.mu.RUnlock()
	c.mu.Lock()
	c.apps, c.groups = apps, groups
	c.source, c.index, c.cache = source, index, cache
	c.mu.Unlock()
}

func (c *AppCatalog) LoadFromDir(dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Full reload: wipe before rebuilding so stale entries from a
	// previously-loaded dir don't survive a swap.
	c.apps = make(map[string]*AppTemplate)
	c.groups = make(map[string]*catalogGroup)
	c.source, c.index, c.cache = nil, nil, nil

	for _, f := range files {
		// Skip index.ts etc
		if !strings.HasSuffix(f, ".json") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			log.Printf("[CATALOG] skipped %s: %v", filepath.Base(f), err)
			continue
		}
		var app AppTemplate
		if err := json.Unmarshal(data, &app); err != nil {
			log.Printf("[CATALOG] skipped %s: invalid JSON: %v", filepath.Base(f), err)
			continue
		}
		if app.Slug == "" {
			log.Printf("[CATALOG] skipped %s: no slug", filepath.Base(f))
			continue
		}
		c.apps[app.Slug] = &app

		// Aggregate into the group map when this app opts into a suite.
		// First app declaring the group seeds its metadata (name, logo,
		// description, discovery). Subsequent members just append.
		if app.CredentialGroup != nil && app.CredentialGroup.ID != "" {
			gid := app.CredentialGroup.ID
			g, ok := c.groups[gid]
			if !ok {
				g = &catalogGroup{Meta: *app.CredentialGroup}
				// Inherit discovery from the first member that
				// declares it (templates usually duplicate it — we
				// only need it once).
				c.groups[gid] = g
			}
			if g.Meta.Discovery == nil && app.CredentialGroup.Discovery != nil {
				g.Meta.Discovery = app.CredentialGroup.Discovery
			}
			g.Members = append(g.Members, app.Slug)
		}
	}

	return nil
}

// LoadFromFS is the fs.FS-shaped sibling of LoadFromDir, used by
// the boot path to read the embedded integrations-catalog/ tree
// out of the apteva-server binary. Same semantics as LoadFromDir
// (full reload, populate apps + groups maps), just sourced from
// an io/fs.FS so we can swap in embed.FS without rewriting the
// loader. Returns the count of apps loaded so the caller can
// decide whether to fall through to the disk / GitHub paths.
func (c *AppCatalog) LoadFromFS(fsys fs.FS) (int, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return 0, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.apps = make(map[string]*AppTemplate)
	c.groups = make(map[string]*catalogGroup)
	c.source, c.index, c.cache = nil, nil, nil

	count := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			log.Printf("[CATALOG] skipped %s: %v", name, err)
			continue
		}
		var app AppTemplate
		if err := json.Unmarshal(data, &app); err != nil {
			log.Printf("[CATALOG] skipped %s: invalid JSON: %v", name, err)
			continue
		}
		if app.Slug == "" {
			log.Printf("[CATALOG] skipped %s: no slug", name)
			continue
		}
		c.apps[app.Slug] = &app
		count++
		if app.CredentialGroup != nil && app.CredentialGroup.ID != "" {
			gid := app.CredentialGroup.ID
			g, ok := c.groups[gid]
			if !ok {
				g = &catalogGroup{Meta: *app.CredentialGroup}
				c.groups[gid] = g
			}
			if g.Meta.Discovery == nil && app.CredentialGroup.Discovery != nil {
				g.Meta.Discovery = app.CredentialGroup.Discovery
			}
			g.Members = append(g.Members, app.Slug)
		}
	}
	return count, nil
}

func (c *AppCatalog) Register(app *AppTemplate) {
	c.ensure()
	c.mu.Lock()
	c.apps[app.Slug] = app
	// A registered entry replaces an indexed one of the same slug.
	if _, indexed := c.index[app.Slug]; indexed {
		delete(c.index, app.Slug)
		c.cache.drop(app.Slug)
	}
	if app.CredentialGroup != nil && app.CredentialGroup.ID != "" {
		gid := app.CredentialGroup.ID
		g, ok := c.groups[gid]
		if !ok {
			g = &catalogGroup{Meta: *app.CredentialGroup}
			c.groups[gid] = g
		}
		if g.Meta.Discovery == nil && app.CredentialGroup.Discovery != nil {
			g.Meta.Discovery = app.CredentialGroup.Discovery
		}
		g.Members = append(g.Members, app.Slug)
	}
	c.mu.Unlock()
}

// GetGroup returns the metadata + member list for a credential group,
// or nil if no app in the catalog participates in it.
func (c *AppCatalog) GetGroup(id string) *catalogGroup {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.groups[id]
}

// ListGroups returns a stable-sorted summary of every credential group
// represented in the catalog.
func (c *AppCatalog) ListGroups() []GroupSummary {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]GroupSummary, 0, len(c.groups))
	for _, g := range c.groups {
		s := GroupSummary{
			ID:          g.Meta.ID,
			Name:        g.Meta.Name,
			Logo:        g.Meta.Logo,
			Description: g.Meta.Description,
		}
		for _, slug := range g.Members {
			app := c.apps[slug]
			if app == nil {
				// Not parsed: the index has what a member row needs.
				if entry := c.index[slug]; entry != nil {
					s.Members = append(s.Members, GroupMemberSummary{
						Slug:      entry.Summary.Slug,
						Name:      entry.Summary.Name,
						ToolCount: entry.Summary.ToolCount,
						Logo:      entry.Summary.Logo,
					})
					s.HasAccountScope = s.HasAccountScope || entry.HasAccountScope
					s.HasProjectScope = s.HasProjectScope || entry.HasProjectScope
				}
				continue
			}
			s.Members = append(s.Members, GroupMemberSummary{
				Slug:      app.Slug,
				Name:      app.Name,
				ToolCount: len(app.Tools),
				Logo:      app.Logo,
			})
			if app.Scopes != nil {
				if app.Scopes.Account != nil {
					s.HasAccountScope = true
				}
				if app.Scopes.Project != nil {
					s.HasProjectScope = true
				}
			}
		}
		sort.Slice(s.Members, func(i, j int) bool { return s.Members[i].Name < s.Members[j].Name })
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// appInGroup returns true when `slug` is a member of any credential
// group — used to hide members from the flat catalog (the group card
// is shown instead). Read lock must not be held by the caller.
func (c *AppCatalog) appInGroup(slug string) bool {
	for _, g := range c.groups {
		for _, m := range g.Members {
			if m == slug {
				return true
			}
		}
	}
	return false
}

// Get returns the definition for slug, or nil. Treat the result as read-only:
// the same pointer is shared by every caller.
func (c *AppCatalog) Get(slug string) *AppTemplate {
	c.ensure()
	c.mu.RLock()
	app := c.apps[slug]
	entry := c.index[slug]
	source, cache := c.source, c.cache
	c.mu.RUnlock()
	if app != nil || entry == nil {
		return app
	}
	return cache.load(source, slug, entry)
}

func (c *AppCatalog) List() []AppSummary {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()

	var summaries []AppSummary
	for _, app := range c.apps {
		summaries = append(summaries, summarizeApp(app))
	}
	for _, entry := range c.index {
		summaries = append(summaries, entry.Summary)
	}
	sortSummaries(summaries)
	return summaries
}

// ListUngrouped returns catalog entries that are NOT members of any
// credential group. For the dashboard: grouped apps surface as their
// suite card instead.
func (c *AppCatalog) ListUngrouped() []AppSummary {
	all := c.List()
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]AppSummary, 0, len(all))
	for _, s := range all {
		inGroup := false
		for _, g := range c.groups {
			for _, m := range g.Members {
				if m == s.Slug {
					inGroup = true
					break
				}
			}
			if inGroup {
				break
			}
		}
		if !inGroup {
			out = append(out, s)
		}
	}
	return out
}

func (c *AppCatalog) Search(query string) []AppSummary {
	q := strings.ToLower(query)
	all := c.List()
	if q == "" {
		return all
	}
	var results []AppSummary
	for _, s := range all {
		if strings.Contains(strings.ToLower(s.Name), q) ||
			strings.Contains(strings.ToLower(s.Description), q) ||
			strings.Contains(strings.ToLower(s.Slug), q) {
			results = append(results, s)
		}
		if len(results) == 0 {
			for _, cat := range s.Categories {
				if strings.Contains(strings.ToLower(cat), q) {
					results = append(results, s)
					break
				}
			}
		}
	}
	return results
}

func (c *AppCatalog) Count() int {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.apps) + len(c.index)
}

// --- HTTP Handlers ---

// GET /integrations/catalog?q=search
//
// When `group=1` is passed, omits apps that are members of a
// credential group so the dashboard can render one card per suite
// (the group details come from /integrations/groups). When omitted
// the legacy flat list is returned, for backwards compatibility with
// clients that don't know about groups yet.
func (s *Server) handleListCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}

	// ?runtime_role=llm — only catalog apps that can back an agent
	// runtime. Onboarding needs this filter server-side: the catalog is
	// 600+ entries and the "ai" category is far too broad to stand in for
	// it (62 apps carry that tag, most of them ordinary integrations).
	// Returns RuntimeCatalogEntry rather than AppSummary because a
	// credential form needs auth types and credential fields.
	if role := r.URL.Query().Get("runtime_role"); role != "" {
		entries := s.runtimeCatalogForRole(role)
		if entries == nil {
			entries = []RuntimeCatalogEntry{}
		}
		writeJSON(w, entries)
		return
	}

	q := r.URL.Query().Get("q")
	group := r.URL.Query().Get("group")
	var apps []AppSummary
	if q != "" {
		apps = s.catalog.Search(q)
	} else if group == "1" || group == "true" {
		apps = s.catalog.ListUngrouped()
	} else {
		apps = s.catalog.List()
	}
	if apps == nil {
		apps = []AppSummary{}
	}
	writeJSON(w, apps)
}

// GET /integrations/groups
// Returns every credential group represented in the catalog plus
// their member apps. The dashboard uses this to render suite cards.
func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, s.catalog.ListGroups())
}

// GET /integrations/groups/:id
func (s *Server) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/integrations/groups/")
	id = strings.TrimSuffix(id, "/")
	if id == "" {
		http.Error(w, "group id required", http.StatusBadRequest)
		return
	}
	g := s.catalog.GetGroup(id)
	if g == nil {
		http.Error(w, "group not found", http.StatusNotFound)
		return
	}
	// Return the summary shape the dashboard expects + the discovery
	// config + the two account/project scope credential_fields lists
	// (pick from any member — they're validated identical at load).
	sum := GroupSummary{
		ID: g.Meta.ID, Name: g.Meta.Name, Logo: g.Meta.Logo,
		Description: g.Meta.Description,
	}
	var accountScope, projectScope *AppScope
	for _, slug := range g.Members {
		app := s.catalog.Get(slug)
		if app == nil {
			continue
		}
		sum.Members = append(sum.Members, GroupMemberSummary{
			Slug: app.Slug, Name: app.Name, ToolCount: len(app.Tools), Logo: app.Logo,
		})
		if app.Scopes != nil {
			if accountScope == nil && app.Scopes.Account != nil {
				accountScope = app.Scopes.Account
				sum.HasAccountScope = true
			}
			if projectScope == nil && app.Scopes.Project != nil {
				projectScope = app.Scopes.Project
				sum.HasProjectScope = true
			}
		}
	}
	sort.Slice(sum.Members, func(i, j int) bool { return sum.Members[i].Name < sum.Members[j].Name })

	writeJSON(w, map[string]any{
		"summary":       sum,
		"discovery":     g.Meta.Discovery,
		"account_scope": accountScope,
		"project_scope": projectScope,
	})
}

// GET /integrations/catalog/:slug
func (s *Server) handleGetCatalogApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}

	slug := strings.TrimPrefix(r.URL.Path, "/integrations/catalog/")
	app := s.catalog.Get(slug)
	if app == nil {
		http.Error(w, "app not found", http.StatusNotFound)
		return
	}
	writeJSON(w, app)
}

// --- Template resolution for HTTP execution ---

// credAliases groups credential field names that should all resolve to
// the same value. Within a group, the first non-empty value found in the
// credentials map is mirrored under every other name in the group, so a
// template using {{token}} works whether the credential blob has
// `token`, `access_token`, `accessToken`, `bearer_token`, etc.
//
// This is what fixes 48 templates that ship with cred field names like
// `accessToken`, `apiToken`, `authToken`, `apikey`, etc. and headers
// using `{{token}}` or `{{api_key}}`. Without normalization the literal
// substitution would leave the placeholder unresolved → 401 on every
// outbound call.
var credAliases = [][]string{
	// Bearer access tokens — the canonical "API access" credential.
	// Anything in this group becomes available under all other names.
	{"access_token", "accessToken", "token", "bearer_token", "auth_token", "authToken"},
	// API keys — same idea, plus the camelCase variants we keep seeing.
	{"api_key", "apiKey", "apikey", "api_token", "apiToken", "x_api_key", "streamApiKey"},
	// Refresh tokens
	{"refresh_token", "refreshToken"},
	// Token metadata
	{"token_type", "tokenType"},
	{"expires_in", "expiresIn"},
	// OAuth client identity (mostly internal but template authors sometimes
	// reference these in custom auth flows)
	{"client_id", "clientId"},
	{"client_secret", "clientSecret"},
}

// normalizeCredentials returns a copy of the credentials map with every
// alias group filled in from the first non-empty member found. Order
// inside each group is significant — earlier names are preferred as the
// canonical value source.
func normalizeCredentials(c map[string]string) map[string]string {
	out := make(map[string]string, len(c)*2)
	for k, v := range c {
		out[k] = v
	}
	for _, group := range credAliases {
		var val string
		for _, name := range group {
			if v, ok := out[name]; ok && v != "" {
				val = v
				break
			}
		}
		if val == "" {
			continue
		}
		for _, name := range group {
			if existing, ok := out[name]; !ok || existing == "" {
				out[name] = val
			}
		}
	}
	// Derived credentials. basic_auth is base64(username:password) for
	// HTTP Basic auth — Twilio uses (account_sid, auth_token); generic
	// Basic users put (username, password) in their connection.
	// Computed once here so auth.headers can declare a clean
	// "Basic {{basic_auth}}" template without runner-internal hooks.
	if out["basic_auth"] == "" {
		user, pass := basicAuthPair(out)
		if user != "" {
			out["basic_auth"] = base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		}
	}
	return out
}

// basicAuthPair picks the (username, password) pair for HTTP Basic
// auth from a credential map. Recognises the conventional pairings
// used by the catalog today; integrations that need a different
// pairing can declare them in their credential field names.
func basicAuthPair(c map[string]string) (user, pass string) {
	pairs := [][2]string{
		{"username", "password"},
		{"username", "application_password"}, // WordPress application passwords
		{"login", "password"},
		{"account_sid", "auth_token"},
		{"api_key", "api_secret"},
	}
	for _, p := range pairs {
		u := c[p[0]]
		v := c[p[1]]
		if u != "" && v != "" {
			return u, v
		}
	}
	if c["api_key"] != "" {
		return c["api_key"], ""
	}
	return "", ""
}

func resolveTemplate(template string, credentials map[string]string) string {
	norm := normalizeCredentials(credentials)
	result := template
	for key, val := range norm {
		result = strings.ReplaceAll(result, "{{"+key+"}}", val)
		result = strings.ReplaceAll(result, "{{credential."+key+"}}", val)
	}
	return result
}

// formEncode marshals body fields as application/x-www-form-urlencoded.
// Used when an integration declares Content-Type:
// application/x-www-form-urlencoded in auth.headers (Twilio, Stripe,
// etc.). Arrays of primitives become repeated key=value pairs, which
// is what Twilio expects for things like Tags / MediaUrl.
func formEncode(body map[string]any) string {
	values := url.Values{}
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		appendFormValue(values, k, body[k])
	}
	return values.Encode()
}

func appendFormValue(values url.Values, key string, v any) {
	switch x := v.(type) {
	case nil:
		return
	case map[string]any:
		keys := make([]string, 0, len(x))
		for child := range x {
			keys = append(keys, child)
		}
		sort.Strings(keys)
		for _, child := range keys {
			appendFormValue(values, key+"["+child+"]", x[child])
		}
	case map[string]string:
		keys := make([]string, 0, len(x))
		for child := range x {
			keys = append(keys, child)
		}
		sort.Strings(keys)
		for _, child := range keys {
			appendFormValue(values, key+"["+child+"]", x[child])
		}
	case []any:
		if formArrayNeedsIndexes(x) {
			for i, item := range x {
				appendFormValue(values, fmt.Sprintf("%s[%d]", key, i), item)
			}
			return
		}
		for _, item := range x {
			appendFormValue(values, key, item)
		}
	case []string:
		for _, item := range x {
			appendFormValue(values, key, item)
		}
	case []int:
		for _, item := range x {
			appendFormValue(values, key, item)
		}
	case []float64:
		for _, item := range x {
			appendFormValue(values, key, item)
		}
	case []bool:
		for _, item := range x {
			appendFormValue(values, key, item)
		}
	default:
		values.Add(key, fmt.Sprintf("%v", v))
	}
}

func formArrayNeedsIndexes(items []any) bool {
	for _, item := range items {
		switch item.(type) {
		case map[string]any, map[string]string, []any:
			return true
		}
	}
	return false
}

func buildURL(baseURL, path string, input map[string]any) string {
	resolved := path
	for key, val := range input {
		placeholder := "{" + key + "}"
		if strings.Contains(resolved, placeholder) {
			resolved = replaceURLPathParam(resolved, placeholder, formatURLPathParamValue(val))
		}
	}
	// If the resolved path is itself absolute, treat it as the full URL
	// and skip baseURL concatenation. Used by tools whose endpoint lives
	// on a different host than the integration's primary base_url —
	// YouTube's resumable-upload init at googleapis.com/upload/youtube/v3
	// (vs the read API at googleapis.com/youtube/v3), Pinecone's per-
	// index data plane at {index_host}, etc. Detected post-substitution
	// so {{credential.host}}-style hostname injection still works.
	if strings.HasPrefix(resolved, "http://") || strings.HasPrefix(resolved, "https://") {
		return resolved
	}
	return baseURL + resolved
}

func validateContinuationURL(raw, resolvedBase string) (string, error) {
	candidate, err := url.Parse(raw)
	if err != nil || !candidate.IsAbs() || candidate.Host == "" {
		return "", fmt.Errorf("continuation URL must be absolute")
	}
	base, err := url.Parse(resolvedBase)
	if err != nil || !base.IsAbs() || base.Host == "" {
		return "", fmt.Errorf("invalid integration base URL")
	}
	if (candidate.Scheme != "https" && candidate.Scheme != "http") ||
		!strings.EqualFold(candidate.Scheme, base.Scheme) ||
		!strings.EqualFold(candidate.Host, base.Host) {
		return "", fmt.Errorf("continuation URL must use the integration API origin")
	}
	return candidate.String(), nil
}

func replaceURLPathParam(path, placeholder, value string) string {
	// Full-URL passthrough: tools like Gemini's download_video declare
	// path="{videoUrl}" and expect the input to become the complete
	// request URL, not an escaped path segment.
	if path == placeholder && (strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")) {
		return value
	}

	// Absolute URL host placeholders: Pinecone data-plane tools use
	// "https://{index_host}/..." where the placeholder is the authority,
	// so escaping dots/slashes would corrupt the host. Path placeholders
	// after the authority are still escaped below.
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		if idx := strings.Index(path, placeholder); idx >= 0 {
			schemeEnd := strings.Index(path, "://")
			firstPathSlash := -1
			if schemeEnd >= 0 {
				if rel := strings.Index(path[schemeEnd+3:], "/"); rel >= 0 {
					firstPathSlash = schemeEnd + 3 + rel
				}
			}
			if firstPathSlash < 0 || idx < firstPathSlash {
				return strings.ReplaceAll(path, placeholder, value)
			}
		}
	}

	return strings.ReplaceAll(path, placeholder, url.PathEscape(value))
}

func formatURLPathParamValue(value any) string {
	switch v := value.(type) {
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	default:
		return fmt.Sprintf("%v", value)
	}
}

// buildAuthQuery returns the auth credentials encoded as "k=v&k=v" with no
// leading separator. The caller is responsible for joining with "?" or "&"
// depending on whether the URL already has a query string — Namecheap and
// any other integration whose tool.path embeds "?Command=..." would otherwise
// produce a URL with two "?" separators, which standard parsers split on "&"
// and so swallow the first auth field into the preceding param's value.
func buildAuthQuery(queryParams map[string]string, credentials map[string]string) string {
	if len(queryParams) == 0 {
		return ""
	}
	var parts []string
	for key, tmpl := range queryParams {
		val := resolveTemplate(tmpl, credentials)
		// An unresolved placeholder means the credential was not
		// supplied (keyless calls): omit the parameter, as buildHeaders
		// does, rather than sending a literal "{{field}}".
		if val != "" && !strings.Contains(val, "{{") {
			parts = append(parts, key+"="+val)
		}
	}
	return strings.Join(parts, "&")
}

func buildAuthBodyParams(bodyParams map[string]string, credentials map[string]string) map[string]any {
	out := map[string]any{}
	for key, tmpl := range bodyParams {
		val := resolveTemplate(tmpl, credentials)
		if val != "" && !strings.Contains(val, "{{") {
			out[key] = val
		}
	}
	return out
}

func buildHeaders(authHeaders map[string]string, credentials map[string]string) map[string]string {
	headers := map[string]string{}
	for key, tmpl := range authHeaders {
		value := resolveTemplate(tmpl, credentials)
		// Optional credential-backed headers must disappear when their value
		// was not supplied. Sending a literal "{{field}}" is never useful and
		// breaks APIs such as Google Ads, where login-customer-id is optional.
		if value == "" || strings.Contains(value, "{{") {
			continue
		}
		headers[key] = value
	}
	return headers
}
