package main

// Apteva Apps loader — the platform side of the Apps system declared
// in github.com/apteva/app-sdk. At server boot we:
//
//  1. Read every row in app_installs whose status='running'.
//  2. For each install, look up the orchestrator service URL.
//  3. Register a reverse proxy at /apps/<name>/* pointing at the sidecar.
//  4. Register an mcp_servers row of source='app' so the install's MCP
//     tools are available to instances on the same project.
//  5. Cache enabled prompt fragments per project so instance start can
//     concatenate them onto the directive.
//
// This file holds the boot-time wiring + the small RPC surface apps use
// to call back into the platform (see apps_handlers.go for the HTTP
// handlers; see callbacks_apps.go for the per-permission router).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	sdk "github.com/apteva/app-sdk"
)

// InstalledAppsRegistry is the in-memory index built at boot from app_installs +
// orchestrator service URLs. Read by every place that needs to know
// "is app X mounted?" or "what's its sidecar URL?".
type appInstallScope struct{ name, project string }

type InstalledAppsRegistry struct {
	defaults map[appInstallScope]int64
	mu       sync.RWMutex
	entries  map[int64]*InstalledApp // keyed by install id
	byName   map[string]*InstalledApp

	// Serialize loading DB snapshots with local exit handling. If SQLite
	// cannot record an exit, keep that exact process out of later reloads.
	loadMu      sync.Mutex
	failedExits map[localAppRoute]localExitRecord
}

type localAppRoute struct {
	installID int64
	pid       int
	url       string
}

type localExitRecord struct {
	port    int
	message string
}

type InstalledApp struct {
	MCPName         string
	RuntimeReplicas []runtimeReplicaEndpoint
	RuntimeRouting  string
	InstallID       int64
	AppName         string
	ProjectID       string
	Manifest        sdk.Manifest
	SidecarURL      string            // http://<worker-ip>:<port> from orchestrator (sidecar apps only)
	StaticDir       string            // absolute path on disk (kind=static apps only)
	MountPath       string            // URL prefix this app is served at (kind=static apps only, e.g. "/client")
	Config          map[string]string // decrypted config_json — used for branding / kiosk-key injection
	Permissions     []sdk.Permission
	Token           string // platform-issued APTEVA_APP_TOKEN for callbacks
	localPID        int    // owner of the published route for an unmanaged local sidecar
	// Private installations are reachable only by install id, for the apps
	// allowed to call them. Name lookups and listings skip them.
	Private bool
}

func NewInstalledAppsRegistry() *InstalledAppsRegistry {
	return &InstalledAppsRegistry{entries: map[int64]*InstalledApp{}, byName: map[string]*InstalledApp{}}
}

func (r *InstalledAppsRegistry) Get(installID int64) *InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.entries[installID]
}

// GetByName returns the global default, or the oldest project default.
// The legacy last-registered index is used only before defaults are loaded.
//
// IMPORTANT: for apps that can be installed in more than one project
// (storage, media, anything declaring scopes:[project,global] in its
// manifest), prefer GetByNameAndProject — this method's last-wins
// resolution silently misroutes requests across project boundaries.
//
// Safe for callers that target single-instance apps (routes, certs,
// host-routing for static apps, the dashboard itself).
func (r *InstalledAppsRegistry) GetByName(name string) *InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.defaults != nil {
		if id, exists := r.defaults[appInstallScope{name, ""}]; exists {
			return r.entries[id]
		}
		var chosen int64
		for scope, id := range r.defaults {
			if scope.name == name && id > 0 && (chosen == 0 || id < chosen) {
				chosen = id
			}
		}
		return r.entries[chosen]
	}
	return r.byName[name]
}

// GetByNameAndProject returns the install of the given app name that
// is reachable from a request scoped to projectID. Resolution order:
//
//  1. Exact match on (name, projectID).
//  2. Global install for the name (project_id == "").
//  3. nil.
//
// When projectID is "" only the global install is considered. This
// resolves the designated default for each scope. A scope with an unavailable
// default blocks fallback, even when another installation is running.
//
// Used by handleAppProxy to dispatch /api/apps/<name>/...?project_id=...
// requests to the correct install, instead of last-wins which leaks
// requests across projects (the storage→media bug).
func (r *InstalledAppsRegistry) GetByNameAndProject(name, projectID string) *InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if id, exists := r.defaults[appInstallScope{name, projectID}]; exists {
		return r.entries[id]
	}
	if r.defaults != nil {
		return r.entries[r.defaults[appInstallScope{name, ""}]]
	}
	var globalMatch *InstalledApp
	for _, e := range r.entries {
		if e.AppName != name || e.Private {
			continue
		}
		if e.ProjectID == projectID {
			return e
		}
		if e.ProjectID == "" {
			globalMatch = e
		}
	}
	return globalMatch
}

func (r *InstalledAppsRegistry) GetByNameAndProjectExact(name, projectID string) *InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if id, exists := r.defaults[appInstallScope{name, projectID}]; exists {
		return r.entries[id]
	}
	for _, e := range r.entries {
		if e.AppName == name && e.ProjectID == projectID && !e.Private {
			return e
		}
	}
	return nil
}

// List returns every mounted install except private ones. Event delivery,
// panels, the runtime catalog and tool lookups by name all read this list,
// so a private installation never shows up there. Use Get for one install.
func (r *InstalledAppsRegistry) List() []*InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*InstalledApp, 0, len(r.entries))
	for _, e := range r.entries {
		if !e.Private {
			out = append(out, e)
		}
	}
	return out
}

// ListForProject returns installs visible to a given project — its
// own installs plus globals. Private installs are never included.
func (r *InstalledAppsRegistry) ListForProject(projectID string) []*InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []*InstalledApp{}
	for _, e := range r.entries {
		if (e.ProjectID == "" || e.ProjectID == projectID) && !e.Private {
			out = append(out, e)
		}
	}
	return out
}

// ListAll includes private installations. Only security and lifecycle views
// that must account for every mounted install use it.
func (r *InstalledAppsRegistry) ListAll() []*InstalledApp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*InstalledApp, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	return out
}

func (r *InstalledAppsRegistry) Add(e *InstalledApp) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[e.InstallID] = e
	if !e.Private {
		r.byName[e.AppName] = e
	}
}

func (r *InstalledAppsRegistry) Remove(installID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeLocked(installID)
}

func (r *InstalledAppsRegistry) removeLocalRoute(route localAppRoute, committedOwner bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Resume can commit a new PID on the same port before reloading the
	// registry. A matching DB owner also invalidates that cached address.
	if app := r.entries[route.installID]; app != nil && app.localPID > 0 && app.SidecarURL == route.url &&
		(app.localPID == route.pid || committedOwner) {
		r.removeLocked(route.installID)
	}
}

func (r *InstalledAppsRegistry) removeLocked(installID int64) {
	if e, ok := r.entries[installID]; ok {
		delete(r.byName, e.AppName)
		delete(r.entries, installID)
		// Keep the legacy name index coherent when another project/global
		// install with the same app name remains mounted.
		for _, candidate := range r.entries {
			if candidate.AppName == e.AppName && !candidate.Private {
				r.byName[e.AppName] = candidate
				if candidate.ProjectID == "" {
					break
				}
			}
		}
		return
	}
}

// LoadInstalledApps reads every running app_install from the DB and
// populates the in-memory registry. Called at server boot. Failures
// for one install are logged and skipped — they don't block boot.
func (s *Server) LoadInstalledApps() { s.LoadInstalledAppsContext(nil) }
func (s *Server) LoadInstalledAppsContext(parent context.Context) {
	ctx, cancel := s.store.databaseContext(parent)
	defer cancel()
	registry := s.installedApps
	if registry == nil {
		return
	}
	for !registry.loadMu.TryLock() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Millisecond):
		}
	}
	defer registry.loadMu.Unlock()
	for route, exit := range registry.failedExits {
		if committedOwner, err := s.recordLocalProcessExit(route, exit.port, exit.message); err == nil {
			registry.removeLocalRoute(route, committedOwner)
			delete(registry.failedExits, route)
		}
	}

	defaults, err := s.loadInstallationDefaults()
	if err != nil {
		log.Printf("[APPS] load installation defaults: %v", err)
		return
	}
	registry.mu.Lock()
	registry.defaults = defaults
	registry.mu.Unlock()

	records, err := s.readRunningInstalls(ctx)
	if err != nil {
		log.Printf("[APPS] read installs: %v", err)
		return
	}
	count := 0
	for _, record := range records {
		if ctx.Err() != nil {
			return
		}
		id := record.id
		projectID := record.projectID
		serviceName := record.serviceName
		sidecarOverride := record.sidecarOverride
		configEnc := record.configEnc
		permsJSON := record.permsJSON
		appName := record.appName
		manifestJSON := record.manifestJSON
		installationKey := record.installationKey
		localPID := record.localPID

		if _, exited := registry.failedExits[localAppRoute{id, localPID, sidecarOverride}]; exited {
			continue
		}
		var manifest sdk.Manifest
		if err := json.Unmarshal([]byte(manifestJSON), &manifest); err != nil {
			log.Printf("[APPS] %s: bad manifest: %v", appName, err)
			continue
		}
		var perms []sdk.Permission
		_ = json.Unmarshal([]byte(permsJSON), &perms)

		// Decrypt the install's config so static apps can inject branding
		// + the kiosk api key into their served index.html. Sidecar apps
		// don't read this here (the env-var pass-through happens at
		// spawn time), but loading it once is cheap and keeps the
		// runtime single-source-of-truth.
		var cfg map[string]string
		if configEnc != "" {
			if plain, derr := Decrypt(s.secret, configEnc); derr == nil {
				_ = json.Unmarshal([]byte(plain), &cfg)
			}
		}

		// Static-app detection. The install-time path stores
		// "static://<absolute-disk-path>" in the same column normally
		// used for a sidecar URL. Recognising this short-circuits the
		// orchestrator lookup and tells the mount loop to wire a
		// path-mounted file server instead of a reverse proxy.
		// Token must match what apps_source.installFromSource and
		// apps_local.installLocally set as APTEVA_APP_TOKEN at spawn.
		// Without this, handleAppProxy sends no
		// Authorization header to the sidecar and every dashboard
		// iframe request comes back 401 from withTokenAuth.
		token, tokenErr := s.appInstallTokenContext(ctx, id)
		if tokenErr != nil {
			log.Printf("[APPS] install=%d credential unavailable: %v", id, tokenErr)
			continue
		}
		entry := &InstalledApp{
			MCPName:     installationMCPName(appName, installationKey, id),
			InstallID:   id,
			AppName:     appName,
			ProjectID:   projectID,
			Manifest:    manifest,
			Config:      cfg,
			Permissions: perms,
			Token:       token,
			localPID:    localPID,
			Private:     record.private,
		}
		if strings.HasPrefix(sidecarOverride, "static://") {
			entry.StaticDir = strings.TrimPrefix(sidecarOverride, "static://")
			entry.MountPath = resolveMountPath(&manifest, cfg)
			if defaults[appInstallScope{appName, projectID}] != id {
				entry.MountPath = strings.TrimRight(entry.MountPath, "/") + "/_install/" + strconv.FormatInt(id, 10)
			}
			s.installedApps.Add(entry)
			count++
			log.Printf("[APPS] mounted %s (install=%d project=%q static_dir=%s mount=%s)",
				appName, id, projectID, entry.StaticDir, entry.MountPath)
			continue
		}

		// URL precedence: explicit override (local dev) > orchestrator
		// service lookup. Override is the cheap escape hatch — paste a
		// literal http://host:port at install time and you don't need
		// the orchestrator at all.
		sidecarURL := sidecarOverride
		if sidecarURL == "" {
			sidecarURL = s.resolveSidecarURLContext(ctx, serviceName, manifest.Runtime.Port)
		}
		entry.SidecarURL = sidecarURL
		s.loadRuntimeEndpoints(entry)
		s.installedApps.Add(entry)
		count++
		log.Printf("[APPS] mounted %s (install=%d project=%q sidecar=%s)",
			appName, id, projectID, entry.SidecarURL)
	}
	log.Printf("[APPS] loaded %d installed apps", count)
}

// resolveSidecarURL asks the orchestrator where the named service is
// running and returns http://<ip>:<host_port>. Empty string if the
// orchestrator can't tell us — callers fall back gracefully.
func (s *Server) resolveSidecarURL(serviceName string, primaryPort int) string {
	return s.resolveSidecarURLContext(nil, serviceName, primaryPort)
}
func (s *Server) resolveSidecarURLContext(parent context.Context, serviceName string, primaryPort int) string {
	ctx, cancel := s.store.databaseContext(parent)
	defer cancel()
	if serviceName == "" || s.orchestratorURL == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.orchestratorURL+"/api/v1/services/"+url.PathEscape(serviceName), nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[APPS] orchestrator unreachable for %s: %v", serviceName, err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	var body struct {
		Data struct {
			Containers []struct {
				AgentID string             `json:"instance_id"`
				Ports   []orchestratorPort `json:"ports"`
			} `json:"containers"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	if len(body.Data.Containers) == 0 || len(body.Data.Containers[0].Ports) == 0 {
		return ""
	}
	c := body.Data.Containers[0]
	ip := s.workerIP(c.AgentID)
	if ip == "" {
		return ""
	}
	hostPort := selectPrimaryHostPort(c.Ports, primaryPort)
	if hostPort == 0 {
		return ""
	}
	return fmt.Sprintf("http://%s:%d", ip, hostPort)
}

type orchestratorPort struct {
	HostPort      int `json:"host_port"`
	ContainerPort int `json:"container_port"`
}

// selectPrimaryHostPort keeps the HTTP proxy pinned to runtime.port even when
// a sidecar also exposes raw TCP/UDP listeners. The legacy fallback preserves
// compatibility with orchestrators that did not return container_port.
func selectPrimaryHostPort(ports []orchestratorPort, primaryPort int) int {
	for _, p := range ports {
		if p.ContainerPort == primaryPort && p.HostPort > 0 {
			return p.HostPort
		}
	}
	if len(ports) == 1 && ports[0].ContainerPort == 0 {
		return ports[0].HostPort
	}
	return 0
}

// workerIP returns the public IP of the named worker instance from the
// orchestrator. Cached briefly. Empty string on failure.
func (s *Server) workerIP(instanceID string) string {
	if instanceID == "" {
		return ""
	}
	resp, err := registryHTTPClient.Get(s.orchestratorURL + "/api/v1/instances/" + instanceID)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	var body struct {
		Data struct {
			PublicIP string `json:"public_ip"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	return body.Data.PublicIP
}

// AppProxy — single handler that reverse-proxies /apps/<name>/* to the
// sidecar URL the registry has on record. Auth is the same session
// the rest of the dashboard uses; the token sent to the sidecar is
// the install's APTEVA_APP_TOKEN, swapped in on the way through.
func (s *Server) handleAppProxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/apps/")
	if rest == "" {
		http.Error(w, "app name required", http.StatusBadRequest)
		return
	}
	parts := strings.SplitN(rest, "/", 2)
	appName := parts[0]
	tail := ""
	if len(parts) == 2 {
		tail = "/" + parts[1]
	}
	// External streaming providers do not consistently preserve query strings
	// on WebSocket URLs (Twilio explicitly forbids them on <Stream url>). Allow
	// an install to be selected in the path instead:
	//
	//   /api/apps/<name>/_install/<id>/<app route>
	//
	// The selector is removed before route authorization and proxying, so the
	// sidecar still sees its declared path such as /media/twilio/....
	var pathInstallID int64
	if strippedPath, installID, hasSelector, err := splitAppInstallSelector(tail); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	} else if hasSelector {
		tail = strippedPath
		pathInstallID = installID
	}
	// MCP clients get this route's own errors as JSON-RPC. The app itself is
	// served through clientWriter, so its responses are never rewritten.
	clientWriter := w
	mcpPost := tail == "/mcp" && r.Method == http.MethodPost
	if mcpPost {
		routeErrors := newAppMCPRouteErrors(w, r)
		defer routeErrors.finish()
		w = routeErrors
	}
	// Project-aware dispatch. /api/apps/<name>/...?project_id=<X>
	// must route to the install of <name> in project X (or the
	// global install if no project-X install exists). Without this,
	// the last-wins byName map silently routes every storage call
	// to one install, leaking writes across project boundaries when
	// multiple project-scoped installs of the same app coexist.
	//
	// Reject an EMPTY project_id query param explicitly. Caller
	// included the key but didn't fill it — typically a dashboard
	// panel rendering before its project context was hydrated. In
	// that state we'd silently fall through to byName.GetByName,
	// which returns whichever install registered last and serves
	// THAT project's data — the cross-project flashing operators
	// see on first paint. 400 with a clear error message surfaces
	// the bug to the panel author instead of papering over it.
	//
	// An absent project_id may only resolve a global install. Picking an
	// arbitrary project install here would cross tenant boundaries.
	if tail == sdk.FileReferenceReadPath {
		http.Error(w, "internal file resolver route", http.StatusForbidden)
		return
	}
	isAppMCPCall := tail == "/mcp" && r.Method == http.MethodPost
	// signedAgentID is the agent named by a server-signed app MCP URL; it is
	// 0 for any other caller.
	var signedAgentID int64
	var activityTool string
	if isAppMCPCall {
		if r.URL.Query().Get("file_auth") != "" {
			agentID, err := s.fileReferenceAgent(r)
			if err != nil {
				writeFileToolFailure(w, r, err)
				return
			}
			signedAgentID = agentID
			r.Header.Set("X-Apteva-Caller-Agent", strconv.FormatInt(agentID, 10))
		}
		// Core carries the active thread as a hidden tools/call argument. Lift
		// it into a server-owned header before project routing so a validated
		// app-spawned thread scope can select a global app safely.
		if err := extractCallerThreadFromMCPRequest(r); err != nil {
			http.Error(w, "invalid MCP caller context: "+err.Error(), http.StatusBadRequest)
			return
		}
		if tool := peekMCPToolName(r); tool != "" {
			activityTool = tool
			noteAuditMCPTool(r, appName, tool, "")
		}
	}
	// An agent granted this app in other projects may name one per call.
	// Without a grant (or without the parameter) routing below is unchanged.
	var grantRoute *projectGrantRoute
	if isAppMCPCall {
		var handled bool
		if grantRoute, handled = s.projectGrantForAppMCP(w, r, appName); handled {
			return
		}
	}
	rerouted := grantRoute != nil && grantRoute.entry != nil

	rawQuery := r.URL.Query()
	_, hasProjectIDKey := rawQuery["project_id"]
	requestedProjectID := strings.TrimSpace(rawQuery.Get("project_id"))

	// X-Apteva-Project-ID is a server-owned identity header. The auth
	// middleware removes client-supplied identity headers before setting
	// these principal fields for delegated user keys. Capture that trusted
	// project context, then remove the header so it can only be re-added by
	// the proxy after routing and authorization have completed.
	trustedProjectID := ""
	if strings.TrimSpace(r.Header.Get("X-Apteva-Subject-Type")) != "" {
		trustedProjectID = strings.TrimSpace(r.Header.Get("X-Apteva-Project-ID"))
	}
	r.Header.Del("X-Apteva-Project-ID")
	r.Header.Del(sdk.HeaderActivityTrace)
	if trustedProjectID != "" {
		if requestedProjectID != "" && requestedProjectID != trustedProjectID {
			http.Error(w, "project_id does not match delegated key project", http.StatusForbidden)
			return
		}
		if requestedProjectID == "" && !hasProjectIDKey {
			requestedProjectID = trustedProjectID
			rawQuery.Set("project_id", requestedProjectID)
			r.URL.RawQuery = rawQuery.Encode()
		}
	}
	if isAppMCPCall && !rerouted {
		threadProjectID, err := s.appMCPThreadProject(r)
		if err != nil {
			http.Error(w, "resolve MCP thread project: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if threadProjectID != "" {
			if requestedProjectID != "" && requestedProjectID != threadProjectID {
				http.Error(w, "project_id does not match trusted thread project", http.StatusForbidden)
				return
			}
			if requestedProjectID == "" && !hasProjectIDKey {
				requestedProjectID = threadProjectID
				rawQuery.Set("project_id", requestedProjectID)
				r.URL.RawQuery = rawQuery.Encode()
			}
		}
	}
	if hasProjectIDKey && requestedProjectID == "" {
		http.Error(w, "project_id query param present but empty — caller must supply the project context", http.StatusBadRequest)
		return
	}
	var entry *InstalledApp
	if rerouted {
		entry = grantRoute.entry
		requestedProjectID = grantRoute.project
		rawQuery.Set("project_id", requestedProjectID)
		r.URL.RawQuery = rawQuery.Encode()
	} else if pathInstallID > 0 {
		if installIDRaw := rawQuery.Get("install_id"); installIDRaw != "" && installIDRaw != strconv.FormatInt(pathInstallID, 10) {
			http.Error(w, "install_id query does not match app path", http.StatusBadRequest)
			return
		}
		entry = s.installedApps.Get(pathInstallID)
		if entry != nil && entry.AppName != appName {
			http.Error(w, "install path does not match app: "+appName, http.StatusBadRequest)
			return
		}
	} else if installIDRaw := rawQuery.Get("install_id"); installIDRaw != "" {
		installID, err := strconv.ParseInt(installIDRaw, 10, 64)
		if err != nil || installID <= 0 {
			http.Error(w, "invalid install_id query param", http.StatusBadRequest)
			return
		}
		entry = s.installedApps.Get(installID)
		if entry != nil && entry.AppName != appName {
			http.Error(w, "install_id does not match app: "+appName, http.StatusBadRequest)
			return
		}
	} else if installID := installIDFromDevAPIKey(rawQuery.Get("api_key")); installID > 0 {
		entry = s.installedApps.Get(installID)
		if entry != nil && entry.AppName != appName {
			http.Error(w, "api_key install does not match app: "+appName, http.StatusBadRequest)
			return
		}
	} else if requestedProjectID != "" {
		entry = s.installedApps.GetByNameAndProject(appName, requestedProjectID)
	} else {
		entry = s.installedApps.GetByNameAndProject(appName, "")
	}
	if entry == nil {
		http.Error(w, "app not installed: "+appName, http.StatusNotFound)
		return
	}
	if s.isOwnedComponent(entry.InstallID) {
		http.Error(w, "owned components are callable only through their owner", http.StatusForbidden)
		return
	}
	// A private installation serves its allowed apps through app calls. Here
	// pass only its public routes (provider webhooks), its own credential,
	// the API keys an administrator listed as callers, and a platform
	// administrator's dashboard session (see privateInstallAdmits).
	if entry.Private {
		ownCredential, _ := strconv.ParseInt(r.Header.Get("X-Apteva-App-Install-ID"), 10, 64)
		if ownCredential != entry.InstallID && !appProxyRouteIsNoAuth(entry, tail, corsRequestedMethod(r)) && !s.privateInstallAdmits(r, entry.InstallID) {
			if requestFromAgentGateway(r) {
				http.Error(w, "app not installed: "+appName, http.StatusNotFound)
				return
			}
			http.Error(w, "private installation: reachable only by the apps and API keys allowed to call it", http.StatusForbidden)
			return
		}
	}
	effectiveProjectID := entry.ProjectID
	if effectiveProjectID == "" {
		// Global installs execute inside the validated request project. This
		// lets project members use a shared sidecar without giving them
		// platform-admin access or exposing another project's data.
		effectiveProjectID = requestedProjectID
	} else if requestedProjectID != "" && requestedProjectID != effectiveProjectID {
		http.Error(w, "project_id does not match selected app install", http.StatusBadRequest)
		return
	}
	// A project role cannot delegate the installation's platform-wide backup
	// privileges. This covers REST and MCP, including explicit install routing.
	if isPlatformBackupApp(entry) {
		if !s.isAdmin(getUserID(r)) {
			http.Error(w, "platform administrator required for backup access", http.StatusForbidden)
			return
		}
	}
	authenticatedAppID, _ := strconv.ParseInt(r.Header.Get("X-Apteva-App-Install-ID"), 10, 64)
	if authenticatedAppID > 0 {
		if authenticatedAppID != entry.InstallID {
			http.Error(w, "app credential does not match target install", http.StatusForbidden)
			return
		}
	} else if !appProxyRouteIsNoAuth(entry, tail, corsRequestedMethod(r)) {
		need := ProjectViewer
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			need = ProjectEditor
		}
		if !s.requireScopedProjectAccess(w, r, effectiveProjectID, need) {
			return
		}
	}
	if entry.StaticDir != "" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "GET or HEAD only", 405)
			return
		}
		request := r.Clone(r.Context())
		request.URL.Path = path.Clean("/" + strings.TrimPrefix(tail, "/"))
		selected := *entry
		selected.MountPath = fmt.Sprintf("/api/apps/%s/_install/%d", appName, entry.InstallID)
		newStaticAppFileHandler(s, &selected).ServeHTTP(w, request)
		return
	}
	if entry.SidecarURL == "" {
		http.Error(w, "app sidecar not reachable: "+appName, http.StatusServiceUnavailable)
		return
	}
	// Ordinary HTTP bodies stream through the proxy. Reserve encoded memory
	// only for MCP requests which the gateway actually decodes/buffers.
	if tail == "/mcp" && r.Method == http.MethodPost {
		releaseBody, ok := s.holdAdmissionBody(w, r)
		if !ok {
			return
		}
		defer releaseBody()
	}
	if effectiveProjectID != "" && tail == "/mcp" && r.Method == http.MethodPost {
		if body, err := s.mcpProjectArgConflict(r, effectiveProjectID); err != nil {
			writePlatformGatewayToolError(w, body, err)
			return
		}
		if err := injectProjectIntoMCPRequest(r, effectiveProjectID); err != nil {
			http.Error(w, "invalid MCP request: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if isAppMCPCall {
		s.applyChannelChatSubjectContext(r)
		// Before file references become content, so that the owner approves what
		// the agent wrote. A call into another project follows the same rules.
		if signedAgentID > 0 && activityTool != "" {
			rules := appToolRules(entry.InstallID, appName, &entry.Manifest)
			if rerouted {
				rules.crossProject = true
				rules.id, rules.name = s.toolPolicyInstall(signedAgentID, appName, entry.InstallID), appName+" in project "+effectiveProjectID
			}
			if body, err := s.gateRequest(r, signedAgentID, rules); err != nil {
				writePlatformGatewayToolError(w, body, err)
				return
			}
		}
		releaseFiles, err := s.resolveAppFileRequest(r, entry)
		if err != nil {
			writeFileToolFailure(w, r, err)
			return
		}
		defer releaseFiles()
	}
	// An attached agent subscribes to this app's events through a tool the
	// server adds to the app's MCP and answers itself.
	listAppEvents := false
	if isAppMCPCall && signedAgentID > 0 && !rerouted && appEventsSubscribeAvailable(entry) {
		if req := peekAppEventsMCPRequest(r); req != nil {
			switch {
			case req.method == "tools/list" && !req.cursor:
				listAppEvents = true
			case req.method == "tools/call" && req.tool == appEventsSubscribeTool:
				s.handleAppEventsSubscribe(w, req.body, agentAppEventsCall{entry: entry, agentID: signedAgentID,
					projectID: effectiveProjectID, callerThread: r.Header.Get("X-Apteva-Caller-Thread"), args: req.args})
				return
			}
		}
	}
	var systemCallerToken string
	if isAppMCPCall && signedAgentID > 0 && !rerouted && activityTool != "" && effectiveProjectID != "" {
		systemCallerToken = s.beginSystemCall(r.Context(), entry.InstallID, effectiveProjectID, signedAgentID, r.Header.Get("X-Apteva-Caller-Thread"))
		defer s.systemCallers.Delete(systemCallerToken)
	}
	var asyncReq *appMCPAsyncRequest
	if tail == "/mcp" && r.Method == http.MethodPost {
		asyncReq = s.inspectAppMCPAsyncRequest(entry, r, effectiveProjectID)
	}
	if strings.HasPrefix(tail, runtimeControlPrefix) {
		http.Error(w, "not found", 404)
		return
	}
	entry = s.runtimeProxyEntry(entry, r)
	target, err := url.Parse(entry.SidecarURL)
	if err != nil {
		http.Error(w, "invalid sidecar url", http.StatusInternalServerError)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	if !requestIsProtocolUpgrade(r) && !strings.HasPrefix(tail, "/ui/") && tail != "/health" && !strings.HasPrefix(tail, "/runtime/") && tail != "/capacity" && !strings.HasPrefix(tail, "/capacity/") {
		proxy.Transport = &automaticTransport{server: s, target: fmt.Sprintf("app:%d", entry.InstallID), operation: admissionOperation(r, tail), caller: fmt.Sprintf("user:%d:%s", getUserID(r), effectiveProjectID)}
		proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			if mcpPost {
				routeErrors := newAppMCPRouteErrors(w, r)
				defer routeErrors.finish()
				w = routeErrors
			}
			writeAdmissionError(w, err)
		}
	}
	publicRoute := appProxyRouteIsNoAuth(entry, tail, corsRequestedMethod(r))
	overview := entry.Manifest.Provides.AutomationExport()
	checkOverview := r.Method == http.MethodGet && overview != nil && tail == overview.Endpoint && !publicRoute
	var requestPrincipal *sdk.TrustedPrincipal
	if !publicRoute && authenticatedAppID == 0 {
		requestPrincipal = s.trustedAppPrincipal(r, effectiveProjectID)
	}
	// Rewrite path so the sidecar sees its own routes (without the
	// /apps/<name> prefix). The token swap happens in Director.
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.URL.Path = tail
		if checkOverview {
			// Validate the same bounded JSON representation as contribution reads.
			req.Header.Set("Accept-Encoding", "identity")
		}
		if publicRoute && !requestIsProtocolUpgrade(r) {
			s.applyGeoCountryHeader(req.Header, r)
		} else {
			req.Header.Del(geoCountryHeader)
		}
		// Ordinary app routes are agent/user-facing. Only the authenticated
		// /apps/callback/apps/:name/call bridge may mint this identity.
		req.Header.Del(sdk.HeaderFileReadSignature)
		query := req.URL.Query()
		query.Del("file_agent")
		query.Del("file_auth")
		req.URL.RawQuery = query.Encode()
		req.Header.Del(sdk.HeaderBoundCallerInstallID)
		req.Header.Del(sdk.HeaderBoundCallerAppName)
		req.Header.Del(sdk.HeaderTrustedPrincipal)
		req.Header.Del(sdk.HeaderTrustedPrincipalSignature)
		req.Header.Del(sdk.HeaderSystemCaller)
		if systemCallerToken != "" {
			req.Header.Set(sdk.HeaderSystemCaller, systemCallerToken)
		}
		// Named app MCP profiles were abandoned. Scrub the old header so
		// sidecars built with the short-lived SDK implementation cannot split
		// their tool surface when reached through a current server.
		req.Header.Del("X-Apteva-MCP-Profile")
		req.Header.Del("X-Apteva-Project-ID")
		if effectiveProjectID != "" {
			req.Header.Set("X-Apteva-Project-ID", effectiveProjectID)
		}
		originalAuth := req.Header.Get("Authorization")
		if originalAuth != "" {
			req.Header.Set("X-Apteva-Original-Authorization", originalAuth)
		}
		if entry.Token != "" {
			if originalAuth != "" && appProxyRouteIsNoAuth(entry, tail, corsRequestedMethod(req)) {
				req.Header.Set("X-Apteva-App-Token", entry.Token)
			} else {
				req.Header.Set("Authorization", "Bearer "+entry.Token)
			}
		}
		setTrustedAppPrincipalHeaders(req, entry.Token, requestPrincipal)
		req.Header.Set("X-Apteva-App-Install-ID", fmt.Sprintf("%d", entry.InstallID))
	}
	if checkOverview {
		proxy.ModifyResponse = validateAutomationResponse
	}
	if asyncReq != nil || isAppMCPCall {
		proxy.ModifyResponse = func(resp *http.Response) error {
			// Convert bytes before any async result inspection buffers or
			// augments the response. Both consumers see the same handle.
			if isAppMCPCall {
				if err := s.storeAppBlobResponse(r, resp); err != nil {
					return err
				}
			}
			if grantRoute != nil && grantRoute.listing != nil {
				if err := grantRoute.rewriteToolList(resp); err != nil {
					return err
				}
			}
			// After the grant rewrite, so this server-answered tool does not
			// offer a project parameter it cannot honour.
			if listAppEvents {
				if err := appendAppEventsSubscribeTool(entry, resp); err != nil {
					return err
				}
			}
			if asyncReq != nil {
				return s.maybeAugmentAppMCPAsyncResponse(entry, asyncReq, resp)
			}
			return nil
		}
	}

	if isAppMCPCall && signedAgentID > 0 && effectiveProjectID != "" && !entry.Private {
		if activityTool != "" {
			// Provider call IDs can repeat across turns. Keep the tool's retry
			// identity intact but give every invocation its own public trace.
			trace := generateID()
			r.Header.Set(sdk.HeaderActivityTrace, trace)
			finish := s.beginActivity(effectiveProjectID, "tool.call", signedAgentID, 0, trace, sdk.NativeActivity{TargetInstallID: entry.InstallID, Operation: activityTool})
			observed := &toolActivityResponse{}
			defer func() { finish(observed.success()) }()
			modify := proxy.ModifyResponse
			proxy.ModifyResponse = func(resp *http.Response) error {
				if err := modify(resp); err != nil {
					return err
				}
				if resp.StatusCode/100 == 2 {
					observed.ReadCloser = resp.Body
					resp.Body = observed
				}
				return nil
			}
		}
	}
	configureAppClientIP(proxy, r, entry.Token)
	s.serveObservedWebsocketProxy(proxy, clientWriter, r, websocketProxyMetadata{Proxy: "app", App: entry.AppName, InstallID: entry.InstallID})
}

func appProxyRouteIsNoAuth(entry *InstalledApp, path, method string) bool {
	if entry == nil {
		return false
	}
	for _, route := range entry.Manifest.Provides.HTTPRoutes {
		if !route.NoAuth {
			continue
		}
		if route.Method != "" && !strings.EqualFold(route.Method, method) {
			continue
		}
		if appRouteMatches(route.Prefix, path) {
			return true
		}
	}
	return false
}

func splitAppInstallSelector(appPath string) (strippedPath string, installID int64, hasSelector bool, err error) {
	if !strings.HasPrefix(appPath, "/_install/") {
		return appPath, 0, false, nil
	}
	selected := strings.TrimPrefix(appPath, "/_install/")
	parts := strings.SplitN(selected, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", 0, true, fmt.Errorf("install path must include an install id and app route")
	}
	installID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil || installID <= 0 {
		return "", 0, true, fmt.Errorf("invalid install id in app path")
	}
	return "/" + parts[1], installID, true, nil
}

func installIDFromDevAPIKey(apiKey string) int64 {
	raw, ok := strings.CutPrefix(apiKey, "dev-")
	if !ok || raw == "" {
		return 0
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// decodeMCPProxyRequest preserves numeric literals while the proxy edits caller
// and project metadata. Decoding through float64 here would irreversibly round
// nested app values and JSON-RPC IDs before an exact-number SDK can see them.
func decodeMCPProxyRequest(body []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	// Keep json.Unmarshal's single-value validation: malformed trailing data
	// must pass through unchanged, not be silently discarded by the rewrite.
	if len(bytes.TrimSpace(body[decoder.InputOffset():])) != 0 {
		return fmt.Errorf("unexpected data after MCP request")
	}
	return nil
}

func injectProjectIntoMCPRequest(r *http.Request, projectID string) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_ = r.Body.Close()
	nextBody := body
	defer func() {
		r.Body = io.NopCloser(bytes.NewReader(nextBody))
		r.ContentLength = int64(len(nextBody))
		r.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(nextBody)), nil
		}
	}()
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var decoded any
	if err := decodeMCPProxyRequest(body, &decoded); err != nil {
		return nil
	}
	rpc, _ := decoded.(map[string]any)
	if rpc == nil {
		return nil
	}
	method, _ := rpc["method"].(string)
	if method != "tools/call" {
		return nil
	}
	params, _ := rpc["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
		rpc["params"] = params
	}
	args, _ := params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
		params["arguments"] = args
	}
	injectProjectArgAny(args, projectID)
	rewritten, err := json.Marshal(rpc)
	if err != nil {
		return err
	}
	nextBody = rewritten
	return nil
}

// extractCallerThreadFromMCPRequest converts Core's hidden, post-telemetry
// caller value into a server-owned header for the app SDK and removes it from
// tool arguments. The value is accepted only alongside the authenticated
// caller-agent header; dashboard/API callers cannot forge thread identity.
func extractCallerThreadFromMCPRequest(r *http.Request) error {
	incomingToolCallID := strings.TrimSpace(r.Header.Get("X-Apteva-Tool-Call-ID"))
	r.Header.Del("X-Apteva-Caller-Thread")
	r.Header.Del("X-Apteva-Caller-Thread-Role")
	r.Header.Del("X-Apteva-Tool-Call-ID")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_ = r.Body.Close()
	nextBody := body
	defer func() {
		r.Body = io.NopCloser(bytes.NewReader(nextBody))
		r.ContentLength = int64(len(nextBody))
		r.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(nextBody)), nil
		}
	}()
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var rpc map[string]any
	if err := decodeMCPProxyRequest(body, &rpc); err != nil {
		return nil
	}
	if method, _ := rpc["method"].(string); method != "tools/call" {
		return nil
	}
	params, _ := rpc["params"].(map[string]any)
	args, _ := params["arguments"].(map[string]any)
	if args == nil {
		return nil
	}
	threadID, _ := args["_apteva_caller_thread"].(string)
	delete(args, "_apteva_caller_thread")
	toolCallID, _ := args["_apteva_tool_call_id"].(string)
	delete(args, "_apteva_tool_call_id")
	if strings.TrimSpace(toolCallID) == "" {
		toolCallID = incomingToolCallID
	}
	if strings.TrimSpace(r.Header.Get("X-Apteva-Caller-Agent")) != "" && strings.TrimSpace(threadID) != "" {
		threadID = strings.TrimSpace(threadID)
		r.Header.Set("X-Apteva-Caller-Thread", threadID)
		r.Header.Set("X-Apteva-Caller-Thread-Role", callerThreadRole(threadID))
		if validTrustedMCPIdentity(toolCallID) {
			r.Header.Set("X-Apteva-Tool-Call-ID", strings.TrimSpace(toolCallID))
		}
	}
	rewritten, err := json.Marshal(rpc)
	if err != nil {
		return err
	}
	nextBody = rewritten
	return nil
}

func callerThreadRole(threadID string) string {
	threadID = strings.TrimSpace(threadID)
	switch {
	case threadID == "main":
		return "main"
	case strings.HasPrefix(threadID, "chat-"):
		return "conversation"
	default:
		return "worker"
	}
}

func validTrustedMCPIdentity(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && len(value) <= 256 && !strings.ContainsAny(value, "\r\n\x00")
}

func manifestHasPlatformBackupPermission(m sdk.Manifest) bool {
	for _, permission := range m.Requires.Permissions {
		if permission == sdk.PermPlatformBackupRead || permission == sdk.PermPlatformBackupRestore {
			return true
		}
	}
	return false
}

func isPlatformBackupApp(entry *InstalledApp) bool {
	return entry.AppName == "backup" || manifestHasPlatformBackupPermission(entry.Manifest)
}
