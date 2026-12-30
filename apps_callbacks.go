package main

// PlatformClient callback router — the surface app sidecars hit when
// they call back into apteva-server. Auth is the per-install
// APTEVA_APP_TOKEN; authMiddleware resolves it to user_id +
// X-Apteva-App-Install-ID. Each handler enforces its own additional
// authorization (declared permissions, binding membership) on top.
//
// Routes (all under /api/apps/callback):
//
//   GET  /whoami                         — install identity (id, app_name, project_id)
//   GET  /connections/:id                — connection metadata (no creds)
//   GET  /connections                    — list connections (filtered by project + slug)
//   GET  /instances/:id                  — instance metadata
//   POST /instances/:id/event            — send a chat-style event into an instance
//   POST /channels/send                  — send a message to a named channel
//   POST /integrations/:connID/execute   — call an integration tool (binding-gated)
//   POST /apps/:appName/call             — call another app's MCP tool (binding-gated)
//   PUT  /cors-origins/:key              — replace this install's browser origins for a client
//   GET  /templates[/:id]                 — read project setup templates (permission + project scoped)
//   GET  /platform/snapshot              — stream a full platform snapshot (privileged global installs only)
//   POST /platform/restore               — restore a platform snapshot (separate destructive permission)
//
// The bindings-gated routes are the heart of the dependency system:
// ExecuteIntegrationTool lets an app call an upstream API through a
// connection it was bound to at install time, without ever touching
// the credentials. CallApp lets an app call a sibling app's MCP tools
// when its manifest declares a kind=app dependency. Both verify the
// caller install's integration_bindings JSON to prevent enumeration
// of unrelated resources.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	"github.com/apteva/server/apps/framework"
)

// ─── Router ────────────────────────────────────────────────────────

func (s *Server) handleAppCallback(w http.ResponseWriter, r *http.Request) {
	if raw := r.Header.Get(sdk.HeaderAppCallDeadline); raw != "" {
		millis, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			http.Error(w, "invalid app deadline", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), time.UnixMilli(millis))
		defer cancel()
		r = r.WithContext(ctx)
		if ctx.Err() != nil {
			http.Error(w, "app deadline exceeded", http.StatusGatewayTimeout)
			return
		}
	}
	releaseBody, ok := s.holdAdmissionBody(w, r)
	if !ok {
		return
	}
	defer releaseBody()
	rest := strings.TrimPrefix(r.URL.Path, "/apps/callback/")
	if rest == "" {
		http.Error(w, "callback path required", http.StatusBadRequest)
		return
	}
	parts := strings.Split(rest, "/")

	switch parts[0] {
	case "blobs":
		s.handleCallbackBlobs(w, r)
	case "file-references":
		s.handleCallbackFileReferences(w, r, parts[1:])
	case "event-subscriptions":
		s.handleCallbackEventSubscriptions(w, r, parts[1:])
	case "system":
		if rest == "system/owner" {
			s.handleCallbackOwner(w, r)
			return
		}
		s.handleCallbackSystem(w, r)
	case "whoami":
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		s.handleCallbackWhoami(w, r)
	case "connections":
		s.handleCallbackConnections(w, r, parts[1:])
	case "instances", "agents":
		// Phase 2 alias — sidecars can call /api/apps/callback/agents/:id
		// or the original /instances/:id; the handler treats them as
		// identical. Apps are migrating from PlatformInstance to
		// PlatformAgent and the SDK's GetAgent helper points here.
		s.handleCallbackInstances(w, r, parts[1:])
	case "channels":
		s.handleCallbackChannels(w, r, parts[1:])
	case "integrations":
		s.handleCallbackIntegrations(w, r, parts[1:])
	case "integration-webhooks":
		s.handleCallbackIntegrationWebhooks(w, r, parts[1:])
	case "apps":
		s.handleCallbackApps(w, r, parts[1:])
	case "contributions":
		s.handleCallbackContributions(w, r, parts[1:])
	case "agent-tools":
		s.handleCallbackAgentTools(w, r, parts[1:])
	case "oauth":
		s.handleCallbackOAuth(w, r, parts[1:])
	case "grants":
		s.handleCallbackGrants(w, r, parts[1:])
	case "ingress":
		s.handleCallbackIngress(w, r, parts[1:])
	case "dns":
		s.handleCallbackDNS(w, r, parts[1:])
	case "projects":
		s.handleCallbackProjects(w, r, parts[1:])
	case "templates":
		s.handleCallbackProjectTemplates(w, r, parts[1:])
	case "threads":
		s.handleCallbackThreads(w, r, parts[1:])
	case "telemetry":
		installID, err := requireInstallID(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if len(parts) == 1 {
			s.handleCallbackTelemetry(w, r, installID)
		} else if parts[1] == "stream" {
			http.NotFound(w, r)
		} else {
			s.handleTelemetryRead(w, r, installID, "/"+strings.Join(parts[1:], "/"))
		}
	case "runtimes":
		s.handleCallbackRuntimes(w, r, parts[1:])
	case "environment-time":
		s.handleCallbackEnvironmentTime(w, r)
	case "platform-info":
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		s.handleCallbackPlatformInfo(w, r)
	case "platform":
		s.handleCallbackPlatformBackup(w, r, parts[1:])
	case "delegated-keys":
		s.handleCallbackDelegatedKeys(w, r, parts[1:])
	case "dashboard-connect-origins":
		s.handleCallbackDashboardConnectOrigins(w, r, parts[1:])
	case "cors-origins":
		s.handleCallbackCORSOrigins(w, r, parts[1:])
	case "managed-tenants":
		s.handleCallbackManagedTenants(w, r, parts[1:])
	default:
		http.Error(w, "unknown callback: "+parts[0], http.StatusNotFound)
	}
}

// ─── /platform-info ────────────────────────────────────────────────
//
// GET /api/apps/callback/platform-info — returns the small bag of
// platform-level facts the SDK's PlatformInfo() helper consumes.
// Used by sidecars to get a hot-refreshed public_url + apteva version
// instead of relying on the spawn-time APTEVA_PUBLIC_URL env (which
// goes stale when operators change settings without restarting every
// sidecar). The SDK caches the response for 60s so the call frequency
// is bounded.
//
// Permission-free: public_url is the URL operators publish for
// external services anyway (webhooks, signed URLs). Version is the
// release string already returned by /api/platform-status.
func (s *Server) handleCallbackPlatformInfo(w http.ResponseWriter, r *http.Request) {
	publicURL := s.publicBaseURL()
	if installID, err := requireInstallID(r); err == nil {
		if runtimeURL := s.runtimePlatformURLForInstall(installID); runtimeURL != "" {
			publicURL = runtimeURL
		}
	}
	writeJSON(w, map[string]any{
		"system":                     sdk.SystemCapabilities{Version: 1, Threads: true, Delegation: true, ReplyEvents: true, ExchangeOwnership: true, DirectAgents: true, OwnerRequests: true},
		"async_result_notifications": sdk.AsyncResultCapabilities{Version: 1, Modes: []string{"once", "stream"}, Replay: true, ThreadCleanup: true},
		"file_references":            sdk.FileReferencesVersion,
		"file_reference_dispatch":    map[string]bool{"app_mcp": true, "integration_mcp": true, "integration_mcp_thread_header": true, "app_integration_callback": true, "server_blobs": true},
		"public_url":                 publicURL,
		"thread_provider_selection":  sdk.ThreadProviderSelectionVersion,
		"version":                    Version,
	})
}

// ─── /projects ─────────────────────────────────────────────────────
//
// GET /api/apps/callback/projects — returns the projects this install
// can dispatch against. Project-scoped installs see a singleton list
// holding only their pinned project; global installs see every
// project the owning user has access to. The SDK's worker dispatcher
// uses this to fan workers out per project. Each project carries the
// colour chosen in Project Settings ("" when none), for apps that
// want to show it; how they show it is up to them.
//
// No declared permission required — every install is allowed to
// enumerate its own projection. The listing is scoped server-side
// to the install's project (project-scoped) or the install's owner
// (global).

func (s *Server) handleCallbackProjects(w http.ResponseWriter, r *http.Request, parts []string) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if len(parts) > 0 && parts[0] != "" {
		http.Error(w, "unexpected sub-path", http.StatusNotFound)
		return
	}
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	// Look up the install's project + owner. Project-scoped installs
	// return only their own project — apps can't enumerate sibling
	// projects via the SDK; that's a global-only privilege.
	//
	// The owner column on app_installs is `installed_by`, NOT
	// `user_id` — a stale schema mismatch from an earlier rename. An
	// errant `user_id` here makes every call return 404 "install not
	// found" since the column doesn't exist, which silently neuters
	// every global-install worker's per-project fan-out.
	var (
		installProject string
		userID         int64
	)
	if err := s.store.dbQueryRowContext(r.Context(),
		`SELECT COALESCE(project_id,''), COALESCE(installed_by, 0) FROM app_installs WHERE id=?`, installID,
	).Scan(&installProject, &userID); err != nil {
		http.Error(w, "install not found", http.StatusNotFound)
		return
	}
	if installProject != "" {
		// Singleton — same project as the install.
		var name, description, color string
		_ = s.store.dbQueryRowContext(r.Context(),
			`SELECT COALESCE(name,''), COALESCE(description,''), COALESCE(color,'') FROM projects WHERE id=?`, installProject,
		).Scan(&name, &description, &color)
		writeJSON(w, []map[string]any{{"id": installProject, "name": name, "description": description, "color": projectColorHex(color)}})
		return
	}
	// Global install — return every project belonging to the owning
	// user. The SDK will fan workers out across this list.
	projects, err := s.store.ListProjects(userID)
	if err != nil {
		http.Error(w, "list projects: "+err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(projects))
	for _, p := range projects {
		out = append(out, map[string]any{"id": p.ID, "name": p.Name, "description": p.Description, "color": projectColorHex(p.Color)})
	}
	writeJSON(w, out)
}

// projectColorHex returns a project colour as lower-case #rgb or #rrggbb,
// or "" when the stored value is empty or anything else. The colour is
// stored as given, so apps only ever receive a value that is safe to use
// in a style.
func projectColorHex(raw string) string {
	color := strings.ToLower(strings.TrimSpace(raw))
	if len(color) != 4 && len(color) != 7 || color[0] != '#' {
		return ""
	}
	for _, c := range color[1:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return color
}

// ─── /whoami ───────────────────────────────────────────────────────

func (s *Server) handleCallbackWhoami(w http.ResponseWriter, r *http.Request) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var (
		appName, projectID, version string
	)
	if err := s.store.dbQueryRowContext(r.Context(),
		`SELECT a.name, COALESCE(i.project_id,''), COALESCE(i.version,'')
		 FROM app_installs i JOIN apps a ON a.id=i.app_id
		 WHERE i.id=?`, installID,
	).Scan(&appName, &projectID, &version); err != nil {
		http.Error(w, "install not found", http.StatusNotFound)
		return
	}
	// Fetch project metadata so apps can use the operator-set name +
	// description as context (e.g. media's describer prepends them
	// to the LLM system prompt). Cheap — single indexed row read,
	// silent fall-through if the project was deleted out from under
	// the install.
	var projectName, projectDescription string
	if projectID != "" {
		_ = s.store.dbQueryRowContext(r.Context(),
			`SELECT COALESCE(name,''), COALESCE(description,'') FROM projects WHERE id=?`, projectID,
		).Scan(&projectName, &projectDescription)
	}
	publicURL := s.publicBaseURL()
	if runtimeURL := s.runtimePlatformURLForInstall(installID); runtimeURL != "" {
		publicURL = runtimeURL
	}
	writeJSON(w, map[string]any{
		"install_id":          installID,
		"app_name":            appName,
		"project_id":          projectID,
		"project_name":        projectName,
		"project_description": projectDescription,
		"version":             version,
		"bindings":            bindingsForInstall(s, installID),
		// Live-fresh: read on every whoami call so a setting change
		// in Settings → Server propagates to apps within the SDK's
		// sub-second WhoAmI cache. The env-var-only path requires a
		// sidecar restart; this doesn't.
		"public_url": publicURL,
	})
}

// ─── /connections ──────────────────────────────────────────────────

// GET  /connections/:id            — fetch one
// GET  /connections?project_id=…   — list. ?owned=true filters to only
//
//	rows the calling install owns.
//
// POST /connections/:id/disconnect — revoke. Permission-gated: caller
//
//	must own the row.
//
// Returns metadata only — never credentials. Apps that need to actually
// call an integration go through /integrations/:id/execute where the
// platform decrypts + injects auth headers server-side.
func (s *Server) handleCallbackConnections(w http.ResponseWriter, r *http.Request, parts []string) {
	// Managed connection lifecycle. These routes use their own high-risk
	// permission and are intentionally separate from OAuth connection manage.
	if r.Method == http.MethodPost && len(parts) == 2 && parts[0] == "managed" && parts[1] == "ensure" {
		s.handleCallbackManagedConnectionEnsure(w, r)
		return
	}
	if r.Method == http.MethodPut && len(parts) == 3 && parts[1] == "managed" && parts[2] == "credentials" {
		s.handleCallbackManagedConnectionRotate(w, r, parts[0])
		return
	}
	if r.Method == http.MethodDelete && len(parts) == 2 && parts[1] == "managed" {
		s.handleCallbackManagedConnectionRevoke(w, r, parts[0])
		return
	}
	// POST /connections/:id/disconnect
	if r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "disconnect" {
		s.handleCallbackConnectionDisconnect(w, r, parts[0])
		return
	}
	// GET /connections/:id/credentials
	if r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "credentials" {
		s.handleCallbackConnectionCredentials(w, r, parts[0])
		return
	}
	if r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "public-config" {
		s.handleCallbackConnectionPublicConfig(w, r, parts[0])
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	userID := getUserID(r)
	if len(parts) == 1 && parts[0] != "" {
		id, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		conn, _, err := s.store.GetConnection(userID, id)
		if err != nil || conn == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		writeJSON(w, managedPlatformConnection(conn))
		return
	}
	// list
	pid := r.URL.Query().Get("project_id")
	slug := r.URL.Query().Get("app_slug")
	ownedOnly := r.URL.Query().Get("owned") == "true"
	installID, _ := requireInstallID(r) // fine to be 0 when not owned-only
	conns, err := s.store.ListConnections(userID, pid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]sdk.PlatformConnection, 0, len(conns))
	for _, c := range conns {
		if slug != "" && c.AppSlug != slug {
			continue
		}
		if ownedOnly {
			ownerID := connectionOwnerInstallID(s, c.ID)
			if ownerID != installID {
				continue
			}
		}
		out = append(out, managedPlatformConnection(&c))
	}
	writeJSON(w, out)
}

// handleCallbackConnectionDisconnect revokes a connection an app
// previously created via platform.oauth.start. Apps may only disconnect
// rows they own (owner_app_install_id matches the calling install).
// Operator-managed connections are off-limits.
func (s *Server) handleCallbackConnectionDisconnect(w http.ResponseWriter, r *http.Request, idStr string) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if !installHasPermission(s, installID, sdk.PermConnectionsManage) {
		http.Error(w, "missing permission platform.connections.manage", http.StatusForbidden)
		return
	}
	connID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || connID <= 0 {
		http.Error(w, "invalid connection id", http.StatusBadRequest)
		return
	}
	if connectionOwnerInstallID(s, connID) != installID {
		http.Error(w, "not owned by this app", http.StatusForbidden)
		return
	}
	userID := getUserID(r)
	if err := s.store.DeleteConnection(userID, connID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"deleted": connID})
}

// handleCallbackConnectionCredentials returns the decrypted credential
// fields for a bound connection. The most sensitive callback in this
// surface — gated by three independent checks:
//
//  1. Install declared platform.connections.read_credentials in its
//     manifest. This is opt-in per app and the dashboard install
//     consent screen flags it specially.
//  2. The connection's slug appears in some
//     requires.integrations[].compatible_slugs entry on this install
//     (can't read creds for an integration the manifest never asked
//     about, even if a binding accidentally points there).
//  3. The connection ID is in the install's integration_bindings —
//     the operator actually bound this connection to a role.
//
// Owner-bypass and operator-bypass paths used by ExecuteIntegrationTool
// are intentionally NOT honored here. Those bypasses are appropriate
// for tool-call brokering (the runner sees the creds, the app
// doesn't); for raw-credential reads we want every release to be
// traceable to a manifest-declared role + operator binding.
//
// Each successful read appends a row to connection_credential_reads.
func (s *Server) handleCallbackConnectionCredentials(w http.ResponseWriter, r *http.Request, idStr string) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	connID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || connID <= 0 {
		http.Error(w, "invalid connection id", http.StatusBadRequest)
		return
	}

	// 1. Permission gate.
	if !installHasPermission(s, installID, sdk.PermConnectionsReadCredentials) {
		http.Error(w, "missing permission: "+string(sdk.PermConnectionsReadCredentials), http.StatusForbidden)
		return
	}

	// 2. & 3. Binding + slug compatibility.
	role, bound := installBoundConnection(s, installID, connID)
	if !bound {
		http.Error(w, "connection not bound to this install", http.StatusForbidden)
		return
	}
	dep, derr := installRoleDep(s, installID, role)
	if derr != nil {
		http.Error(w, derr.Error(), http.StatusInternalServerError)
		return
	}

	userID := getUserID(r)
	conn, encCreds, err := s.store.GetConnection(userID, connID)
	if err != nil || conn == nil {
		http.Error(w, "connection not found", http.StatusNotFound)
		return
	}
	if dep != nil && dep.Kind != "app" && len(dep.CompatibleSlugs) > 0 && !contains(dep.CompatibleSlugs, conn.AppSlug) {
		http.Error(w, fmt.Sprintf("connection slug %q not in role %q compatible_slugs", conn.AppSlug, role), http.StatusForbidden)
		return
	}
	if denyNonExportableConnection(w, conn) {
		return
	}

	// Decrypt + parse.
	fields := map[string]string{}
	if encCreds != "" {
		plain, derr := Decrypt(s.secret, encCreds)
		if derr != nil {
			http.Error(w, "decrypt failed", http.StatusInternalServerError)
			return
		}
		// Catalog credentials are stored as a flat string-string map.
		// Coerce non-string values (rare) to their JSON repr so the
		// caller still gets something usable rather than a parse error.
		raw := map[string]any{}
		if jerr := json.Unmarshal([]byte(plain), &raw); jerr != nil {
			http.Error(w, "parse creds failed", http.StatusInternalServerError)
			return
		}
		for k, v := range raw {
			switch tv := v.(type) {
			case string:
				fields[k] = tv
			default:
				if b, _ := json.Marshal(tv); b != nil {
					fields[k] = string(b)
				}
			}
		}
	}
	// Catalogs may add server-generated secrets after a connection already
	// exists. Materialize missing values on the first authorized app read,
	// persist them in the same encrypted blob, and return them immediately.
	// Existing generated values are never rotated by this path.
	if s.catalog != nil {
		if template := s.catalog.Get(conn.AppSlug); template != nil {
			missingGenerated := hasMissingGeneratedConnectionCredentials(template, fields)
			withGenerated, generationErr := backfillGeneratedConnectionCredentials(template, fields)
			if generationErr != nil {
				http.Error(w, "credential generation failed", http.StatusInternalServerError)
				return
			}
			if missingGenerated {
				serialized, marshalErr := json.Marshal(withGenerated)
				if marshalErr != nil {
					http.Error(w, "credential generation failed", http.StatusInternalServerError)
					return
				}
				encrypted, encryptErr := Encrypt(s.secret, string(serialized))
				if encryptErr != nil || s.store.UpdateConnectionCredentials(conn.ID, encrypted) != nil {
					http.Error(w, "credential persistence failed", http.StatusInternalServerError)
					return
				}
				fields = withGenerated
			}
		}
	}

	debugLogf("[CRED-READ] install=%d conn=%d slug=%s role=%s fields=%d",
		installID, connID, conn.AppSlug, role, len(fields))
	s.recordCredentialUse(r, installID, connID, conn.AppSlug, role, len(fields))

	writeJSON(w, sdk.ConnectionCredentials{
		ConnectionID: conn.ID,
		Slug:         conn.AppSlug,
		Fields:       fields,
		FetchedAt:    time.Now().UTC(),
	})
}

func (s *Server) handleCallbackConnectionPublicConfig(w http.ResponseWriter, r *http.Request, idStr string) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	connID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || connID <= 0 {
		http.Error(w, "invalid connection id", http.StatusBadRequest)
		return
	}
	if !installHasPermission(s, installID, sdk.PermConnectionsReadPublicConfig) {
		http.Error(w, "missing permission: "+string(sdk.PermConnectionsReadPublicConfig), http.StatusForbidden)
		return
	}
	role, bound := installBoundConnection(s, installID, connID)
	if !bound {
		http.Error(w, "connection not bound to this install", http.StatusForbidden)
		return
	}
	dep, derr := installRoleDep(s, installID, role)
	if derr != nil {
		http.Error(w, derr.Error(), http.StatusInternalServerError)
		return
	}
	userID := getUserID(r)
	conn, encCreds, err := s.store.GetConnection(userID, connID)
	if err != nil || conn == nil {
		http.Error(w, "connection not found", http.StatusNotFound)
		return
	}
	if dep != nil && dep.Kind != "app" && len(dep.CompatibleSlugs) > 0 && !contains(dep.CompatibleSlugs, conn.AppSlug) {
		http.Error(w, fmt.Sprintf("connection slug %q not in role %q compatible_slugs", conn.AppSlug, role), http.StatusForbidden)
		return
	}
	if s.catalog == nil {
		http.Error(w, "integration catalog unavailable", http.StatusServiceUnavailable)
		return
	}
	app := s.catalog.Get(conn.AppSlug)
	if app == nil {
		http.Error(w, "integration catalog entry not found", http.StatusNotFound)
		return
	}
	publicNames := map[string]bool{}
	for _, field := range app.Auth.CredentialFields {
		if field.Exposure == "public" {
			publicNames[field.Name] = true
		}
	}
	fields := map[string]string{}
	if encCreds != "" && len(publicNames) > 0 {
		plain, derr := Decrypt(s.secret, encCreds)
		if derr != nil {
			http.Error(w, "decrypt failed", http.StatusInternalServerError)
			return
		}
		raw := map[string]any{}
		if jerr := json.Unmarshal([]byte(plain), &raw); jerr != nil {
			http.Error(w, "parse creds failed", http.StatusInternalServerError)
			return
		}
		for name := range publicNames {
			if value, ok := raw[name]; ok {
				fields[name] = fmt.Sprint(value)
			}
		}
	}
	writeJSON(w, sdk.ConnectionPublicConfig{
		ConnectionID: conn.ID,
		Slug:         conn.AppSlug,
		Fields:       fields,
		FetchedAt:    time.Now().UTC(),
	})
}

// connectionCreatedVia reads the created_via column on connections —
// 'integration' (operator-installed via Settings → Integrations),
// 'app_install' (created by an app via platform.oauth.start), or ” /
// other for legacy rows. Returns "" on lookup error.
func connectionCreatedVia(s *Server, connID int64) string {
	var v string
	_ = s.store.dbQueryRow(
		`SELECT COALESCE(created_via,'') FROM connections WHERE id=?`,
		connID,
	).Scan(&v)
	return v
}

// connectionOwnerInstallID reads owner_app_install_id from the
// connections row. Returns 0 for legacy / operator-managed rows.
func connectionOwnerInstallID(s *Server, connID int64) int64 {
	var ownerID int64
	_ = s.store.dbQueryRow(
		`SELECT COALESCE(owner_app_install_id, 0) FROM connections WHERE id=?`,
		connID,
	).Scan(&ownerID)
	return ownerID
}

// ─── /instances ────────────────────────────────────────────────────

func (s *Server) handleCallbackInstances(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 0 || parts[0] == "" {
		// GET /agents (no id) — the SDK's optional AgentDirectoryClient.
		if r.Method == http.MethodGet {
			s.handleCallbackAgentList(w, r)
			return
		}
		http.Error(w, "instance id required", http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	agent, err := s.callbackAgentForInstall(r, installID, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		if err := s.store.populateAgentAppearance(agent); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, callbackAgentRecord(agent, sdk.PlatformInstance{
			ID: agent.ID, Name: agent.Name, Status: agent.Status,
			Icon: agent.Icon, IconColor: agent.IconColor,
			Mode: agent.Mode, ProjectID: agent.ProjectID, DefaultThreadID: "main",
			AttachedToCaller: s.runtimeContainsInstallAndAgent(installID, agent.ID),
		}))
		return
	}
	if len(parts) == 2 && parts[1] == "event" && r.Method == http.MethodPost {
		var body struct {
			Message        json.RawMessage `json:"message"`
			ThreadID       string          `json:"thread_id,omitempty"`
			SourceEventID  string          `json:"source_event_id,omitempty"`
			TrackLifecycle bool            `json:"track_lifecycle,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if len(body.Message) == 0 || string(body.Message) == "null" {
			http.Error(w, "message required", http.StatusBadRequest)
			return
		}
		tracked := body.TrackLifecycle || strings.TrimSpace(body.SourceEventID) != ""
		if tracked {
			if !body.TrackLifecycle || strings.TrimSpace(body.SourceEventID) == "" {
				http.Error(w, "tracked events require source_event_id and track_lifecycle=true", http.StatusBadRequest)
				return
			}
			if !installHasPermission(s, installID, sdk.PermInstancesWrite) {
				http.Error(w, "missing permission: "+string(sdk.PermInstancesWrite), http.StatusForbidden)
				return
			}
		}
		requestedThreadID := strings.TrimSpace(body.ThreadID)
		if requestedThreadID != "" && requestedThreadID != "main" && !installHasPermission(s, installID, sdk.PermThreadsWrite) {
			http.Error(w, "missing permission: "+string(sdk.PermThreadsWrite), http.StatusForbidden)
			return
		}
		agent, err = s.ensureCallbackDeliveryTargetRunning(installID, agent)
		if err != nil {
			http.Error(w, "platform helper: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		port := s.agents.GetPort(id)
		if port == 0 {
			http.Error(w, "agent is not running", http.StatusBadGateway)
			return
		}
		message, err := normalizeCallbackEventMessage(body.Message)
		if err != nil {
			http.Error(w, "invalid message", http.StatusBadRequest)
			return
		}
		if tracked {
			receipt, err := s.sendTrackedAgentEvent(r.Context(), agent, installID, body.SourceEventID, body.ThreadID, message)
			if err != nil {
				switch {
				case errors.Is(err, errAgentEventInvalid):
					http.Error(w, err.Error(), http.StatusBadRequest)
				case errors.Is(err, errAgentEventConflict):
					http.Error(w, err.Error(), http.StatusConflict)
				default:
					http.Error(w, err.Error(), http.StatusBadGateway)
				}
				return
			}
			if receipt.Accepted && !receipt.Duplicate {
				s.deliveredActivity(agent, installID, body.ThreadID)
			}
			writeJSON(w, receipt)
			return
		}
		payload := map[string]any{"message": message}
		if strings.TrimSpace(body.ThreadID) != "" {
			payload["thread_id"] = strings.TrimSpace(body.ThreadID)
		}
		raw, _ := json.Marshal(payload)
		req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/event", port), bytes.NewReader(raw))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if key := s.agents.GetCoreAPIKey(id); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			http.Error(w, "core event: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			raw, _ := io.ReadAll(resp.Body)
			http.Error(w, fmt.Sprintf("core event http %d: %s", resp.StatusCode, string(raw)), http.StatusBadGateway)
			return
		}
		s.deliveredActivity(agent, installID, body.ThreadID)
		writeJSON(w, map[string]any{"queued": true, "message": body.Message})
		return
	}
	http.Error(w, "not found", http.StatusNotFound)
}

// normalizeCallbackEventMessage bridges the richer app callback contract to
// Core's stable event contract without making Core app-aware. Text remains
// text, content-part arrays remain multimodal arrays, and structured app
// events become compact JSON text that any addressed thread can interpret.
func normalizeCallbackEventMessage(raw json.RawMessage) (any, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("message required")
		}
		return text, nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return nil, errors.New("invalid message")
	}
	if _, ok := value.([]any); ok {
		return value, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return string(encoded), nil
}

// ─── /channels/send ────────────────────────────────────────────────

func (s *Server) handleCallbackChannels(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 0 || parts[0] != "send" || r.Method != http.MethodPost {
		http.Error(w, "POST /channels/send only", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Channel   string `json:"channel"`
		ProjectID string `json:"project_id"`
		Message   string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	// Best-effort accept; the actual channel router is set up
	// elsewhere when channels were registered.
	writeJSON(w, map[string]any{"queued": true})
}

// ─── /integrations/:connID/execute ─────────────────────────────────

// POST /integrations/:connID/execute
//
// Body: {"tool": "<tool name>", "input": {...}}
//
// Authorization model:
//  1. Caller is a sidecar (X-Apteva-App-Install-ID set by middleware).
//  2. Install's manifest declares the platform.connections.execute
//     permission.
//  3. The connection is reachable by this install — one of:
//     a. connID appears in the install's integration_bindings, OR
//     b. owner_app_install_id == installID (the app created this
//     connection itself via platform.oauth.start), OR
//     c. created_via='integration' (operator-installed in Settings
//     → Integrations) — any permitted install in the same user's
//     scope may call it. Operator connections are explicitly
//     shared resources; gating them behind a separate role-bind
//     ceremony defeats their purpose.
//  4. When the role is bound (3a), the connection's app_slug must be
//     in the role's compatible_slugs. Skipped for 3b/3c which have
//     no role-dep to validate against.
//
// Without these checks an installed app could enumerate every
// connection in its owner's account.
//
// On success, dispatches through executeIntegrationToolWithRefresh —
// the same code path /connections/:id/execute uses, including OAuth
// refresh + 401 retry + token persistence.
func (s *Server) handleCallbackIntegrations(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 3 && parts[1] == "url-properties" && r.Method == http.MethodGet {
		s.handleCallbackIntegrationURLProperty(w, r, parts[0], parts[2])
		return
	}
	if len(parts) == 3 && parts[0] == "public" && parts[2] == "execute" && r.Method == http.MethodPost {
		s.handleCallbackPublicIntegration(w, r, parts[1])
		return
	}
	if len(parts) != 2 || parts[1] != "execute" || r.Method != http.MethodPost {
		http.Error(w, "unsupported integration callback", http.StatusMethodNotAllowed)
		return
	}
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	connID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || connID <= 0 {
		http.Error(w, "invalid connID", http.StatusBadRequest)
		return
	}
	var body struct {
		FileScope *sdk.FileReferenceScope `json:"file_scope,omitempty"`
		Tool      string                  `json:"tool"`
		Input     map[string]any          `json:"input"`
	}
	// 50 MiB is generous enough for typical file-bearing tool calls
	// (storage.files_upload with a base64 PDF, media uploads, etc.).
	// 1 MiB was the prior cap and silently truncated mid-base64 for
	// any input larger than ~700 KB raw → cryptic "invalid json"
	// errors with no body info. The error includes err.Error() now
	// so EOF mid-decode is distinguishable from real malformed JSON.
	limit := int64(50 << 20)
	if r.ContentLength > limit && s.callerAppName(installID) == "media-studio" && appBindingContains(bindingsForInstall(s, installID)["music_provider"], connID) {
		// Lyria edits echo signed audio from earlier turns.
		limit = 192 << 20
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, limit)).Decode(&body); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.Tool == "" {
		http.Error(w, "tool required", http.StatusBadRequest)
		return
	}
	if body.Input == nil {
		body.Input = map[string]any{}
	}
	delegatedProject, executionInput := sanitizeIntegrationCallbackInput(body.Input)

	usageCtx := integrationUsageContext(r.Context(), executionInput)
	// 2. Permission check.
	if !installHasPermission(s, installID, sdk.PermConnectionsExecute) {
		log.Printf("[INTEGRATIONS-EXEC] DENY install=%d conn=%d reason=missing-permission", installID, connID)
		http.Error(w, "missing permission: "+string(sdk.PermConnectionsExecute), http.StatusForbidden)
		return
	}

	// Look up connection up-front so the access decision can read
	// owner_app_install_id and created_via.
	userID := getUserID(r)
	conn, encCreds, err := s.store.GetConnection(userID, connID)
	if err != nil || conn == nil {
		http.Error(w, "connection not found", http.StatusNotFound)
		return
	}

	// 3. Reachability — accept any of:
	//    a. role-bound via integration_bindings,
	//    b. owned by this install (created itself via oauth.start),
	//    c. operator-installed integration (created_via='integration').
	role, bound := installBoundConnection(s, installID, connID)
	ownerID := connectionOwnerInstallID(s, connID)
	createdVia := connectionCreatedVia(s, connID)
	debugLogf("[INTEGRATIONS-EXEC] install=%d conn=%d slug=%s tool=%s bound=%t role=%q owner=%d created_via=%q",
		installID, connID, conn.AppSlug, body.Tool, bound, role, ownerID, createdVia)
	switch {
	case bound:
		// 4. Slug-compatibility — only meaningful for role-bound (3a).
		// Owner / operator paths have no role-dep to validate against
		// and the caller already passed the permission check.
		dep, err := installRoleDep(s, installID, role)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if dep != nil && dep.Kind != "app" && len(dep.CompatibleSlugs) > 0 && !contains(dep.CompatibleSlugs, conn.AppSlug) {
			log.Printf("[INTEGRATIONS-EXEC] DENY install=%d conn=%d slug=%s reason=incompatible-role role=%q", installID, connID, conn.AppSlug, role)
			http.Error(w, fmt.Sprintf("connection slug %q not in role %q compatible_slugs", conn.AppSlug, role), http.StatusForbidden)
			return
		}
	case ownerID == installID:
		debugLogf("[INTEGRATIONS-EXEC] grant=owner install=%d conn=%d", installID, connID)
	case createdVia == "integration":
		debugLogf("[INTEGRATIONS-EXEC] grant=operator install=%d conn=%d slug=%s", installID, connID, conn.AppSlug)
	default:
		// Dynamic bypass — caller declares requires.dynamic_integration_
		// access and is identified as official (apps_dynamic_call.go).
		// Project isolation is preserved: the connection's project_id
		// must match the caller install's.
		if ok, msg := s.resolveDynamicIntegration(installID, connID, conn.ProjectID, delegatedProject); ok {
			debugLogf("[INTEGRATIONS-EXEC] grant=dynamic install=%d conn=%d slug=%s", installID, connID, conn.AppSlug)
		} else if msg != "" {
			// Eligible caller, wrong project — distinct diagnostic so
			// consumers can tell this apart from "not eligible".
			log.Printf("[INTEGRATIONS-EXEC] DENY install=%d conn=%d reason=%s", installID, connID, msg)
			http.Error(w, msg, http.StatusForbidden)
			return
		} else {
			log.Printf("[INTEGRATIONS-EXEC] DENY install=%d conn=%d slug=%s reason=not-bound-not-owned-not-operator owner=%d created_via=%q",
				installID, connID, conn.AppSlug, ownerID, createdVia)
			http.Error(w, "connection not reachable by this install (not bound, not owned, not operator-installed)", http.StatusForbidden)
			return
		}
	}

	// Resolve catalog tool. Accept the same three forms as
	// handleExecuteTool (the dashboard-facing /connections/:id/execute):
	// bare name, canonical MCP-prefixed form (what /tools returns), or
	// the legacy app-slug-prefixed form. Sidecars discovering tools via
	// /api/connections/:id/tools see the prefixed name, so refusing it
	// here makes the workflows-builder picker hand back tool names that
	// the executor rejects.
	app := s.catalog.Get(conn.AppSlug)
	if app == nil {
		log.Printf("[INTEGRATIONS-EXEC] ERROR install=%d conn=%d slug=%s reason=catalog-entry-missing", installID, connID, conn.AppSlug)
		http.Error(w, "integration app not in catalog: "+conn.AppSlug, http.StatusBadGateway)
		return
	}
	prefix := s.store.CanonicalMCPNameForConnection(conn.ID)
	var tool *AppToolDef
	for i, t := range app.Tools {
		if t.Name == body.Tool || prefix+"_"+t.Name == body.Tool || conn.AppSlug+"_"+t.Name == body.Tool {
			tool = &app.Tools[i]
			break
		}
	}
	if tool == nil && bound && role == "music_provider" && s.callerAppName(installID) == "media-studio" {
		tool = sunoCallbackTool(app, body.Tool)
	}
	if tool == nil {
		http.Error(w, "tool not found on integration: "+body.Tool, http.StatusNotFound)
		return
	}

	var fileCallerContext fileCaller
	if containsFileReference(executionInput) || body.FileScope != nil {
		var ok bool
		fileCallerContext, ok = s.callbackFileCaller(w, r, installID, body.FileScope)
		if !ok {
			return
		}
		if (conn.ProjectID != "" && conn.ProjectID != body.FileScope.ProjectID) || (delegatedProject != "" && delegatedProject != body.FileScope.ProjectID) {
			writeFileProblem(w, fileProblem(403, "file_inaccessible", "connection project does not match file scope"))
			return
		}
	}

	// Decrypt + execute. Mirrors handleExecuteTool exactly.
	plain, err := Decrypt(s.secret, encCreds)
	if err != nil {
		log.Printf("[INTEGRATIONS-EXEC] ERROR install=%d conn=%d slug=%s reason=decrypt-failed", installID, connID, conn.AppSlug)
		http.Error(w, "decryption failed", http.StatusInternalServerError)
		return
	}
	var credentials map[string]string
	_ = json.Unmarshal([]byte(plain), &credentials)

	if grant, ok, err := parseDelegatedProviderCredentials(plain); err != nil {
		log.Printf("[INTEGRATIONS-EXEC] ERROR install=%d conn=%d slug=%s reason=delegated-credentials-invalid", installID, connID, conn.AppSlug)
		http.Error(w, "delegated provider credentials invalid: "+err.Error(), http.StatusBadGateway)
		return
	} else if ok {
		if containsFileReference(executionInput) {
			writeFileProblem(w, fileProblem(400, "unsupported_file_argument", "delegated provider tools do not declare file arguments"))
			return
		}
		finishActivity := s.integrationActivity(r, conn, installID, tool.Name, "")
		result, err := s.executeDelegatedProviderToolContext(usageCtx, installID, connID, conn, grant, tool.Name, executionInput)
		finishActivity(err == nil && (result == nil || result.Success))
		if err != nil {
			log.Printf("[INTEGRATIONS-EXEC] ERROR install=%d conn=%d slug=%s tool=%s error=%s", installID, connID, conn.AppSlug, tool.Name, truncate(integrationLogError(usageCtx, err).Error(), 500))
			writeJSON(w, map[string]any{"success": false, "data": err.Error()})
			return
		}
		if result == nil {
			writeJSON(w, map[string]any{"success": true})
			return
		}
		writeJSON(w, result)
		return
	}

	ctx, err := s.resolveConnectionContext(userID, app, credentials, executionInput)
	if err != nil {
		if isAdmissionFailure(err) {
			writeAdmissionError(w, err)
			return
		}
		log.Printf("[INTEGRATIONS-EXEC] ERROR install=%d conn=%d slug=%s tool=%s error=%s", installID, connID, conn.AppSlug, tool.Name, truncate(integrationLogError(usageCtx, err).Error(), 500))
		s.recordIntegrationUsage(integrationUsageFromResult(usageCtx, conn, installID, s.callerAppName(installID), tool.Name, executionInput, nil, err))
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	persistTargetID := connID
	if ctx.MasterConnID != 0 {
		persistTargetID = ctx.MasterConnID
	}
	environmentID := r.Header.Get("X-Apteva-Environment-Id")
	if environmentID == "" {
		environmentID = r.Header.Get("X-Apteva-Environment-Id")
	}
	if containsFileReference(ctx.Input) {
		resolved, releaseFiles, resolveErr := s.resolveFileArguments(r.Context(), ctx.Input, integrationFileSchema(tool), fileCallerContext)
		if resolveErr != nil {
			writeFileProblem(w, resolveErr)
			return
		}
		defer releaseFiles()
		ctx.Input = resolved
	}
	if environmentID == "" {
		err = s.prepareIntegrationExternalFetch(ctx.App, tool, ctx.Credentials, ctx.Input)
	}
	var result *ExecuteResult
	if err == nil {
		finishActivity := s.integrationActivity(r, conn, installID, tool.Name, environmentID)
		result, err = s.executeConnectionToolWithRefreshContext(usageCtx, persistTargetID, ctx.App, tool, ctx.Credentials, ctx.Input, environmentID)
		finishActivity(err == nil && result != nil && result.Success)
	}
	if err == nil && result != nil && result.Success && fileCallerContext.agentID != 0 {
		result.Data, err = s.storeToolBlobValue(r.Context(), result.Data, fileCallerContext)
	}
	if err != nil && isAdmissionFailure(err) {
		writeAdmissionError(w, err)
		return
	}
	usage := integrationUsageFromResult(usageCtx, conn, installID, s.callerAppName(installID), tool.Name, executionInput, result, err)
	if ev, ok := delegatedUsageFromHeaders(r, usage); ok {
		s.recordDelegatedProviderUsage(ev)
	} else {
		s.recordIntegrationUsage(usage)
	}
	if err != nil {
		log.Printf("[INTEGRATIONS-EXEC] ERROR install=%d conn=%d slug=%s tool=%s error=%s", installID, connID, conn.AppSlug, tool.Name, truncate(usage.Error, 500))
		writeJSON(w, map[string]any{"success": false, "data": err.Error()})
		return
	}
	// Match handleExecuteTool's response shape. The SDK caller can
	// json.Unmarshal the data field into whatever type they expect.
	if result == nil {
		writeJSON(w, map[string]any{"success": true})
		return
	}
	writeJSON(w, result)
}

func (s *Server) handleCallbackIntegrationURLProperty(w http.ResponseWriter, r *http.Request, connIDRaw, property string) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if !installHasPermission(s, installID, sdk.PermConnectionsExecute) {
		http.Error(w, "missing permission: "+string(sdk.PermConnectionsExecute), http.StatusForbidden)
		return
	}
	connID, err := strconv.ParseInt(connIDRaw, 10, 64)
	if err != nil || connID <= 0 {
		http.Error(w, "invalid connID", http.StatusBadRequest)
		return
	}
	conn, encrypted, err := s.store.GetConnection(getUserID(r), connID)
	if err != nil || conn == nil {
		http.Error(w, "connection not found", http.StatusNotFound)
		return
	}
	_, bound := installBoundConnection(s, installID, connID)
	if !bound && connectionOwnerInstallID(s, connID) != installID && connectionCreatedVia(s, connID) != "integration" {
		http.Error(w, "connection not reachable by this install", http.StatusForbidden)
		return
	}
	app := s.catalog.Get(conn.AppSlug)
	def := findURLProperty(app, property)
	if def == nil {
		http.Error(w, "URL property not found", http.StatusNotFound)
		return
	}
	credentials := map[string]string{}
	if encrypted != "" {
		plain, err := Decrypt(s.secret, encrypted)
		if err != nil || json.Unmarshal([]byte(plain), &credentials) != nil {
			http.Error(w, "connection credentials unavailable", http.StatusInternalServerError)
			return
		}
	}
	response := s.urlPropertyResponse(app, *def, integrationOAuthFingerprint(credentials))
	response["integration"] = app.Slug
	response["property"] = property
	writeJSON(w, response)
}

// sanitizeIntegrationCallbackInput separates server-owned routing metadata
// from provider input. App callbacks may use _project_id to authorize a
// dynamic integration call, but upstream APIs must never receive that field.
func sanitizeIntegrationCallbackInput(input map[string]any) (string, map[string]any) {
	projectID, _ := input["_project_id"].(string)
	clean := make(map[string]any, len(input))
	for key, value := range input {
		if key == "_project_id" {
			continue
		}
		clean[key] = value
	}
	return strings.TrimSpace(projectID), clean
}

// ─── /apps/:appName/call ───────────────────────────────────────────

// POST /apps/:appName/call
//
// Body: {"tool": "<tool name>", "input": {...}}
//
// Authorization:
//  1. Caller is a sidecar (X-Apteva-App-Install-ID set).
//  2. Install's manifest declares platform.apps.call permission.
//  3. appName appears in the install's integration_bindings (under
//     a kind=app dep).
//
// On success, calls the target app's /mcp endpoint via the same
// proxy machinery the dashboard uses — credentials in the form of
// the target's APTEVA_APP_TOKEN are injected by handleAppProxy.
func (s *Server) handleCallbackApps(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) >= 2 && parts[1] == "proxy" {
		s.handleCallbackAppProxy(w, r, parts[0], parts[2:])
		return
	}
	if len(parts) == 2 && parts[1] == "batch" && r.Method == http.MethodPost {
		s.handleCallbackAppBatch(w, r, parts[0])
		return
	}
	if len(parts) != 2 || parts[1] != "call" || r.Method != http.MethodPost {
		http.Error(w, "use /apps/:name/call or /apps/:name/proxy/*", http.StatusMethodNotAllowed)
		return
	}
	callStarted := time.Now()
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	targetAppName := parts[0]
	if targetAppName == "" {
		http.Error(w, "appName required", http.StatusBadRequest)
		return
	}
	var body struct {
		TargetInstallID int64          `json:"target_install_id,omitempty"`
		Tool            string         `json:"tool"`
		Input           map[string]any `json:"input"`
	}
	// 50 MiB is generous enough for typical file-bearing tool calls
	// (storage.files_upload with a base64 PDF, media uploads, etc.).
	// 1 MiB was the prior cap and silently truncated mid-base64 for
	// any input larger than ~700 KB raw → cryptic "invalid json"
	// errors with no body info. The error includes err.Error() now
	// so EOF mid-decode is distinguishable from real malformed JSON.
	if err := json.NewDecoder(io.LimitReader(r.Body, 50<<20)).Decode(&body); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.Tool == "" {
		http.Error(w, "tool required", http.StatusBadRequest)
		return
	}
	if body.Input == nil {
		body.Input = map[string]any{}
	}
	requestedProjectID, err := appCallProjectArg(body.Input)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.serveRuntimePassthrough(w, r, installID, targetAppName, body.Tool, body.TargetInstallID, body.Input) {
		return
	}
	authorized, ok := s.authorizeAppCallback(w, installID, targetAppName, requestedProjectID, body.TargetInstallID)
	if !ok {
		return
	}
	target, targetInstallID := authorized.target, authorized.targetInstallID
	effectiveProjectID, callerAppName := authorized.effectiveProject, authorized.callerAppName
	if isPlatformBackupApp(target) {
		// Scheduled calls may only enqueue an existing policy. General backup
		// management and restore require a direct authenticated administrator.
		var owner int64
		_ = s.store.dbQueryRowContext(r.Context(), `SELECT COALESCE(installed_by,0) FROM app_installs WHERE id=?`, installID).Scan(&owner)
		async, _ := body.Input["async"].(bool)
		policyID, _ := body.Input["policy_id"].(float64)
		if callerAppName != "jobs" || !s.isAdmin(owner) || body.Tool != "backup_now" || !async || policyID <= 0 {
			http.Error(w, "backup management requires a direct platform administrator request", http.StatusForbidden)
			return
		}
	}
	asserted, err := s.assertedSubjectPrincipal(r, installID, callerAppName, effectiveProjectID)
	if err != nil {
		writeAssertedSubjectError(w, err)
		return
	}
	authDone := time.Now()
	// Replace rather than preserve routing metadata. The value above is
	// pinned by the caller install or validated against its owning user.
	delete(body.Input, "_project_id")
	if err := s.projectArgConflict(body.Input, effectiveProjectID); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	injectProjectArgAny(body.Input, effectiveProjectID)

	// Construct an MCP tools/call JSON-RPC request and POST to the
	// target's /mcp. The target's withTokenAuth requires its own
	// APTEVA_APP_TOKEN — we use target.Token directly since we're
	// internal to the platform.
	rpc := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      body.Tool,
			"arguments": body.Input,
		},
	}
	rpcBody, _ := json.Marshal(rpc)
	requestContext := withAutomaticAdmissionMetadata(appActivityContext(r), automaticAdmissionMetadata{
		target:     fmt.Sprintf("app:%d", targetInstallID),
		operation:  admissionCallbackIdentity(body.Tool, body.Input),
		caller:     fmt.Sprintf("app:%d", installID),
		source:     fmt.Sprintf("app:%d", installID),
		background: callerAppName == "jobs",
	})
	req, _ := http.NewRequestWithContext(requestContext, "POST", target.SidecarURL+"/mcp", strings.NewReader(string(rpcBody)))
	req.Header.Set("Content-Type", "application/json")
	if target.Token != "" {
		req.Header.Set("Authorization", "Bearer "+target.Token)
	}
	// This identity is minted only after the caller token, platform.apps.call,
	// dependency binding, and project scope have all been verified above. The
	// target SDK uses it to admit app_only tools while rejecting the same tool
	// through an agent-facing MCP connection.
	req.Header.Set(sdk.HeaderBoundCallerInstallID, strconv.FormatInt(installID, 10))
	req.Header.Set(sdk.HeaderBoundCallerAppName, callerAppName)
	setAppCallbackCallerHeaders(req, requestContext, effectiveProjectID)
	setTrustedAppPrincipalHeaders(req, target.Token, asserted)
	if deadline, ok := requestContext.Deadline(); ok {
		req.Header.Set(sdk.HeaderAppCallDeadline, strconv.FormatInt(deadline.UnixMilli(), 10))
	}
	if r.Header.Get(sdk.HeaderAppResultFormat) == sdk.AppResultJSON {
		req.Header.Set(sdk.HeaderAppResultFormat, sdk.AppResultJSON)
	}
	finish := s.beginActivity(effectiveProjectID, "app.call", 0, installID, sdk.ActivityTrace(requestContext), sdk.NativeActivity{TargetInstallID: targetInstallID, Operation: body.Tool})
	success := false
	defer func() { finish(success) }()
	resp, err := s.appCallbackClient().Do(req)
	if err != nil {
		if isAdmissionFailure(err) {
			writeAdmissionError(w, err)
			return
		}
		log.Printf("[APPS-CALL] ERROR caller_install=%d project=%s target=%s tool=%s error=%s", installID, effectiveProjectID, targetAppName, body.Tool, truncate(err.Error(), 500))
		http.Error(w, "target unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("[APPS-CALL] ERROR caller_install=%d project=%s target=%s tool=%s status=%d", installID, effectiveProjectID, targetAppName, body.Tool, resp.StatusCode)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAppCallResponseBytes+1))
	if readErr != nil {
		http.Error(w, "downstream response interrupted", 502)
		return
	}
	if len(respBody) > maxAppCallResponseBytes {
		http.Error(w, "app response too large", 502)
		return
	}
	direct := resp.Header.Get(sdk.HeaderAppResultFormat) == sdk.AppResultJSON && r.Header.Get(sdk.HeaderAppResultFormat) == sdk.AppResultJSON
	success = resp.StatusCode/100 == 2 && json.Valid(respBody) && (direct || appCallProtocolError(respBody) == nil)
	if direct {
		w.Header().Set(sdk.HeaderAppResultFormat, sdk.AppResultJSON)
	}
	// Negotiating clients can decode legacy MCP themselves. Do not strip that
	// envelope without a format marker: application data may contain "error".
	if !direct && r.Header.Get(sdk.HeaderAppResultFormat) != sdk.AppResultJSON && resp.StatusCode >= 200 && resp.StatusCode < 300 && r.Header.Get(sdk.HeaderAppCallResult) == "inner" {
		respBody = unwrapAppCallResult(respBody)
	}
	if wait := resp.Header.Get("X-Apteva-Admission-Wait-Ms"); wait != "" {
		w.Header().Set("X-Apteva-Admission-Wait-Ms", wait)
	}
	w.Header().Set("Server-Timing", fmt.Sprintf("apteva_app_auth;dur=%.1f, apteva_app_dispatch;dur=%.1f", authDone.Sub(callStarted).Seconds()*1000, time.Since(authDone).Seconds()*1000))
	debugLogf("[APPS-CALL] caller_install=%d target=%s tool=%s auth_ms=%.1f dispatch_ms=%.1f total_ms=%.1f", installID, targetAppName, body.Tool, authDone.Sub(callStarted).Seconds()*1000, time.Since(authDone).Seconds()*1000, time.Since(callStarted).Seconds()*1000)
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// appCallProjectArg reads the SDK's delegated project routing field. It is
// accepted only as a string and is never forwarded until appCallProject has
// pinned or authorized it.
func appCallProjectArg(input map[string]any) (string, error) {
	raw, present := input["_project_id"]
	if !present || raw == nil {
		return "", nil
	}
	projectID, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("_project_id must be a string")
	}
	return strings.TrimSpace(projectID), nil
}

// appCallProject resolves the effective project for an authenticated app
// callback. Project installs are pinned to their installation project. Global
// installs may delegate a project only when their owning user can access it.
// An empty project remains valid for genuinely global app tools.
func (s *Server) appCallProject(w http.ResponseWriter, installID int64, requestedProjectID string) (string, bool) {
	metadata, err := s.appMetadata(installID)
	if err != nil || metadata.owner == 0 {
		http.Error(w, "install not found", http.StatusUnauthorized)
		return "", false
	}
	return s.appCallProjectMetadata(w, metadata, requestedProjectID)
}

func (s *Server) appCallProjectMetadata(w http.ResponseWriter, metadata *appInstallMetadata, requestedProjectID string) (string, bool) {
	if metadata.owner == 0 {
		http.Error(w, "install not found", http.StatusUnauthorized)
		return "", false
	}
	installProjectID, ownerUserID := metadata.project, metadata.owner
	requestedProjectID = strings.TrimSpace(requestedProjectID)
	if installProjectID != "" {
		if requestedProjectID != "" && requestedProjectID != installProjectID {
			http.Error(w, "app install is scoped to another project", http.StatusForbidden)
			return "", false
		}
		return installProjectID, true
	}
	if requestedProjectID == "" {
		return "", true
	}
	if s.store.GetPlatformRole(ownerUserID) != PlatformAdmin {
		role, err := s.store.GetProjectRole(requestedProjectID, ownerUserID)
		if err != nil || role.Rank() < ProjectViewer.Rank() {
			http.Error(w, "insufficient role on project", http.StatusForbidden)
			return "", false
		}
	}
	return requestedProjectID, true
}

// handleCallbackAppProxy is the streaming counterpart to CallApp.
// It is intentionally mounted below the authenticated callback
// surface rather than /api/apps/<name>: the caller keeps its own app
// credential, the server verifies platform.apps.call plus the exact
// requires.apps binding, then swaps in the target install's token.
// This supports large downloads, resumable uploads, Range requests,
// and SSE without exposing target credentials or weakening the
// ordinary app proxy's same-install credential rule.
func (s *Server) handleCallbackAppProxy(w http.ResponseWriter, r *http.Request, targetAppName string, tailParts []string) {
	callerInstallID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if targetAppName == "" || len(tailParts) == 0 {
		http.Error(w, "target app and proxy path required", http.StatusBadRequest)
		return
	}
	if !installHasPermission(s, callerInstallID, sdk.PermAppsCall) {
		http.Error(w, "missing permission: "+string(sdk.PermAppsCall), http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	caller, err := s.appMetadata(callerInstallID)
	if err != nil {
		http.Error(w, "calling app unavailable", http.StatusUnauthorized)
		return
	}
	// The requested project only picks among installs this app is already bound
	// to. runtimeCallerProject authorizes it below, before anything is forwarded.
	targetInstallID, err := s.installBoundAppMetadataForProject(caller, targetAppName, strings.TrimSpace(q.Get("project_id")))
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if targetInstallID == 0 {
		http.Error(w, "target app is not bound: "+targetAppName, http.StatusForbidden)
		return
	}
	if err := s.privateAppCallError(callerInstallID, targetInstallID); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if !s.runtimeCallBoundary(w, callerInstallID, targetAppName, targetInstallID) {
		return
	}
	target := s.installedApps.Get(targetInstallID)
	if target == nil || target.SidecarURL == "" {
		http.Error(w, "target app not reachable: "+targetAppName, http.StatusBadGateway)
		return
	}
	if isPlatformBackupApp(target) {
		http.Error(w, "backup management requires a direct platform administrator request", http.StatusForbidden)
		return
	}
	callerAppName := strings.TrimSpace(s.callerAppName(callerInstallID))
	if callerAppName == "" {
		http.Error(w, "calling app is not running", http.StatusUnauthorized)
		return
	}
	// A platform-wide caller has no project of its own and cannot look up the
	// project of an install it is bound to. When it names none, the call runs
	// in the bound target's project, as an ordinary app call does. The project
	// is still authorized below for the same user as before.
	requestedProjectID := strings.TrimSpace(q.Get("project_id"))
	if caller.project == "" && requestedProjectID == "" {
		requestedProjectID = target.ProjectID
	}
	var callerUserID int64
	if caller.project == "" && requestedProjectID == "" {
		// Both installs are platform-wide: there is no project to authorize.
		callerUserID = caller.owner
		if principal, ok := r.Context().Value(appCallbackPrincipalKey{}).(appCallbackPrincipal); ok && principal.installID == callerInstallID && principal.userSession {
			callerUserID = principal.userID
		}
		if callerUserID == 0 {
			http.Error(w, "install not found", http.StatusUnauthorized)
			return
		}
	} else {
		var ok bool
		callerUserID, requestedProjectID, ok = s.runtimeCallerProject(
			w, r, callerInstallID, requestedProjectID, ProjectViewer,
		)
		if !ok {
			return
		}
	}
	if target.ProjectID != "" && requestedProjectID != target.ProjectID {
		http.Error(w, "project_id does not match bound target install", http.StatusForbidden)
		return
	}
	if requestedProjectID != "" {
		q.Set("project_id", requestedProjectID)
	} else {
		q.Del("project_id")
	}
	r.URL.RawQuery = q.Encode()
	asserted, err := s.assertedSubjectPrincipal(r, callerInstallID, callerAppName, requestedProjectID)
	if err != nil {
		writeAssertedSubjectError(w, err)
		return
	}
	for _, part := range tailParts {
		if part == "." || part == ".." {
			http.Error(w, "invalid proxy path", http.StatusBadRequest)
			return
		}
	}

	upstream, err := url.Parse(target.SidecarURL)
	if err != nil {
		http.Error(w, "invalid target sidecar URL", http.StatusInternalServerError)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.URL.Path = "/" + strings.Join(tailParts, "/")
		req.URL.RawPath = ""
		setBoundAppCallHeaders(req, target, callerInstallID, callerAppName, callerUserID, requestedProjectID)
		clearAssertedSubjectHeaders(req)
		setTrustedAppPrincipalHeaders(req, target.Token, asserted)
	}
	configureAppClientIP(proxy, r, target.Token)
	r = r.WithContext(appActivityContext(r))
	r.Header.Set(sdk.HeaderActivityTrace, sdk.ActivityTrace(r.Context()))
	finish := s.beginActivity(requestedProjectID, "app.call", 0, callerInstallID, sdk.ActivityTrace(r.Context()), sdk.NativeActivity{TargetInstallID: targetInstallID, Operation: "http." + r.Method})
	success := false
	defer func() { finish(success) }()
	modify := proxy.ModifyResponse
	proxy.ModifyResponse = func(resp *http.Response) error {
		if modify != nil {
			if err := modify(resp); err != nil {
				return err
			}
		}
		success = resp.StatusCode < 400
		return nil
	}
	proxy.ServeHTTP(w, r)
}

// setBoundAppCallHeaders replaces the caller's identity headers with the
// target's token and the platform-asserted caller, user and project.
func setBoundAppCallHeaders(req *http.Request, target *InstalledApp, callerInstallID int64, callerAppName string, userID int64, projectID string) {
	req.Header.Set("X-User-ID", strconv.FormatInt(userID, 10))
	req.Header.Del("X-Apteva-Project-ID")
	if projectID != "" {
		req.Header.Set("X-Apteva-Project-ID", projectID)
	}
	req.Header.Del("X-Apteva-Subject-Type")
	req.Header.Del("X-Apteva-Original-Authorization")
	if target.Token != "" {
		req.Header.Set("Authorization", "Bearer "+target.Token)
	} else {
		req.Header.Del("Authorization")
	}
	req.Header.Set("X-Apteva-App-Install-ID", strconv.FormatInt(target.InstallID, 10))
	req.Header.Del("X-Apteva-Operator-ID")
	req.Header.Set("X-Apteva-Bound-Caller-Install-ID", strconv.FormatInt(callerInstallID, 10))
	req.Header.Set(sdk.HeaderBoundCallerAppName, callerAppName)
}

// ─── helpers ───────────────────────────────────────────────────────

func requireInstallID(r *http.Request) (int64, error) {
	v := r.Header.Get("X-Apteva-App-Install-ID")
	if v == "" {
		return 0, errors.New("sidecar token required")
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid install id")
	}
	return id, nil
}

// bindingsForInstall returns the parsed integration_bindings JSON for
// an install. Returns an empty map on missing/malformed.
func bindingsForInstall(s *Server, installID int64) map[string]any {
	metadata, err := s.appMetadata(installID)
	if err != nil {
		return map[string]any{}
	}
	return cloneAppBinding(metadata.bindings).(map[string]any)
}

// ─── /oauth/start ──────────────────────────────────────────────────

// POST /oauth/start
//
// Body: {integration_slug, return_url, name?, project_id?}
//
// Creates a pending connection owned by the calling install, returns
// the upstream authorize URL. After the user completes the dance, the
// callback at /oauth/local/callback 302s the browser to return_url
// with ?conn_id=<id>&status=ok so the app can pick up.
//
// Authorization: install must declare platform.oauth.start.
func (s *Server) handleCallbackOAuth(w http.ResponseWriter, r *http.Request, parts []string) {
	if r.Method == http.MethodPost && len(parts) >= 1 && parts[0] == "reconnect" {
		switch {
		case len(parts) == 1:
			s.handleAppOAuthReconnect(w, r, false)
			return
		case len(parts) == 2 && parts[1] == "status":
			s.handleAppOAuthReconnect(w, r, true)
			return
		}
	}
	if len(parts) != 1 || parts[0] != "start" || r.Method != http.MethodPost {
		http.Error(w, "POST /oauth/start only", http.StatusMethodNotAllowed)
		return
	}
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if !installHasPermission(s, installID, sdk.PermOAuthStart) {
		http.Error(w, "missing permission platform.oauth.start", http.StatusForbidden)
		return
	}
	var body struct {
		IntegrationSlug string `json:"integration_slug"`
		ReturnURL       string `json:"return_url"`
		Name            string `json:"name"`
		ProjectID       string `json:"project_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<19)).Decode(&body); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.IntegrationSlug == "" {
		http.Error(w, "integration_slug required", http.StatusBadRequest)
		return
	}
	if body.ReturnURL == "" {
		http.Error(w, "return_url required", http.StatusBadRequest)
		return
	}
	app := s.catalog.Get(body.IntegrationSlug)
	if app == nil {
		http.Error(w, "unknown integration: "+body.IntegrationSlug, http.StatusNotFound)
		return
	}
	if app.Auth.OAuth1 == nil && app.Auth.OAuth2 == nil {
		http.Error(w, body.IntegrationSlug+" has no browser OAuth config — cannot use platform.oauth.start", http.StatusBadRequest)
		return
	}
	// Default name + project from the install if the caller didn't
	// supply them. The install's project is the natural default scope.
	name := body.Name
	if name == "" {
		name = app.Name
	}
	userID, pid, ok := s.runtimeCallerProject(w, r, installID, body.ProjectID, ProjectViewer)
	if !ok {
		return
	}
	setup, err := s.findStoredOAuthSetup(userID, pid, app, installID)
	if err != nil {
		http.Error(w, "oauth start: "+err.Error(), http.StatusBadRequest)
		return
	}

	// nil autoMCP — app-install connections always skip auto-MCP via the
	// owner_app_install_id check; the per-row flag isn't relevant here.
	conn, authURL, err := s.startLocalOAuthResolved(
		userID, app, name, pid,
		setup.ClientID, setup.ClientSecret, setup.Credentials,
		installID, body.ReturnURL, nil,
	)
	if err != nil {
		http.Error(w, "oauth start: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// 10-minute window matches mintOAuthState's TTL.
	expiresAt := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	writeJSON(w, map[string]any{
		"connection_id": conn.ID,
		"authorize_url": authURL,
		"expires_at":    expiresAt,
	})
}

// ─── /threads ──────────────────────────────────────────────────────
//
// Surface for app-spawned sub-threads, including realtime (voice/audio)
// threads bridged by the calling app:
//
//   POST   /threads/ensure         — create a thread or reconcile its live
//                                    directive/tool/MCP profile, atomically
//                                    queueing stable events in either case.
//   POST   /threads/spawn-realtime — create a realtime thread inside
//                                    a target agent; return the audio
//                                    bridge URL the app dials to pipe
//                                    PCM frames.
//   DELETE /threads/{id}           — kill a thread the app spawned.
//                                    Idempotent — 404 on unknown id is
//                                    treated as success.
//
// Generic operations require platform.threads.write. Realtime operations keep
// their separate platform.realtime.spawn cost/safety permission.
// The target agent (RealtimeSpawnRequest.AgentID) must be owned by the
// install's user — otherwise installs could spawn threads inside other
// users' agents.

func (s *Server) handleCallbackThreads(w http.ResponseWriter, r *http.Request, parts []string) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	switch {
	case len(parts) == 1 && parts[0] == "ensure" && r.Method == http.MethodPost:
		if !installHasPermission(s, installID, sdk.PermThreadsWrite) {
			http.Error(w, "missing permission: "+string(sdk.PermThreadsWrite), http.StatusForbidden)
			return
		}
		s.handleCallbackEnsureThread(w, r, installID)
	case len(parts) == 1 && parts[0] == "spawn" && r.Method == http.MethodPost:
		if !installHasPermission(s, installID, sdk.PermThreadsWrite) {
			http.Error(w, "missing permission: "+string(sdk.PermThreadsWrite), http.StatusForbidden)
			return
		}
		s.handleCallbackSpawnThread(w, r, installID)
	case len(parts) == 1 && parts[0] == "spawn-realtime" && r.Method == http.MethodPost:
		if !installHasPermission(s, installID, sdk.PermRealtimeSpawn) {
			http.Error(w, "missing permission: "+string(sdk.PermRealtimeSpawn), http.StatusForbidden)
			return
		}
		s.handleCallbackSpawnRealtime(w, r, installID)
	case len(parts) == 1 && parts[0] != "" && r.Method == http.MethodDelete:
		if !installHasPermission(s, installID, sdk.PermThreadsWrite) &&
			!installHasPermission(s, installID, sdk.PermRealtimeSpawn) {
			http.Error(w, "missing permission: "+string(sdk.PermThreadsWrite), http.StatusForbidden)
			return
		}
		s.handleCallbackKillThread(w, r, installID, parts[0])
	case len(parts) == 2 && parts[0] != "" && parts[1] == "capabilities" && r.Method == http.MethodGet:
		if !installHasPermission(s, installID, sdk.PermRealtimeSpawn) {
			http.Error(w, "missing permission: "+string(sdk.PermRealtimeSpawn), http.StatusForbidden)
			return
		}
		s.handleCallbackRealtimeCapabilities(w, r, installID, parts[0])
	case len(parts) == 2 && parts[0] != "" && parts[1] == "audio-token" && r.Method == http.MethodPost:
		if !installHasPermission(s, installID, sdk.PermRealtimeSpawn) {
			http.Error(w, "missing permission: "+string(sdk.PermRealtimeSpawn), http.StatusForbidden)
			return
		}
		s.handleCallbackRenewRealtimeAudio(w, r, installID, parts[0])
	default:
		http.Error(w, "unsupported threads operation", http.StatusNotFound)
	}
}

func (s *Server) handleCallbackEnsureThread(w http.ResponseWriter, r *http.Request, installID int64) {
	var body sdk.ThreadEnsureRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if body.AgentID <= 0 || strings.TrimSpace(body.ThreadID) == "" {
		http.Error(w, "agent_id and thread_id required", http.StatusBadRequest)
		return
	}
	if err := validateThreadSpawnEvents(body.Events); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agent, err := s.callbackAgentForInstall(r, installID, body.AgentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	scopeCreated, ok := s.bindCallbackThreadProject(w, r, installID, agent, body.ThreadID, body.ProjectID)
	if !ok {
		return
	}
	agent, err = s.ensureCallbackDeliveryTargetRunning(installID, agent)
	if err != nil {
		if scopeCreated {
			_ = s.store.DeleteAgentThreadScope(agent.ID, body.ThreadID)
		}
		http.Error(w, "platform helper: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	inst := framework.InstanceInfo{
		ID: agent.ID, Name: agent.Name, UserID: agent.UserID, ProjectID: agent.ProjectID,
		Port: s.agents.GetPort(agent.ID), CoreAPIKey: s.agents.GetCoreAPIKey(agent.ID),
	}
	mcps := body.MCP
	if mcps == nil {
		mcps, err = s.agentSpawnableMCPNames(agent.ID)
		if err != nil {
			http.Error(w, "load agent capabilities: "+err.Error(), http.StatusBadGateway)
			return
		}
	}
	result, err := s.resolver().ensureThreadOnProvider(
		inst, body.ThreadID, body.DirectiveSuffix, body.Tools, mcps, body.Ephemeral, body.Events, body.ProfileHash,
		s.threadProviderChoiceFor(agent, body.Provider),
	)
	if err != nil {
		if scopeCreated {
			_ = s.store.DeleteAgentThreadScope(agent.ID, body.ThreadID)
		}
		writeThreadCallbackError(w, err)
		return
	}
	writeJSON(w, result)
}

func (s *Server) handleCallbackSpawnThread(w http.ResponseWriter, r *http.Request, installID int64) {
	var body sdk.ThreadSpawnRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if body.AgentID <= 0 || strings.TrimSpace(body.ThreadID) == "" {
		http.Error(w, "agent_id and thread_id required", http.StatusBadRequest)
		return
	}
	if err := validateThreadSpawnEvents(body.Events); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agent, err := s.callbackAgentForInstall(r, installID, body.AgentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	scopeCreated, ok := s.bindCallbackThreadProject(w, r, installID, agent, body.ThreadID, body.ProjectID)
	if !ok {
		return
	}
	agent, err = s.ensureCallbackDeliveryTargetRunning(installID, agent)
	if err != nil {
		if scopeCreated {
			_ = s.store.DeleteAgentThreadScope(agent.ID, body.ThreadID)
		}
		http.Error(w, "platform helper: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	inst := framework.InstanceInfo{
		ID: agent.ID, Name: agent.Name, UserID: agent.UserID, ProjectID: agent.ProjectID,
		Port: s.agents.GetPort(agent.ID), CoreAPIKey: s.agents.GetCoreAPIKey(agent.ID),
	}
	mcps := body.MCP
	if mcps == nil {
		mcps, err = s.agentSpawnableMCPNames(agent.ID)
		if err != nil {
			http.Error(w, "load agent capabilities: "+err.Error(), http.StatusBadGateway)
			return
		}
	}
	result, err := s.resolver().spawnThreadOnProvider(
		inst, body.ThreadID, body.DirectiveSuffix, body.Tools, mcps, body.Ephemeral, body.Events,
		s.threadProviderChoiceFor(agent, body.Provider),
	)
	if err != nil {
		if scopeCreated {
			_ = s.store.DeleteAgentThreadScope(agent.ID, body.ThreadID)
		}
		writeThreadCallbackError(w, err)
		return
	}
	writeJSON(w, result)
}

// bindCallbackThreadProject turns an app-supplied project hint into durable,
// server-owned thread context. The install owner must be a member of the
// project, and a project-scoped ordinary agent cannot be rebound elsewhere.
// Empty project_id remains backward compatible and creates no scope.
func (s *Server) bindCallbackThreadProject(w http.ResponseWriter, r *http.Request, installID int64, agent *Agent, threadID, requestedProjectID string) (bool, bool) {
	requestedProjectID = strings.TrimSpace(requestedProjectID)
	if requestedProjectID == "" {
		return false, true
	}
	_, projectID, ok := s.runtimeCallerProject(w, r, installID, requestedProjectID, ProjectViewer)
	if !ok {
		return false, false
	}
	if agent == nil {
		http.Error(w, "agent not found", http.StatusNotFound)
		return false, false
	}
	if agent.ProjectID != "" && agent.ProjectID != projectID {
		http.Error(w, "thread project does not match target agent project", http.StatusForbidden)
		return false, false
	}
	// A shared app's service identity must not place a user's global Helper in
	// a project that the Helper's owner cannot access.
	if agent.Kind == "platform_helper" && s.store.GetPlatformRole(agent.UserID) != PlatformAdmin {
		role, err := s.store.GetProjectRole(projectID, agent.UserID)
		if err != nil || role.Rank() < ProjectViewer.Rank() {
			http.Error(w, "helper owner cannot access this project", http.StatusForbidden)
			return false, false
		}
	}
	created, err := s.store.BindAgentThreadScope(agent.ID, threadID, projectID, installID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return false, false
	}
	return created, true
}

func validateThreadSpawnEvents(events []sdk.ThreadEvent) error {
	for i, event := range events {
		id := strings.TrimSpace(event.ID)
		if id == "" {
			return fmt.Errorf("events[%d].id required", i)
		}
		if id != event.ID {
			return fmt.Errorf("events[%d].id must not contain surrounding whitespace", i)
		}
		if len(id) > 256 || strings.ContainsAny(id, "\r\n\x00") {
			return fmt.Errorf("events[%d].id must be at most 256 bytes and contain no control separators", i)
		}
		if event.Message == nil {
			return fmt.Errorf("events[%d].message required", i)
		}
		raw, err := json.Marshal(event.Message)
		if err != nil || string(raw) == "null" {
			return fmt.Errorf("events[%d].message required", i)
		}
		var text string
		if json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) == "" {
			return fmt.Errorf("events[%d].message required", i)
		}
		var parts []json.RawMessage
		if len(raw) > 0 && raw[0] == '[' && (json.Unmarshal(raw, &parts) != nil || len(parts) == 0) {
			return fmt.Errorf("events[%d].message required", i)
		}
	}
	return nil
}

func (s *Server) handleCallbackSpawnRealtime(w http.ResponseWriter, r *http.Request, installID int64) {
	var body sdk.RealtimeSpawnRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if body.AgentID == 0 || body.ThreadID == "" || body.Directive == "" {
		http.Error(w, "agent_id, thread_id, directive all required", http.StatusBadRequest)
		return
	}
	if err := validateRealtimeCallContext(body.CallContext); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Authorize: the install's owning user must also own the target
	// agent. Prevents enumeration of other users' agents via
	// well-known thread ids.
	agent, err := s.callbackAgentForInstall(r, installID, body.AgentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	mode, err := normalizeRealtimeCapabilityMode(body.CapabilityMode, body.Tools, body.MCP)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body.CapabilityMode = mode
	switch mode {
	case sdk.RealtimeCapabilitiesInheritAgent:
		body.MCP, err = s.agentSpawnableMCPNames(agent.ID)
		if err != nil {
			log.Printf("[REALTIME-SPAWN] install=%d agent=%d load MCPs: %v", installID, body.AgentID, err)
			http.Error(w, "load agent realtime capabilities: "+err.Error(), http.StatusBadGateway)
			return
		}
		body.Tools = nil
	case sdk.RealtimeCapabilitiesExplicit:
		body.Tools = nonNilStrings(body.Tools)
		body.MCP = nonNilStrings(body.MCP)
	case sdk.RealtimeCapabilitiesNone:
		body.Tools = []string{}
		body.MCP = []string{}
	}

	inst := framework.InstanceInfo{
		ID:         agent.ID,
		Name:       agent.Name,
		UserID:     agent.UserID,
		ProjectID:  agent.ProjectID,
		Port:       s.agents.GetPort(agent.ID),
		CoreAPIKey: s.agents.GetCoreAPIKey(agent.ID),
	}
	res, err := s.resolver().SpawnRealtimeThread(inst, body)
	if err != nil {
		log.Printf("[REALTIME-SPAWN] install=%d agent=%d thread=%q: %v", installID, body.AgentID, body.ThreadID, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	// Return the server's public, token-scoped proxy URL. Sidecars run in
	// separate containers, where 127.0.0.1 is not the host/core process.
	// The proxy authenticates to core without exposing its long-lived key.
	if res.AudioToken != "" && inst.Port != 0 {
		baseURL := s.callbackRealtimeAudioBaseURL(r, installID, body.AgentID)
		bridgeURL, parseErr := publicRealtimeAudioURL(baseURL, body.AgentID, body.ThreadID, res.AudioToken)
		if parseErr != nil {
			http.Error(w, "invalid public server URL", http.StatusInternalServerError)
			return
		}
		res.AudioBridgeURL = bridgeURL
	}
	log.Printf("[REALTIME-SPAWN] install=%d agent=%d thread=%q status=%s capabilities_verified=%t presented_tools=%v connected_mcp=%v",
		installID, body.AgentID, body.ThreadID, res.Status, res.CapabilitiesVerified, res.EffectiveTools, res.EffectiveMCP)
	writeJSON(w, res)
}

func normalizeRealtimeCapabilityMode(mode sdk.RealtimeCapabilityMode, tools, mcp []string) (sdk.RealtimeCapabilityMode, error) {
	if mode == "" {
		// Backward compatibility for pre-mode callers: omitted fields inherit,
		// while any explicitly present field selects the explicit surface.
		if tools == nil && mcp == nil {
			return sdk.RealtimeCapabilitiesInheritAgent, nil
		}
		return sdk.RealtimeCapabilitiesExplicit, nil
	}
	switch mode {
	case sdk.RealtimeCapabilitiesExplicit:
		return mode, nil
	case sdk.RealtimeCapabilitiesInheritAgent, sdk.RealtimeCapabilitiesNone:
		if len(tools) != 0 || len(mcp) != 0 {
			return "", fmt.Errorf("capability_mode %q cannot include tools or mcp", mode)
		}
		return mode, nil
	default:
		return "", fmt.Errorf("invalid capability_mode %q", mode)
	}
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

type callbackMCPServerConfig struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Transport string `json:"transport"`
	NoSpawn   bool   `json:"no_spawn"`
}

func (s *Server) agentSpawnableMCPNames(agentID int64) ([]string, error) {
	port := s.agents.GetPort(agentID)
	if port == 0 {
		return nil, errors.New("agent is not running")
	}
	target := fmt.Sprintf("http://127.0.0.1:%d/config", port)
	resp, err := s.coreDoWithBootWait(agentID, http.MethodGet, target, nil, s.agents.GetCoreAPIKey(agentID))
	if err != nil {
		return nil, fmt.Errorf("read agent config: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("read agent config: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var config struct {
		MCPServers []callbackMCPServerConfig `json:"mcp_servers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&config); err != nil {
		return nil, fmt.Errorf("decode agent config: %w", err)
	}
	return spawnableMCPNames(config.MCPServers), nil
}

func spawnableMCPNames(servers []callbackMCPServerConfig) []string {
	names := make([]string, 0, len(servers))
	seen := make(map[string]bool, len(servers))
	for _, server := range servers {
		name := strings.TrimSpace(server.Name)
		normalHelperGateway := name == "apteva-server" && server.Transport == "http" &&
			strings.Contains(server.URL, "/api/apps/apteva-server/mcp")
		system := (name == "apteva-server" && !normalHelperGateway) || isServerOwnedOutputMCP(name)
		if name == "" || server.NoSpawn || system || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

func (s *Server) handleCallbackKillThread(w http.ResponseWriter, r *http.Request, installID int64, threadID string) {
	// We don't know which agent owns the thread from the path alone —
	// the caller's install scope is the discriminator. For v1 we
	// require the caller to pass agent_id as a query param so the
	// server doesn't have to scan every running instance for the id.
	agentParam := r.URL.Query().Get("agent_id")
	if agentParam == "" {
		http.Error(w, "agent_id query param required for kill", http.StatusBadRequest)
		return
	}
	agentID, err := strconv.ParseInt(agentParam, 10, 64)
	if err != nil || agentID <= 0 {
		http.Error(w, "invalid agent_id", http.StatusBadRequest)
		return
	}
	agent, err := s.callbackAgentForInstall(r, installID, agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	inst := framework.InstanceInfo{
		ID: agent.ID, Name: agent.Name, UserID: agent.UserID, ProjectID: agent.ProjectID,
		Port: s.agents.GetPort(agent.ID), CoreAPIKey: s.agents.GetCoreAPIKey(agent.ID),
	}
	if err := s.resolver().KillThread(inst, threadID); err != nil {
		log.Printf("[REALTIME-KILL] install=%d agent=%d thread=%q: %v", installID, agentID, threadID, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCallbackRenewRealtimeAudio(w http.ResponseWriter, r *http.Request, installID int64, threadID string) {
	agentID, err := strconv.ParseInt(r.URL.Query().Get("agent_id"), 10, 64)
	if err != nil || agentID <= 0 {
		http.Error(w, "valid agent_id query param required", http.StatusBadRequest)
		return
	}
	agent, err := s.callbackAgentForInstall(r, installID, agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	inst := framework.InstanceInfo{
		ID: agent.ID, Name: agent.Name, UserID: agent.UserID, ProjectID: agent.ProjectID,
		Port: s.agents.GetPort(agent.ID), CoreAPIKey: s.agents.GetCoreAPIKey(agent.ID),
	}
	res, err := s.resolver().RenewRealtimeAudioBridge(inst, threadID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if res.AudioToken != "" {
		baseURL := s.callbackRealtimeAudioBaseURL(r, installID, agentID)
		bridgeURL, parseErr := publicRealtimeAudioURL(baseURL, agentID, threadID, res.AudioToken)
		if parseErr != nil {
			http.Error(w, "invalid public server URL", http.StatusInternalServerError)
			return
		}
		res.AudioBridgeURL = bridgeURL
	}
	writeJSON(w, res)
}

func (s *Server) callbackRealtimeAudioBaseURL(r *http.Request, installID, agentID int64) string {
	// The authenticated sidecar already reached this gateway through this
	// origin. Preserve it for ordinary installations as well as managed
	// runtimes: a public URL may unnecessarily route local media via a tunnel.
	// Never substitute localhost; a remote/container sidecar cannot use it.
	return requestReachableBaseURL(r, s.publicBaseURL())
}

// handleCallbackAgentList serves GET /api/apps/callback/agents — the
// SDK's optional AgentDirectoryClient surface. Requires the declared
// platform.instances.read permission. Project-scoped installs are
// pinned to their own project regardless of ?project_id; global
// installs may filter by project or omit it to list every user agent.
// Ordinary listing excludes platform-owned helpers. A global app explicitly
// attached to the caller's active Helper may discover that same Helper, so
// conversation apps can select it without changing the dashboard agent roster.
func (s *Server) handleCallbackAgentList(w http.ResponseWriter, r *http.Request) {
	installID, err := requireInstallID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if !installHasPermission(s, installID, sdk.PermInstancesRead) {
		http.Error(w, "missing permission: "+string(sdk.PermInstancesRead), http.StatusForbidden)
		return
	}
	var installProject string
	if err := s.store.dbQueryRowContext(r.Context(),
		`SELECT COALESCE(project_id,'') FROM app_installs WHERE id=?`, installID,
	).Scan(&installProject); err != nil {
		http.Error(w, "app installation not found", http.StatusNotFound)
		return
	}
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if installProject != "" {
		projectID = installProject
	}
	// In-environment installs (project == environment id) list the
	// environment's agents by alias instead of the operator roster —
	// environment agent rows are kind='environment_agent' and would
	// otherwise be invisible. Every environment agent gets the
	// environment's app MCPs wired at spawn, so attached=true.
	if s.environments != nil && installProject != "" {
		if environment, ok := s.environments.Get(installProject); ok {
			out := []sdk.PlatformInstance{}
			for _, environmentAgent := range environment.Agents() {
				status := "stopped"
				mode := "autonomous"
				icon, iconColor := defaultAgentIcon, defaultAgentIconColor
				if agent, err := s.store.GetAgent(getUserID(r), environmentAgent.AgentID); err == nil && agent != nil {
					if err := s.store.populateAgentAppearance(agent); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					icon, iconColor = agent.Icon, agent.IconColor
					status = agent.Status
					mode = agent.Mode
				}
				out = append(out, sdk.PlatformInstance{
					ID: environmentAgent.AgentID, Name: environmentAgent.Alias,
					Status: status, Mode: mode, ProjectID: environment.ID,
					Icon: icon, IconColor: iconColor,
					DefaultThreadID: "main", AttachedToCaller: true,
				})
			}
			writeJSON(w, out)
			return
		}
	}
	agents, err := s.store.ListAgents(getUserID(r), projectID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Annotate which agents have the calling install bound
	// (app_agent_bindings is derived from live MCP attachments), so
	// capability-aware apps like a2a can scope discovery to agents
	// that actually hold their tools.
	bound := map[int64]bool{}
	if rows, err := s.store.dbQueryContext(r.Context(),
		`SELECT agent_id FROM app_agent_bindings WHERE install_id=? AND enabled=1`, installID,
	); err == nil {
		for rows.Next() {
			var agentID int64
			if rows.Scan(&agentID) == nil {
				bound[agentID] = true
			}
		}
		rows.Close()
	}
	if installProject == "" {
		role, roleErr := s.store.GetProjectRole(projectID, getUserID(r))
		projectAccessible := projectID == "" || s.store.GetPlatformRole(getUserID(r)) == PlatformAdmin || (roleErr == nil && role.Rank() >= ProjectViewer.Rank())
		if helper, err := s.store.GetPlatformHelper(getUserID(r)); err == nil && projectAccessible && helper.ProjectID == "" && bound[helper.ID] && platformHelperActivated(helper) {
			agents = append(agents, *helper)
		}
	}
	if err := s.store.populateAgentAppearances(agents); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]callbackAgent, 0, len(agents))
	for i := range agents {
		agent := &agents[i]
		out = append(out, callbackAgentRecord(agent, sdk.PlatformInstance{
			ID: agent.ID, Name: agent.Name, Status: agent.Status,
			Icon: agent.Icon, IconColor: agent.IconColor,
			Mode: agent.Mode, ProjectID: agent.ProjectID, DefaultThreadID: "main",
			AttachedToCaller: bound[agent.ID],
		}))
	}
	writeJSON(w, out)
}

func (s *Server) callbackAgentForInstall(r *http.Request, installID, agentID int64) (*Agent, error) {
	agent, err := s.store.GetAgent(getUserID(r), agentID)
	if err != nil || agent == nil {
		// Durable app workers have no browser session. An authenticated install
		// may deliver to an explicitly attached agent even when another member
		// owns it. This never applies to a browser user's request or a forged
		// identity header, and revoking the binding revokes access immediately.
		principal, authenticated := r.Context().Value(appCallbackPrincipalKey{}).(appCallbackPrincipal)
		if authenticated && principal.installID == installID && !principal.userSession {
			var ownerID int64
			if lookupErr := s.store.dbQueryRowContext(r.Context(), `SELECT a.user_id FROM agents a
				JOIN app_agent_bindings b ON b.agent_id=a.id
				WHERE a.id=? AND b.install_id=? AND b.enabled=1`, agentID, installID).Scan(&ownerID); lookupErr == nil {
				agent, err = s.store.GetAgent(ownerID, agentID)
			}
		}
	}
	if err != nil || agent == nil {
		return nil, errors.New("agent not found or not owned by this user")
	}
	var installProject string
	if err := s.store.dbQueryRowContext(r.Context(), `SELECT COALESCE(project_id,'') FROM app_installs WHERE id=?`, installID).Scan(&installProject); err != nil {
		return nil, errors.New("app installation not found")
	}
	runtime, runtimeAgent, inRuntime := s.runtimeAgentForInstall(installID, agentID)
	if installProject != "" && installProject != agent.ProjectID && !inRuntime {
		return nil, errors.New("agent does not belong to the app installation project")
	}
	if inRuntime {
		// Environment agents are real transient DB rows for execution, but their
		// app-facing identity is runtime-local. Return a copy so authorization and
		// downstream event/thread calls keep the ephemeral ID while callers never
		// see the generated row name or source project ID.
		projected := *agent
		projected.Name = runtimeAgent.Alias
		projected.ProjectID = runtime.ID
		return &projected, nil
	}
	return agent, nil
}

func (s *Server) runtimeAgentForInstall(installID, agentID int64) (*Environment, *EnvironmentAgent, bool) {
	if s.environments == nil || installID <= 0 || agentID <= 0 {
		return nil, nil, false
	}
	for _, runtime := range s.environments.List() {
		runtimeAgent := runtime.GetAgent(agentID)
		if runtimeAgent == nil {
			continue
		}
		for _, name := range runtime.InstallNames() {
			if install, ok := runtime.Install(name); ok && install.InstallID == installID {
				return runtime, runtimeAgent, true
			}
		}
	}
	return nil, nil, false
}

// ensureCallbackDeliveryTargetRunning gives platform-owned Helper the same
// lazy-start behavior as its first-party chat surface. Ordinary agents retain
// their existing explicit lifecycle: a stopped ordinary agent still produces
// "agent is not running" at the delivery site.
//
// The binding check is the capability boundary. Merely owning a global app
// with thread permission is not enough to wake Helper; the app must have been
// explicitly attached to that Helper through app_agent_bindings.
func (s *Server) ensureCallbackDeliveryTargetRunning(installID int64, agent *Agent) (*Agent, error) {
	if agent == nil {
		return agent, nil
	}
	if agent.Kind != "platform_helper" {
		return s.startAgentOnDemand(agent)
	}
	var enabled int
	if err := s.store.dbQueryRow(`
		SELECT enabled
		  FROM app_agent_bindings
		 WHERE install_id=? AND agent_id=?`,
		installID, agent.ID,
	).Scan(&enabled); err != nil || enabled != 1 {
		return nil, errors.New("calling app is not attached to platform helper")
	}
	if s.agents.IsRunning(agent.ID) {
		return agent, nil
	}
	starter := s.platformHelperStarter
	if starter == nil {
		starter = s.ensureMetaAgentRunning
	}
	started, err := starter(agent.UserID)
	if err != nil {
		return nil, err
	}
	if started == nil || started.ID != agent.ID {
		return nil, errors.New("platform helper identity changed while starting")
	}
	return started, nil
}

func (s *Server) runtimeContainsInstallAndAgent(installID, agentID int64) bool {
	_, _, ok := s.runtimeAgentForInstall(installID, agentID)
	return ok
}

// resolver returns the canonical serverResolver used for forwarding
// to core. Allocated once per call — cheap because it just wraps
// *Server.
func (s *Server) resolver() *serverResolver { return &serverResolver{srv: s} }

// installHasPermission checks the install's approved permission snapshot.
// app_installs.permissions_json is the consent boundary: a manifest update
// may declare new platform permissions, but those permissions are not granted
// until the install row is explicitly backfilled/approved.
func installHasPermission(s *Server, installID int64, perm sdk.Permission) bool {
	metadata, err := s.appMetadata(installID)
	return err == nil && metadata.permissions[perm]
}

// installManifest returns a shared read-only parsed manifest. Callers must not
// mutate it; installation updates go through persisted metadata instead.
func installManifest(s *Server, installID int64) (*sdk.Manifest, error) {
	return installManifestContext(context.Background(), s, installID)
}
func installManifestContext(ctx context.Context, s *Server, installID int64) (*sdk.Manifest, error) {
	metadata, err := s.appMetadataContext(ctx, installID)
	if err != nil {
		return nil, err
	}
	if metadata.manifestErr != nil {
		return nil, metadata.manifestErr
	}
	return &metadata.manifest, nil
}

// installRoleDep returns the IntegrationDep for the named role.
func installRoleDep(s *Server, installID int64, role string) (*sdk.IntegrationDep, error) {
	m, err := installManifest(s, installID)
	if err != nil {
		return nil, err
	}
	for i, d := range m.Requires.Integrations {
		if d.Role == role {
			return &m.Requires.Integrations[i], nil
		}
	}
	return nil, nil
}

// installBoundConnection returns the role name a connection_id is
// bound to in the install's bindings, or ("", false) when missing.
func installBoundConnection(s *Server, installID, connID int64) (string, bool) {
	bindings := bindingsForInstall(s, installID)
	for role, raw := range bindings {
		if appBindingContains(raw, connID) {
			return role, true
		}
	}
	return "", false
}

// installBoundApp returns true if the named app name appears as a
// dependency of the install. Two manifest shapes are recognised:
//
//   - Modern: requires.apps[].name (RequiredAppRef). Bindings are
//     keyed by the dep's app name.
//   - Legacy: requires.integrations[].kind="app" (IntegrationDep).
//     Bindings are keyed by the integration's role.
//
// The bound install must be persisted as running and its AppName must match
// the requested name. Runtime reachability is checked separately by the
// callback handler. Keeping authorization independent from the in-memory
// registry prevents a valid binding from becoming a false 403 during server
// boot, before all sidecars have been registered.
func installBoundApp(s *Server, installID int64, appName string) bool {
	return installBoundAppID(s, installID, appName) != 0
}

// installBoundAppID is the binding-aware sister to installBoundApp:
// returns the install_id of the target app the caller is bound to,
// or 0 when no binding (or the bound install isn't running). Used by
// handleCallbackApps to dispatch app→app calls to the EXACT bound
// install — last-wins GetByName misroutes when multiple project-
// scoped installs of the target exist.
func installBoundAppID(s *Server, installID int64, appName string) int64 {
	metadata, err := s.appMetadata(installID)
	if err != nil {
		return 0
	}
	return s.installBoundAppMetadata(metadata, appName)
}

func (s *Server) installBoundAppMetadata(metadata *appInstallMetadata, appName string) int64 {
	id, _ := s.installBoundAppMetadataForProject(metadata, appName, "")
	return id
}

// Global callers can explicitly bind several project-scoped instances of the
// same dependency. Select only an already-bound instance in the authorized
// project. Scalar bindings and calls without a project retain their existing
// behavior; this never discovers or grants access to an unbound installation.
func (s *Server) installBoundAppMetadataForProject(metadata *appInstallMetadata, appName, projectID string, includeUnavailable ...bool) (int64, error) {
	keepUnavailable := len(includeUnavailable) > 0 && includeUnavailable[0]
	if metadata.manifestErr != nil {
		return 0, nil
	}
	m := &metadata.manifest
	bindings := metadata.bindings
	resolve := func(key string) (int64, error) {
		raw, ok := bindings[key]
		if !ok || raw == nil {
			return 0, nil
		}
		ids, defaultID := appBindingIDs(raw)
		boundInstallID := defaultID
		if boundInstallID == 0 && len(ids) > 0 {
			boundInstallID = ids[0]
		}
		if metadata.project == "" && projectID != "" && len(ids) > 1 {
			matched := int64(0)
			for _, id := range ids {
				bound, err := s.appMetadata(id)
				if err != nil || bound.name != appName || (!keepUnavailable && bound.status != "running") || bound.project != projectID {
					continue
				}
				if matched != 0 {
					return 0, fmt.Errorf("multiple bound %s installations in project", appName)
				}
				matched = id
			}
			if matched != 0 {
				boundInstallID = matched
			}
		}
		if boundInstallID == 0 {
			return 0, nil
		}
		bound, err := s.appMetadata(boundInstallID)
		if err != nil && keepUnavailable && key == appName {
			return boundInstallID, nil
		}
		if err != nil || bound.name != appName || (!keepUnavailable && bound.status != "running") {
			return 0, nil
		}
		return boundInstallID, nil
	}
	for _, dep := range m.Requires.Apps {
		if dep.Name != appName {
			continue
		}
		if id, err := resolve(dep.Name); id != 0 || err != nil {
			return id, err
		}
	}
	for _, dep := range m.Requires.Integrations {
		if dep.Kind != "app" {
			continue
		}
		if id, err := resolve(dep.Role); id != 0 || err != nil {
			return id, err
		}
	}
	return 0, nil
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
