package main

// Dependency cascade for app installs.
//
// When an app's manifest declares `requires.apps`, the install handler
// walks the dependency graph and installs every missing app first
// (topological order, deps before dependents). Already-installed apps
// are skipped. Cycles are detected and rejected.
//
// Resolution: each dep is named (manifest.name); the registry tells
// us where to fetch its apteva.yaml. The cascade fetches the
// configured registry once, builds a name → manifest_url map, and
// uses that to resolve every dep recursively.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
)

// installDependencies installs the required entries in
// `manifest.Requires.Apps` recursively. Optional deps are opt-in: they
// are only resolved when the operator supplied a non-null binding for
// that app name. Returns a map keyed by the parent's TOP-LEVEL dep names
// (not transitive grand-deps) → resolved install_id, so the caller can write
// `parent.bindings[depName] = installID`. Built-ins are satisfied
// without a binding entry (id=0); the caller skips writing those.
func (s *Server) installDependencies(userID int64, manifest *sdk.Manifest, projectID string, bindings map[string]any) (map[string]int64, error) {
	if len(manifest.Requires.Apps) == 0 {
		return nil, nil
	}
	if !appDepsNeedResolution(manifest.Requires.Apps, bindings) {
		return nil, nil
	}
	registryName2URL, err := s.loadRegistryNameMap()
	if err != nil {
		return nil, fmt.Errorf("load registry: %w", err)
	}
	visiting := map[string]bool{} // cycle detection
	visited := map[string]bool{}  // already-resolved (installed or in this run)
	resolved := map[string]int64{}
	if err := s.installDepsRecursive(userID, projectID, manifest.Requires.Apps, bindings, registryName2URL, visiting, visited, resolved); err != nil {
		return nil, err
	}
	// Filter resolved down to the parent's top-level dep names — the
	// caller only writes those, since requires.apps is what
	// installBoundApp reads. Transitive grand-deps live on the dep's
	// own bindings (set by its own cascade run).
	out := map[string]int64{}
	for _, d := range manifest.Requires.Apps {
		if id, ok := resolved[normalizeAppName(d.Name)]; ok && id != 0 {
			out[d.Name] = id
		}
	}
	return out, nil
}

func appDepsNeedResolution(deps []sdk.RequiredAppRef, bindings map[string]any) bool {
	for _, dep := range deps {
		if !dep.Optional || appDepExplicitlySelected(dep.Name, bindings) {
			return true
		}
	}
	return false
}

func (s *Server) installDepsRecursive(
	userID int64,
	projectID string,
	deps []sdk.RequiredAppRef,
	bindings map[string]any,
	registryName2URL map[string]string,
	visiting, visited map[string]bool,
	resolved map[string]int64,
) error {
	for _, dep := range deps {
		key := normalizeAppName(dep.Name)
		if dep.Optional && !appDepExplicitlySelected(dep.Name, bindings) {
			log.Printf("[APPS-DEP] optional dep %q not selected — skipping", dep.Name)
			continue
		}
		if visited[key] {
			continue
		}
		if visiting[key] {
			return fmt.Errorf("dependency cycle detected involving %q", dep.Name)
		}

		// Already installed (or built-in)? Record the existing
		// install_id (0 for built-ins) and move on.
		if id, ok := s.findInstalledApp(dep.Name, projectID); ok {
			resolved[key] = id
			visited[key] = true
			continue
		}
		var occupied int
		if err := s.store.dbQueryRow(`SELECT COUNT(*) FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE a.name=? AND (COALESCE(i.project_id,'')=? OR COALESCE(i.project_id,'')='')`, dep.Name, projectID).Scan(&occupied); err != nil {
			return err
		}
		if occupied > 0 {
			// Say which installation is in the way and why, so a failed
			// earlier attempt can be retried or removed instead of guessed at.
			var blockingID int64
			var status, reason string
			_ = s.store.dbQueryRow(`SELECT i.id, i.status, COALESCE(i.error_message,'') FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE a.name=? AND (COALESCE(i.project_id,'')=? OR COALESCE(i.project_id,'')='') ORDER BY (COALESCE(i.project_id,'')=?) DESC, i.id LIMIT 1`, dep.Name, projectID, projectID).Scan(&blockingID, &status, &reason)
			if status == "error" {
				if len(reason) > 300 {
					reason = reason[:300] + "…"
				}
				return fmt.Errorf("dependency %q is installed (install %d) but failed to start: %s. Retry or remove that installation, then install again", dep.Name, blockingID, reason)
			}
			return fmt.Errorf("dependency %q has installations but no ready default (install %d is %s); select an explicit installation or start its default", dep.Name, blockingID, status)
		}
		if info, ok := deprecatedApp(dep.Name); ok {
			return fmt.Errorf("dependency %q is deprecated and can no longer be installed: %s", dep.Name, info.Message)
		}

		// Resolve the dep's manifest URL via the registry.
		manifestURL := registryName2URL[key]
		if manifestURL == "" {
			if dep.Optional {
				log.Printf("[APPS-DEP] optional dep %q not in registry — skipping", dep.Name)
				visited[key] = true
				continue
			}
			return fmt.Errorf("required dep %q not found in registry", dep.Name)
		}

		// Fetch + parse the dep's manifest.
		release, err := s.fetchAndCacheAppRelease(manifestURL)
		depManifest := release.manifest
		if err != nil {
			if dep.Optional {
				log.Printf("[APPS-DEP] optional dep %q manifest fetch failed: %v", dep.Name, err)
				visited[key] = true
				continue
			}
			return fmt.Errorf("fetch dep %q manifest: %w", dep.Name, err)
		}

		// Recurse into the dep's own deps before installing it
		// (topo order — leaves first).
		if len(depManifest.Requires.Apps) > 0 {
			visiting[key] = true
			if err := s.installDepsRecursive(userID, projectID, depManifest.Requires.Apps, bindings, registryName2URL, visiting, visited, resolved); err != nil {
				if dep.Optional {
					log.Printf("[APPS-DEP] optional dep %q sub-deps failed: %v", dep.Name, err)
					visiting[key] = false
					visited[key] = true
					continue
				}
				return err
			}
			visiting[key] = false
		}

		// Install the dep itself.
		newID, err := s.installAppFromManifest(userID, depManifest, projectID, release.components)
		if err != nil {
			if dep.Optional {
				log.Printf("[APPS-DEP] optional dep %q install failed: %v", dep.Name, err)
				visited[key] = true
				continue
			}
			return fmt.Errorf("install dep %q: %w", dep.Name, err)
		}
		log.Printf("[APPS-DEP] installed %q (required by parent) install_id=%d", dep.Name, newID)
		resolved[key] = newID
		visited[key] = true
	}
	return nil
}

func appDepExplicitlySelected(name string, bindings map[string]any) bool {
	if bindings == nil {
		return false
	}
	raw, ok := bindings[name]
	return ok && raw != nil
}

// findInstalledApp resolves an app dep by name to a concrete install_id
// in a scope that satisfies the caller. Returns (0, true) for
// built-in framework apps (no install row, but the dep is satisfied).
// Returns (0, false) when nothing matches.
//
// Scope rules:
//   - projectID == "" (a GLOBAL parent resolving its dep): any
//     existing install of the dep satisfies — sidecar proxies are
//     keyed on app name (apps_mcp.go: /api/apps/<name>/mcp), so we
//     never need two sidecars of the same app just because the
//     parents have different scopes. Without this, installing a
//     global app whose deps already exist project-scoped spawns a
//     second sidecar per dep.
//   - projectID != "" (a PROJECT parent): prefer a same-project
//     install of the dep, fall back to a global install.
func (s *Server) findInstalledApp(name, projectID string) (int64, bool) {
	target := normalizeAppName(name)
	if s.apps != nil {
		for _, a := range s.apps.Loaded() {
			m := a.Manifest()
			if normalizeAppName(m.Slug) == target || normalizeAppName(m.Name) == target {
				// Built-in: no install row to point at, but the dep
				// is satisfied. The cascade treats id=0 as "satisfied
				// without a binding to write" — built-ins aren't
				// reachable via /api/apps/callback/apps so binding
				// them is a no-op anyway.
				return 0, true
			}
		}
	}
	// Resolve the small app catalog first, then constrain the install lookup by
	// app_id. The old implementation normalized names while scanning every
	// running install; a retry storm with many leaked rows made this path burn
	// CPU quadratically. Exact canonical names take the indexed fast path, while
	// the bounded catalog fallback preserves slug/display-name compatibility.
	var appID int64
	err := s.store.dbQueryRow(`SELECT id FROM apps WHERE name=?`, name).Scan(&appID)
	if err == sql.ErrNoRows {
		rows, queryErr := s.store.dbQuery(`SELECT id, name FROM apps`)
		if queryErr != nil {
			return 0, false
		}
		for rows.Next() {
			var candidateID int64
			var candidateName string
			if rows.Scan(&candidateID, &candidateName) == nil && normalizeAppName(candidateName) == target {
				appID = candidateID
				break
			}
		}
		rows.Close()
	} else if err != nil {
		return 0, false
	}
	if appID == 0 {
		return 0, false
	}

	// Select the scope before checking readiness. An unavailable default
	// cannot silently redirect dependency calls to a candidate or global app.
	var installID int64
	var status string
	// Private installations never satisfy a lookup by name.
	query := `SELECT id,status FROM app_installs WHERE app_id=? AND private=0 AND (project_id=? OR project_id='') ORDER BY (project_id=?) DESC,is_default DESC,id LIMIT 1`
	if projectID == "" {
		err = s.store.dbQueryRow(`SELECT id,status FROM app_installs WHERE app_id=? AND private=0 AND is_default=1 ORDER BY (project_id='') DESC,id LIMIT 1`, appID).Scan(&installID, &status)
	} else {
		err = s.store.dbQueryRow(query, appID, projectID, projectID).Scan(&installID, &status)
	}
	if err != nil {
		return 0, false
	}
	var selected bool
	if s.store.dbQueryRow(`SELECT is_default FROM app_installs WHERE id=?`, installID).Scan(&selected) != nil || !selected || status != "running" {
		return 0, false
	}

	return installID, true
}

// loadRegistryNameMap fetches the configured registry once and
// returns a name (normalized) → manifest_url map. Goes through the
// existing registry URL resolution (env override or default github
// raw) so behaviour matches handleMarketplace.
// registryHTTPClient bounds registry and orchestrator lookups made while a
// request or an install waits on them.
var registryHTTPClient = &http.Client{Timeout: 30 * time.Second}

func (s *Server) loadRegistryNameMap() (map[string]string, error) {
	url := getRegistryURLFromEnv()
	if url == "" {
		url = defaultRegistryURL
	}
	resp, err := registryHTTPClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("registry %s returned %d", url, resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	var reg struct {
		Apps []RegistryEntry `json:"apps"`
	}
	if err := json.Unmarshal(body, &reg); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range reg.Apps {
		if e.ManifestURL == "" {
			continue
		}
		out[normalizeAppName(e.Name)] = e.ManifestURL
	}
	return out, nil
}

// requiredAppDependent is a running or pending install whose manifest
// hard-requires the app being uninstalled.
type requiredAppDependent struct {
	name      string
	projectID string
	binding   any
	bound     bool
}

// requiredAppDependents lists the other running or pending installs whose
// manifest hard-requires the app of installID, with their binding for it.
// Optional dependents are left out: they degrade when the app goes away.
func (s *Server) requiredAppDependents(installID int64) ([]requiredAppDependent, error) {
	var targetName string
	err := s.store.dbQueryRow(
		`SELECT a.name FROM apps a JOIN app_installs i ON i.app_id = a.id WHERE i.id = ?`,
		installID,
	).Scan(&targetName)
	if err != nil {
		return nil, err
	}
	target := normalizeAppName(targetName)

	rows, err := s.store.dbQuery(
		`SELECT a.name, COALESCE(NULLIF(i.manifest_json, ''), a.manifest_json),
		        COALESCE(i.integration_bindings, '{}'), COALESCE(i.project_id, '')
		 FROM apps a JOIN app_installs i ON i.app_id = a.id
		 WHERE i.id != ? AND i.status IN ('running', 'pending')`,
		installID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []requiredAppDependent
	for rows.Next() {
		var name, manifestJSON, bindingsJSON, projectID string
		if err := rows.Scan(&name, &manifestJSON, &bindingsJSON, &projectID); err != nil {
			continue
		}
		var m sdk.Manifest
		if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
			continue
		}
		var bindings map[string]any
		_ = json.Unmarshal([]byte(bindingsJSON), &bindings)
		for _, dep := range m.Requires.Apps {
			if dep.Optional || normalizeAppName(dep.Name) != target {
				continue
			}
			raw := bindings[dep.Name]
			out = append(out, requiredAppDependent{name: name, projectID: projectID, binding: raw, bound: appBindingIsSet(raw)})
			break
		}
	}
	return out, rows.Err()
}

// dependentsBlockingUninstall returns the names of running or pending installs
// whose required-app binding points at installID, including multi-install
// `ids` lists. App-to-app calls resolve only through these bindings, so an
// install nothing is bound to can go without breaking a dependent. Empty list
// (and nil err) means the uninstall is safe.
func (s *Server) dependentsBlockingUninstall(installID int64) ([]string, error) {
	dependents, err := s.requiredAppDependents(installID)
	if err != nil {
		return nil, err
	}
	var blockers []string
	for _, dependent := range dependents {
		if appBindingContains(dependent.binding, installID) {
			blockers = append(blockers, dependent.name)
		}
	}
	return blockers, nil
}

// uninstallLeavesDependentsWithoutApp returns a warning for each unbound
// dependent that could use installID and has no other running install of the
// app to bind to. Startup reconciliation binds such a dependent by name, so
// after this uninstall it would have nothing to bind. These do not block.
func (s *Server) uninstallLeavesDependentsWithoutApp(installID int64) ([]string, error) {
	var appID int64
	var appName, targetProject string
	if err := s.store.dbQueryRow(
		`SELECT i.app_id, a.name, COALESCE(i.project_id, '') FROM app_installs i JOIN apps a ON a.id = i.app_id WHERE i.id = ?`,
		installID,
	).Scan(&appID, &appName, &targetProject); err != nil {
		return nil, err
	}
	dependents, err := s.requiredAppDependents(installID)
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, dependent := range dependents {
		if dependent.bound {
			continue
		}
		// A project dependent can use its own project's installs and global
		// ones; a global dependent can use any.
		if dependent.projectID != "" && targetProject != "" && targetProject != dependent.projectID {
			continue
		}
		var others int
		if err := s.store.dbQueryRow(
			`SELECT COUNT(*) FROM app_installs
			 WHERE app_id = ? AND id != ? AND status = 'running'
			   AND (? = '' OR COALESCE(project_id, '') IN (?, ''))`,
			appID, installID, dependent.projectID, dependent.projectID,
		).Scan(&others); err != nil {
			return nil, err
		}
		if others == 0 {
			warnings = append(warnings, fmt.Sprintf("%s requires %s and has no other running installation to use", dependent.name, appName))
		}
	}
	return warnings, nil
}

// writeJSONStatus is writeJSON + an explicit HTTP status. Used by
// the uninstall handler to return 409 with a structured payload
// instead of a plain text error so the dashboard can pretty-print
// the dependents list.
func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// installAppFromManifest creates the apps + app_installs rows for a
// dep and dispatches to the right local-install path. Mirrors the
// happy-path branches of handleInstallApp without the HTTP wrapping.
// Used only by the dependency cascade — operator-driven installs
// still go through handleInstallApp for full validation + responses.
//
// Returns the new install_id so the cascade can record it in the
// parent's bindings JSON.
func (s *Server) installAppFromManifest(userID int64, manifest *sdk.Manifest, projectID string, declarations ...appComponentDeclarations) (int64, error) {
	if info, ok := deprecatedApp(manifest.Name); ok {
		return 0, fmt.Errorf("%s is deprecated and can no longer be installed: %s", manifest.Name, info.Message)
	}
	// A project-scoped parent may require a global-only dependency (notably
	// Conversations). Install that dependency once globally instead of writing
	// an invalid project install that its own manifest would reject through the
	// ordinary install endpoint.
	installProjectID := projectID
	if installProjectID != "" && !manifestAllowsScope(manifest, sdk.ScopeProject) {
		if !manifestAllowsScope(manifest, sdk.ScopeGlobal) {
			return 0, fmt.Errorf("app %s supports neither project nor global dependency scope", manifest.Name)
		}
		installProjectID = ""
	}
	if installProjectID == "" && !manifestAllowsScope(manifest, sdk.ScopeGlobal) {
		return 0, fmt.Errorf("app %s does not support global dependency scope", manifest.Name)
	}
	manifestJSON, _ := json.Marshal(manifest)

	var appID int64
	err := s.store.dbQueryRow(`SELECT id FROM apps WHERE name = ?`, manifest.Name).Scan(&appID)
	if err != nil {
		res, ierr := s.store.dbExec(
			`INSERT INTO apps (name, source, repo, ref, manifest_json) VALUES (?, 'registry', '', '', ?)`,
			manifest.Name, string(manifestJSON))
		if ierr != nil {
			return 0, fmt.Errorf("create app row: %w", ierr)
		}
		appID, _ = res.LastInsertId()
	} else {
		s.updateAppCatalogMetadata(appID, manifest, "registry", "", "")
	}

	permsJSON, _ := json.Marshal(manifest.Requires.Permissions)
	var components appComponentDeclarations
	if len(declarations) > 0 {
		components = declarations[0]
	}
	res, err := s.insertManifestInstall(userID, "", "", manifest.Version, components,
		`INSERT INTO app_installs
		 (app_id, project_id, config_encrypted, status, upgrade_policy, version, manifest_json, source, repo, ref, permissions_json, installed_by)
		 VALUES (?, ?, '', 'pending', 'manual', ?, ?, 'registry', '', '', ?, ?)`,
		appID, installProjectID, manifest.Version, string(manifestJSON), string(permsJSON), userID)
	if err != nil {
		return 0, fmt.Errorf("create install row: %w", err)
	}
	installID, _ := res.LastInsertId()

	// Static and source paths both go through installLocally —
	// installLocally's kind=static branch handles UI-only apps
	// inline; the source path is delegated for kind=source. Service
	// kind goes via the orchestrator and is rare locally; we let
	// installLocally reject it gracefully there.
	switch manifest.Runtime.Kind {
	case "source":
		err := s.installFromSource(installID, manifest, installProjectID, nil)
		if errors.Is(err, errInstallInFlight) {
			err = nil // someone else is building this dependency
		}
		return installID, err
	default:
		err := s.installLocally(installID, manifest, installProjectID, nil)
		if errors.Is(err, errInstallInFlight) {
			err = nil // someone else is installing this dependency
		}
		return installID, err
	}
}

// manifestBindingKeys returns the complete set of binding keys the
// current manifest is allowed to retain. Integration bindings are keyed
// by role; requires.apps bindings are keyed by app name.
func manifestBindingKeys(m *sdk.Manifest) map[string]bool {
	allowed := make(map[string]bool)
	if m == nil {
		return allowed
	}
	for _, dep := range m.Requires.Integrations {
		if key := strings.TrimSpace(dep.Role); key != "" {
			allowed[key] = true
		}
	}
	for _, dep := range m.Requires.Apps {
		if key := strings.TrimSpace(dep.Name); key != "" {
			allowed[key] = true
		}
	}
	return allowed
}

// pruneUnknownManifestBindings removes grants that are no longer
// declared by the current manifest. This is security-sensitive:
// integration_bindings is also the app-to-app authorization surface,
// so preserving an obsolete key preserves an obsolete capability.
func pruneUnknownManifestBindings(m *sdk.Manifest, bindings map[string]any) bool {
	allowed := manifestBindingKeys(m)
	changed := false
	for key := range bindings {
		if !allowed[key] {
			delete(bindings, key)
			changed = true
		}
	}
	return changed
}

// reconcileAppDepBindings reconciles the complete binding set for one
// install against its current manifest. It first removes obsolete
// integration roles and requires.apps keys, then backfills missing
// required app dependencies for parents installed before the cascade
// learned to write them or whose dependencies came online later.
//
// Idempotent: a key already present in integration_bindings is
// preserved verbatim, even if it's nil. That matters for operators
// who explicitly set a dep's binding to null to disable an optional
// integration — a missing key is treated as "never set", a present
// nil key is treated as "deliberately unbound".
//
// Returns true if any keys were written (so callers can decide
// whether to recomputePendingOptions / log).
func (s *Server) reconcileAppDepBindings(installID int64) (bool, error) {
	m, err := installManifest(s, installID)
	if err != nil || m == nil {
		return false, err
	}
	var (
		bindingsRaw string
		projectID   string
	)
	if err := s.store.dbQueryRow(
		`SELECT COALESCE(integration_bindings, '{}'), COALESCE(project_id, '') FROM app_installs WHERE id = ?`,
		installID,
	).Scan(&bindingsRaw, &projectID); err != nil {
		return false, err
	}
	bindings := map[string]any{}
	if err := json.Unmarshal([]byte(bindingsRaw), &bindings); err != nil {
		return false, fmt.Errorf("decode integration_bindings for install %d: %w", installID, err)
	}

	changed := pruneUnknownManifestBindings(m, bindings)
	for _, dep := range m.Requires.Apps {
		if dep.Optional {
			continue
		}
		if _, present := bindings[dep.Name]; present {
			continue // operator may have set null; respect it
		}
		id, ok := s.findInstalledApp(dep.Name, projectID)
		if !ok || id == 0 {
			continue // built-in or not yet installed; nothing to record
		}
		bindings[dep.Name] = id
		changed = true
	}
	if !changed {
		return false, nil
	}
	bj, _ := json.Marshal(bindings)
	if _, err := s.store.dbExec(
		`UPDATE app_installs SET integration_bindings = ? WHERE id = ?`,
		string(bj), installID,
	); err != nil {
		return false, err
	}
	return true, nil
}

// reconcileAllAppDepBindings is the repeatable startup migration for
// bindings. It walks every running install and applies the current
// manifest as the authority, pruning removed roles and app deps while
// healing missing required app-dependency bindings.
func (s *Server) reconcileAllAppDepBindings() {
	rows, err := s.store.dbQuery(`SELECT id FROM app_installs WHERE status = 'running'`)
	if err != nil {
		log.Printf("[APPS-DEP] reconcile-all: %v", err)
		return
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	healed := 0
	for _, id := range ids {
		if changed, err := s.reconcileAppDepBindings(id); err != nil {
			log.Printf("[APPS-DEP] reconcile install=%d: %v", id, err)
		} else if changed {
			healed++
		}
	}
	if healed > 0 {
		log.Printf("[APPS-BIND] reconcile-all: repaired bindings on %d install(s)", healed)
	}
}
