package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	semver "github.com/Masterminds/semver/v3"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// A package is the whole project: the team and its tests, the apps, each app's
// own setup and the dashboard. An import goes through the ordinary system plan,
// so it adds to a project and never removes from it.

const packageReason = "Imported project package"

type packageDashboard struct {
	Layouts *ProjectPresetLayouts     `json:"layouts,omitempty"`
	Setup   []ProjectPresetConnection `json:"setup,omitempty"`
}

func (s *Server) handlePackage(w http.ResponseWriter, r *http.Request, pid string, uid int64, op string) {
	fail := func(err error) {
		switch {
		case errors.Is(err, errSystemConflict):
			http.Error(w, err.Error(), 409)
		default:
			log.Printf("project package failed project=%s: %v", pid, err)
			http.Error(w, "could not process the project package", 500)
		}
	}
	if op == "system/package" {
		out, err := s.exportPackage(r.Context(), pid, uid, r.URL.Query().Get("samples") == "1")
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, out)
		return
	}
	var in spec.PackageRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*spec.MaxBytes+4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(&struct{}{}) != io.EOF || in.Document == "" {
		http.Error(w, "provide one package document", 400)
		return
	}
	pkg, err := spec.ParsePackage([]byte(in.Document))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if op == "system/package/preview" {
		var warnings []string
		if in.Install {
			if s.store.GetPlatformRole(uid) != PlatformAdmin {
				http.Error(w, "a platform administrator must install the missing apps", 403)
				return
			}
			if warnings, err = s.installPackageApps(r, pid, uid, pkg); err != nil {
				fail(err)
				return
			}
		}
		plan, err := s.planPackage(r.Context(), pid, uid, pkg)
		if err != nil {
			fail(err)
			return
		}
		plan.out.Warnings = append(plan.out.Warnings, warnings...)
		writeJSON(w, plan.out)
		return
	}
	out, plan, err := s.applyPackage(r.Context(), pid, uid, pkg, &in)
	if err != nil {
		fail(err)
		return
	}
	if plan != nil {
		http.Error(w, strings.Join(plan.out.Problems, "\n"), 422)
		return
	}
	writeJSON(w, out)
}

func (s *Server) exportPackage(ctx context.Context, pid string, uid int64, samples bool) (*spec.PackageExport, error) {
	st, err := s.store.systemCheckpoint(pid, uid, "Before package export")
	if err != nil {
		return nil, err
	}
	pkg := spec.Package{APIVersion: spec.Version, Kind: spec.PackageKind, System: st.Doc, Apps: map[string]spec.PackageApp{}}
	out := &spec.PackageExport{Warnings: slices.Clone(st.Warnings)}
	used, agentApps := map[string]bool{}, map[string][]string{}
	if b := st.Doc.Bindings; b != nil {
		b.People = nil // Accounts belong to this server.
		for _, k := range slices.Sorted(maps.Keys(b.Capabilities)) {
			switch v := b.Capabilities[k]; v.Type {
			case "app":
				used[v.Name] = true
			case "connection":
				pkg.Connections = append(pkg.Connections, spec.PackageConnection{Name: v.Name, Service: v.Service})
			}
		}
	}
	keys := map[int64]string{}
	for k, a := range st.Rows {
		keys[a.ID] = k
		for _, b := range systemAgentBindings(st.Doc, k, st.Doc.Agents[k]) {
			if b.Type == "app" {
				agentApps[k] = append(agentApps[k], b.Name)
			}
		}
	}
	layouts, setup := s.capturePresetLayouts(uid, pid, keys, func(key, app string) bool { return slices.Contains(agentApps[key], app) })
	raw := systemJSON(packageDashboard{Layouts: layouts, Setup: setup})
	if err = json.Unmarshal([]byte(raw), &pkg.Dashboard); err != nil {
		return nil, err
	}
	for _, app := range projectPresetApps(ProjectPreset{Layouts: layouts, Connections: setup}) {
		used[app] = true
	}
	visible, err := s.visibleProjectPresetApps(pid)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(visible)) {
		app := s.packageApp(visible, name)
		if app == nil {
			if used[name] {
				pkg.Apps[name] = spec.PackageApp{}
			}
			continue
		}
		data, supported, err := s.callProjectData(ctx, app, map[string]any{"export": sdk.ProjectDataExport{ProjectID: pid, Agents: keys, Samples: samples}})
		if err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: its own setup is missing from this package: %v", name, err))
		}
		hasData := supported && err == nil && string(data) != "null"
		if !hasData && !used[name] {
			continue
		}
		entry := spec.PackageApp{Version: app.Manifest.Version, Settings: s.portableAppSettings(app)}
		if hasData {
			if err := json.Unmarshal(data, &entry.Data); err != nil {
				return nil, err
			}
		}
		pkg.Apps[name] = entry
	}
	out.Package = pkg
	if out.YAML, err = pkg.YAML(); err != nil {
		return nil, err
	}
	// Never hand out a file that cannot be imported again.
	if _, err = spec.ParsePackage([]byte(out.YAML)); err != nil {
		return nil, fmt.Errorf("exported package is invalid: %w", err)
	}
	return out, nil
}

func (s *Server) packageApp(visible map[string]visibleProjectPresetApp, name string) *InstalledApp {
	if s.installedApps == nil || visible[name].InstallID == 0 {
		return nil
	}
	app := s.installedApps.Get(visible[name].InstallID)
	if app == nil || app.SidecarURL == "" {
		return nil
	}
	return app
}

// portableAppSettings copies plain choices only. A field that can hold a
// credential, an account or a resource of this server stays behind.
func (s *Server) portableAppSettings(app *InstalledApp) map[string]any {
	config, err := decryptInstallConfig(s, app.InstallID)
	if err != nil {
		return nil
	}
	plain := map[string]any{}
	for _, f := range app.Manifest.ConfigSchema {
		if v, ok := config[f.Name]; ok && slices.Contains([]string{"text", "toggle", "select", "number"}, f.Type) {
			plain[f.Name] = v
		}
	}
	return portablePresetSettings(plain)
}

// callProjectData reports whether the app takes part in packages at all.
func (s *Server) callProjectData(ctx context.Context, app *InstalledApp, in any) (json.RawMessage, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	target := fmt.Sprintf("app:%d", app.InstallID)
	ctx = withAutomaticAdmissionMetadata(ctx, automaticAdmissionMetadata{target: target, operation: "project-data", caller: "platform", source: target})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(app.SidecarURL, "/")+sdk.ProjectDataPath, strings.NewReader(systemJSON(in)))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+app.Token)
	res, err := s.appCallbackClient().Do(req)
	if err != nil {
		return nil, true, errors.New("the app did not answer")
	}
	defer res.Body.Close()
	if res.Header.Get(sdk.HeaderProjectData) == "" {
		return nil, false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, sdk.ProjectDataMaxBytes+1))
	switch {
	case err != nil || len(raw) > sdk.ProjectDataMaxBytes:
		return nil, true, errors.New("the app's answer was too large or incomplete")
	case res.StatusCode != http.StatusOK:
		return nil, true, errors.New(cleanPresetText(string(raw), 500))
	}
	return bytes.TrimSpace(raw), true, nil
}

func (s *Server) importProjectData(ctx context.Context, app *InstalledApp, in sdk.ProjectDataImport) (sdk.ProjectDataResult, error) {
	var out sdk.ProjectDataResult
	raw, supported, err := s.callProjectData(ctx, app, map[string]any{"import": in})
	if err == nil && !supported {
		err = errors.New("this version cannot import project setup")
	}
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

type packagePlan struct {
	out  spec.PackagePlan
	plan *systemPlan
	st   *systemState
	pkg  spec.Package
	apps map[string]*InstalledApp // the ones with setup to import
}

func (p *packagePlan) problem(format string, args ...any) {
	p.out.Problems = append(p.out.Problems, fmt.Sprintf(format, args...))
}
func (p *packagePlan) warn(format string, args ...any) {
	p.out.Warnings = append(p.out.Warnings, fmt.Sprintf(format, args...))
}

func (s *Server) planPackage(ctx context.Context, pid string, uid int64, pkg spec.Package) (*packagePlan, error) {
	st, err := s.store.systemCheckpoint(pid, uid, "Before package import")
	if err != nil {
		return nil, err
	}
	p := &packagePlan{st: st, pkg: pkg, apps: map[string]*InstalledApp{}, out: spec.PackagePlan{Plan: spec.Plan{Base: st.Revision, Changes: []spec.Change{}, CanApply: true}}}
	if err = s.checkPackageApps(p, pid); err != nil {
		return nil, err
	}
	source, err := cloneSystem(pkg.System)
	if err != nil {
		return nil, err
	}
	s.bindPackage(p, pid, uid, &source)
	// Without its apps and connections a team cannot be planned.
	if len(p.out.Problems) > 0 {
		return p, nil
	}
	target, err := cloneSystem(st.Doc)
	if err != nil {
		return nil, err
	}
	p.merge(&target, source)
	if len(p.out.Problems) > 0 {
		return p, nil
	}
	if err = target.Validate(); err != nil {
		p.problem("the combined project is not valid: %v", err)
		return p, nil
	}
	p.plan = s.planSystem(ctx, pid, uid, st, target)
	warnings := p.out.Warnings
	p.out.Plan = p.plan.Plan
	p.out.CanApply = true
	p.out.Warnings = append(slices.Clone(p.plan.Warnings), warnings...)
	ids := map[string]int64{}
	for k := range pkg.System.Agents {
		if a := st.Rows[k]; a != nil {
			ids[k] = a.ID
		} else {
			ids[k] = 0
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.apps)) {
		result, err := s.importProjectData(ctx, p.apps[name], sdk.ProjectDataImport{ProjectID: pid, Agents: ids, Preview: true, Data: json.RawMessage(systemJSON(pkg.Apps[name].Data))})
		if err != nil {
			p.problem("%s: %v", name, err)
			continue
		}
		p.out.Data = append(p.out.Data, packageChanges(name, result)...)
		for _, text := range result.Warnings {
			p.warn("%s: %s", name, text)
		}
	}
	p.out.Plan.Plan = systemDigest([]any{p.plan.Plan.Plan, pkg, p.out.Data})
	return p, nil
}

func packageChanges(app string, r sdk.ProjectDataResult) []spec.PackageDataChange {
	var out []spec.PackageDataChange
	for _, c := range r.Changes {
		out = append(out, spec.PackageDataChange{App: app, Action: c.Action, Kind: c.Kind, Name: c.Name})
	}
	return out
}

func (s *Server) checkPackageApps(p *packagePlan, pid string) error {
	visible, err := s.visibleProjectPresetApps(pid)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(p.pkg.Apps)) {
		want := p.pkg.Apps[name]
		entry := spec.PackageAppPlan{Name: name, Needed: want.Version, Status: "ready"}
		app := s.packageApp(visible, name)
		switch {
		case visible[name].InstallID == 0:
			entry.Status = "missing"
			p.problem("Install %s first", name)
		case want.Data == nil:
			if app != nil {
				entry.Installed = app.Manifest.Version
			}
		case app == nil:
			entry.Status = "missing"
			p.problem("%s is installed but not running", name)
		default:
			entry.Installed = app.Manifest.Version
			if olderVersion(entry.Installed, want.Version) {
				entry.Status = "outdated"
				p.problem("Update %s to %s or newer first (installed: %s)", name, want.Version, entry.Installed)
			}
			p.apps[name] = app
		}
		p.out.Apps = append(p.out.Apps, entry)
	}
	return nil
}
func olderVersion(installed, needed string) bool {
	have, e := semver.NewVersion(installed)
	want, e2 := semver.NewVersion(needed)
	return e == nil && e2 == nil && have.LessThan(want)
}

// bindPackage points the package's references at this server. It only accepts
// an unambiguous match and never creates or borrows a connection.
func (s *Server) bindPackage(p *packagePlan, pid string, uid int64, d *spec.System) {
	if d.Bindings == nil {
		return
	}
	for _, k := range slices.Sorted(maps.Keys(d.Bindings.Capabilities)) {
		b := d.Bindings.Capabilities[k]
		if b.Type == "app" {
			// The same app may be shared here and project-owned there.
			if visible, err := s.visibleProjectPresetApps(pid); err == nil && visible[b.Name].InstallID != 0 {
				b.Scope = visible[b.Name].Scope
				d.Bindings.Capabilities[k] = b
			} else if _, listed := p.pkg.Apps[b.Name]; !listed {
				p.problem("Install %s first", b.Name)
			}
			continue
		}
		want := spec.PackageConnection{Name: b.Name, Service: b.Service}
		match, scope, count, err := s.packageConnection(uid, pid, want)
		entry := spec.PackageConnectionPlan{PackageConnection: want}
		switch {
		case err != nil:
			p.problem("could not look up connections")
		case count == 0:
			p.problem("Connect %s first", b.Service)
		case match == "":
			p.problem("Several %s connections could be used. Name the right one %q", b.Service, b.Name)
		default:
			entry.Match = match
			b.Name, b.Scope = match, scope
			d.Bindings.Capabilities[k] = b
		}
		p.out.Connections = append(p.out.Connections, entry)
	}
	available := map[string]bool{}
	for _, provider := range eligibleProviderPool(s.GetProviderPool(uid, pid)) {
		available[providerKeyFromName(provider.Type)] = true
	}
	for _, k := range slices.Sorted(maps.Keys(d.Bindings.Models)) {
		m := d.Bindings.Models[k]
		if available[providerKeyFromName(m.Provider)] {
			continue
		}
		p.warn("%s is not set up here. Agents that used it start on this project's default model", m.Provider)
		delete(d.Bindings.Models, k)
		for _, agents := range []map[string]spec.Agent{d.Agents, d.Templates} {
			for key, a := range agents {
				if a.Model == k {
					a.Model = ""
					agents[key] = a
				}
			}
		}
		if d.Quality != nil && d.Quality.Model == k {
			d.Quality.Model = ""
		}
		for key, e := range d.Evaluations {
			if e.Quality != nil && e.Quality.Model == k {
				e.Quality.Model = ""
				d.Evaluations[key] = e
			}
		}
	}
}

// packageConnection prefers the same name, then the only one of its service.
func (s *Server) packageConnection(uid int64, pid string, want spec.PackageConnection) (name, scope string, count int, err error) {
	rows, err := s.store.dbQuery(`SELECT name,COALESCE(project_id,'') FROM connections WHERE user_id=? AND app_slug=? AND status='active' AND COALESCE(project_id,'') IN ('',?) ORDER BY CASE WHEN project_id=? THEN 0 ELSE 1 END,id`, uid, want.Service, pid, pid)
	if err != nil {
		return
	}
	defer rows.Close()
	same := 0
	for rows.Next() {
		var n, project string
		if err = rows.Scan(&n, &project); err != nil {
			return
		}
		count++
		if n == want.Name {
			same++
		}
		if same == 1 && n == want.Name || count == 1 {
			name, scope = n, "global"
			if project != "" {
				scope = "project"
			}
		}
	}
	if count > 1 && same == 0 {
		name = ""
	}
	return name, scope, count, rows.Err()
}

func cloneSystem(d spec.System) (out spec.System, err error) {
	err = json.Unmarshal([]byte(systemJSON(d)), &out)
	return
}

// merge adds the package to a project. The preview lists every agent or test
// that changes. Project-wide rules stay as they are when the project has some.
func (p *packagePlan) merge(target *spec.System, source spec.System) {
	mergeMap(&target.Agents, source.Agents)
	mergeMap(&target.Templates, source.Templates)
	mergeMap(&target.Groups, source.Groups)
	mergeMap(&target.Interfaces, source.Interfaces)
	mergeMap(&target.Capabilities, source.Capabilities)
	mergeMap(&target.Scenarios, source.Scenarios)
	mergeMap(&target.Evaluations, source.Evaluations)
	if source.Bindings != nil {
		if target.Bindings == nil {
			target.Bindings = &spec.Bindings{}
		}
		// Agents already here rely on these names.
		for k, b := range source.Bindings.Capabilities {
			if old, ok := target.Bindings.Capabilities[k]; ok && old != b {
				p.problem("%q already names a different app or connection in this project", k)
			}
		}
		for k, m := range source.Bindings.Models {
			if old, ok := target.Bindings.Models[k]; ok && old != m {
				p.problem("%q already names a different model in this project", k)
			}
		}
		mergeMap(&target.Bindings.Capabilities, source.Bindings.Capabilities)
		mergeMap(&target.Bindings.Models, source.Bindings.Models)
	}
	if target.Description == "" {
		target.Description = source.Description
	}
	keepOwn(p, "communication and agent limits", &target.Policies, source.Policies)
	keepOwn(p, "scoring settings", &target.Quality, source.Quality)
	keepOwn(p, "change approval policy", &target.Evolution, source.Evolution)
	keepOwn(p, "test access", &target.EvaluationAccess, source.EvaluationAccess)
}
func mergeMap[V any](target *map[string]V, source map[string]V) {
	if *target == nil && len(source) > 0 {
		*target = map[string]V{}
	}
	maps.Copy(*target, source)
}
func keepOwn[T any](p *packagePlan, label string, target **T, source *T) {
	switch {
	case source == nil:
	case *target == nil:
		*target = source
	case systemJSON(*target) != systemJSON(source):
		p.warn("This project keeps its own %s", label)
	}
}

// applyPackage returns the plan instead of a result when it has problems. The
// approval is nil for a caller that has no separate preview step.
func (s *Server) applyPackage(ctx context.Context, pid string, uid int64, pkg spec.Package, approval *spec.PackageRequest) (*spec.PackageResult, *packagePlan, error) {
	p, st, err := func() (*packagePlan, *systemState, error) {
		agentAdmissionMu.Lock()
		defer agentAdmissionMu.Unlock()
		p, err := s.planPackage(ctx, pid, uid, pkg)
		if err != nil {
			return nil, nil, err
		}
		if approval != nil && (approval.Base != p.out.Base || approval.Plan != p.out.Plan.Plan) {
			return nil, nil, errSystemConflict
		}
		if len(p.out.Problems) > 0 {
			return p, nil, nil
		}
		st, err := s.applySystem(ctx, pid, uid, p.st, p.plan, packageReason)
		return p, st, err
	}()
	if err != nil || st == nil {
		return nil, p, err
	}
	out := &spec.PackageResult{Snapshot: st.snapshot(), Failed: map[string]string{}}
	out.Warnings = append(out.Warnings, p.out.Warnings...)
	ids := map[string]int64{}
	for k := range pkg.System.Agents {
		if a := st.Rows[k]; a != nil {
			ids[k] = a.ID
		}
	}
	// Each app saves its own part. A failure leaves the team in place, and
	// importing again completes what is missing.
	for _, name := range slices.Sorted(maps.Keys(p.apps)) {
		result, err := s.importProjectData(ctx, p.apps[name], sdk.ProjectDataImport{ProjectID: pid, Agents: ids, Data: json.RawMessage(systemJSON(pkg.Apps[name].Data))})
		if err != nil {
			out.Failed[name] = err.Error()
			continue
		}
		out.Data = append(out.Data, packageChanges(name, result)...)
	}
	notices, err := s.applyPackageDashboard(uid, pid, pkg, ids)
	if err != nil {
		out.Failed["dashboard"] = err.Error()
	}
	out.Warnings = append(out.Warnings, notices...)
	return out, nil, nil
}

func (s *Server) applyPackageDashboard(uid int64, pid string, pkg spec.Package, ids map[string]int64) ([]string, error) {
	var d packageDashboard
	if err := json.Unmarshal([]byte(systemJSON(pkg.Dashboard)), &d); err != nil {
		return nil, errors.New("the dashboard layout has an unknown format")
	}
	if d.Layouts == nil {
		return nil, nil
	}
	preset := ProjectPreset{ID: "package-" + presetSlug(pkg.System.Name), Layouts: d.Layouts, Connections: d.Setup}
	for _, k := range slices.Sorted(maps.Keys(pkg.System.Agents)) {
		a := ProjectPresetAgent{Key: k}
		for _, b := range systemAgentBindings(pkg.System, k, pkg.System.Agents[k]) {
			if b.Type == "app" {
				a.Apps = append(a.Apps, b.Name)
			}
		}
		preset.Agents = append(preset.Agents, a)
	}
	if err := validatePresetLayouts(preset); err != nil {
		return nil, err
	}
	home, notices := s.compileProjectPresetDashboardLayout(pid, preset)
	agents, more := s.compilePresetAgentLayouts(pid, preset)
	notices = append(notices, more...)
	return append(notices, s.applyPresetLayouts(uid, pid, &ProjectPresetPreview{Preset: preset, Layout: home, AgentLayouts: agents}, ids)...), nil
}

// installPackageApps adds missing apps and gives only those the packaged
// settings. An app that was already here keeps its own.
func (s *Server) installPackageApps(r *http.Request, pid string, uid int64, pkg spec.Package) ([]string, error) {
	before, err := s.visibleProjectPresetApps(pid)
	if err != nil {
		return nil, err
	}
	warnings := s.installMissingPresetApps(uid, pid, slices.Sorted(maps.Keys(pkg.Apps)), before)
	after, err := s.visibleProjectPresetApps(pid)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(pkg.Apps)) {
		settings := pkg.Apps[name].Settings
		id := after[name].InstallID
		if before[name].InstallID != 0 || id == 0 || len(settings) == 0 {
			continue
		}
		req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/apps/installs/%d/config", id), strings.NewReader(systemJSON(map[string]any{"config": settings}))).WithContext(r.Context())
		rec := httptest.NewRecorder()
		s.handleSetInstallConfig(rec, req)
		if rec.Code != http.StatusOK {
			warnings = append(warnings, fmt.Sprintf("%s: review its settings, they could not be copied", name))
		}
	}
	return warnings, nil
}

// applyPresetPackage imports a captured project with its tests, routes and
// procedures, then starts its agents as a preset always has. It returns nothing
// when the preset has no package, or when the project already has these agents
// or the caller may not change project rules. The preset's agents still apply.
func (s *Server) applyPresetPackage(r *http.Request, pid string, preview *ProjectPresetPreview) (map[string]Agent, []string, error) {
	if preview.Preset.Package == nil {
		return nil, nil, nil
	}
	uid := getUserID(r)
	skipped := func(why string) (map[string]Agent, []string, error) {
		return nil, []string{"Routes, tests and app setup were not added: " + why}, nil
	}
	role, _ := s.store.GetProjectRoleContext(r.Context(), pid, uid)
	if role != ProjectOwner && s.store.GetPlatformRole(uid) != PlatformAdmin {
		return skipped("the project owner has to apply this preset")
	}
	st, err := s.store.systemCheckpoint(pid, uid, "Before package import")
	if err != nil {
		return nil, nil, errors.New("could not read the project")
	}
	pkg := *preview.Preset.Package
	if pkg.System, err = cloneSystem(pkg.System); err != nil {
		return nil, nil, err
	}
	for _, a := range preview.Agents {
		if _, found := s.findPresetAgentByName(pid, a.Name); found || st.Rows[a.Key] != nil {
			return skipped("this project already has " + a.Name)
		}
		next, ok := pkg.System.Agents[a.Key]
		if !ok {
			continue
		}
		next.Name, next.Instructions, next.Mode = a.Name, a.Directive, a.Mode
		pkg.System.Agents[a.Key] = next
	}
	out, plan, err := s.applyPackage(r.Context(), pid, uid, pkg, nil)
	if err != nil {
		log.Printf("preset package failed project=%s: %v", pid, err)
		return nil, nil, errors.New("could not add the preset's project setup")
	}
	if plan != nil {
		return skipped(strings.Join(plan.out.Problems, ". "))
	}
	notices := out.Warnings
	for _, name := range slices.Sorted(maps.Keys(out.Failed)) {
		notices = append(notices, name+": "+out.Failed[name])
	}
	agents := map[string]Agent{}
	for _, a := range preview.Agents {
		id := out.AgentIDs[a.Key]
		if id == 0 {
			continue
		}
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/instances/%d/start", id), nil).WithContext(r.Context())
		req.Header.Set("X-User-ID", r.Header.Get("X-User-ID"))
		rec := httptest.NewRecorder()
		s.handleStartInstance(rec, req)
		if rec.Code/100 != 2 {
			notices = append(notices, a.Name+" was added but not started: "+cleanPresetText(rec.Body.String(), 300))
		}
		if row, err := s.store.GetAgentByID(id); err == nil && row != nil {
			agents[a.Key] = *row
		}
	}
	return agents, notices, nil
}
