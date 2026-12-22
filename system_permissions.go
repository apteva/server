package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	spec "github.com/apteva/app-sdk/agentsystem"
	"slices"
)

// Keep only references to locally authorized connection bridges, alongside
// the existing app binding index. Rebuilt on the same startup reconciliation.
func indexSystemConnections(tx *sql.Tx, id int64, servers []map[string]any) error {
	ids := []int64{}
	for _, server := range servers {
		if mid, ok := localMCPServerIDFromConfig(server); ok {
			ids = append(ids, mid)
		}
	}
	slices.Sort(ids)
	_, err := tx.Exec(`INSERT INTO system_mcp_index(agent_id,servers) VALUES(?,?) ON CONFLICT(agent_id) DO UPDATE SET servers=excluded.servers WHERE servers<>excluded.servers`, id, systemJSON(slices.Compact(ids)))
	return err
}
func systemConnections(tx *sql.Tx, id int64, servers []map[string]any) ([]int64, error) {
	var raw string
	err := tx.QueryRow("SELECT servers FROM system_mcp_index WHERE agent_id=?", id).Scan(&raw)
	var ids []int64
	if err == sql.ErrNoRows {
		for _, m := range servers {
			if mid, ok := localMCPServerIDFromConfig(m); ok {
				ids = append(ids, mid)
			}
		}
		return ids, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, err
	}
	return ids, nil
}
func systemPermissions(tx *sql.Tx, agent, install int64) (*spec.PermissionSet, error) {
	var p spec.PermissionSet
	var inherited string
	if err := tx.QueryRow(`SELECT COALESCE(d.default_effect,''),i.default_effect FROM app_installs i
 LEFT JOIN app_grant_defaults d ON d.install_id=i.id AND d.agent_id=? WHERE i.id=?`, agent, install).Scan(&p.Default, &inherited); err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT effect,permission,resource FROM app_grants WHERE install_id=? AND agent_id=? ORDER BY id", install, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r spec.PermissionRule
		if err = rows.Scan(&r.Effect, &r.Permission, &r.Resource); err != nil {
			return nil, err
		}
		p.Rules = append(p.Rules, r)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if p.Default == "" {
		if len(p.Rules) == 0 && inherited == "allow" {
			return nil, nil
		}
		p.Default = inherited
	}
	return &p, nil
}

func (s *Server) checkSystemGrants(u *systemUpdate, id int64, permission spec.PermissionSet) error {
	seen := map[spec.PermissionRule]bool{}
	for _, r := range permission.Rules {
		if seen[r] {
			return fmt.Errorf("duplicate permission rule")
		}
		seen[r] = true
	}
	if err := s.validateAgentGrants(id, grantRows(permission)); err != nil {
		return err
	}
	if u.Permissions == nil {
		u.Permissions = map[int64]spec.PermissionSet{}
	}
	u.Permissions[id] = permission
	return nil
}
func grantRows(p spec.PermissionSet) []grantRow {
	rows := make([]grantRow, 0, len(p.Rules))
	for _, r := range p.Rules {
		rows = append(rows, grantRow{Effect: r.Effect, Permission: r.Permission, Resource: r.Resource})
	}
	return rows
}
func systemGrants(u systemUpdate) []agentGrant {
	var out []agentGrant
	for install, p := range u.Permissions {
		out = append(out, agentGrant{install, p.Default, grantRows(p), "system"})
	}
	return out
}
func setSystemGrants(tx *sql.Tx, id int64, u systemUpdate) error {
	return writeAllGrants(tx, id, systemGrants(u))
}
