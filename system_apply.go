package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"os"
	"path/filepath"
	"slices"
	"time"
)

var errSystemConflict = errors.New("the project or resolved dependencies changed. Preview again")

func (s *Server) applySystem(ctx context.Context, pid string, uid int64, prior *systemState, p *systemPlan, reason string) (*systemState, error) {
	if len(p.Changes) == 0 {
		return prior, nil
	}
	// Use the ordinary configuration locks in numeric order. Only Core
	// writes its own file while running.
	var ids []int64
	for _, u := range p.Updates {
		if u.ID != 0 {
			ids = append(ids, u.ID)
		}
	}
	limitChanged := parallelLimit(prior.Doc) != parallelLimit(p.Target)
	if limitChanged {
		for _, row := range prior.Rows {
			ids = append(ids, row.ID)
		}
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		defer s.lockAgentConfig(id)()
	}
	tx, err := s.store.dbBeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := checkpointSystem(tx, pid, uid, "Configuration changed")
	if err != nil {
		return nil, err
	}
	if current.Revision != prior.Revision || current.Tests != prior.Tests {
		return nil, errSystemConflict
	}
	if limitChanged {
		for _, a := range current.Rows {
			if a.Status != "stopped" || s.agents != nil && s.agents.IsRunning(a.ID) {
				return nil, errSystemConflict
			}
		}
	}
	live := map[int64]bool{}
	// Verify all inputs including local settings that never appear in a document.
	for _, u := range p.Updates {
		if u.ID != 0 {
			a := current.Rows[u.Key]
			if a == nil || a.ID != u.ID || a.Config != prior.Rows[u.Key].Config || a.UserID != prior.Rows[u.Key].UserID {
				return nil, errSystemConflict
			}
			live[a.ID] = s.agents != nil && s.agents.IsRunning(a.ID)
			if live[a.ID] {
				if !u.LiveAccess || a.Status != "running" || s.agents.GetPort(a.ID) == 0 {
					return nil, errSystemConflict
				}
			} else if a.Status != "stopped" {
				return nil, errSystemConflict
			}
		}
	}
	if err = writeProject(tx.Exec, pid, p.Target.Name, p.Target.Description, nil, nil); err != nil {
		return nil, err
	}
	var undo []func() error
	committed := false
	defer func() {
		if !committed {
			for i := len(undo) - 1; i >= 0; i-- {
				_ = undo[i]()
			}
		}
	}()
	var reconcile []*Agent
	before := map[string]map[int64]bool{}
	for _, u := range p.Updates {
		a := p.Target.Agents[u.Key]
		row := current.Rows[u.Key]
		if row == nil {
			before[u.Key] = map[int64]bool{}
			origin := AgentOrigin{Via: agentOriginUser}
			if p.hiredBy > 0 {
				origin = AgentOrigin{Via: agentOriginAgent, AgentID: p.hiredBy}
			}
			if q := p.proposal; q != nil {
				if q.Child == u.Key && q.ParentID > 0 {
					origin = AgentOrigin{Via: agentOriginAgent, AgentID: q.ParentID}
				} else if q.Origin == agentOriginHelper {
					origin = AgentOrigin{Via: agentOriginHelper, AgentID: q.ActorID}
				}
			}
			row = &Agent{UserID: uid, ProjectID: pid, Name: a.Name, Mode: a.Mode, Directive: a.Instructions, Proactivity: *a.Proactivity, Config: u.Config, Kind: "user"}
			var cfg map[string]any
			if err = json.Unmarshal([]byte(u.Config), &cfg); err != nil {
				return nil, err
			}
			if p.rest {
				cfg[firstWait] = map[string]any{"sleep": "24h"}
				u.Config = systemJSON(cfg)
				row.Config = u.Config
			}
			setup := &agentSetup{server: s, origin: origin, installs: u.Installs, grants: systemGrants(u), memory: savedMemory(cfg)}
			rollback, e := insertAgent(tx, row, setup, true)
			if e != nil {
				return nil, e
			}
			if p.hiredBy > 0 {
				if _, err = tx.Exec("INSERT INTO system_dependents(project_id,creator,child) VALUES(?,?,?)", pid, p.hiredBy, row.ID); err != nil {
					if rollback != nil {
						rollback()
					}
					return nil, err
				}
			}
			if rollback != nil {
				undo = append(undo, rollback)
			}
			if err = u.writeApprovers(tx, row.ID); err != nil {
				return nil, err
			}
			if err = u.writeConnectionPolicies(tx, row.ID); err != nil {
				return nil, err
			}
			if _, err = tx.Exec("INSERT INTO system_refs(project_id,agent_id,alias) VALUES(?,?,?)", pid, row.ID, u.Key); err != nil {
				return nil, err
			}
			if len(u.Installs) > 0 {
				reconcile = append(reconcile, row)
			}
		} else {
			next := *row
			next.rememberOriginal()
			next.Name, next.Directive, next.Mode, next.Proactivity, next.Config = a.Name, a.Instructions, a.Mode, *a.Proactivity, u.Config
			if err = writeAgent(tx.Exec, &next); err != nil {
				return nil, err
			}
		}
		if u.ReplaceBindings && u.ID != 0 {
			if err = recordAccessChange(tx, row.ID, live[row.ID]); err != nil {
				return nil, err
			}
			before[u.Key], err = readAgentInstallIDs(tx.Query, row.ID)
			if err != nil {
				return nil, err
			}
			if err = writeAgentBindings(tx, row.ID, pid, u.Installs, replacePublicBindings); err != nil {
				return nil, err
			}
			if err = setSystemGrants(tx, row.ID, u); err != nil {
				return nil, err
			}
			var config map[string]any
			if err = json.Unmarshal([]byte(u.Config), &config); err != nil {
				return nil, err
			}
			if err = indexSystemConnections(tx, row.ID, mcpMaps(config["mcp_servers"])); err != nil {
				return nil, err
			}
			reconcile = append(reconcile, row)
		}
		if s.agents != nil && u.ID != 0 && !live[u.ID] {
			rollback, e := s.syncSystemDisk(row, a, u)
			if e != nil {
				return nil, e
			}
			undo = append(undo, rollback)
		}
		current.Rows[u.Key] = row
		row.Config = u.Config
		row.Name = a.Name
		row.Directive = a.Instructions
		row.Mode = a.Mode
		row.Proactivity = *a.Proactivity
	}
	if err = p.applyTriggers(tx, pid, current.Rows); err != nil {
		return nil, err
	}
	current.Doc = p.Target
	if err = current.save(tx, pid, uid, reason); err != nil {
		return nil, err
	}
	if err = syncEvaluationSchedule(tx, pid, uid, prior.Doc, p.Target, time.Now()); err != nil {
		return nil, err
	}
	if proposal := p.proposal; proposal != nil {
		proposal.Deployed = current.Revision
		proposalEvent(proposal, "deployed", uid, reason)
		if err = writeProposal(tx, proposal); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	s.store.agentEligibilityRevision.Add(1)
	current.Warnings = p.Warnings
	if len(p.Triggers) > 0 && s.appEventDispatcher != nil {
		if e := s.appEventDispatcher.Reconcile(); e != nil {
			current.Warnings = append(current.Warnings, "Triggers start after the next restart: "+e.Error())
		}
	}
	if s.agents != nil {
		for _, row := range reconcile {
			if live[row.ID] {
				if e := s.syncAccessCatalog(row); e != nil {
					current.Warnings = append(current.Warnings, fmt.Sprintf("Access saved for %s. The tool list is still refreshing and will retry automatically.", row.Name))
					s.retryAccessCatalog(row.ID, time.Second)
				}
			}
			if _, e := s.reconcileAgentAppSkills(row); e != nil {
				current.Warnings = append(current.Warnings, fmt.Sprintf("Agent %s needs skill reconciliation", row.Name))
			}
		}
	}
	for _, u := range p.Updates {
		actor, trace, op := p.hiredBy, "", "system.apply"
		if q := p.proposal; q != nil {
			actor, trace, op = q.ActorID, q.ID, "system.deploy"
			if q.Child == u.Key && q.ParentID > 0 {
				actor = q.ParentID
			}
		}
		row := current.Rows[u.Key]
		kind := "updated"
		if u.ID == 0 {
			kind = "created"
		}
		s.agentChangeActivity(row, kind, sdk.NativeActivity{ActorAgentID: actor, ActorUserID: uid, Operation: op}, trace, before[u.Key])
	}
	return current, nil
}

// Preserve Core's private settings and learned directive when only unrelated
// fields changed. A new agent has no saved file and boots from its DB config.
func (s *Server) syncSystemDisk(row *Agent, a spec.Agent, u systemUpdate) (func() error, error) {
	path := filepath.Join(s.agents.instanceDir(row.ID), "config.json")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return func() error { return nil }, nil
	} else if err != nil {
		return nil, err
	}
	var next, prev map[string]any
	if json.Unmarshal([]byte(u.Config), &next) != nil || json.Unmarshal([]byte(row.Config), &prev) != nil {
		return nil, errors.New("invalid agent config")
	}
	return s.stageAgentConfig(row.ID, func(saved map[string]any) error {
		if row.Directive != a.Instructions {
			saved["directive"] = a.Instructions
		}
		if u.ReplaceBindings {
			saved["mcp_servers"] = next["mcp_servers"]
		}
		if systemJSON(next["memory"]) != systemJSON(prev["memory"]) {
			setMemoryConfig(saved, savedMemory(next))
		}
		for _, field := range []string{"default_provider", "model_override", "reasoning"} {
			if systemJSON(next[field]) != systemJSON(prev[field]) {
				if v, ok := next[field]; ok {
					saved[field] = v
				} else {
					delete(saved, field)
				}
			}
		}
		return nil
	})
}

func (s *Store) systemVersions(pid string) ([]spec.VersionInfo, error) {
	rs, e := s.dbQuery("SELECT revision,author,reason,created_at FROM system_revisions WHERE project_id=? ORDER BY revision DESC", pid)
	if e != nil {
		return nil, e
	}
	defer rs.Close()
	out := []spec.VersionInfo{}
	for rs.Next() {
		var v spec.VersionInfo
		if e := rs.Scan(&v.Revision, &v.Author, &v.Reason, &v.CreatedAt); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rs.Err()
}

func (s *Store) systemVersion(pid string, n int) (*systemState, error) {
	var raw string
	if err := s.dbQueryRow("SELECT definition FROM system_revisions WHERE project_id=? AND revision=?", pid, n).Scan(&raw); err != nil {
		return nil, err
	}
	st := &systemState{Revision: n}
	if err := json.Unmarshal([]byte(raw), &st.Doc); err != nil {
		return nil, err
	}
	if err := st.loadTests(s.dbQueryRow(latestTests, pid)); err != nil {
		return nil, err
	}
	return st, nil
}

func (s *systemState) agentIDs() map[string]int64 {
	ids := make(map[string]int64, len(s.Rows))
	for key, row := range s.Rows {
		if row != nil {
			ids[key] = row.ID
		}
	}
	return ids
}

func (s *systemState) snapshot() spec.Snapshot {
	yaml, _ := s.Doc.YAML()
	return spec.Snapshot{AgentIDs: s.agentIDs(), Revision: s.Revision, TestsVersion: s.Tests, Definition: s.Doc, YAML: yaml, Warnings: s.Warnings}
}
