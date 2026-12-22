package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type agentExec func(string, ...any) (sql.Result, error)

func writeProject(exec agentExec, id, name, description string, color *string, owner *int64) error {
	q := "UPDATE projects SET name=?,description=?"
	args := []any{name, description}
	if color != nil {
		q += ",color=?"
		args = append(args, *color)
	}
	q += " WHERE id=?"
	args = append(args, id)
	if owner != nil {
		q += " AND user_id=?"
		args = append(args, *owner)
	}
	_, err := exec(q, args...)
	return err
}

// Only changed columns are written. The behavior trigger is the single
// revision writer for directive, mode and proactivity changes.
func writeAgent(exec agentExec, inst *Agent) error {
	if !validProactivity(inst.Proactivity) {
		return fmt.Errorf("proactivity must be an integer from 0 to 100")
	}
	if inst.original == nil || inst.Mode != inst.original.Mode || inst.Proactivity != inst.original.Proactivity || inst.Directive != inst.original.Directive {
		inst.Mode = agentMode(inst.Mode)
		inst.Directive = withoutAgentControls(inst.Directive)
	}
	inst.Config = withoutCoreMode(inst.Config)
	if strings.EqualFold(inst.Status, "stopped") && (inst.original == nil || inst.original.Status != inst.Status) {
		inst.Port = 0
		inst.Pid = 0
		inst.CoreAPIKey = ""
		inst.CoreStartedAt = ""
	}
	values := func(a *Agent) []any {
		return []any{a.Name, a.Directive, a.Mode, a.Proactivity, a.Config, a.Port, a.Pid, a.CoreAPIKey, a.Status, a.ProjectID}
	}
	columns := []string{"name", "directive", "mode", "proactivity", "config", "port", "pid", "core_api_key", "status", "project_id"}
	next := values(inst)
	var prev []any
	if inst.original != nil {
		prev = values(inst.original)
	}
	set := []string{}
	args := []any{}
	for i, col := range columns {
		if prev == nil || next[i] != prev[i] {
			set = append(set, col+"=?")
			args = append(args, next[i])
		}
	}
	if len(set) == 0 {
		return nil
	}
	if strings.EqualFold(inst.Status, "stopped") && (inst.original == nil || inst.original.Status != inst.Status) {
		set = append(set, "core_started_at=NULL")
	}
	args = append(args, inst.ID)
	_, err := exec("UPDATE agents SET "+strings.Join(set, ",")+" WHERE id=?", args...)
	return err
}

// Check the current head inside the insertion statement, after any idempotent
// lookup. Environment identities belong to their separate test environment.
const insertAgentRow = `INSERT INTO agents(user_id,name,directive,mode,proactivity,config,project_id,kind)
 SELECT ?,?,?,?,?,?,?,? WHERE ? OR NOT EXISTS(
 SELECT 1 FROM (SELECT definition FROM system_revisions WHERE project_id=? ORDER BY revision DESC LIMIT 1) v
 WHERE json_extract(v.definition,'$.policies.max_agents') <=
 (SELECT count(*) FROM agents WHERE project_id=? AND kind='user'))`

// The system planner checks the complete target (including simultaneous changes
// to max_agents) under the same transaction. Individual creates use the live cap.
func insertAgent(tx *sql.Tx, a *Agent, setup *agentSetup, planned bool) (func() error, error) {
	if a.Mode == "" {
		a.Mode = "autonomous"
	}
	if !validAgentMode(a.Mode) {
		return nil, fmt.Errorf("invalid agent mode %q", a.Mode)
	}
	if !validProactivity(a.Proactivity) {
		return nil, fmt.Errorf("proactivity must be an integer from 0 to 100")
	}
	a.Directive = withoutAgentControls(a.Directive)
	a.Config = withoutCoreMode(a.Config)
	result, err := tx.Exec(insertAgentRow, a.UserID, a.Name, a.Directive, a.Mode, a.Proactivity, a.Config, a.ProjectID, a.Kind, planned || a.Kind == "environment_agent", a.ProjectID, a.ProjectID)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, fmt.Errorf("system max_agents reached")
	}
	a.ID, err = result.LastInsertId()
	if err != nil {
		return nil, err
	}
	a.Status = "stopped"
	a.CreatedAt = time.Now()
	if setup == nil {
		return nil, nil
	}
	return setup.install(tx, a)
}

type agentGrant struct {
	install int64
	effect  string
	rules   []grantRow
	creator string
}

func writeAllGrants(tx *sql.Tx, id int64, grants []agentGrant) error {
	for _, g := range grants {
		if err := writeAgentGrants(tx, g.install, id, g.effect, g.rules, g.creator); err != nil {
			return err
		}
	}
	return nil
}

type agentSetup struct {
	server       *Server
	origin       AgentOrigin
	labels       map[string]string
	icon, color  string
	template     *agentTemplateSelection
	templateMode string
	installs     []int64
	grants       []agentGrant
	memory       *coreMemorySettings
	unconscious  *bool
}

func (s *Server) initialAgentConfig(ctx context.Context, userID int64, pid, config string, channels bool, memory *coreMemorySettings, unconscious *bool) (string, error) {
	// Freeze the creation preference even when the agent is created stopped.
	config = s.applyNewAgentProviderDefault(userID, pid, config)
	createPool := s.GetProviderPool(userID, pid)
	var createConfig map[string]any
	_ = json.Unmarshal([]byte(config), &createConfig)
	if raw, ok := createConfig["reasoning"]; ok {
		effort, err := checkReasoning(raw)
		if err == nil {
			selected := effectiveProviderDefault(createPool, configuredAgentDefaultProvider(config))
			err = prepareInitialReasoning(ctx, createPool, createConfig, selected, configuredAgentModelOverride(config, selected), effort)
			if err == nil && effort != "auto" {
				encoded, _ := json.Marshal(createConfig)
				config = string(encoded)
			}
		}
		if err != nil {
			return "", err
		}
	}

	config, err := s.prepareAgentBuiltins(ctx, config, createPool)
	if err != nil {
		return "", err
	}
	var cfg map[string]any
	if err = json.Unmarshal([]byte(config), &cfg); err != nil {
		return "", err
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["include_apteva_server"] = false
	for _, entry := range mcpMaps(cfg["mcp_servers"]) {
		if entry["name"] == platformMCPName {
			cfg["include_apteva_server"] = true
		}
	}
	cfg["include_channels"] = channels
	if unconscious != nil {
		cfg["unconscious"] = *unconscious
	}
	if memory != nil {
		setMemoryConfig(cfg, memory)
	}
	b, err := json.Marshal(cfg)
	return string(b), err
}

func (p *agentSetup) install(tx *sql.Tx, a *Agent) (func() error, error) {
	a.Icon, a.IconColor = p.icon, p.color
	if a.Icon == "" {
		a.Icon = defaultAgentIcon
	}
	if a.IconColor == "" {
		a.IconColor = defaultAgentIconColor
	}
	if err := writeAgentIdentity(tx, a.ID, nil, &a.Icon, &a.IconColor); err != nil {
		return nil, err
	}
	if err := recordAgentOrigin(tx.Exec, a.ID, p.origin, p.labels); err != nil {
		return nil, err
	}
	if t := p.template; t != nil {
		if err := linkAgentToTemplate(tx.Exec, a.ID, t.Template.ID, t.Version, t.Follow, t.Body.Directive, p.templateMode, nil); err != nil {
			return nil, err
		}
	}
	if err := writeAgentBindings(tx, a.ID, a.ProjectID, p.installs, addBindings); err != nil {
		return nil, err
	}
	if err := writeAllGrants(tx, a.ID, p.grants); err != nil {
		return nil, err
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(a.Config), &cfg); err != nil {
		return nil, err
	}
	servers := mcpMaps(cfg["mcp_servers"])
	if err := indexSystemConnections(tx, a.ID, servers); err != nil {
		return nil, err
	}
	if p.server.agents == nil || len(servers) == 0 && p.memory == nil && p.unconscious == nil {
		return nil, nil
	}
	// The new ID is still private to the transaction. No config locks or
	// external calls while holding SQLite's writer lock.
	return p.server.stageAgentConfig(a.ID, func(saved map[string]any) error {
		if len(servers) > 0 {
			saved["mcp_servers"] = mcpMapsAsAny(mutateMCPServers(mcpMaps(saved["mcp_servers"]), servers, "add"))
		}
		if p.memory != nil {
			setMemoryConfig(saved, p.memory)
		} else if p.unconscious != nil {
			setBackgroundMemoryConfig(saved, *p.unconscious)
		}
		return nil
	})
}

func (s *Server) stageAgentConfig(id int64, mutate func(map[string]any) error) (func() error, error) {
	path := filepath.Join(s.agents.instanceDir(id), "config.json")
	before, e := os.ReadFile(path)
	absent := os.IsNotExist(e)
	if e != nil && !absent {
		return nil, e
	}
	if e = s.writeStoppedConfigAtomic(id, mutate); e != nil {
		return nil, e
	}
	return func() error {
		if absent {
			return os.Remove(path)
		}
		if e := os.WriteFile(path+".restore", before, 0600); e != nil {
			return e
		}
		return os.Rename(path+".restore", path)
	}, nil
}

// Both single-agent requests and reviewed plans reserve capacity under
// agentAdmissionMu. Preview checks are advisory and repeated at commit.
func (s *Server) agentCapacity(uid int64, pid string, added int) (limit int, exceeded bool, err error) {
	if added <= 0 || s.store.GetPlatformRole(uid) == PlatformAdmin {
		return 0, false, nil
	}
	policy, err := s.loadAccessPolicy()
	if err != nil {
		return 0, false, err
	}
	limit = policy.Limits.AgentsPerProject
	return limit, limit > 0 && (pid == "" || s.store.CountProjectAgents(pid, false)+added > limit), nil
}
