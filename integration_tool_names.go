package main

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
)

// Integration tools are identified by their catalog name within one MCP row.
// Prefixes belong to discovery / display. Older clients persisted prefixed
// selections, so accept only exact aliases of tools in this connection's catalog.
type integrationToolNames map[string]string

func toolNamesForIntegration(app *AppTemplate, prefixes ...string) integrationToolNames {
	names := make(integrationToolNames)
	for _, t := range app.Tools {
		names[t.Name] = t.Name
	}
	for _, prefix := range append(prefixes, app.Slug) {
		if prefix == "" {
			continue
		}
		for _, t := range app.Tools {
			alias := prefix + "_" + t.Name
			if original, ok := names[alias]; ok && original != t.Name {
				// A real catalog name wins. Conflicting legacy aliases grant neither.
				if original != alias {
					names[alias] = ""
				}
				continue
			}
			names[alias] = t.Name
		}
	}
	return names
}

func (names integrationToolNames) selection(input []string) ([]string, error) {
	if len(input) == 0 {
		return input, nil
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(input))
	for _, name := range input {
		bare := names[name]
		if bare == "" {
			return nil, fmt.Errorf("unknown or ambiguous integration tool %q", name)
		}
		if !seen[bare] {
			out = append(out, bare)
			seen[bare] = true
		}
	}
	return out, nil
}

// A non-empty filter must stay restrictive, including when a catalog tool
// is removed. Never turn unrecognized entries into an empty (all) selection.
func (s *Store) integrationToolFilter(app *AppTemplate, connectionID int64, row string, selected []string) map[string]bool {
	if len(selected) == 0 {
		return nil
	}
	names := toolNamesForIntegration(app, row, s.CanonicalMCPNameForConnection(connectionID))
	allowed := make(map[string]bool)
	for _, name := range selected {
		if bare := names[name]; bare != "" {
			allowed[bare] = true
		}
	}
	return allowed
}

func (s *Store) validateToolSelection(catalog *AppCatalog, row *MCPServerRecord, selected []string) ([]string, error) {
	if row.Source != "local" || len(selected) == 0 {
		return selected, nil
	}
	conn, _, err := s.GetConnection(row.UserID, row.ConnectionID)
	if err != nil {
		return nil, err
	}
	app := catalog.Get(conn.AppSlug)
	if app == nil {
		return nil, fmt.Errorf("integration catalog unavailable")
	}
	return toolNamesForIntegration(app, row.Name, s.CanonicalMCPNameForConnection(conn.ID)).selection(selected)
}

// Older boots replaced even user-named MCPs with the integration slug while
// leaving their filters prefixed by the original connection name. Repair only
// verified selections, before agents start. Never guess from a suffix alone.
func (s *Server) repairIntegrationToolSelections() {
	rows, err := s.store.dbQuery(`SELECT m.id,m.connection_id,m.name,c.app_slug,c.name,m.allowed_tools
 FROM mcp_servers m JOIN connections c ON c.id=m.connection_id AND c.user_id=m.user_id
 WHERE m.source='local' AND COALESCE(m.allowed_tools,'') NOT IN ('','[]')`)
	if err != nil {
		log.Printf("[MCP] read tool selections: %v", err)
		return
	}
	defer rows.Close()
	type saved struct {
		id, connection         int64
		name, slug, label, raw string
	}
	entries, err := collectSQLRows(rows, func(row rowScanner) (saved, error) {
		var e saved
		err := row.Scan(&e.id, &e.connection, &e.name, &e.slug, &e.label, &e.raw)
		return e, err
	})
	if err != nil {
		log.Printf("[MCP] read tool selections: %v", err)
		return
	}
	for _, e := range entries {
		var selected []string
		if json.Unmarshal([]byte(e.raw), &selected) != nil || len(selected) == 0 {
			continue
		}
		app := s.catalog.Get(e.slug)
		if app == nil {
			continue
		}
		canonical := s.store.CanonicalMCPNameForConnection(e.connection)
		prefixes := []string{e.name, canonical}
		if canonical == e.slug {
			prefixes = append(prefixes, slugify(e.label))
		}
		clean, err := toolNamesForIntegration(app, prefixes...).selection(selected)
		if err != nil {
			log.Printf("[MCP] server %d has unresolved tool selections", e.id)
			continue
		}
		if slices.Equal(clean, selected) {
			continue
		}
		if _, err := s.store.dbExec("UPDATE mcp_servers SET allowed_tools=? WHERE id=? AND allowed_tools=?", systemJSON(clean), e.id, e.raw); err != nil {
			log.Printf("[MCP] repair tool selection %d: %v", e.id, err)
		}
	}
}
