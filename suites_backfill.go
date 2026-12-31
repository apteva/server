package main

// Startup reconciler: create mcp_servers rows for any local
// connections that don't have one yet. Exists to heal the
// pre-auto-MCP state left behind by suite fan-outs created before
// suites_handlers.go and mcp_gateway.go started calling
// CreateMCPServerFromConnection. Safe to run on every boot: a single
// query skips rows that already have an MCP, and
// CreateMCPServerFromConnection is idempotent-ish (it appends a
// suffix if the name collides, so even a mid-flight duplicate is
// survivable).

import (
	"database/sql"
	"encoding/json"
	"log"
)

// Recover only opted-in connections. An existing row's name is its stable
// MCP namespace, including when a suite or connection label changes.
func (s *Server) BackfillMissingMCPServers() {
	s.backfillMissingMCPRows()
	s.repairIntegrationToolSelections()
}

func (s *Server) backfillMissingMCPRows() {
	rows, err := s.store.dbQuery(`
		SELECT c.id, c.user_id, c.app_slug, c.app_name, c.name, c.auth_type,
		       COALESCE(c.source,'local'), c.status, COALESCE(c.project_id,''), c.encrypted_credentials
		FROM connections c
		LEFT JOIN mcp_servers m ON m.connection_id = c.id
		WHERE m.id IS NULL AND COALESCE(c.auto_mcp,1)=1
		  AND COALESCE(c.source,'local') = 'local'
		  AND c.app_slug NOT LIKE '_group:%'`)
	if err != nil {
		log.Printf("[BACKFILL-MCP] query failed: %v", err)
		return
	}
	defer rows.Close()

	count := 0
	type databaseRecord struct {
		conn      Connection
		source    string
		projectID string
		encCreds  string
	}
	readRecords, err := collectSQLRows(rows, func(scanner rowScanner) (databaseRecord, error) {
		var record databaseRecord
		if err := scanner.Scan(&record.conn.ID, &record.conn.UserID, &record.conn.AppSlug, &record.conn.AppName, &record.conn.Name, &record.conn.AuthType, &record.source, &record.conn.Status, &record.projectID, &record.encCreds); err != nil {
			return record, err
		}
		return record, nil
	})
	if err != nil {
		return
	}
	for _, record := range readRecords {
		conn := record.conn
		source := record.source
		projectID := record.projectID
		encCreds := record.encCreds

		conn.Source = source
		conn.ProjectID = projectID
		toolCount := 0
		if app := s.catalog.Get(conn.AppSlug); app != nil {
			toolCount = len(app.Tools)
		}
		// Apply the new suite-aware slug rule when the connection is
		// a child: base = "<app_slug>-<project_label>". Detected by
		// peeking at the decrypted blob for `_type == "child"`.
		slugBase := ""
		if plain, err := Decrypt(s.secret, encCreds); err == nil {
			var blob map[string]string
			if json.Unmarshal([]byte(plain), &blob) == nil && blob[credKeyType] == "child" {
				slugBase = conn.AppSlug + "-" + conn.Name
			}
		}
		if mcpID, err := s.store.CreateMCPServerFromConnectionWithSlug(conn.UserID, &conn, toolCount, slugBase); err != nil {
			if err != sql.ErrNoRows {
				log.Printf("[BACKFILL-MCP] create failed conn=%d slug=%s: %v", conn.ID, conn.AppSlug, err)
			}
		} else {
			log.Printf("[BACKFILL-MCP] recovered conn=%d (%s/%s) → mcp=%d", conn.ID, conn.AppSlug, conn.Name, mcpID)
			count++
		}
	}

	if count > 0 {
		log.Printf("[BACKFILL-MCP] healed %d orphaned connections", count)
	}
}
