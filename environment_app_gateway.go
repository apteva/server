package main

// environment_app_gateway.go — the bridge that lets an in-environment agent core reach
// the environment's token-protected app sidecars.
//
// In-environment apps are real installs spawned with a per-install app token, so
// their /mcp requires that bearer. The agent core isn't app-sdk and can't add
// a per-server auth header (and we don't change core). So the agent's
// mcp_servers point here — a loopback reverse-proxy that looks up the
// in-environment install and injects its dev token before forwarding to the real
// sidecar. The server brokers the token; the agent never sees it.
//
// Path: /api/environment-app-gateway/<environmentID>/<app>/<tail...>
// (e.g. .../mcp). Loopback only; the (unguessable) environment id in the path is the credential,
// It is not behind authMiddleware so the
// spawned core can reach it.

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"

	sdk "github.com/apteva/app-sdk"
)

func (s *Server) handleEnvironmentAppGateway(w http.ResponseWriter, r *http.Request) {
	if !requestFromLoopback(r) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/environment-app-gateway/")
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		http.Error(w, "environment-app-gateway: need /<environmentID>[/agent-<id>]/<app>/<path>", http.StatusBadRequest)
		return
	}
	environmentID := parts[0]
	// Optional agent attribution segment: URLs minted per environment-agent
	// carry /agent-<id>/ so sidecars receive a Caller (a2a and other
	// caller-aware apps need it). The plain 2-segment form stays valid for
	// seeding and legacy callers — those run caller-less as before.
	var callerAgentID int64
	if strings.HasPrefix(parts[1], "agent-") {
		callerAgentID, _ = strconv.ParseInt(strings.TrimPrefix(parts[1], "agent-"), 10, 64)
		if len(parts) < 3 || callerAgentID <= 0 {
			http.Error(w, "environment-app-gateway: invalid agent segment", http.StatusBadRequest)
			return
		}
		rest = parts[0] + "/" + parts[2]
		parts = strings.SplitN(rest, "/", 3)
		if len(parts) < 2 || parts[1] == "" {
			http.Error(w, "environment-app-gateway: need /<environmentID>/agent-<id>/<app>/<path>", http.StatusBadRequest)
			return
		}
	}
	app := parts[1]
	tail := "/"
	if len(parts) == 3 {
		tail = "/" + parts[2]
	}
	if appControlTail(tail) {
		http.NotFound(w, r)
		return
	}
	environment, ok := s.environments.Get(environmentID)
	if !ok {
		http.Error(w, "environment not found: "+environmentID, http.StatusNotFound)
		return
	}
	inst, ok := environment.Install(app)
	if !ok {
		http.Error(w, "app not in environment: "+app, http.StatusNotFound)
		return
	}
	// The agent id is a server-owned path capability. Set it before extracting
	// Core's hidden tool metadata so the shared app gateway can mint trusted
	// thread-role and tool-call headers for runtime sidecars too.
	r.Header.Del("X-Apteva-Caller-Agent")
	if callerAgentID > 0 {
		r.Header.Set("X-Apteva-Caller-Agent", strconv.FormatInt(callerAgentID, 10))
	}
	if tail == "/mcp" && r.Method == http.MethodPost {
		if err := extractCallerThreadFromMCPRequest(r); err != nil {
			http.Error(w, "invalid MCP caller context: "+err.Error(), http.StatusBadRequest)
			return
		}
		if callerAgentID > 0 {
			manifest, err := s.loadInstallManifest(inst.InstallID)
			if err != nil {
				http.Error(w, "app permissions unavailable", http.StatusServiceUnavailable)
				return
			}
			if body, err := s.gateRequest(r, callerAgentID, appToolRules(inst.InstallID, app, manifest)); err != nil {
				writePlatformGatewayToolError(w, body, err)
				return
			}
		}
	}
	target, err := url.Parse(inst.SidecarURL)
	if err != nil {
		http.Error(w, "invalid sidecar url", http.StatusInternalServerError)
		return
	}
	token, err := s.appInstallToken(inst.InstallID)
	if err != nil {
		http.Error(w, "app credential unavailable", http.StatusServiceUnavailable)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	orig := proxy.Director
	proxy.Director = func(req *http.Request) {
		orig(req)
		req.URL.Path = tail
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Del("X-Apteva-Operator-ID")
		// Caller-agent identity is server-attributed from the URL segment.
		req.Header.Del("X-Apteva-Caller-Agent")
		req.Header.Del("X-Apteva-Project-ID")
		req.Header.Del("X-Apteva-MCP-Profile")
		if callerAgentID > 0 {
			req.Header.Set("X-Apteva-Caller-Agent", strconv.FormatInt(callerAgentID, 10))
			req.Header.Set("X-Apteva-Project-ID", environmentID)
		}
	}
	configureAppClientIP(proxy, r, token)
	s.serveObservedWebsocketProxy(proxy, w, r, websocketProxyMetadata{Proxy: "environment_app", App: inst.AppName, InstallID: inst.InstallID})
}

// environmentAppMCPURL is the mcp_servers URL an in-environment agent uses to reach a
// real (install-backed) app through the token-brokering gateway.
func (s *Server) environmentAppMCPURL(environmentID, app string) string {
	return fmt.Sprintf("http://127.0.0.1:%s/api/environment-app-gateway/%s/%s/mcp", s.port, environmentID, app)
}

// environmentAgentAppMCPURL is the per-agent variant: the agent segment lets
// the gateway attribute calls so sidecars receive an sdk.Caller.
func (s *Server) environmentAgentAppMCPURL(environmentID string, agentID int64, app string) string {
	return fmt.Sprintf("http://127.0.0.1:%s/api/environment-app-gateway/%s/agent-%d/%s/mcp", s.port, environmentID, agentID, app)
}

// handleEnvironmentAppPublicGateway exposes a runtime app's regular HTTP and
// WebSocket routes to local protocol fixtures. The runtime id is an unguessable
// capability and the route is loopback-only; app credentials stay server-side.
//
// Shape: /api/environment-app-public/<runtime>/api/apps/<app>[/_install/<id>]/...
func (s *Server) handleEnvironmentAppPublicGateway(w http.ResponseWriter, r *http.Request) {
	if !requestFromLoopback(r) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/environment-app-public/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	environment, ok := s.environments.Get(parts[0])
	if !ok {
		http.Error(w, "runtime not found", http.StatusNotFound)
		return
	}
	appPath := strings.TrimPrefix(parts[1], "api/apps/")
	appParts := strings.SplitN(appPath, "/", 2)
	if len(appParts) == 0 || appParts[0] == "" {
		http.NotFound(w, r)
		return
	}
	appName, err := url.PathUnescape(appParts[0])
	if err != nil {
		http.Error(w, "invalid app name", http.StatusBadRequest)
		return
	}
	inst, ok := environment.Install(appName)
	if !ok {
		http.Error(w, "app not in runtime", http.StatusNotFound)
		return
	}
	tail := "/"
	if len(appParts) == 2 {
		tail = "/" + appParts[1]
	}
	if strings.HasPrefix(tail, "/_install/") {
		installParts := strings.SplitN(strings.TrimPrefix(tail, "/_install/"), "/", 2)
		if len(installParts) == 0 || installParts[0] != strconv.FormatInt(inst.InstallID, 10) {
			http.Error(w, "runtime install mismatch", http.StatusNotFound)
			return
		}
		tail = "/"
		if len(installParts) == 2 {
			tail += installParts[1]
		}
	}
	if appControlTail(tail) {
		http.NotFound(w, r)
		return
	}
	s.proxyEnvironmentInstall(w, r, inst, tail)
}

// appControlTail reports whether an app path is under /_apteva/, the app's
// platform control routes (runtime control, integration simulation
// hand-offs). Only the server calls them, in-process; the gateways, which
// add the app's own credential, never forward them.
func appControlTail(tail string) bool {
	clean := path.Clean("/" + tail)
	return clean == "/_apteva" || strings.HasPrefix(clean, "/_apteva/")
}

func (s *Server) proxyEnvironmentInstall(w http.ResponseWriter, r *http.Request, inst *localInstall, tail string) {
	target, err := url.Parse(inst.SidecarURL)
	if err != nil {
		http.Error(w, "invalid sidecar url", http.StatusInternalServerError)
		return
	}
	token, err := s.appInstallToken(inst.InstallID)
	if err != nil {
		http.Error(w, "app credential unavailable", http.StatusServiceUnavailable)
		return
	}
	var entry *InstalledApp
	if s.installedApps != nil {
		entry = s.installedApps.Get(inst.InstallID)
	}
	public := appProxyRouteIsNoAuth(entry, tail, corsRequestedMethod(r))
	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.URL.Path = tail
		req.URL.RawPath = ""
		req.Header.Del("X-Apteva-App-Token")
		if public {
			// The app authenticates its own public caller. Keep its bearer
			// independent of the internal proxy credential.
			req.Header.Set("X-Apteva-App-Token", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Del("X-Apteva-Operator-ID")
	}
	proxy.ModifyResponse = func(response *http.Response) error {
		response.Header.Del("X-Apteva-Runtime-Public-Auth")
		if public {
			response.Header.Set("X-Apteva-Runtime-Public-Auth", "preserved")
		}
		return nil
	}
	configureAppClientIP(proxy, r, token)
	s.serveObservedWebsocketProxy(proxy, w, r, websocketProxyMetadata{Proxy: "environment_app", App: inst.AppName, InstallID: inst.InstallID})
}

func (s *Server) runtimePlatformURL(runtimeID string) string {
	return fmt.Sprintf("https://runtime.apteva.invalid/%s", url.PathEscape(runtimeID))
}

func (s *Server) runtimeGatewayURL(runtimeID string) string {
	port := s.port
	if port == "" {
		port = "5280"
	}
	return fmt.Sprintf("http://127.0.0.1:%s/api/environment-app-public/%s", port, url.PathEscape(runtimeID))
}

func (s *Server) runtimeAppEndpoint(runtime *Environment, appName string) (*sdk.RuntimeAppEndpoint, error) {
	inst, ok := runtime.Install(appName)
	if !ok {
		return nil, fmt.Errorf("app %q is not install-backed", appName)
	}
	platformURL := s.runtimePlatformURL(runtime.ID)
	gatewayURL := s.runtimeGatewayURL(runtime.ID)
	return &sdk.RuntimeAppEndpoint{
		PlatformURL: platformURL,
		GatewayURL:  gatewayURL,
		AppURL: fmt.Sprintf(
			"%s/api/apps/%s/_install/%d",
			gatewayURL,
			url.PathEscape(appName),
			inst.InstallID,
		),
	}, nil
}

// runtimePlatformURLForInstall returns the runtime base URL for an install
// that belongs to an environment, and "" for any other install. Installs of
// an environment still being created are not in the live list yet, so the
// install row decides for them: a sidecar asking from OnMount or a restore
// hook gets the same URL it will see afterwards.
func (s *Server) runtimePlatformURLForInstall(installID int64) string {
	if s.environments == nil || installID <= 0 {
		return ""
	}
	for _, runtime := range s.environments.List() {
		for _, name := range runtime.InstallNames() {
			if inst, ok := runtime.Install(name); ok && inst.InstallID == installID {
				return s.runtimePlatformURL(runtime.ID)
			}
		}
	}
	if s.store == nil {
		return ""
	}
	var projectID string
	if err := s.store.db.QueryRow(
		`SELECT project_id FROM app_installs WHERE id = ? AND source = 'environment'`, installID,
	).Scan(&projectID); err != nil || projectID == "" {
		return ""
	}
	return s.runtimePlatformURL(projectID)
}
