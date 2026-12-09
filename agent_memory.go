package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Memory levels. Core owns the behaviour (core docs/agent-memory.md); the
// server checks a memory block before it reaches config.json, because Core
// refuses to boot on a value it does not know, and keeps the older
// `unconscious` switch in step with the level.

const (
	memoryLevelOff        = "off"
	memoryLevelNotes      = "notes"
	memoryLevelNotesFlush = "notes+flush"
	memoryLevelRetrieval  = "retrieval"
	memoryLevelLearning   = "learning"

	// defaultMemoryLevel is what the dashboard and the gateway offer for a new
	// agent: the agent keeps its own notes and saves lasting facts when its
	// context is compacted, at no standing cost.
	defaultMemoryLevel = memoryLevelNotesFlush
)

var memoryLevels = []string{memoryLevelOff, memoryLevelNotes, memoryLevelNotesFlush, memoryLevelRetrieval, memoryLevelLearning}

type coreMemoryWrite struct {
	Explicit *bool `json:"explicit,omitempty"`
	Flush    *bool `json:"flush,omitempty"`
	Excerpts *bool `json:"excerpts,omitempty"`
	Learner  *bool `json:"learner,omitempty"`
}

type coreMemoryRead struct {
	Recall *bool `json:"recall,omitempty"`
	Search *bool `json:"search,omitempty"`
}

// coreMemorySettings is the `memory` block of an agent's config.json.
type coreMemorySettings struct {
	Level      string           `json:"level"`
	Write      *coreMemoryWrite `json:"write,omitempty"`
	Read       *coreMemoryRead  `json:"read,omitempty"`
	Scope      string           `json:"scope,omitempty"`
	Embeddings string           `json:"embeddings,omitempty"`
}

// memorySwitches is a block resolved to its switches, the way Core resolves it.
type memorySwitches struct {
	Explicit, Flush, Excerpts, Learner bool
	Recall, Search                     bool
	Scope                              string
}

func validMemoryLevel(level string) bool {
	for _, known := range memoryLevels {
		if level == known {
			return true
		}
	}
	return false
}

// checkAgentMemory decodes and checks a memory block. Core also accepts an
// empty level (recall only); the server asks for one of the five so a client
// never lands there by leaving the field out.
func checkAgentMemory(value any) (*coreMemorySettings, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("memory: %v", err)
	}
	var block coreMemorySettings
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&block); err != nil {
		return nil, fmt.Errorf("memory must be an object with level, write, read, scope and embeddings: %v", err)
	}
	if !validMemoryLevel(block.Level) {
		return nil, fmt.Errorf("memory.level must be one of %s", strings.Join(memoryLevels, ", "))
	}
	switch block.Scope {
	case "", "thread", "agent":
	default:
		return nil, fmt.Errorf("memory.scope must be thread or agent")
	}
	switch block.Embeddings {
	case "", "auto", "off":
	default:
		return nil, fmt.Errorf("memory.embeddings must be auto or off")
	}
	return &block, nil
}

// resolve mirrors Core's resolveMemorySettings. A nil block is the behaviour
// from before levels: recall on, the learner following `unconscious`.
func (m *coreMemorySettings) resolve(unconscious bool) memorySwitches {
	s := memorySwitches{Recall: true, Learner: unconscious, Scope: "thread"}
	if m == nil {
		return s
	}
	switch m.Level {
	case memoryLevelOff:
		s.Recall = false
	case memoryLevelNotes:
		s.Explicit, s.Search = true, true
	case memoryLevelNotesFlush:
		s.Explicit, s.Search, s.Flush = true, true, true
	case memoryLevelRetrieval:
		s.Explicit, s.Search, s.Flush, s.Excerpts = true, true, true, true
	case memoryLevelLearning:
		s.Explicit, s.Search, s.Flush, s.Excerpts, s.Learner = true, true, true, true, true
	}
	set := func(target *bool, override *bool) {
		if override != nil {
			*target = *override
		}
	}
	if m.Write != nil {
		set(&s.Explicit, m.Write.Explicit)
		set(&s.Flush, m.Write.Flush)
		set(&s.Excerpts, m.Write.Excerpts)
		set(&s.Learner, m.Write.Learner)
	}
	if m.Read != nil {
		set(&s.Recall, m.Read.Recall)
		set(&s.Search, m.Read.Search)
	}
	if m.Scope != "" {
		s.Scope = m.Scope
	}
	return s
}

// savedMemory reads the memory block of a saved config. A block that does not
// pass the check counts as none: Core would not have booted with it.
func savedMemory(cfg map[string]any) *coreMemorySettings {
	raw, ok := cfg["memory"]
	if !ok || raw == nil {
		return nil
	}
	block, err := checkAgentMemory(raw)
	if err != nil {
		return nil
	}
	return block
}

// memoryLearnerEnabled says whether a saved config runs the learner thread.
func memoryLearnerEnabled(cfg map[string]any) bool {
	unconscious, _ := cfg["unconscious"].(bool)
	return savedMemory(cfg).resolve(unconscious).Learner
}

// setMemoryConfig writes a memory block into a config that no Core is
// running on. The learner state is written to `unconscious` as well, so every
// reader of the older switch stays right, and a learner that is now off loses
// its saved thread the same way the background-memory switch removes it.
func setMemoryConfig(cfg map[string]any, block *coreMemorySettings) {
	if block == nil {
		delete(cfg, "memory")
		return
	}
	// The level decides the learner unless the block overrides it; the older
	// switch must not keep a learner alive under a level that has none.
	learner := block.resolve(false).Learner
	cfg["memory"] = block
	setBackgroundMemoryConfig(cfg, learner)
}

// memoryStatusFromConfig is the `memory` object of /status for an agent whose
// Core is not running: what is configured, with nothing counted.
func memoryStatusFromConfig(cfg map[string]any) map[string]any {
	unconscious, _ := cfg["unconscious"].(bool)
	block := savedMemory(cfg)
	s := block.resolve(unconscious)
	level := "legacy"
	if block != nil {
		level = block.Level
	}
	return map[string]any{
		"level":           level,
		"write":           map[string]bool{"explicit": s.Explicit, "flush": s.Flush, "excerpts": s.Excerpts, "learner": s.Learner},
		"read":            map[string]bool{"recall": s.Recall, "search": s.Search},
		"scope":           s.Scope,
		"learner_running": false,
	}
}

// memoryLevelCores remembers which Core versions report memory levels. A Core
// from before levels ignores the memory block without a word, so the only
// proof is a /status that carries a `memory` object.
type memoryLevelCores struct {
	mu       sync.RWMutex
	versions map[string]bool
}

func (m *memoryLevelCores) observe(version string, supported bool) {
	if !supported {
		return
	}
	m.mu.Lock()
	if m.versions == nil {
		m.versions = map[string]bool{}
	}
	m.versions[strings.TrimSpace(version)] = true
	m.mu.Unlock()
}

// supports reports whether a Core of this version is known to have levels.
// Development builds all report the version "dev", which is recorded like any
// other.
func (m *memoryLevelCores) supports(version string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.versions[strings.TrimSpace(version)]
}

// agentMemoryLevels reports whether this agent's Core has memory levels: the
// Core it runs on now, or the one it would start on.
//
// ask is true where the answer decides something (the settings endpoint): a
// running Core is then asked when nothing is cached. Lists pass false and
// never wait on a Core.
func (s *Server) agentMemoryLevels(inst *Agent, ask bool) bool {
	if inst == nil {
		return false
	}
	if s.agents.IsRunning(inst.ID) {
		if info, ok := s.agents.CachedCoreRuntimeInfo(inst.ID); ok {
			return info.MemoryLevels
		}
		if ask {
			if info, ok := s.agents.CoreRuntimeInfo(inst.ID); ok {
				return info.MemoryLevels
			}
		}
		return false
	}
	return s.agents.memoryLevelCores.supports(CoreVersion)
}

func (s *Server) savedAgentConfig(inst *Agent) map[string]any {
	cfg := map[string]any{}
	path := filepath.Join(s.agents.instanceDir(inst.ID), "config.json")
	if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &cfg) == nil && cfg != nil {
		return cfg
	}
	cfg = map[string]any{}
	_ = json.Unmarshal([]byte(inst.Config), &cfg)
	if cfg == nil {
		cfg = map[string]any{}
	}
	return cfg
}

// GET /memory-levels
//
// What a client needs to offer the choice before an agent exists: the levels,
// the one to preselect, and whether this server's Core has them at all.
func (s *Server) handleMemoryLevels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]any{
		"supported": s.agents.memoryLevelCores.supports(CoreVersion),
		"levels":    memoryLevels,
		"default":   defaultMemoryLevel,
	})
}

// GET/PUT /instances/:id/memory-settings
//
// GET returns the saved block, whether the agent's Core has levels, and
// whether the learner is on. PUT accepts {"memory":{...},"restart":bool};
// "memory": null goes back to the behaviour from before levels. Every switch
// applies at once on a running agent except the learner, which Core starts
// and stops only with the process: a change that flips it answers 409 unless
// restart is true. Stored memories are never touched.
func (s *Server) handleAgentMemorySettings(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	instanceID, err := atoi64(strings.TrimSuffix(path, "/memory-settings"))
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}
	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	saved := s.savedAgentConfig(inst)
	previousLearner := memoryLearnerEnabled(saved)
	running := s.agents.IsRunning(inst.ID)
	state := func(cfg map[string]any, extra map[string]any) map[string]any {
		out := map[string]any{
			"memory":    savedMemory(cfg),
			"level":     memoryStatusFromConfig(cfg)["level"],
			"learner":   memoryLearnerEnabled(cfg),
			"supported": s.agentMemoryLevels(inst, true),
			"running":   s.agents.IsRunning(inst.ID),
			"default":   defaultMemoryLevel,
		}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	if r.Method == http.MethodGet {
		writeJSON(w, state(saved, nil))
		return
	}
	if r.Method != http.MethodPut {
		http.Error(w, "GET or PUT only", http.StatusMethodNotAllowed)
		return
	}
	if isReadOnlyAPIKey(r) {
		http.Error(w, "read-only API key", http.StatusForbidden)
		return
	}
	var body struct {
		Memory  json.RawMessage `json:"memory"`
		Restart bool            `json:"restart"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if len(body.Memory) == 0 {
		http.Error(w, "memory is required: an object, or null for the behaviour from before levels", http.StatusBadRequest)
		return
	}
	var block *coreMemorySettings
	if string(bytes.TrimSpace(body.Memory)) != "null" {
		var raw any
		if err := json.Unmarshal(body.Memory, &raw); err != nil {
			http.Error(w, "invalid memory", http.StatusBadRequest)
			return
		}
		if block, err = checkAgentMemory(raw); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	next := map[string]any{}
	for key, value := range saved {
		next[key] = value
	}
	setMemoryConfig(next, block)
	learnerChanged := memoryLearnerEnabled(next) != previousLearner
	if running && !s.agentMemoryLevels(inst, true) {
		http.Error(w, "this agent's Core does not have memory levels; update it first", http.StatusConflict)
		return
	}
	// Core cannot drop the block while it runs, so going back to no block
	// also waits for a restart.
	if running && (learnerChanged || block == nil) && !body.Restart {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(state(saved, map[string]any{
			"restart_required": true,
			"error":            "restart required to apply this memory change on a running agent",
		}))
		return
	}

	// A change that leaves the learner alone goes to the running Core, which
	// applies it at once and saves it. Core has no way to remove the block, so
	// going back to no block is done on the saved config.
	if running && !learnerChanged && block != nil {
		port := s.agents.GetPort(inst.ID)
		payload, _ := json.Marshal(map[string]any{"memory": block})
		resp, err := s.coreDoWithBootWaitContext(r.Context(), inst.ID, http.MethodPut,
			fmt.Sprintf("http://127.0.0.1:%d/config", port), payload, s.agents.GetCoreAPIKey(inst.ID),
			http.Header{"Content-Type": []string{"application/json"}})
		if err != nil {
			http.Error(w, "core unreachable: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			http.Error(w, "core refused the memory settings: "+strings.TrimSpace(string(detail)), http.StatusBadGateway)
			return
		}
		writeJSON(w, state(next, map[string]any{"restarted": false, "restart_required": false}))
		return
	}

	restarted, ok := s.rewriteAgentConfig(w, inst, running, func(cfg map[string]any) { setMemoryConfig(cfg, block) })
	if !ok {
		return
	}
	writeJSON(w, state(s.savedAgentConfig(inst), map[string]any{"restarted": restarted, "restart_required": false}))
}

// rewriteAgentConfig changes a setting Core reads only at boot: it stops a
// running agent, rewrites the saved config (on disk and on the agent row) and
// starts the agent again. It writes the error response itself and returns
// ok=false when it did.
func (s *Server) rewriteAgentConfig(w http.ResponseWriter, inst *Agent, running bool, change func(cfg map[string]any)) (restarted bool, ok bool) {
	if running {
		s.stopAgentWithConfigLock(inst.ID)
		inst.Status = "stopped"
		inst.Pid = 0
		inst.Port = 0
		inst.CoreAPIKey = ""
		_ = s.store.UpdateAgent(inst)
	}
	if err := s.writeStoppedConfigAtomic(inst.ID, func(cfg map[string]any) error {
		change(cfg)
		return nil
	}); err != nil {
		http.Error(w, "persist agent config: "+err.Error(), http.StatusInternalServerError)
		return false, false
	}
	var instCfg map[string]any
	if inst.Config != "" {
		_ = json.Unmarshal([]byte(inst.Config), &instCfg)
	}
	if instCfg == nil {
		instCfg = map[string]any{}
	}
	change(instCfg)
	if out, err := json.Marshal(instCfg); err == nil {
		inst.Config = string(out)
	}
	if err := s.store.UpdateAgent(inst); err != nil {
		http.Error(w, "persist agent config: "+err.Error(), http.StatusInternalServerError)
		return false, false
	}
	if !running {
		return false, true
	}
	providerEnv, err := s.GetAllProviderEnvVars(inst.UserID, inst.ProjectID)
	if err != nil {
		http.Error(w, "provider environment: "+err.Error(), http.StatusBadGateway)
		return false, false
	}
	pool := s.GetProviderPool(inst.UserID, inst.ProjectID)
	if len(pool) == 0 {
		http.Error(w, "no LLM provider configured", http.StatusBadRequest)
		return false, false
	}
	if _, err := s.startManagedAgent(inst, providerEnv, pool, s.loadChannelConfigs(inst.ID)...); err != nil {
		if !writeCoreStartExit(w, err) {
			http.Error(w, "restart agent: "+err.Error(), http.StatusInternalServerError)
		}
		return false, false
	}
	_ = s.store.UpdateAgent(inst)
	s.restoreSlackForInstance(inst)
	s.restoreEmailForInstance(inst)
	s.notifyAgentSubscriptionStartup(inst)
	return true, true
}
