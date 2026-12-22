package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const officeTest = `apiVersion: agentsystem/v1alpha1
kind: System
name: Office
templates:
  assistant:
    instructions: Record decisions.
    mode: cautious
agents:
  manager:
    name: Manager
    instructions: Delegate work.
    communication: {delegate: [files]}
    creation: {templates: [assistant], max_children: 2}
  files:
    name: File Manager
    template: assistant
    proactivity: 0
groups:
  office: {agents: [manager, files]}
interfaces:
  inbox: {agent: manager, type: conversation}
policies: {max_agents: 4, communication: deny}
`

func systemFixture(t *testing.T) (*Server, string, spec.Client) {
	t.Helper()
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	p, e := s.store.CreateProject(1, "Empty", "", "")
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(http.StripPrefix("/api", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.Header.Set("X-User-ID", "1"); s.handleProject(w, r) })))
	t.Cleanup(srv.Close)
	return s, p.ID, spec.Client{BaseURL: srv.URL}
}
func applyOffice(t *testing.T, c spec.Client, pid, body string) spec.Snapshot {
	t.Helper()
	r := spec.Request{Document: body}
	plan, e := c.Diff(t.Context(), pid, r)
	if e != nil || len(plan.Problems) > 0 {
		t.Fatalf("preview %+v %v", plan, e)
	}
	r.Base = plan.Base
	r.Plan = plan.Plan
	v, e := c.Apply(t.Context(), pid, r)
	if e != nil {
		t.Fatal(e)
	}
	return v
}
func TestProjectSystemRoundTrip(t *testing.T) {
	s, pid, c := systemFixture(t)
	v := applyOffice(t, c, pid, officeTest)
	if len(v.Definition.Agents) != 2 || v.Definition.Agents["files"].Instructions != "Record decisions." {
		t.Fatal(v)
	}
	exp, e := c.Export(t.Context(), pid)
	if e != nil || v.Revision != exp.Revision {
		t.Fatal(exp, e)
	}
	copyProject, e := s.store.CreateProject(1, "Copy", "", "")
	if e != nil {
		t.Fatal(e)
	}
	cp := applyOffice(t, c, copyProject.ID, exp.YAML)
	if cp.YAML != exp.YAML {
		t.Fatalf("roundtrip\n%s\n%s", exp.YAML, cp.YAML)
	}
	if v2 := applyOffice(t, c, pid, exp.YAML); v2.Revision != v.Revision {
		t.Fatal("not idempotent")
	}
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	a := st.Rows["manager"]
	a.Name = "Director"
	a.Directive = "Updated"
	a.Config = `{"api_key":"SECRET","include_channels":false,"mcp_servers":[{"name":"untrusted","url":"https://SECRET"}]}`
	if e = s.store.UpdateAgent(a); e != nil {
		t.Fatal(e)
	}
	v2, e := c.Export(t.Context(), pid)
	if e != nil || v2.Revision != v.Revision+1 || strings.Contains(v2.YAML, "SECRET") || v2.Definition.Agents["manager"].Name != "Director" {
		t.Fatalf("export %v %+v", e, v2)
	}
	plan, e := c.Diff(t.Context(), pid, spec.Request{Restore: v.Revision})
	if e != nil || len(plan.Changes) != 1 {
		t.Fatal(plan, e)
	}
	rev, e := c.Restore(t.Context(), pid, v.Revision, plan)
	if e != nil || rev.YAML != v.YAML {
		t.Fatal(e, rev)
	}
	versions, e := c.Versions(t.Context(), pid)
	if e != nil || len(versions) != 4 {
		t.Fatal(versions, e)
	}
	orig, e := c.Version(t.Context(), pid, v.Revision)
	if e != nil || orig.YAML != v.YAML {
		t.Fatal(orig, e)
	}
	after, e := s.store.GetAgentByID(a.ID)
	if e != nil || !strings.Contains(after.Config, "SECRET") || after.Status != "stopped" {
		t.Fatal(after, e)
	}
}
func TestProjectSystemRejectUnsafeOrStale(t *testing.T) {
	s, pid, c := systemFixture(t)
	ctx := t.Context()
	for _, doc := range []string{officeTest + "token: secret", strings.Replace(officeTest, "[files]", "[missing]", 1), officeTest + "---\n{}", strings.Replace(officeTest, "proactivity: 0", "proactivity: -1", 1)} {
		if _, e := c.Validate(ctx, pid, spec.Request{Document: doc}); e == nil {
			t.Fatalf("accepted %s", doc)
		}
	}
	plan, e := c.Diff(ctx, pid, spec.Request{Document: officeTest})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Apply(ctx, pid, spec.Request{Document: strings.Replace(officeTest, "Delegate", "Changed", 1), Base: plan.Base, Plan: plan.Plan}); e == nil {
		t.Fatal("changed input")
	}
	agent, e := s.store.CreateAgent(1, "Foreign", "Hello", "learn", "{}", pid)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Apply(ctx, pid, spec.Request{Document: officeTest, Base: plan.Base, Plan: plan.Plan}); e == nil {
		t.Fatal("stale")
	}
	if s.store.CountProjectAgents(pid, false) != 1 {
		t.Fatal("mutated")
	}
	w := httptest.NewRecorder()
	r := authedRequest(t, "GET", "/projects/"+pid+"/system", "", nil)
	r.Header.Set("X-User-ID", "2")
	s.handleProject(w, r)
	if w.Code != 403 {
		t.Fatalf("unauthorized %d", w.Code)
	}
	agent.Status = "running"
	if e = s.store.UpdateAgent(agent); e != nil {
		t.Fatal(e)
	}
	cur, e := c.Export(ctx, pid)
	if e != nil {
		t.Fatal(e)
	}
	plan, e = c.Diff(ctx, pid, spec.Request{Document: strings.Replace(cur.YAML, "Hello", "Edited", 1)})
	if e != nil || len(plan.Problems) == 0 {
		t.Fatal("running agent", e, plan)
	}
}
func TestProjectSystemMissingBindings(t *testing.T) {
	s, pid, c := systemFixture(t)
	doc := strings.Replace(officeTest, "proactivity: 0", "capabilities: [files]", 1) + "capabilities: {files: {}}\nbindings: {capabilities: {files: {type: app, name: storage}}}"
	plan, e := c.Diff(t.Context(), pid, spec.Request{Document: doc})
	if e != nil || len(plan.Problems) == 0 {
		t.Fatal(plan, e)
	}
	if _, e = c.Apply(t.Context(), pid, spec.Request{Document: doc, Plan: plan.Plan, Base: plan.Base}); e == nil {
		t.Fatal("missing install allowed")
	}
	if s.store.CountProjectAgents(pid, false) != 0 {
		t.Fatal("partial apply")
	}
}
func TestProjectSystemAtomicRollback(t *testing.T) {
	s, pid, c := systemFixture(t)
	v := applyOffice(t, c, pid, officeTest)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	file := func(k string) string { return filepath.Join(s.agents.instanceDir(st.Rows[k].ID), "config.json") }
	for k, data := range map[string]string{"files": `{"directive":"Old"}`, "manager": "broken"} {
		if e = os.WriteFile(file(k), []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
	}
	doc := strings.NewReplacer("Delegate work.", "Other", "Record decisions.", "Something else").Replace(v.YAML)
	plan, e := c.Diff(t.Context(), pid, spec.Request{Document: doc})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Apply(t.Context(), pid, spec.Request{Document: doc, Base: plan.Base, Plan: plan.Plan}); e == nil {
		t.Fatal("expected invalid disk config")
	}
	b, e := os.ReadFile(file("files"))
	if e != nil || string(b) != `{"directive":"Old"}` {
		t.Fatal(string(b), e)
	}
	current, e := c.Export(t.Context(), pid)
	if e != nil || current.YAML != v.YAML {
		t.Fatal(current, e)
	}
}
func TestProjectSystemGateway(t *testing.T) {
	_, pid, c := systemFixture(t)
	applyOffice(t, c, pid, officeTest)
	api := gatewayAPIClient{baseURL: c.BaseURL + "/api", userID: 1, instanceSecret: "example"}
	for _, td := range systemTools() {
		if !projectToolAllowed(td.Name) || projectConversationGatewayTools[td.Name] {
			t.Fatal(td)
		}
		out, err := gatewaySystemTool(td.Name, map[string]any{"document": officeTest}, pid, api)
		if err != nil || out == nil {
			t.Fatal(td.Name, out, err)
		}
	}
	if _, err := gatewaySystemTool("system_apply", nil, pid, api); err == nil {
		t.Fatal("MCP mutation")
	}
}

func TestProjectSystemAppAndConnection(t *testing.T) {
	s, pid, c := systemFixture(t)
	install := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	if err := s.registerAppMCP(install); err != nil {
		t.Fatal(err)
	}
	conn := seedProjectConnection(t, s, pid, "calendar")
	record, e := s.connectionMCPServer(1, conn.ID, pid, true)
	if e != nil {
		t.Fatal(e)
	}
	doc := strings.Replace(officeTest, "proactivity: 0", `capabilities: [calendar, files]
    permissions:
      files:
        default: deny
        rules:
          - {effect: allow, permission: '*', resource: '/office/*'}`, 1) + `capabilities: {files: {}, calendar: {}}
bindings:
  capabilities:
    files: {type: app, name: storage}
    calendar: {type: connection, service: calendar, name: '` + conn.Name + `'}
`
	v := applyOffice(t, c, pid, doc)
	exp, e := c.Export(t.Context(), pid)
	if e != nil || v.YAML != exp.YAML {
		t.Fatalf("roundtrip: %v\n%s\n%s", e, v.YAML, exp.YAML)
	}
	if strings.Contains(exp.YAML, "http:") || strings.Contains(exp.YAML, "test-secret") || len(exp.Definition.Agents["manager"].Capabilities) != 0 {
		t.Fatal(exp.YAML)
	}
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	files := st.Rows["files"]
	var attachments int
	if e = s.store.dbQueryRow("SELECT COUNT(*) FROM project_activity WHERE agent_id=? AND type='agent.attachment.added'", files.ID).Scan(&attachments); e != nil || attachments != 1 {
		t.Fatalf("expected one attachment event, got %d: %v", attachments, e)
	}
	grants, err := s.fetchGrantsForInstance(install, files.ID)
	if err != nil || grants.DefaultEffect != "deny" || len(grants.Grants) != 1 {
		t.Fatal(grants, err)
	}
	if ok, e := s.store.agentAttachedToInstall(files.ID, install); e != nil || !ok {
		t.Fatal(e, ok)
	}
	// An attachment made after creation can exist only on disk. The startup
	// reconciler and the live attachment path feed the same index.
	manager := st.Rows["manager"]
	configs, e := s.resolveAgentMCPConfigs(1, manager, []int64{record.ID})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.writeStoppedConfigAtomic(manager.ID, func(cfg map[string]any) error { cfg["mcp_servers"] = configs; return nil }); e != nil {
		t.Fatal(e)
	}
	s.reconcileAllAgentAppBindings()
	exp, e = c.Export(t.Context(), pid)
	if e != nil || len(exp.Definition.Agents["manager"].Capabilities) != 1 {
		t.Fatal(exp.YAML, e)
	}
	// No match in another project and no automatic use of the original connection.
	other, e := s.store.CreateProject(1, "Other", "", "")
	if e != nil {
		t.Fatal(e)
	}
	p, e := c.Diff(t.Context(), other.ID, spec.Request{Document: exp.YAML})
	if e != nil || len(p.Problems) == 0 {
		t.Fatal(p, e)
	}
}

func TestProjectSystemMemberAndDatabaseIsolation(t *testing.T) {
	s, pid, c := systemFixture(t)
	v := applyOffice(t, c, pid, officeTest)
	if _, e := s.store.db.Exec("INSERT INTO users(id,email,password_hash,role) VALUES(2,'viewer@local','hash','user')"); e != nil {
		t.Fatal(e)
	}
	if e := s.store.AddProjectMember(pid, 2, ProjectViewer, 1); e != nil {
		t.Fatal(e)
	}
	for _, op := range []string{"", "/diff", "/versions", "/apply"} {
		w := httptest.NewRecorder()
		method := "GET"
		if op == "/diff" || op == "/apply" {
			method = "POST"
		}
		r := authedRequest(t, method, "/projects/"+pid+"/system"+op, "", nil)
		r.Header.Set("X-User-ID", "2")
		s.handleProject(w, r)
		if w.Code != 403 {
			t.Fatalf("%s viewer %d", op, w.Code)
		}
	}
	other, e := s.store.CreateProject(1, "Other", "", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Version(t.Context(), other.ID, v.Revision); e == nil {
		t.Fatal("cross-project history leak")
	}
}

func TestProjectSystemNativeChangesAndReferenceCleanup(t *testing.T) {
	s, pid, c := systemFixture(t)
	v := applyOffice(t, c, pid, officeTest)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.store.DeleteAgent(1, st.Rows["files"].ID); e != nil {
		t.Fatal(e)
	}
	changed, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = spec.Parse([]byte(changed.YAML)); e != nil || strings.Contains(changed.YAML, "file-manager") {
		t.Fatal(e, changed.YAML)
	}
	plan, e := c.Diff(t.Context(), pid, spec.Request{Restore: v.Revision})
	if e != nil || len(plan.Problems) > 0 {
		t.Fatal(e, plan)
	}
	after, e := c.Restore(t.Context(), pid, v.Revision, plan)
	if e != nil || after.YAML != v.YAML {
		t.Fatal(after, e)
	}
}

func TestProjectSystemPrivateAPIAndProjectName(t *testing.T) {
	s, pid, c := systemFixture(t)
	key := testPrivateAPIKey(t, s)
	for _, auth := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/projects/"+pid+"/system", nil)
		if auth {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		s.authMiddleware(s.handleProject)(rec, req)
		if auth && rec.Code != 200 || !auth && rec.Code < 400 {
			t.Fatalf("authorized=%v: %d %s", auth, rec.Code, rec.Body.String())
		}
	}
	ctx := t.Context()
	req := spec.Request{Document: officeTest, KeepProjectName: true}
	plan, e := c.Diff(ctx, pid, req)
	if e != nil || len(plan.Problems) != 0 {
		t.Fatal(e, plan)
	}
	req.Base, req.Plan = plan.Base, plan.Plan
	v, e := c.Apply(ctx, pid, req)
	if e != nil || v.Definition.Name != "Empty" {
		t.Fatal(e, v)
	}
	for _, body := range []string{
		strings.Replace(officeTest, "name: Manager", "name: __environment_hidden", 1),
		officeTest + "capabilities: {one: {}, two: {}}\nbindings: {capabilities: {one: {type: app, name: storage}, two: {type: app, name: storage, scope: project}}}",
	} {
		plan, e := c.Validate(ctx, pid, spec.Request{Document: body})
		if e != nil || len(plan.Problems) == 0 {
			t.Fatal(e, plan)
		}
	}
}

func TestProjectSystemLinkedTemplateAndModel(t *testing.T) {
	s, pid, c := systemFixture(t)
	tpl := templateTestCreate(t, s, "Support", "Answer support requests.", "cautious")
	a := templateTestMustCreateAgent(t, s, map[string]any{"name": "Support A", "project_id": pid, "template_id": tpl.ID, "template_version": 1})
	templateTestNewVersion(t, s, tpl.ID, "New version.", "cautious", 1)
	a = templateTestAgent(t, s, a.ID)
	a.Config = `{"default_provider":"openai","model_override":{"provider":"openai","model":"test-model"},"reasoning":"medium","providers":[{"api_key":"sensitive-token"}]}`
	if err := s.store.UpdateAgent(a); err != nil {
		t.Fatal(err)
	}
	v, e := c.Export(t.Context(), pid)
	if e != nil {
		t.Fatal(e)
	}
	def := v.Definition
	agent := def.Agents["support-a"]
	if agent.Template == "" || def.Templates[agent.Template].Instructions != "Answer support requests." || def.Bindings == nil || def.Bindings.Models[agent.Model].Model != "test-model" || agent.Reasoning == nil || agent.Reasoning.Effort != "medium" || strings.Contains(v.YAML, "sensitive-token") {
		t.Fatal(v.YAML)
	}
	if _, e := spec.Parse([]byte(v.YAML)); e != nil {
		t.Fatal(e)
	}
}

func TestProjectSystemEditorReviewOnly(t *testing.T) {
	s, pid, c := systemFixture(t)
	v := applyOffice(t, c, pid, officeTest)
	if _, e := s.store.db.Exec("INSERT INTO users(id,email,password_hash,role) VALUES(2,'editor@local','hash','user')"); e != nil {
		t.Fatal(e)
	}
	if e := s.store.AddProjectMember(pid, 2, ProjectEditor, 1); e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(http.StripPrefix("/api", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.Header.Set("X-User-ID", "2"); s.handleProject(w, r) })))
	defer srv.Close()
	editor := spec.Client{BaseURL: srv.URL}
	q := spec.Request{Document: strings.Replace(v.YAML, "name: Office", "name: Updated", 1)}
	plan, e := editor.Diff(t.Context(), pid, q)
	if e != nil || plan.CanApply || len(plan.Changes) != 1 || plan.Changes[0].Before["name"] != "Office" || plan.Changes[0].After["name"] != "Updated" {
		t.Fatal(plan, e)
	}
	if len(plan.Changes[0].After) != 1 {
		t.Fatal("unrelated fields in diff")
	}
	q.Base, q.Plan = plan.Base, plan.Plan
	if _, e = editor.Apply(t.Context(), pid, q); e == nil || !strings.Contains(e.Error(), "403") {
		t.Fatal("editor applied", e)
	}
	ownerPlan, e := c.Diff(t.Context(), pid, q)
	if e != nil || !ownerPlan.CanApply {
		t.Fatal(e, ownerPlan)
	}
	if _, e = c.Apply(t.Context(), pid, q); e == nil || !strings.Contains(e.Error(), "409") {
		t.Fatal("transferred review", e)
	}
}

func TestProjectSystemMoveAndAliasReuse(t *testing.T) {
	s, pid, c := systemFixture(t)
	other, e := s.store.CreateProject(1, "Other", "", "")
	if e != nil {
		t.Fatal(e)
	}
	a, e := s.store.CreateAgent(1, "Agent", "Original", "cautious", "{}", pid)
	if e != nil {
		t.Fatal(e)
	}
	a, e = s.store.GetAgentByID(a.ID)
	if e != nil {
		t.Fatal(e)
	}
	a.ProjectID = other.ID
	if e = s.store.UpdateAgent(a); e != nil {
		t.Fatal(e)
	}
	if _, e = s.store.CreateAgent(1, "Agent", "Replacement", "cautious", "{}", pid); e != nil {
		t.Fatal(e)
	}
	for project, want := range map[string]string{pid: "Replacement", other.ID: "Original"} {
		v, e := c.Export(t.Context(), project)
		if e != nil || v.Definition.Agents["agent"].Instructions != want || len(v.Definition.Agents) != 1 {
			t.Fatal(e, v)
		}
	}
}

func TestProjectSystemInheritedAppPermissions(t *testing.T) {
	s, pid, c := systemFixture(t)
	install := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	if err := s.registerAppMCP(install); err != nil {
		t.Fatal(err)
	}
	if _, e := s.store.db.Exec("UPDATE app_installs SET default_effect='deny' WHERE id=?", install); e != nil {
		t.Fatal(e)
	}
	doc := strings.Replace(officeTest, "proactivity: 0", "capabilities: [files]", 1) + "capabilities: {files: {}}\nbindings: {capabilities: {files: {type: app, name: storage}}}"
	v := applyOffice(t, c, pid, doc)
	exp, e := c.Export(t.Context(), pid)
	if e != nil || exp.Revision != v.Revision || v.Definition.Agents["files"].Permissions["files"].Default != "deny" {
		t.Fatal(e, v, exp)
	}
}
