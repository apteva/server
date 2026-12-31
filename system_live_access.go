package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"time"
)

// The agent system and its binding indexes are authoritative. Only record
// which catalog needs refreshing, never a second copy of the permissions.
const accessSyncSchema = `
CREATE TABLE IF NOT EXISTS system_access_sync(
 agent_id INTEGER PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE,
 generation INTEGER NOT NULL,
 pending INTEGER NOT NULL);`

func recordAccessChange(tx *sql.Tx, id int64, running bool) error {
	_, err := tx.Exec(`INSERT INTO system_access_sync(agent_id,generation,pending) VALUES(?,1,?)
 ON CONFLICT(agent_id) DO UPDATE SET generation=generation+1,pending=excluded.pending`, id, running)
	return err
}

// Called with the configuration lock held, outside a SQL transaction. Core
// may call back into this server to discover tools under the new permissions.
func (s *Server) syncAccessCatalog(row *Agent) error {
	var generation int64
	err := s.store.dbQueryRow("SELECT generation FROM system_access_sync WHERE agent_id=? AND pending=1", row.ID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err = json.Unmarshal([]byte(row.Config), &cfg); err != nil {
		return err
	}
	if port := s.agents.GetPort(row.ID); port > 0 {
		if err = s.authorizeRuntimeMCPs(row, cfg); err != nil {
			return err
		}
		desired := mcpMaps(cfg["mcp_servers"])
		// A permissions-only change can hide or restore a tool at the same
		// endpoint. Force discovery for managed bridges even if their URL is stable.
		for _, m := range desired {
			_, connection := localMCPServerIDFromConfig(m)
			if connection || appInstallIDFromMCPConfig(m) != 0 {
				if url, ok := m["url"].(string); ok {
					m["url"] = addQueryParam(url, "access_revision", strconv.FormatInt(generation, 10))
				}
			}
		}
		ctx, cancel := context.WithTimeout(s.store.guard().ctx, 15*time.Second)
		defer cancel()
		if err = s.putRunningAgentMCPs(ctx, row.ID, port, desired, 0); err != nil {
			return err
		}
	} else {
		// Startup reconciles bindings before reattaching surviving Core
		// processes. Defer those updates until we know who owns the file.
		if row.Status != "stopped" || s.agents.IsRunning(row.ID) {
			return errSystemConflict
		}
		if err = s.writeStoppedConfigAtomic(row.ID, func(saved map[string]any) error {
			saved["mcp_servers"] = cfg["mcp_servers"]
			return nil
		}); err != nil {
			return err
		}
	}
	_, err = s.store.dbExec("UPDATE system_access_sync SET pending=0 WHERE agent_id=? AND generation=?", row.ID, generation)
	return err
}

func (s *Server) retryAccessCatalog(id int64, delay time.Duration) {
	time.AfterFunc(delay, func() {
		if s.store.guard().ctx.Err() != nil {
			return
		}
		defer s.lockAgentConfig(id)()
		row, err := s.store.GetAgentByID(id)
		if err == nil && row != nil {
			err = s.syncAccessCatalog(row)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) && s.store.guard().ctx.Err() == nil {
			log.Printf("[MCP] agent %d catalog refresh pending", id)
			s.retryAccessCatalog(id, min(2*delay, time.Minute))
		}
	})
}

// A removed tool may still be held by a previous Core turn. Check the same
// binding indexes the system writes, even when removal also erased its policy.
func (s *Server) accessGeneration(ctx context.Context, agent int64, t toolRules) (int64, error) {
	var generation int64
	var attached bool
	err := s.store.dbQueryRowContext(ctx, `SELECT generation,CASE WHEN ?='app' THEN
 EXISTS(SELECT 1 FROM app_agent_bindings WHERE agent_id=x.agent_id AND enabled=1 AND install_id=?)
 ELSE EXISTS(SELECT 1 FROM system_mcp_index i,json_each(i.servers) j JOIN mcp_servers m ON m.id=j.value
 WHERE i.agent_id=x.agent_id AND m.connection_id=?) END
 FROM system_access_sync x WHERE agent_id=?`, t.kind, t.id, t.id, agent).Scan(&generation, &attached)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil || !attached {
		return 0, deniedRoute()
	}
	return generation, nil
}
