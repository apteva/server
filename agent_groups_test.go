package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
)

type agentGroupFixture struct {
	t       *testing.T
	s       *Server
	project string
	api     string
}

func newAgentGroupFixture(t *testing.T) *agentGroupFixture {
	t.Helper()
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	project, err := s.store.CreateProject(1, "Group", "", "")
	if err != nil {
		t.Fatal(err)
	}
	ts := newGatewayAgentAPITestServer(s)
	t.Cleanup(ts.Close)
	return &agentGroupFixture{t: t, s: s, project: project.ID, api: ts.URL + "/api"}
}

// as returns the gateway client acting for an agent, or for a person when
// agentID is 0.
func (f *agentGroupFixture) as(agentID int64) gatewayAPIClient {
	return gatewayAPIClient{baseURL: f.api, userID: 1, instanceSecret: "test-secret", callerAgentID: agentID}
}

func (f *agentGroupFixture) tool(agentID int64, name string, args map[string]any) (map[string]any, error) {
	f.t.Helper()
	out, err := handleGatewayAgentTool(name, args, f.project, f.as(agentID), f.s.store, "")
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(out)
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		f.t.Fatalf("%s result: %v", name, err)
	}
	return row, nil
}

func (f *agentGroupFixture) create(agentID int64, name string, extra map[string]any) (int64, error) {
	f.t.Helper()
	args := map[string]any{"name": name, "directive": "Work.", "start": false, "use_default_apps": false}
	for key, value := range extra {
		args[key] = value
	}
	row, err := f.tool(agentID, "agents_create", args)
	if err != nil {
		return 0, err
	}
	return int64(row["id"].(float64)), nil
}

func (f *agentGroupFixture) mustCreate(agentID int64, name string, extra map[string]any) int64 {
	f.t.Helper()
	id, err := f.create(agentID, name, extra)
	if err != nil {
		f.t.Fatalf("create %s: %v", name, err)
	}
	return id
}

func (f *agentGroupFixture) agent(id int64) *Agent {
	f.t.Helper()
	agent, err := f.s.store.GetAgentByID(id)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.store.populateAgentAppearance(agent); err != nil {
		f.t.Fatal(err)
	}
	return agent
}

func (f *agentGroupFixture) listed(args map[string]any) []string {
	f.t.Helper()
	row, err := f.tool(0, "agents_list", args)
	if err != nil {
		f.t.Fatalf("agents_list: %v", err)
	}
	var names []string
	for _, item := range row["agents"].([]any) {
		names = append(names, item.(map[string]any)["name"].(string))
	}
	return names
}

// install makes an app installation in the fixture's project.
func (f *agentGroupFixture) install(name string) int64 {
	f.t.Helper()
	res, err := f.s.store.db.Exec(`INSERT INTO apps (name, source, manifest_json) VALUES (?, 'test', '{}')`, name)
	if err != nil {
		f.t.Fatal(err)
	}
	appID, _ := res.LastInsertId()
	res, err = f.s.store.db.Exec(`INSERT INTO app_installs (app_id, project_id, status, installed_by) VALUES (?,?,'running',1)`, appID, f.project)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (f *agentGroupFixture) bind(agentID, installID int64) {
	f.t.Helper()
	if _, err := f.s.store.db.Exec(`INSERT INTO app_agent_bindings (install_id, agent_id, enabled) VALUES (?,?,1)`, installID, agentID); err != nil {
		f.t.Fatal(err)
	}
}

func TestAgentOriginRecordsWhoCreatedTheAgent(t *testing.T) {
	f := newAgentGroupFixture(t)
	lead := f.mustCreate(0, "Lead", nil)
	if origin := f.agent(lead).Origin; origin == nil || origin.Via != agentOriginUser || origin.AgentID != 0 {
		t.Fatalf("agent a person created: origin=%+v", origin)
	}
	worker := f.mustCreate(lead, "Worker", map[string]any{"idempotency_key": "worker-1"})
	if origin := f.agent(worker).Origin; origin == nil || origin.Via != agentOriginAgent || origin.AgentID != lead {
		t.Fatalf("agent an agent created: origin=%+v", origin)
	}
	// agents_get and agents_list show it.
	got, err := f.tool(0, "agents_get", map[string]any{"id": worker})
	if err != nil {
		t.Fatal(err)
	}
	if origin, _ := got["origin"].(map[string]any); origin["via"] != agentOriginAgent || origin["agent_id"] != float64(lead) {
		t.Fatalf("agents_get origin=%v", got["origin"])
	}
	// A replay by someone else returns the same agent and keeps its origin.
	replay := f.mustCreate(0, "Worker", map[string]any{"idempotency_key": "worker-1"})
	if replay != worker || f.agent(worker).Origin.AgentID != lead {
		t.Fatalf("replay id=%d origin=%+v", replay, f.agent(worker).Origin)
	}
	// Changing labels or pausing leaves the origin alone.
	if _, err := f.tool(0, "agents_update", map[string]any{"id": worker, "labels": map[string]any{"group": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.store.setAgentPaused(worker, true); err != nil {
		t.Fatal(err)
	}
	if origin := f.agent(worker).Origin; origin.Via != agentOriginAgent || origin.AgentID != lead {
		t.Fatalf("origin changed: %+v", origin)
	}
}

func TestAgentOriginIgnoresACallerNamedByAClient(t *testing.T) {
	f := newAgentGroupFixture(t)
	lead := f.mustCreate(0, "Lead", nil)
	for name, secret := range map[string]string{"wrong secret": "nope", "no secret": ""} {
		req := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(`{}`))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set(internalCallerAgentHeader, strconv.FormatInt(lead, 10))
		if secret != "" {
			req.Header.Set("X-Agent-Secret", secret)
		}
		if got := f.s.internalCallerAgent(req); got != 0 {
			t.Fatalf("%s: caller agent %d accepted", name, got)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(`{}`))
	req.RemoteAddr = "203.0.113.9:5000"
	req.Header.Set(internalCallerAgentHeader, strconv.FormatInt(lead, 10))
	req.Header.Set("X-Agent-Secret", "test-secret")
	if got := f.s.internalCallerAgent(req); got != 0 {
		t.Fatalf("remote request: caller agent %d accepted", got)
	}
}

func TestAgentLabelsFilterListsAndMonitoring(t *testing.T) {
	f := newAgentGroupFixture(t)
	f.mustCreate(0, "Alpha", map[string]any{"labels": map[string]any{"group": "launch", "role": "lead"}})
	f.mustCreate(0, "Beta", map[string]any{"labels": map[string]any{"group": "launch"}})
	f.mustCreate(0, "Gamma", map[string]any{"labels": map[string]any{"group": "other"}})
	plain := f.mustCreate(0, "Delta", nil)

	for filter, want := range map[string]string{
		"group=launch": "Alpha,Beta", "group": "Alpha,Beta,Gamma", "role": "Alpha", "group=none": "", "": "Alpha,Beta,Delta,Gamma",
	} {
		names := f.listed(map[string]any{"label": filter})
		sort.Strings(names)
		if got := strings.Join(names, ","); got != want {
			t.Errorf("agents_list label=%q: %s, want %s", filter, got, want)
		}
	}
	if _, err := f.tool(0, "agents_list", map[string]any{"label": "Bad Key"}); err == nil {
		t.Error("an invalid label filter was accepted")
	}

	// Monitoring tools read the same filter.
	scope, err := gatewayMonitorScope(f.s.store, 1, map[string]any{"label": "group=launch"}, f.project, time.Now().UTC(), "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(scope.Agents) != 2 {
		t.Errorf("monitoring scope: %d agents, want 2", len(scope.Agents))
	}
	if _, err := handleGatewayMonitoringTool("agents_usage", map[string]any{"label": "group=launch"}, f.project, f.as(0), f.s.store); err != nil {
		t.Errorf("agents_usage with a label: %v", err)
	}

	// Update replaces the set; {} clears it.
	if _, err := f.tool(0, "agents_update", map[string]any{"id": plain, "labels": map[string]any{"group": "launch"}}); err != nil {
		t.Fatal(err)
	}
	if got := f.agent(plain).Labels; len(got) != 1 || got["group"] != "launch" {
		t.Fatalf("labels after update: %v", got)
	}
	if _, err := f.tool(0, "agents_update", map[string]any{"id": plain, "labels": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if got := f.agent(plain).Labels; len(got) != 0 {
		t.Fatalf("labels after clearing: %v", got)
	}
}

func TestAgentLabelsAreValidated(t *testing.T) {
	f := newAgentGroupFixture(t)
	tooMany := map[string]any{}
	for i := 0; i < agentLabelMaxCount+1; i++ {
		tooMany["k"+strconv.Itoa(i)] = "v"
	}
	for name, labels := range map[string]any{
		"too many":       tooMany,
		"upper case key": map[string]any{"Group": "x"},
		"long value":     map[string]any{"group": strings.Repeat("x", agentLabelMaxValue+1)},
		"multi-line":     map[string]any{"group": "a\nb"},
		"non-text value": map[string]any{"group": 3},
		"not an object":  "group=launch",
	} {
		if _, err := f.create(0, "Bad "+name, map[string]any{"labels": labels}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if names := f.listed(nil); len(names) != 0 {
		t.Errorf("rejected creates left agents behind: %v", names)
	}
}

// fakePauseCore is a Core whose pause is a toggle, like the real one.
type fakePauseCore struct {
	mu      sync.Mutex
	paused  bool
	toggles int
}

func (c *fakePauseCore) state() (bool, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused, c.toggles
}

func (c *fakePauseCore) set(paused bool) {
	c.mu.Lock()
	c.paused = paused
	c.mu.Unlock()
}

func (f *agentGroupFixture) runCore(agentID int64) *fakePauseCore {
	f.t.Helper()
	core := &fakePauseCore{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		core.mu.Lock()
		defer core.mu.Unlock()
		switch r.URL.Path {
		case "/status":
		case "/pause":
			core.paused = !core.paused
			core.toggles++
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"paused": core.paused})
	}))
	f.t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())
	f.s.agents.mu.Lock()
	f.s.agents.processes[agentID] = &runningAgent{port: port, coreAPIKey: "core-key", reattached: true}
	f.s.agents.mu.Unlock()
	return core
}

func TestAgentPauseIsExplicitAndRepeatable(t *testing.T) {
	f := newAgentGroupFixture(t)
	id := f.mustCreate(0, "Worker", nil)
	core := f.runCore(id)

	for i := 0; i < 2; i++ {
		row, err := f.tool(0, "agents_pause", map[string]any{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		if row["paused"] != true {
			t.Fatalf("pause %d: %v", i, row)
		}
	}
	if paused, toggles := core.state(); !paused || toggles != 1 {
		t.Fatalf("after pausing twice: paused=%v toggles=%d, want paused after one toggle", paused, toggles)
	}
	if !f.agent(id).Paused {
		t.Fatal("pause is not stored")
	}
	if names := f.listed(map[string]any{"query": "Worker"}); len(names) != 1 {
		t.Fatalf("agents_list: %v", names)
	}
	listed, err := f.tool(0, "agents_list", nil)
	if err != nil {
		t.Fatal(err)
	}
	if row := listed["agents"].([]any)[0].(map[string]any); row["paused"] != true {
		t.Fatalf("agents_list does not show the pause: %v", row)
	}
	for i := 0; i < 2; i++ {
		if _, err := f.tool(0, "agents_resume", map[string]any{"id": id}); err != nil {
			t.Fatal(err)
		}
	}
	if paused, toggles := core.state(); paused || toggles != 2 || f.agent(id).Paused {
		t.Fatalf("after resuming twice: paused=%v toggles=%d stored=%v", paused, toggles, f.agent(id).Paused)
	}
}

func TestAgentPauseSurvivesARestartAndAWakingEvent(t *testing.T) {
	f := newAgentGroupFixture(t)
	id := f.mustCreate(0, "Worker", nil)
	other := f.mustCreate(0, "Other", nil)

	// Paused while stopped: nothing to apply yet, the wish is stored.
	if _, err := f.tool(0, "agents_pause", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	// The agent starts: its Core knows nothing of the pause.
	core := f.runCore(id)
	otherCore := f.runCore(other)
	f.s.keepAgentsPaused(context.Background())
	if paused, _ := core.state(); !paused {
		t.Fatal("a paused agent ran un-paused after its Core started")
	}
	// An event wakes Core; the keeper pauses it again.
	core.set(false)
	f.s.keepAgentsPaused(context.Background())
	if paused, _ := core.state(); !paused {
		t.Fatal("a paused agent stayed awake after an event woke it")
	}
	if paused, toggles := otherCore.state(); paused || toggles != 0 {
		t.Fatalf("the keeper touched an agent that is not paused: paused=%v toggles=%d", paused, toggles)
	}
	// Resumed agents are left alone.
	if _, err := f.tool(0, "agents_resume", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	f.s.keepAgentsPaused(context.Background())
	if paused, _ := core.state(); paused {
		t.Fatal("the keeper paused a resumed agent")
	}
}

func TestAgentPauseRouteKeepsTheDashboardToggle(t *testing.T) {
	f := newAgentGroupFixture(t)
	id := f.mustCreate(0, "Worker", nil)
	core := f.runCore(id)
	post := func(path, body string) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		f.s.handleAgentPause(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)), id, strings.HasSuffix(path, "/resume"))
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", path, body, w.Code, w.Body.String())
		}
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	if out := post("/instances/1/pause", ""); out["paused"] != true {
		t.Fatalf("first press: %v", out)
	}
	if out := post("/instances/1/pause", ""); out["paused"] != false {
		t.Fatalf("second press: %v", out)
	}
	if out := post("/instances/1/pause", `{"paused":false}`); out["paused"] != false {
		t.Fatalf("explicit resume when running: %v", out)
	}
	if out := post("/instances/1/pause", `{"paused":true}`); out["paused"] != true {
		t.Fatalf("explicit pause: %v", out)
	}
	if out := post("/instances/1/resume", ""); out["paused"] != false {
		t.Fatalf("resume: %v", out)
	}
	if paused, _ := core.state(); paused {
		t.Fatal("Core is still paused")
	}
}

func TestAgentRunControlByLabelActsOnlyOnTheGroup(t *testing.T) {
	f := newAgentGroupFixture(t)
	inGroup := []int64{
		f.mustCreate(0, "A", map[string]any{"labels": map[string]any{"group": "launch"}}),
		f.mustCreate(0, "B", map[string]any{"labels": map[string]any{"group": "launch"}}),
	}
	outside := f.mustCreate(0, "C", map[string]any{"labels": map[string]any{"group": "other"}})

	// Same label in another project must not be touched.
	elsewhere, err := f.s.store.CreateProject(1, "Elsewhere", "", "")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := f.s.store.CreateAgent(1, "Foreign", "Work.", "autonomous", "{}", elsewhere.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.store.setAgentLabels(foreign.ID, map[string]string{"group": "launch"}); err != nil {
		t.Fatal(err)
	}

	row, err := f.tool(0, "agents_pause", map[string]any{"label": "group=launch"})
	if err != nil {
		t.Fatal(err)
	}
	if row["matched"] != float64(2) || row["failed"] != float64(0) {
		t.Fatalf("pause by label: %v", row)
	}
	for _, id := range inGroup {
		if !f.agent(id).Paused {
			t.Errorf("agent %d in the group is not paused", id)
		}
	}
	if f.agent(outside).Paused || f.agent(foreign.ID).Paused {
		t.Error("an agent outside the group or the project was paused")
	}
	if row, err = f.tool(0, "agents_resume", map[string]any{"label": "group"}); err != nil || row["matched"] != float64(3) {
		t.Fatalf("resume by key: %v %v", row, err)
	}
	for _, id := range inGroup {
		if f.agent(id).Paused {
			t.Errorf("agent %d still paused", id)
		}
	}
	if row, err = f.tool(0, "agents_stop", map[string]any{"label": "group=launch"}); err != nil || row["matched"] != float64(2) {
		t.Fatalf("stop by label: %v %v", row, err)
	}
	if _, err := f.tool(0, "agents_pause", map[string]any{"label": "group=launch", "id": inGroup[0]}); err == nil {
		t.Error("id and label together were accepted")
	}
	if _, err := f.tool(0, "agents_pause", map[string]any{}); err == nil {
		t.Error("a call with neither id nor label was accepted")
	}
}

func TestAgentCreatedAgentsAreLimitedInDepthAndCount(t *testing.T) {
	t.Setenv("APTEVA_AGENT_SPAWN_MAX_DEPTH", "2")
	t.Setenv("APTEVA_AGENT_SPAWN_MAX_CHILDREN", "2")
	f := newAgentGroupFixture(t)
	lead := f.mustCreate(0, "Lead", nil)
	child := f.mustCreate(lead, "Child", nil)
	grandchild := f.mustCreate(child, "Grandchild", nil)
	if _, err := f.create(grandchild, "Too deep", nil); err == nil || !strings.Contains(err.Error(), "levels deep") {
		t.Fatalf("depth limit: %v", err)
	}
	f.mustCreate(lead, "Second", nil)
	if _, err := f.create(lead, "Third", nil); err == nil || !strings.Contains(err.Error(), "already created 2 agents") {
		t.Fatalf("count limit: %v", err)
	}
	// Deleting one frees a place.
	if err := f.s.store.DeleteAgent(1, child); err != nil {
		t.Fatal(err)
	}
	f.mustCreate(lead, "Third", nil)
	// A person is never limited.
	for _, name := range []string{"P1", "P2", "P3"} {
		f.mustCreate(0, name, nil)
	}
}

func TestAgentCreatedAgentCannotGiveMoreThanItHas(t *testing.T) {
	f := newAgentGroupFixture(t)
	has, lacks := f.install("has"), f.install("lacks")
	lead := f.mustCreate(0, "Lead", map[string]any{"mode": "autonomous"})
	child := f.mustCreate(lead, "Child", map[string]any{"mode": "cautious"})
	f.bind(child, has)
	childAgent := f.agent(child)

	if err := f.s.agentGrantCheck(childAgent, []int64{has}, "cautious"); err != nil {
		t.Errorf("giving what it has: %v", err)
	}
	if err := f.s.agentGrantCheck(childAgent, []int64{has}, "learn"); err != nil {
		t.Errorf("a stricter mode: %v", err)
	}
	err := f.s.agentGrantCheck(childAgent, []int64{has, lacks}, "")
	if err == nil || !strings.Contains(err.Error(), strconv.FormatInt(lacks, 10)) || strings.Contains(err.Error(), " "+strconv.FormatInt(has, 10)+",") {
		t.Errorf("giving an app it lacks: %v", err)
	}
	if err := f.s.agentGrantCheck(childAgent, nil, "autonomous"); err == nil || !strings.Contains(err.Error(), "looser") {
		t.Errorf("a looser mode: %v", err)
	}
	// An agent a person created keeps the authority that person gave it.
	if err := f.s.agentGrantCheck(f.agent(lead), []int64{lacks}, "autonomous"); err != nil {
		t.Errorf("an agent a person created was limited: %v", err)
	}

	// Through the tools: create and update are both refused.
	if _, err := f.create(child, "Loose", map[string]any{"mode": "autonomous"}); err == nil || !strings.Contains(err.Error(), "looser") {
		t.Errorf("agents_create with a looser mode: %v", err)
	}
	inherited := f.mustCreate(child, "Inherits", nil)
	if mode := f.agent(inherited).Mode; mode != "cautious" {
		t.Errorf("an agent created without a mode got %q, want its creator's cautious", mode)
	}
	if _, err := f.create(child, "Greedy", map[string]any{"bound_app_install_ids": []any{float64(lacks)}}); err == nil || !strings.Contains(err.Error(), "only give apps it has") {
		t.Errorf("agents_create with an app it lacks: %v", err)
	}
	peer := f.mustCreate(0, "Peer", map[string]any{"mode": "cautious"})
	if _, err := f.tool(child, "agents_update", map[string]any{"id": peer, "mode": "autonomous"}); err == nil || !strings.Contains(err.Error(), "looser") {
		t.Errorf("agents_update with a looser mode: %v", err)
	}
	if _, err := f.tool(child, "agents_update", map[string]any{"id": peer, "bound_app_install_ids": []any{float64(lacks)}}); err == nil || !strings.Contains(err.Error(), "only give apps it has") {
		t.Errorf("agents_update attaching an app it lacks: %v", err)
	}
	if _, err := f.tool(0, "agents_update", map[string]any{"id": peer, "mode": "autonomous"}); err != nil {
		t.Errorf("a person loosening the mode: %v", err)
	}
	for _, name := range []string{"Loose", "Greedy"} {
		for _, listed := range f.listed(nil) {
			if listed == name {
				t.Errorf("refused agent %q was created", name)
			}
		}
	}
}

func TestHelperCreatedAgentsCountAsCreatedByAPerson(t *testing.T) {
	t.Setenv("APTEVA_AGENT_SPAWN_MAX_CHILDREN", "1")
	f := newAgentGroupFixture(t)
	helper, err := f.s.store.CreateAgent(1, "Helper", "Help.", "autonomous", "{}", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.store.db.Exec(`UPDATE agents SET kind='platform_helper' WHERE id=?`, helper.ID); err != nil {
		t.Fatal(err)
	}
	first := f.mustCreate(helper.ID, "First", nil)
	f.mustCreate(helper.ID, "Second", nil)
	if origin := f.agent(first).Origin; origin == nil || origin.Via != agentOriginHelper || origin.AgentID != helper.ID {
		t.Fatalf("origin=%+v", origin)
	}
	if depth, _ := f.s.store.agentSpawnDepth(first); depth != 0 {
		t.Fatalf("depth=%d, want 0", depth)
	}
}

func TestPlatformToolPolicyTreatsPauseToolsAsTheirOwnGrant(t *testing.T) {
	f := newAgentGroupFixture(t)
	limited, err := f.s.store.CreateAgent(1, "Limited", "Work.", "autonomous", `{"include_apteva_server":true}`, f.project)
	if err != nil {
		t.Fatal(err)
	}
	id := limited.ID
	if _, err := f.s.setAgentServerTools(id, []string{"agents_list", "agents_stop"}); err != nil {
		t.Fatal(err)
	}
	agent := f.agent(id)
	if platformToolAllowed(agent, "agents_pause") || platformToolAllowed(agent, "agents_resume") {
		t.Fatal("an agent limited to other tools may pause agents")
	}
	if !platformToolAllowed(agent, "agents_stop") {
		t.Fatal("the granted tool is refused")
	}
	if !projectConversationGatewayTools["agents_pause"] || !projectConversationGatewayTools["agents_resume"] {
		t.Fatal("pause tools are missing from the project tool set")
	}
}

func TestAppsSeeAgentLabelsOriginAndPause(t *testing.T) {
	s := newTestServer(t)
	ensureTestAdmin(t, s)
	lead, err := s.store.CreateAgent(1, "Lead", "d", "autonomous", "{}", "proj-1")
	if err != nil {
		t.Fatal(err)
	}
	worker, err := s.store.CreateAgent(1, "Worker", "d", "autonomous", "{}", "proj-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordAgentOrigin(worker.ID, AgentOrigin{Via: agentOriginAgent, AgentID: lead.ID}, map[string]string{"mission": "12"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setAgentPaused(worker.ID, true); err != nil {
		t.Fatal(err)
	}
	manifest := sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "groups-test"}
	manifest.Requires.Permissions = []sdk.Permission{sdk.PermInstancesRead}
	installID := seedInstallWithBindings(t, s, "groups-test", manifest, nil)
	type record struct {
		ID     int64             `json:"id"`
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
		Origin *AgentOrigin      `json:"origin"`
		Paused bool              `json:"paused"`
	}
	get := func(path string, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Apteva-App-Install-ID", itoa(installID))
		req.Header.Set("X-User-ID", "1")
		rec := httptest.NewRecorder()
		s.handleAppCallback(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		if strings.Count(rec.Body.String(), `"labels"`) > 1 && out != nil {
			if _, single := out.(*record); single {
				t.Fatalf("%s: labels encoded twice: %s", path, rec.Body.String())
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	var listed []record
	get("/apps/callback/agents?project_id=proj-1", &listed)
	var one record
	get("/apps/callback/agents/"+itoa(worker.ID), &one)
	found := false
	for _, row := range append(listed, one) {
		switch row.ID {
		case worker.ID:
			found = true
			if row.Name != "Worker" || row.Labels["mission"] != "12" || row.Origin == nil || row.Origin.AgentID != lead.ID || !row.Paused {
				t.Fatalf("worker record: %+v origin=%+v", row, row.Origin)
			}
		case lead.ID:
			if len(row.Labels) != 0 || row.Origin != nil || row.Paused {
				t.Fatalf("lead record carries another agent's facts: %+v", row)
			}
		}
	}
	if !found || len(listed) != 2 {
		t.Fatalf("listed=%+v", listed)
	}
}

// An app budgeting by tokens needs the cached share: tokens_in includes
// context sent again, which is most of a long conversation.
func TestTelemetryMetadataCarriesCachedTokens(t *testing.T) {
	s := &Server{}
	ev := TelemetryEvent{ID: "e1", AgentID: 7, Type: "llm.done", Data: json.RawMessage(`{"tokens_in":20000,"tokens_cached":19000,"tokens_out":150,"message":"secret text","model":"m"}`)}
	out := s.projectTelemetryEvent(ev, telemetryAgent{}, "metadata")
	var data map[string]any
	if err := json.Unmarshal(out.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["tokens_cached"] != float64(19000) || data["tokens_in"] != float64(20000) || data["tokens_out"] != float64(150) {
		t.Fatalf("token fields = %v", data)
	}
	if _, leaked := data["message"]; leaked {
		t.Fatalf("content leaked into metadata: %v", data)
	}
}
