package main

import (
	"database/sql"
	"encoding/json"
	"maps"
	"slices"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Local identity only, like system_refs for agents. The project definition
// owns capabilities. No permissions or credentials belong in this index.
const capabilityRefSchema = `
CREATE TABLE IF NOT EXISTS system_capability_refs (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL, local_id INTEGER NOT NULL, alias TEXT NOT NULL, binding TEXT NOT NULL,
 PRIMARY KEY(project_id,kind,local_id), UNIQUE(project_id,alias));`

type inventoryID struct {
	kind string
	id   int64
}

// Project membership is independent of which operator inspected the project.
// Include a standalone connection even before an agent has ever used its bridge.
// Private installs, app credentials and global inventory stay out of exports.
func (st *systemState) readInventory(tx *sql.Tx, pid string) error {
	rows, err := tx.Query(`SELECT 'app',i.id,a.name,'' FROM app_installs i JOIN apps a ON a.id=i.app_id
 WHERE i.project_id=? AND i.private=0 AND i.owner_install_id=0
 UNION ALL SELECT 'connection',c.id,c.name,c.app_slug FROM connections c
 WHERE c.project_id=? AND c.status='active' AND COALESCE(c.owner_app_install_id,0)=0
 AND COALESCE(c.created_via,'') NOT IN ('app_install','system_member') AND COALESCE(c.credential_management,'')<>'platform'
 ORDER BY 1,2`, pid, pid)
	if err != nil {
		return err
	}
	defer rows.Close()
	inventory := map[inventoryID]spec.Binding{}
	counts := map[spec.Binding]int{}
	var order []inventoryID
	for rows.Next() {
		var key inventoryID
		b := spec.Binding{Scope: "project"}
		if err := rows.Scan(&key.kind, &key.id, &b.Name, &b.Service); err != nil {
			return err
		}
		b.Type = key.kind
		inventory[key] = b
		counts[b]++
		order = append(order, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	refs, err := tx.Query("SELECT kind,local_id,alias,binding FROM system_capability_refs WHERE project_id=?", pid)
	if err != nil {
		return err
	}
	defer refs.Close()
	d := &st.Doc
	var stale []inventoryID
	for refs.Next() {
		var key inventoryID
		var alias, raw string
		var old spec.Binding
		if err := refs.Scan(&key.kind, &key.id, &alias, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			return err
		}
		// A definition import may already have repurposed this key.
		if d.Bindings.Capabilities[alias] != old {
			stale = append(stale, key)
			continue
		}
		b, ok := inventory[key]
		if ok && counts[b] == 1 {
			d.Bindings.Capabilities[alias] = b
		} else if !ok {
			stale = append(stale, key)
			delete(d.Bindings.Capabilities, alias)
			if !usesCapability(*d, alias) {
				delete(d.Capabilities, alias)
			}
		}
	}
	if err := refs.Err(); err != nil {
		return err
	}
	for _, key := range stale {
		if _, err := tx.Exec("DELETE FROM system_capability_refs WHERE project_id=? AND kind=? AND local_id=?", pid, key.kind, key.id); err != nil {
			return err
		}
	}
	st.inventory = map[string]spec.Binding{}
	for _, key := range order {
		b := inventory[key]
		if counts[b] != 1 {
			st.Warnings = append(st.Warnings, b.Name+": multiple project resources match. Resolve the name before assigning access.")
			continue
		}
		alias := systemBinding(b, d, "")
		st.inventory[alias] = b
		if _, err := tx.Exec(`INSERT INTO system_capability_refs(project_id,kind,local_id,alias,binding) VALUES(?,?,?,?,?)
  ON CONFLICT(project_id,kind,local_id) DO UPDATE SET alias=excluded.alias,binding=excluded.binding
  WHERE alias<>excluded.alias OR binding<>excluded.binding`, pid, key.kind, key.id, alias, systemJSON(b)); err != nil {
			return err
		}
	}
	return nil
}

func usesCapability(d spec.System, key string) bool {
	if len(d.Capabilities[key].Events) > 0 {
		return true
	}
	for _, scenario := range d.Scenarios {
		for _, mock := range scenario.Mocks {
			if mock.Capability == key {
				return true
			}
		}
	}
	for _, a := range d.Agents {
		if slices.Contains(a.Capabilities, key) {
			return true
		}
	}
	for _, a := range d.Templates {
		if slices.Contains(a.Capabilities, key) {
			return true
		}
	}
	for _, g := range d.Groups {
		if g.Member != nil && slices.Contains(g.Member.Capabilities, key) {
			return true
		}
	}
	for _, v := range d.Triggers {
		if v.Capability == key {
			return true
		}
	}
	return false
}

// A package can give a local resource a portable name (for example
// "alerts"). Only an unused inventory entry may yield to that name.
func (st *systemState) reconcileInventory(target *spec.System) {
	if len(st.inventory) == 0 {
		return
	}
	if target.Bindings == nil {
		target.Bindings = &spec.Bindings{}
	}
	if target.Bindings.Capabilities == nil {
		target.Bindings.Capabilities = map[string]spec.Binding{}
	}
	if target.Capabilities == nil {
		target.Capabilities = map[string]spec.Capability{}
	}
	bindings := target.Bindings.Capabilities
	for _, alias := range slices.Sorted(maps.Keys(st.inventory)) {
		b := st.inventory[alias]
		found := false
		for k, other := range bindings {
			if other.Scope == "" {
				other.Scope = "project"
				bindings[k] = other
			}
			if k != alias && other == b {
				found = true
			}
		}
		if found {
			if bindings[alias] == b && !usesCapability(*target, alias) {
				delete(bindings, alias)
				delete(target.Capabilities, alias)
			}
			continue
		}
		if _, ok := target.Capabilities[alias]; !ok {
			target.Capabilities[alias] = spec.Capability{}
			bindings[alias] = b
		} else if bindings[alias] != b {
			systemBinding(b, target, "")
		}
	}
}
