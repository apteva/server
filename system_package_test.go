package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// planner stands in for an app with setup of its own.
type planner struct {
	mu      sync.Mutex
	saved   map[string]map[string]int64 // project, plan name, owner
	refuse  string
	samples bool
}

func (p *planner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.URL.Path != sdk.ProjectDataPath || r.Header.Get("Authorization") != "Bearer planner" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set(sdk.HeaderProjectData, "1")
	var in struct {
		Export *sdk.ProjectDataExport
		Import *sdk.ProjectDataImport
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Export != nil {
		p.samples = in.Export.Samples
		var plans map[string]string
		for name, owner := range p.saved[in.Export.ProjectID] {
			if plans == nil {
				plans = map[string]string{}
			}
			plans[name] = in.Export.Agents[owner]
		}
		writeJSON(w, plans)
		return
	}
	if p.refuse != "" && !in.Import.Preview {
		http.Error(w, p.refuse, 422)
		return
	}
	var plans map[string]string
	_ = json.Unmarshal(in.Import.Data, &plans)
	out := sdk.ProjectDataResult{Changes: []sdk.ProjectDataChange{}}
	project := in.Import.ProjectID
	for name, owner := range plans {
		id, known := in.Import.Agents[owner]
		if !known || id == 0 && !in.Import.Preview {
			http.Error(w, "unknown owner "+owner, 422)
			return
		}
		action := "create"
		if _, ok := p.saved[project][name]; ok {
			action = "unchanged"
		}
		if !in.Import.Preview {
			if p.saved[project] == nil {
				p.saved[project] = map[string]int64{}
			}
			p.saved[project][name] = id
		}
		out.Changes = append(out.Changes, sdk.ProjectDataChange{Action: action, Kind: "plan", Name: name})
	}
	writeJSON(w, out)
}

func installPlanner(t *testing.T, s *Server) (*planner, int64) {
	t.Helper()
	p := &planner{saved: map[string]map[string]int64{}}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	manifest := sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "planner", Version: "1.2.0", ConfigSchema: []sdk.ConfigField{
		{Name: "daily_limit", Type: "text"}, {Name: "api_token", Type: "text"}, {Name: "passphrase", Type: "password"},
	}}
	id := seedInstallWithBindings(t, s, "planner", manifest, nil)
	raw, e := Encrypt(s.secret, `{"daily_limit":"4","api_token":"must-not-leak","passphrase":"must-not-leak"}`)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.store.db.Exec("UPDATE app_installs SET project_id='',config_encrypted=? WHERE id=?", raw, id); e != nil {
		t.Fatal(e)
	}
	if s.installedApps == nil {
		s.installedApps = NewInstalledAppsRegistry()
	}
	s.installedApps.Add(&InstalledApp{InstallID: id, AppName: "planner", SidecarURL: srv.URL, Token: "planner", Manifest: manifest})
	return p, id
}

const packagedTeam = `apiVersion: agentsystem/v1alpha1
kind: System
name: Office
agents:
  desk: {name: Desk, instructions: Answer customers., capabilities: [crm, alerts], communication: {delegate: [files]}}
  files: {name: Files, instructions: Keep records.}
capabilities: {crm: {}, alerts: {}}
bindings:
  capabilities:
    crm: {type: app, name: crm, scope: global}
    alerts: {type: connection, name: CONNECTION, service: pushover}
scenarios:
  greet: {input: {agent: desk, message: Hello}, expect: [{response_received: {from: desk}}]}
`

// shareApp makes a project's app available to every project.
func shareApp(t *testing.T, s *Server, name string) {
	t.Helper()
	for _, q := range []string{"UPDATE app_installs SET project_id='' WHERE app_id=(SELECT id FROM apps WHERE name=?)", "UPDATE mcp_servers SET project_id='' WHERE name=?"} {
		if _, e := s.store.db.Exec(q, name); e != nil {
			t.Fatal(e)
		}
	}
}

func packageFixture(t *testing.T) (*Server, *planner, string, string, spec.Client) {
	t.Helper()
	s, from, c := systemFixture(t)
	s.secret = testSecret()
	s.catalog = createTestCatalog(t)
	p, _ := installPlanner(t, s)
	installTestApp(t, s, from, "crm")
	shareApp(t, s, "crm")
	conn := seedProjectConnection(t, s, from, "pushover")
	if _, e := s.store.CreateMCPServerFromConnection(1, conn, 0); e != nil {
		t.Fatal(e)
	}
	if _, e := s.store.db.Exec("UPDATE connections SET name='Team alerts' WHERE id=?", conn.ID); e != nil {
		t.Fatal(e)
	}
	v := applyOffice(t, c, from, strings.Replace(packagedTeam, "CONNECTION", "Team alerts", 1))
	p.saved[from] = map[string]int64{"Weekly review": v.AgentIDs["files"]}
	target, e := s.store.CreateProject(1, "Copy", "", "")
	if e != nil {
		t.Fatal(e)
	}
	return s, p, from, target.ID, c
}

func TestProjectPackageMovesAWholeProject(t *testing.T) {
	s, p, from, to, c := packageFixture(t)
	ctx := t.Context()
	layout := json.RawMessage(`{"projects":{"` + from + `":{"slots":{"dashboard.home":[{"id":"mine","component":"native:usage","size":"full","settings":{"window":"30d"}}]}}}}`)
	if e := s.store.SetUserUILayout(1, layout); e != nil {
		t.Fatal(e)
	}
	out, e := c.ExportPackage(ctx, from)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Contains(out.YAML, "must-not-leak") || strings.Contains(out.YAML, from) {
		t.Fatal("private data in the package", out.YAML)
	}
	if a := out.Package.Apps["planner"]; a.Version != "1.2.0" || systemJSON(a.Data) != `{"Weekly review":"files"}` || systemJSON(a.Settings) != `{"daily_limit":"4"}` || p.samples {
		t.Fatalf("%+v", a)
	}
	if a, ok := out.Package.Apps["crm"]; !ok || a.Data != nil || len(out.Package.Connections) != 1 {
		t.Fatalf("%+v", out.Package)
	}

	in := spec.PackageRequest{Document: out.YAML}
	status := func(v string) {
		if _, e := s.store.db.Exec("UPDATE app_installs SET status=? WHERE app_id=(SELECT id FROM apps WHERE name='crm')", v); e != nil {
			t.Fatal(e)
		}
	}
	status("stopped")
	plan, e := c.PreviewPackage(ctx, to, in)
	if e != nil {
		t.Fatal(e)
	}
	// Nothing may be planned while the app and the connection are missing.
	if text := strings.Join(plan.Problems, "|"); text != "Install crm first|Connect pushover first" || len(plan.Changes) != 0 {
		t.Fatal(plan)
	}
	status("running")
	conn := seedProjectConnection(t, s, to, "pushover")
	if _, e = s.store.CreateMCPServerFromConnection(1, conn, 0); e != nil {
		t.Fatal(e)
	}
	plan, e = c.PreviewPackage(ctx, to, in)
	if e != nil || len(plan.Problems) != 0 || len(plan.Changes) != 3 || plan.Connections[0].Match != conn.Name {
		t.Fatalf("%v %+v", e, plan)
	}
	if want := []spec.PackageDataChange{{App: "planner", Action: "create", Kind: "plan", Name: "Weekly review"}}; !slices.Equal(plan.Data, want) || len(p.saved[to]) != 0 {
		t.Fatal("a preview must only describe the change", plan.Data)
	}
	if _, e = c.ApplyPackage(ctx, to, in); e == nil {
		t.Fatal("applied without a reviewed plan")
	}
	in.Base, in.Plan = plan.Base, plan.Plan.Plan
	p.refuse = "disk full"
	v, e := c.ApplyPackage(ctx, to, in)
	if e != nil || v.Failed["planner"] != "disk full" || len(v.Definition.Agents) != 2 {
		t.Fatal(e, v)
	}
	// Importing again completes the part that failed and repeats nothing.
	p.refuse = ""
	plan, e = c.PreviewPackage(ctx, to, in)
	if e != nil || len(plan.Changes) != 0 || len(plan.Problems) != 0 {
		t.Fatal(e, plan)
	}
	in.Base, in.Plan = plan.Base, plan.Plan.Plan
	again, e := c.ApplyPackage(ctx, to, in)
	if e != nil || len(again.Failed) != 0 || again.Revision != v.Revision || p.saved[to]["Weekly review"] != v.AgentIDs["files"] {
		t.Fatal(e, again)
	}
	if again.Definition.Name != "Copy" || len(again.Definition.Scenarios) != 1 || again.Definition.Agents["desk"].Communication == nil || again.Definition.Bindings.Capabilities["alerts"].Name != conn.Name {
		t.Fatalf("%+v", again.Definition)
	}
	document, _ := s.store.GetUserUILayoutWithRevision(1)
	home := resolvedDashboardHomeLayout(document, to)
	if !slices.ContainsFunc(home, func(w dashboardWidgetInstance) bool {
		return w.Component == "native:usage" && w.Settings["window"] == "30d"
	}) {
		t.Fatal("lost the dashboard", home)
	}
	for _, a := range again.AgentIDs {
		if row, _ := s.store.GetAgentByID(a); row.Status != "stopped" {
			t.Fatal("an import must not start agents")
		}
	}
}

// A project keeps what it has. Only listed changes happen.
func TestProjectPackageAddsToAnExistingProject(t *testing.T) {
	s, _, from, to, c := packageFixture(t)
	ctx := t.Context()
	conn := seedProjectConnection(t, s, to, "pushover")
	if _, e := s.store.CreateMCPServerFromConnection(1, conn, 0); e != nil {
		t.Fatal(e)
	}
	applyOffice(t, c, to, "apiVersion: agentsystem/v1alpha1\nkind: System\nname: Copy\nagents:\n  own: {name: Own, instructions: Stay.}\npolicies: {max_agents: 5}\n")
	out, e := c.ExportPackage(ctx, from)
	if e != nil {
		t.Fatal(e)
	}
	limit := 9
	pkg := out.Package
	pkg.System.Policies = &spec.Policies{MaxAgents: &limit}
	pkg.System.Bindings.Models = map[string]spec.Model{"smart": {Provider: "absent", Model: "x"}}
	// The app belonged to the other project and is shared here.
	local := pkg.System.Bindings.Capabilities["crm"]
	local.Scope = "project"
	pkg.System.Bindings.Capabilities["crm"] = local
	a := pkg.System.Agents["files"]
	a.Model = "smart"
	pkg.System.Agents["files"] = a
	in := spec.PackageRequest{Document: systemJSON(pkg)}
	plan, e := c.PreviewPackage(ctx, to, in)
	if e != nil || len(plan.Problems) != 0 {
		t.Fatal(e, plan.Problems)
	}
	text := strings.Join(plan.Warnings, "|")
	if !strings.Contains(text, "keeps its own communication and agent limits") || !strings.Contains(text, "absent is not set up here") {
		t.Fatal(text)
	}
	in.Base, in.Plan = plan.Base, plan.Plan.Plan
	v, e := c.ApplyPackage(ctx, to, in)
	if e != nil || len(v.Definition.Agents) != 3 || *v.Definition.Policies.MaxAgents != 5 || v.Definition.Agents["own"].Instructions != "Stay." {
		t.Fatal(e, v.Definition)
	}
	// The same name for another app would silently rewire existing agents.
	b := pkg.System.Bindings.Capabilities["crm"]
	b.Name = "planner"
	pkg.System.Bindings.Capabilities["crm"] = b
	plan, e = c.PreviewPackage(ctx, to, spec.PackageRequest{Document: systemJSON(pkg)})
	if e != nil || len(plan.Problems) != 1 || !strings.Contains(plan.Problems[0], "already names a different app") {
		t.Fatal(e, plan.Problems)
	}
	// Setup from a newer app version may not be understood by an older one.
	app := pkg.Apps["planner"]
	app.Version = "2.0.0"
	pkg.Apps["planner"] = app
	plan, _ = c.PreviewPackage(ctx, to, spec.PackageRequest{Document: systemJSON(pkg)})
	if len(plan.Problems) == 0 || !strings.Contains(plan.Problems[0], "Update planner to 2.0.0") {
		t.Fatal(plan.Problems)
	}
}

func TestCapturedPresetCarriesTheWholeProject(t *testing.T) {
	s, p, from, to, _ := packageFixture(t)
	conn := seedProjectConnection(t, s, to, "pushover")
	if _, e := s.store.CreateMCPServerFromConnection(1, conn, 0); e != nil {
		t.Fatal(e)
	}
	useTeamCore(t, s, to)
	w := httptest.NewRecorder()
	s.handlePresetCapture(w, authedRequest(t, http.MethodPost, "/presets/capture", "", map[string]any{"project_id": from, "name": "Office", "description": "Office team", "category": "work", "scope": "personal"}))
	var preset Preset
	if e := json.Unmarshal(w.Body.Bytes(), &preset); e != nil || w.Code != 201 || preset.Definition.Package == nil {
		t.Fatal(w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleProjectPresetApply(w, authedRequest(t, http.MethodPost, "/", "", map[string]any{"preset_id": preset.ID, "description": "Office team"}), to)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	st, e := s.store.systemCheckpoint(to, 1, "Test")
	if e != nil || len(st.Doc.Agents) != 2 || len(st.Doc.Scenarios) != 1 || st.Doc.Agents["desk"].Communication == nil || p.saved[to]["Weekly review"] != st.Rows["files"].ID {
		t.Fatal(e, w.Body.String())
	}
	if st.Rows["desk"].Status != "running" {
		t.Fatal("a preset starts its agents", w.Body.String())
	}
	// Applying it again keeps the agents and their changes.
	w = httptest.NewRecorder()
	s.handleProjectPresetApply(w, authedRequest(t, http.MethodPost, "/", "", map[string]any{"preset_id": preset.ID, "description": "Office team"}), to)
	if again, _ := s.store.systemCheckpoint(to, 1, "Test"); w.Code != 200 || len(again.Rows) != 2 || !strings.Contains(w.Body.String(), "already has") {
		t.Fatal(w.Body.String())
	}
}
