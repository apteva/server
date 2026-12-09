package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestCheckAgentMemory(t *testing.T) {
	for _, level := range memoryLevels {
		if _, err := checkAgentMemory(map[string]any{"level": level}); err != nil {
			t.Fatalf("level %q refused: %v", level, err)
		}
	}
	full := map[string]any{
		"level": "retrieval", "scope": "agent", "embeddings": "off",
		"write": map[string]any{"learner": true}, "read": map[string]any{"recall": false},
	}
	if _, err := checkAgentMemory(full); err != nil {
		t.Fatalf("full block refused: %v", err)
	}
	for name, block := range map[string]any{
		"unknown level":      map[string]any{"level": "everything"},
		"empty level":        map[string]any{},
		"unknown scope":      map[string]any{"level": "notes", "scope": "project"},
		"unknown embeddings": map[string]any{"level": "notes", "embeddings": "always"},
		"unknown key":        map[string]any{"level": "notes", "mode": "fast"},
		"switch as text":     map[string]any{"level": "notes", "write": map[string]any{"flush": "yes"}},
		"not an object":      "notes",
	} {
		if _, err := checkAgentMemory(block); err == nil {
			t.Fatalf("%s: accepted %v", name, block)
		}
	}
}

func TestMemoryLevelsResolveLikeCore(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name        string
		block       *coreMemorySettings
		unconscious bool
		want        memorySwitches
	}{
		{"no block follows the older switch", nil, true, memorySwitches{Recall: true, Learner: true, Scope: "thread"}},
		{"off recalls nothing", &coreMemorySettings{Level: "off"}, false, memorySwitches{Scope: "thread"}},
		{"notes", &coreMemorySettings{Level: "notes"}, false, memorySwitches{Explicit: true, Search: true, Recall: true, Scope: "thread"}},
		{"notes+flush", &coreMemorySettings{Level: "notes+flush"}, false, memorySwitches{Explicit: true, Search: true, Flush: true, Recall: true, Scope: "thread"}},
		{"retrieval", &coreMemorySettings{Level: "retrieval", Scope: "agent"}, false, memorySwitches{Explicit: true, Search: true, Flush: true, Excerpts: true, Recall: true, Scope: "agent"}},
		{"learning", &coreMemorySettings{Level: "learning"}, false, memorySwitches{Explicit: true, Search: true, Flush: true, Excerpts: true, Learner: true, Recall: true, Scope: "thread"}},
		{"the older switch still turns the learner on", &coreMemorySettings{Level: "notes"}, true, memorySwitches{Explicit: true, Search: true, Recall: true, Learner: true, Scope: "thread"}},
		{"an explicit learner switch wins over the older one", &coreMemorySettings{Level: "notes", Write: &coreMemoryWrite{Learner: &no}}, true, memorySwitches{Explicit: true, Search: true, Recall: true, Scope: "thread"}},
		{"single switches override the level", &coreMemorySettings{Level: "off", Write: &coreMemoryWrite{Explicit: &yes}, Read: &coreMemoryRead{Recall: &yes}}, false, memorySwitches{Explicit: true, Recall: true, Scope: "thread"}},
	} {
		if got := tc.block.resolve(tc.unconscious); got != tc.want {
			t.Fatalf("%s: got %+v want %+v", tc.name, got, tc.want)
		}
	}
}

func TestSetMemoryConfigKeepsTheOlderSwitchInStep(t *testing.T) {
	cfg := map[string]any{
		"unconscious": true,
		"threads":     []any{map[string]any{"id": "unconscious", "system": true}, map[string]any{"id": "worker"}},
	}
	setMemoryConfig(cfg, &coreMemorySettings{Level: "notes"})
	if cfg["unconscious"] != false || memoryLearnerEnabled(cfg) {
		t.Fatalf("learner still on: %#v", cfg)
	}
	if threads := cfg["threads"].([]any); len(threads) != 1 {
		t.Fatalf("learner thread kept: %#v", threads)
	}
	setMemoryConfig(cfg, &coreMemorySettings{Level: "learning"})
	if cfg["unconscious"] != true || !memoryLearnerEnabled(cfg) {
		t.Fatalf("learner not on at learning: %#v", cfg)
	}
	// The background-memory switch writes the block's learner switch too.
	setBackgroundMemoryConfig(cfg, false)
	if memoryLearnerEnabled(cfg) || savedMemory(cfg).Level != "learning" {
		t.Fatalf("switch did not reach the block: %#v", cfg["memory"])
	}
	// Back to no block: the older switch decides again.
	setMemoryConfig(cfg, nil)
	if _, ok := cfg["memory"]; ok || memoryLearnerEnabled(cfg) {
		t.Fatalf("block not removed: %#v", cfg)
	}
}

func TestCoreConfigSettingsCheckMemoryValues(t *testing.T) {
	if err := checkCoreConfigSettings(map[string]any{"memory": map[string]any{"level": "notes+flush"}}); err != nil {
		t.Fatal(err)
	}
	if err := checkCoreConfigSettings(map[string]any{"memory": nil}); err != nil {
		t.Fatalf("null memory (remove the block) refused: %v", err)
	}
	err := checkCoreConfigSettings(map[string]any{"memory": map[string]any{"level": "max"}})
	if err == nil || !strings.Contains(err.Error(), "memory.level") {
		t.Fatalf("invalid level not refused: %v", err)
	}
}

func TestMemoryLevelCoresRememberOnlyWhatTheySaw(t *testing.T) {
	var cores memoryLevelCores
	cores.observe("1.0.0", false)
	if cores.supports("1.0.0") {
		t.Fatal("a Core without memory in /status counted as supporting levels")
	}
	cores.observe("1.1.0", true)
	if !cores.supports("1.1.0") || cores.supports("1.0.0") {
		t.Fatal("support not tracked per version")
	}
}

func readAgentConfig(t *testing.T, s *Server, agentID int64) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.agents.instanceDir(agentID), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMemorySettingsOnAStoppedAgent(t *testing.T) {
	s := newTestServer(t)
	registerAndLogin(t, s)
	agent, err := s.store.CreateAgent(1, "levels", "directive", "autonomous", `{"unconscious":true}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeStoppedConfigAtomic(agent.ID, func(cfg map[string]any) error {
		cfg["unconscious"] = true
		cfg["threads"] = []any{map[string]any{"id": "unconscious", "system": true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	memoryPath := filepath.Join(s.agents.instanceDir(agent.ID), "memory.jsonl")
	if err := os.WriteFile(memoryPath, []byte("keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(method string, body any) (*httptest.ResponseRecorder, map[string]any) {
		w := httptest.NewRecorder()
		s.handleAgentMemorySettings(w, authedRequest(t, method, "/instances/1/memory-settings", "", body))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w, out
	}

	// An agent without a block reports the behaviour from before levels.
	if w, out := call(http.MethodGet, nil); w.Code != http.StatusOK || out["level"] != "legacy" || out["learner"] != true || out["memory"] != nil {
		t.Fatalf("legacy state: %d %s", w.Code, w.Body.String())
	}

	w, out := call(http.MethodPut, map[string]any{"memory": map[string]any{"level": "notes+flush", "scope": "agent"}})
	if w.Code != http.StatusOK || out["level"] != "notes+flush" || out["learner"] != false || out["restarted"] != false {
		t.Fatalf("set level: %d %s", w.Code, w.Body.String())
	}
	cfg := readAgentConfig(t, s, agent.ID)
	if block := savedMemory(cfg); block == nil || block.Level != "notes+flush" || block.Scope != "agent" {
		t.Fatalf("block not saved: %#v", cfg["memory"])
	}
	if cfg["unconscious"] != false || cfg["threads"] != nil {
		t.Fatalf("learner left on: %#v", cfg)
	}
	if got, _ := os.ReadFile(memoryPath); string(got) != "keep\n" {
		t.Fatalf("stored memories changed: %q", got)
	}
	stored, _ := s.store.GetAgentByID(agent.ID)
	if s.backgroundMemoryEnabled(stored) {
		t.Fatal("older switch still reports the learner on")
	}

	// A value Core would refuse to boot on never reaches config.json.
	for _, bad := range []any{map[string]any{"level": "max"}, map[string]any{}, "notes"} {
		if w, _ := call(http.MethodPut, map[string]any{"memory": bad}); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid memory %v: status %d", bad, w.Code)
		}
	}
	if w, _ := call(http.MethodPut, map[string]any{}); w.Code != http.StatusBadRequest {
		t.Fatalf("missing memory: status %d", w.Code)
	}
	if block := savedMemory(readAgentConfig(t, s, agent.ID)); block == nil || block.Level != "notes+flush" {
		t.Fatalf("a refused request changed the block: %#v", block)
	}

	if _, out := call(http.MethodPut, map[string]any{"memory": map[string]any{"level": "learning"}}); out["learner"] != true {
		t.Fatalf("learning did not turn the learner on: %v", out)
	}
	if cfg := readAgentConfig(t, s, agent.ID); cfg["unconscious"] != true {
		t.Fatalf("older switch not on at learning: %#v", cfg)
	}

	// null goes back to no block.
	if w, out := call(http.MethodPut, map[string]any{"memory": nil}); w.Code != http.StatusOK || out["level"] != "legacy" {
		t.Fatalf("remove block: %d %s", w.Code, w.Body.String())
	}
}

func TestStoppedAgentReportsItsMemoryLevel(t *testing.T) {
	s := newTestServer(t)
	registerAndLogin(t, s)
	agent, err := s.store.CreateAgent(1, "levels", "directive", "autonomous", `{}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeStoppedConfigAtomic(agent.ID, func(cfg map[string]any) error {
		setMemoryConfig(cfg, &coreMemorySettings{Level: "notes"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.serveStoppedInstanceData(w, agent, "/status")
	var status struct {
		Memory struct {
			Level string          `json:"level"`
			Write map[string]bool `json:"write"`
			Read  map[string]bool `json:"read"`
		} `json:"memory"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Memory.Level != "notes" || !status.Memory.Write["explicit"] || status.Memory.Write["learner"] || !status.Memory.Read["search"] {
		t.Fatalf("status memory: %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	s.serveStoppedInstanceData(w, agent, "/config")
	var config struct {
		Memory *coreMemorySettings `json:"memory"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &config); err != nil || config.Memory == nil || config.Memory.Level != "notes" {
		t.Fatalf("config memory: %s err=%v", w.Body.String(), err)
	}
}

// memoryCore stands in for a running Core with memory levels: /status carries
// a memory object and PUT /config records what it was sent.
type memoryCore struct {
	mu     sync.Mutex
	levels bool
	puts   []map[string]any
}

func attachMemoryCore(t *testing.T, s *Server, agentID int64, levels bool) *memoryCore {
	t.Helper()
	c := &memoryCore{levels: levels}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			out := map[string]any{"core_version": CoreVersion, "uptime_seconds": 5}
			if c.levels {
				out["memory"] = map[string]any{"level": "legacy"}
			}
			writeJSON(w, out)
		case r.Method == http.MethodPut && r.URL.Path == "/config":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.mu.Lock()
			c.puts = append(c.puts, body)
			c.mu.Unlock()
			writeJSON(w, map[string]any{"status": "updated"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())
	s.agents.mu.Lock()
	s.agents.processes[agentID] = &runningAgent{port: port, coreAPIKey: "test-core", reattached: true}
	s.agents.mu.Unlock()
	return c
}

func TestMemorySettingsOnARunningAgent(t *testing.T) {
	s := newTestServer(t)
	registerAndLogin(t, s)
	agent, err := s.store.CreateAgent(1, "levels", "directive", "autonomous", `{}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeStoppedConfigAtomic(agent.ID, func(cfg map[string]any) error {
		setMemoryConfig(cfg, &coreMemorySettings{Level: "notes"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Before any Core has reported memory levels, nothing is assumed.
	if s.agents.memoryLevelCores.supports(CoreVersion) {
		t.Fatal("levels assumed before a Core reported them")
	}
	c := attachMemoryCore(t, s, agent.ID, true)
	call := func(body any) (*httptest.ResponseRecorder, map[string]any) {
		w := httptest.NewRecorder()
		method := http.MethodPut
		if body == nil {
			method = http.MethodGet
		}
		s.handleAgentMemorySettings(w, authedRequest(t, method, "/instances/1/memory-settings", "", body))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w, out
	}
	if _, out := call(nil); out["supported"] != true || out["running"] != true || out["level"] != "notes" {
		t.Fatalf("running state: %v", out)
	}
	// Seeing one Core report levels is what lets stopped agents offer them.
	if !s.agents.memoryLevelCores.supports(CoreVersion) {
		t.Fatal("a Core that reported memory levels was not remembered")
	}

	// A change that leaves the learner alone goes straight to Core.
	w, out := call(map[string]any{"memory": map[string]any{"level": "off"}})
	if w.Code != http.StatusOK || out["restarted"] != false || len(c.puts) != 1 {
		t.Fatalf("live change: %d %s puts=%v", w.Code, w.Body.String(), c.puts)
	}
	if sent, _ := c.puts[0]["memory"].(map[string]any); sent["level"] != "off" || len(c.puts[0]) != 1 {
		t.Fatalf("sent to core: %v", c.puts[0])
	}

	// One that flips the learner changes nothing without a restart.
	w, out = call(map[string]any{"memory": map[string]any{"level": "learning"}})
	if w.Code != http.StatusConflict || out["restart_required"] != true || len(c.puts) != 1 {
		t.Fatalf("learner flip: %d %s puts=%d", w.Code, w.Body.String(), len(c.puts))
	}
	if block := savedMemory(readAgentConfig(t, s, agent.ID)); block == nil || block.Level != "notes" {
		t.Fatalf("a refused change reached config.json: %#v", block)
	}
	// The general config endpoint follows the same rule.
	rec := httptest.NewRecorder()
	s.handleUpdateConfig(rec, authedRequest(t, http.MethodPut, "/instances/1/config", "", map[string]any{"memory": map[string]any{"level": "learning"}}))
	if rec.Code != http.StatusConflict || len(c.puts) != 1 {
		t.Fatalf("PUT /config learner flip: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.handleUpdateConfig(rec, authedRequest(t, http.MethodPut, "/instances/1/config", "", map[string]any{"memory": map[string]any{"level": "max"}}))
	if rec.Code != http.StatusBadRequest || len(c.puts) != 1 {
		t.Fatalf("PUT /config invalid level: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMemorySettingsRefusedOnACoreWithoutLevels(t *testing.T) {
	s := newTestServer(t)
	registerAndLogin(t, s)
	agent, err := s.store.CreateAgent(1, "old-core", "directive", "autonomous", `{}`, "")
	if err != nil {
		t.Fatal(err)
	}
	c := attachMemoryCore(t, s, agent.ID, false)
	w := httptest.NewRecorder()
	s.handleAgentMemorySettings(w, authedRequest(t, http.MethodPut, "/instances/1/memory-settings", "", map[string]any{"memory": map[string]any{"level": "notes"}}))
	if w.Code != http.StatusConflict || len(c.puts) != 0 {
		t.Fatalf("old core: %d %s", w.Code, w.Body.String())
	}
	if s.agents.memoryLevelCores.supports(CoreVersion) {
		t.Fatal("a Core without memory in /status counted as having levels")
	}
}

func TestCreateAgentWithAMemoryLevel(t *testing.T) {
	s := newTestServer(t)
	registerAndLogin(t, s)
	create := func(body map[string]any) (*httptest.ResponseRecorder, int64) {
		t.Helper()
		body["start"] = false
		w := httptest.NewRecorder()
		s.handleCreateInstance(w, authedRequest(t, http.MethodPost, "/instances", "", body))
		var out struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w, out.ID
	}
	for _, level := range memoryLevels {
		// The older switch is sent too, as an older client would: the level wins.
		w, id := create(map[string]any{"name": "agent-" + level, "directive": "d", "memory_level": level, "unconscious": true})
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("create at %s: %d %s", level, w.Code, w.Body.String())
		}
		// Core reads config.json at boot, so the block is there before any start.
		cfg := readAgentConfig(t, s, id)
		if block := savedMemory(cfg); block == nil || block.Level != level {
			t.Fatalf("level %s: config.json memory=%#v", level, cfg["memory"])
		}
		if cfg["unconscious"] != (level == memoryLevelLearning) {
			t.Fatalf("level %s: unconscious=%v", level, cfg["unconscious"])
		}
	}
	w, id := create(map[string]any{"name": "full-block", "directive": "d", "memory": map[string]any{"level": "notes", "scope": "agent"}})
	if block := savedMemory(readAgentConfig(t, s, id)); w.Code >= 300 || block == nil || block.Scope != "agent" {
		t.Fatalf("full block: %d %s", w.Code, w.Body.String())
	}
	if w, _ := create(map[string]any{"name": "bad-level", "directive": "d", "memory_level": "max"}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid level: %d %s", w.Code, w.Body.String())
	}
	if w, _ := create(map[string]any{"name": "bad-block", "directive": "d", "memory": map[string]any{"level": "notes", "scope": "everywhere"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid block: %d %s", w.Code, w.Body.String())
	}
	// No level asked for: no block written, as before.
	w, id = create(map[string]any{"name": "plain", "directive": "d"})
	if w.Code >= 300 {
		t.Fatalf("plain create: %d %s", w.Code, w.Body.String())
	}
	if data, err := os.ReadFile(filepath.Join(s.agents.instanceDir(id), "config.json")); err == nil && strings.Contains(string(data), `"memory"`) {
		t.Fatalf("a block was written for an agent that asked for none: %s", data)
	}
}
