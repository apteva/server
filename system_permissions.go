package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"slices"
	"strings"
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
	own, err := readToolPolicy(tx.QueryRow(selectToolPolicy, agent, policyApp, install))
	if err != nil {
		return nil, err
	}
	if own != nil {
		p.Rules = append(p.Rules, own.Rules...)
		if own.Default != "" {
			p.Default = own.Default
		}
		p.Approver = own.Approver
		p.Review = own.Review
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
	if err := s.validateAgentGrants(id, permission.Default, grantRows(permission)); err != nil {
		return err
	}
	if permission.Review != nil {
		m, err := s.loadInstallManifest(id)
		if err != nil {
			return err
		}
		if err := appToolRules(id, "", m).validateReview(permission.Review); err != nil {
			return err
		}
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
	if err := writeAllGrants(tx, id, systemGrants(u)); err != nil {
		return err
	}
	if err := u.writeApprovers(tx, id); err != nil {
		return err
	}
	return u.writeConnectionPolicies(tx, id)
}

// writeApprovers stores who decides about the calls to an app that ask.
func (u systemUpdate) writeApprovers(tx *sql.Tx, id int64) error {
	for install, p := range u.Permissions {
		own, err := readToolPolicy(tx.QueryRow(selectToolPolicy, id, policyApp, install))
		if err != nil {
			return err
		}
		if own == nil {
			own = &spec.PermissionSet{}
		}
		if own.Approver != p.Approver || own.Review != nil || p.Review != nil {
			own.Review = p.Review
			own.Approver = p.Approver
			if err = writeToolPolicy(tx, id, policyApp, install, *own); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeConnectionPolicies replaces the rules for every connection, so that a
// detached connection keeps none.
func (u systemUpdate) writeConnectionPolicies(tx *sql.Tx, id int64) error {
	if _, err := tx.Exec("DELETE FROM agent_tool_policies WHERE agent_id=? AND kind=?", id, policyConnection); err != nil {
		return err
	}
	for connection, p := range u.Connections {
		if err := writeToolPolicy(tx, id, policyConnection, connection, p); err != nil {
			return err
		}
	}
	return nil
}

// keepRuleOrder avoids a new revision when only the stored order differs.
func keepRuleOrder(prior, next spec.PermissionSet) spec.PermissionSet {
	if systemJSON(prior.Review) != systemJSON(next.Review) || prior.Approver != next.Approver || prior.Default != next.Default || len(prior.Rules) != len(next.Rules) {
		return next
	}
	for _, r := range prior.Rules {
		if !slices.Contains(next.Rules, r) {
			return next
		}
	}
	return prior
}

// checkConnectionRules accepts what the Server can enforce for a connection.
func checkConnectionRules(t toolRules, p spec.PermissionSet) error {
	seen := map[spec.PermissionRule]bool{}
	for _, r := range p.Rules {
		if r.Permission != spec.PermissionTool {
			return fmt.Errorf("a connection knows only the permission %q, with a tool name as resource", spec.PermissionTool)
		}
		if seen[r] {
			return fmt.Errorf("duplicate permission rule")
		}
		seen[r] = true
		if !strings.Contains(r.Resource, "*") && !slices.ContainsFunc(t.tools, func(x sdk.MCPToolSpec) bool { return x.Name == r.Resource }) {
			return fmt.Errorf("%s has no tool %s", t.name, r.Resource)
		}
	}
	return t.validateReview(p.Review)
}
