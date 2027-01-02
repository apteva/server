package main

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// An access edit is an input to the existing system planner. It carries local
// selectors, never credentials, generated MCP settings or a new grant store.
type accessEdit struct {
	Review        *spec.ToolReview `json:"review,omitempty"`
	Remember      *rememberEdit    `json:"remember,omitempty"`
	Revoke        string           `json:"revoke,omitempty"`
	applyRemember bool
	AgentID       int64  `json:"agent_id,omitempty"`
	InstallID     int64  `json:"install_id,omitempty"`
	ConnectionID  int64  `json:"connection_id,omitempty"`
	Remove        bool   `json:"remove,omitempty"`
	Default       string `json:"default,omitempty"`
	Approver      string `json:"approver,omitempty"`
	// Each entry replaces only its (permission, resource) pair.
	Rules []spec.PermissionRule `json:"rules,omitempty"`
}

func (s *Server) accessChange(pid string, uid int64, st *systemState, input accessEdit, helper bool) (*agentToolChange, error) {
	key := st.alias(input.AgentID)
	row := st.Rows[key]
	if row == nil || input.AgentID <= 0 || input.InstallID < 0 || input.ConnectionID < 0 || (input.InstallID == 0) == (input.ConnectionID == 0) {
		return nil, invalidRoute("choose one project agent and one app or connection")
	}
	field, id := "bound_app_install_ids", input.InstallID
	if input.ConnectionID != 0 {
		if row.UserID != uid {
			return nil, deniedRoute()
		}
		field, id = "bound_connection_ids", input.ConnectionID
	}
	edit := &agentToolChange{key: key, targetID: row.ID}
	if err := s.agentToolBindings(pid, row.UserID, map[string]any{field: strconv.FormatInt(id, 10)}, edit); err != nil {
		return nil, err
	}
	if len(edit.bindings) != 1 {
		return nil, deniedRoute()
	}
	if (input.Review != nil || input.Remember != nil || input.Revoke != "") && (helper || input.Remove) {
		return nil, deniedRoute()
	}
	if input.Remove {
		if len(input.Rules) > 0 || input.Default != "" || input.Approver != "" {
			return nil, invalidRoute("cannot remove and edit the same access")
		}
		edit.action = "remove"
		return edit, nil
	}
	if input.Revoke == "" && input.Review == nil && input.Remember == nil && input.Default == "" && input.Approver == "" && len(input.Rules) == 0 {
		return edit, nil
	}
	// Preserve existing grants, including inherited deny and app resource scopes.
	var p spec.PermissionSet
	if input.InstallID > 0 {
		tx, err := s.store.dbBegin()
		if err != nil {
			return nil, err
		}
		prior, err := systemPermissions(tx, row.ID, id)
		tx.Rollback()
		if err != nil {
			return nil, err
		}
		if prior != nil {
			p = *prior
		}
	} else {
		prior, err := readToolPolicy(s.store.dbQueryRow(selectToolPolicy, row.ID, policyConnection, id))
		if err != nil {
			return nil, err
		}
		if prior != nil {
			p = *prior
		}
	}
	if p.Default == "" {
		p.Default = "allow"
	}
	if input.Revoke != "" {
		if input.Remember != nil || input.Review != nil || len(input.Rules) > 0 || input.Default != "" || input.Approver != "" || s.effectiveRoleOnProject(uid, pid) != ProjectOwner || p.Review == nil {
			return nil, deniedRoute()
		}
		i := slices.IndexFunc(p.Review.Remembered, func(g spec.RememberedCall) bool { return g.Approval == input.Revoke })
		if i < 0 {
			return nil, conflictRoute()
		}
		p.Review.Remembered = slices.Delete(p.Review.Remembered, i, i+1)
	}
	if input.Remember != nil {
		if input.Review != nil || len(input.Rules) > 0 || input.Default != "" || input.Approver != "" {
			return nil, invalidRoute("review remembered access separately")
		}
		if err := s.rememberAccess(pid, uid, input, &p, input.applyRemember); err != nil {
			return nil, err
		}
	}
	if input.Review != nil {
		p.Review = input.Review
	}
	if input.Default != "" {
		p.Default = input.Default
	}
	if input.Approver != "" {
		p.Approver = input.Approver
		if p.Approver == "@owner" {
			p.Approver = ""
		}
	}
	seen := map[[2]string]bool{}
	for _, rule := range input.Rules {
		pair := [2]string{rule.Permission, rule.Resource}
		if rule.Permission == "" || strings.TrimSpace(rule.Resource) == "" || seen[pair] {
			return nil, invalidRoute("choose a unique permission and resource per rule")
		}
		seen[pair] = true
		if helper && rule.Effect != "deny" && slices.ContainsFunc(p.Rules, func(old spec.PermissionRule) bool {
			return old.Permission == rule.Permission && old.Resource == rule.Resource && old.Effect == "deny"
		}) {
			return nil, deniedRoute()
		}
		p.Rules = slices.DeleteFunc(p.Rules, func(old spec.PermissionRule) bool {
			return old.Permission == rule.Permission && old.Resource == rule.Resource
		})
		if rule.Effect != "inherit" {
			p.Rules = append(p.Rules, rule)
		}
	}
	edit.permission = &p
	return edit, nil
}

func (s *Server) accessDocument(pid string, uid int64, st *systemState, changes []accessEdit) (string, error) {
	var d spec.System
	st.newGrants = nil
	if err := json.Unmarshal([]byte(systemJSON(st.Doc)), &d); err != nil {
		return "", err
	}
	seen := map[[3]int64]bool{}
	for _, change := range changes {
		key := [3]int64{change.AgentID, change.InstallID, change.ConnectionID}
		if seen[key] {
			return "", invalidRoute("duplicate access change")
		}
		seen[key] = true
		edit, err := s.accessChange(pid, uid, st, change, false)
		if err != nil {
			return "", err
		}
		if change.Remember != nil {
			if st.newGrants == nil {
				st.newGrants = make(map[spec.RememberedCall]bool)
			}
			saved := edit.permission.Review.Remembered
			st.newGrants[saved[len(saved)-1]] = true
		}
		if err = edit.apply(&d); err != nil {
			return "", err
		}
	}
	return systemJSON(d), nil
}
