package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	spec "github.com/apteva/app-sdk/agentsystem"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
)

func (s *Store) migrateProjectSystems() error {
	_, err := s.dbExec(`CREATE TABLE IF NOT EXISTS system_refs(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
 alias TEXT NOT NULL, PRIMARY KEY(project_id,agent_id), UNIQUE(project_id,alias));
 CREATE TABLE IF NOT EXISTS system_dependents(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 creator INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
 child INTEGER PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE,
 CHECK (creator<>child));
 CREATE INDEX IF NOT EXISTS system_creator ON system_dependents(project_id,creator);
 CREATE TABLE IF NOT EXISTS system_mcp_index(
 agent_id INTEGER PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE, servers TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS system_revisions(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL, definition TEXT NOT NULL, author INTEGER NOT NULL,
 reason TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(project_id,revision));` + capabilityRefSchema + interactionSchema + deliverySchema + systemFileSchema + testsSchema + proposalSchema + evaluationSchema)
	if err == nil {
		_, err = s.dbExec(approvalSchema)
	}
	if err == nil {
		err = s.migrateWork()
	}
	if err == nil {
		_, err = s.dbExec(policySchema + accessSyncSchema + budgetSchema + timeTriggerSchema)
	}
	if err == nil {
		err = s.migrateSchedules()
	}
	if err == nil {
		// Includes cascade deletion when the destination agent is removed.
		_, err = s.dbExec(`CREATE TRIGGER IF NOT EXISTS cancel_planned_work AFTER DELETE ON agent_schedules
 WHEN EXISTS(SELECT 1 FROM system_work_items WHERE id=OLD.id AND project_id=OLD.project_id AND status='scheduled')
 BEGIN
 INSERT INTO system_work_events(work_id,at,action,who) VALUES(OLD.id,strftime('%Y-%m-%dT%H:%M:%SZ','now'),'cancelled','@schedule');
 UPDATE system_work_items SET status='cancelled',updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=OLD.id;
 END;`)
	}
	if err == nil {
		return s.migrateEvaluationSchedules()
	}
	return err
}

// recoverSystemRuns ends the runs of the previous server process. Only the main
// server may call it. Its helper processes open the same database while tests run.
func (s *Store) recoverSystemRuns() error {
	_, err := s.dbExec(`UPDATE system_simulations SET status='interrupted',report=json_set(report,'$.status','interrupted','$.error','Server restarted') WHERE status='running';
UPDATE system_evaluations SET status='interrupted',report=json_set(report,'$.status','interrupted','$.active_run','','$.error','Server restarted') WHERE status='running';
UPDATE system_proposals SET version=version+1,
 data=json_set(data,'$.status','interrupted','$.version',version+1,'$.active_run','','$.error','Server restarted')
 WHERE json_extract(data,'$.status')='testing';`)
	return err
}

type systemState struct {
	// Only populated for this request, after validating an owner shortcut.
	newGrants map[spec.RememberedCall]bool
	Doc       spec.System
	Revision  int
	Rows      map[string]*Agent
	Warnings  []string
	Linked    map[string]bool
	// Tests is the version of the scenarios and evaluations merged into Doc.
	Tests                 int
	savedTeam, savedTests string
	triggers              map[string]triggerRow
	inventory             map[string]spec.Binding
}

var systemKeyChars = regexp.MustCompile("[^a-z0-9_-]+")

func systemAlias(label string, used func(string) bool) string {
	base := strings.Trim(systemKeyChars.ReplaceAllString(strings.ToLower(label), "-"), "-_")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "item-" + base
	}
	if len(base) > 80 {
		base = base[:80]
	}
	id := base
	for i := 2; used(id); i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	return id
}

func systemJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
func systemDigest(v any) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(systemJSON(v)))) }

// systemBinding names the capability behind an attachment of one agent.
func systemBinding(b spec.Binding, d *spec.System, agent string) string {
	for _, k := range slices.Sorted(maps.Keys(d.Bindings.Capabilities)) {
		if own, _ := d.Binding(agent, k); own == b {
			return k
		}
	}
	id := systemAlias(b.Name, func(k string) bool { _, ok := d.Capabilities[k]; return ok })
	d.Capabilities[id] = spec.Capability{}
	d.Bindings.Capabilities[id] = b
	return id
}

func systemModel(b spec.Model, d *spec.System) string {
	for _, k := range slices.Sorted(maps.Keys(d.Bindings.Models)) {
		if d.Bindings.Models[k] == b {
			return k
		}
	}
	id := systemAlias(b.Provider+"-"+b.Model, func(k string) bool { _, ok := d.Bindings.Models[k]; return ok })
	d.Bindings.Models[id] = b
	return id
}

func (st *systemState) readAgent(tx *sql.Tx, id string, row *Agent) error {
	d := &st.Doc
	// Keep only declarations the runtime does not store on an agent. Never
	// serialize raw config, auth headers, plugin settings, MCP URLs or secrets.
	a := d.Agents[id]
	a.Name = row.Name
	a.Instructions = withoutAgentControls(row.Directive)
	a.Mode = row.Mode
	a.Proactivity = &row.Proactivity
	priorModel := a.Model
	a.Model = ""
	a.Reasoning = nil
	a.Memory = ""
	a.Capabilities = nil
	priorRules := a.Permissions
	a.Permissions = nil
	keep := func(k string, p spec.PermissionSet) {
		if a.Permissions == nil {
			a.Permissions = map[string]spec.PermissionSet{}
		}
		a.Permissions[k] = keepRuleOrder(priorRules[k], p)
	}
	if strings.TrimSpace(a.Instructions) == "" {
		st.Warnings = append(st.Warnings, id+": empty instructions must be filled before importing")
	}
	{
		var name string
		var v int
		err := tx.QueryRow("SELECT template_id,version FROM agent_template_links WHERE agent_id=?", row.ID).Scan(&name, &v)
		if err == nil {
			st.Linked[id] = true
			if d.Templates == nil {
				d.Templates = map[string]spec.Agent{}
			}
			var template agentTemplateBody
			var body string
			if e := tx.QueryRow("SELECT body_json FROM agent_template_versions WHERE template_id=? AND version=?", name, v).Scan(&body); e == nil {
				_ = json.Unmarshal([]byte(body), &template)
			} else if e != sql.ErrNoRows {
				return e
			}
			frozen := spec.Agent{Instructions: withoutAgentControls(template.Directive), Mode: template.Mode}
			if frozen.Instructions == "" {
				frozen = spec.Agent{Instructions: a.Instructions, Mode: a.Mode}
			}
			alias := systemAlias(fmt.Sprintf("%s-v%d", name, v), func(k string) bool { prior, ok := d.Templates[k]; return ok && systemJSON(prior) != systemJSON(frozen) })
			d.Templates[alias] = frozen
			a.Template = alias
			st.Warnings = append(st.Warnings, id+": linked template exported as a fixed definition")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if effort := configuredReasoning(row.Config); effort != "auto" {
		a.Reasoning = &spec.Reasoning{Effort: effort}
	}
	provider := configuredAgentDefaultProvider(row.Config)
	if provider != "" {
		model := spec.Model{Provider: provider, Model: configuredAgentModelOverride(row.Config, provider)}
		if priorModel != "" && d.Bindings.Models[priorModel] == model {
			a.Model = priorModel
		} else {
			a.Model = systemModel(model, d)
		}
	}
	bound := map[string]bool{}
	rs, err := tx.Query(`SELECT i.id,a.name,COALESCE(i.project_id,'') FROM app_agent_bindings b
 JOIN app_installs i ON i.id=b.install_id JOIN apps a ON a.id=i.app_id
 WHERE b.agent_id=? AND b.enabled=1 AND (i.project_id=? OR COALESCE(i.project_id,'')='') AND i.private=0 ORDER BY a.name`, row.ID, row.ProjectID)
	if err != nil {
		return err
	}
	defer rs.Close()
	for rs.Next() {
		var name, pid string
		var install int64
		if err := rs.Scan(&install, &name, &pid); err != nil {
			return err
		}
		scope := "project"
		if pid == "" {
			scope = "global"
		}
		k := systemBinding(spec.Binding{Type: "app", Name: name, Scope: scope}, d, id)
		bound[k] = true
		if perm, e := systemPermissions(tx, row.ID, install); e != nil {
			return e
		} else if perm != nil {
			keep(k, *perm)
		}
	}
	if err = rs.Err(); err != nil {
		return err
	}
	var cfg map[string]any
	if row.Config != "" && json.Unmarshal([]byte(row.Config), &cfg) != nil {
		return fmt.Errorf("%s: invalid stored settings", id)
	}
	if block := savedMemory(cfg); block != nil {
		a.Memory = block.Level
	}
	for _, server := range mcpMaps(cfg["mcp_servers"]) {
		if server["name"] == systemMCPName || appInstallIDFromMCPConfig(server) != 0 {
			continue
		}
		_, ok := localMCPServerIDFromConfig(server)
		if !ok {
			st.Warnings = append(st.Warnings, id+": nonportable MCP attachment excluded")
			continue
		}
	}
	ids, err := systemConnections(tx, row.ID, mcpMaps(cfg["mcp_servers"]))
	if err != nil {
		return err
	}
	for _, mid := range ids {
		var service, name, pid string
		var connection int64
		err = tx.QueryRow(`SELECT c.id,c.app_slug,c.name,COALESCE(c.project_id,'') FROM connections c JOIN mcp_servers m ON c.id=m.connection_id WHERE m.id=? AND c.user_id=? AND (c.project_id=? OR COALESCE(c.project_id,'')='')`, mid, row.UserID, row.ProjectID).Scan(&connection, &service, &name, &pid)
		if errors.Is(err, sql.ErrNoRows) {
			st.Warnings = append(st.Warnings, id+": unresolved MCP attachment excluded")
			continue
		}
		if err != nil {
			return err
		}
		scope := "project"
		if pid == "" {
			scope = "global"
		}
		k := systemBinding(spec.Binding{Type: "connection", Name: name, Service: service, Scope: scope}, d, id)
		bound[k] = true
		if p, e := readToolPolicy(tx.QueryRow(selectToolPolicy, row.ID, policyConnection, connection)); e != nil {
			return e
		} else if p != nil {
			keep(k, *p)
		}
	}
	if platformMCPAttached(row) || cfg["include_channels"] == true {
		st.Warnings = append(st.Warnings, id+": management and channel access stays local")
	}
	a.Capabilities = slices.Sorted(maps.Keys(bound))
	if len(a.Capabilities) == 0 {
		a.Capabilities = nil
	}
	d.Agents[id] = a
	return nil
}

// checkpointSystem reprojects authored fields from the DB, carrying forward
// the portable-only declarations from the last revision. IDs survive renames.
func checkpointSystem(tx *sql.Tx, pid string, uid int64, reason string) (*systemState, error) {
	st := &systemState{Rows: map[string]*Agent{}, Linked: map[string]bool{}}
	d := &st.Doc
	var name, desc string
	if err := tx.QueryRow("SELECT name,COALESCE(description,'') FROM projects WHERE id=?", pid).Scan(&name, &desc); err != nil {
		return nil, err
	}
	var last string
	err := tx.QueryRow("SELECT revision,definition FROM system_revisions WHERE project_id=? ORDER BY revision DESC LIMIT 1", pid).Scan(&st.Revision, &last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if last != "" {
		if err = json.Unmarshal([]byte(last), d); err != nil {
			return nil, err
		}
	}
	if err = st.loadTests(tx.QueryRow(latestTests, pid)); err != nil {
		return nil, err
	}
	st.remember()
	d.Kind = "System"
	d.APIVersion = spec.Version
	d.Name = name
	d.Description = desc
	if d.Agents == nil {
		d.Agents = map[string]spec.Agent{}
	}
	if d.Capabilities == nil {
		d.Capabilities = map[string]spec.Capability{}
	}
	if d.Bindings == nil {
		d.Bindings = &spec.Bindings{}
	}
	if d.Bindings.Models == nil {
		d.Bindings.Models = map[string]spec.Model{}
	}
	if d.Bindings.Capabilities == nil {
		d.Bindings.Capabilities = map[string]spec.Binding{}
	}
	rs, err := tx.Query(`SELECT a.id,a.user_id,a.name,a.directive,a.mode,a.proactivity,a.config,a.status,COALESCE(r.alias,'')
 FROM agents a LEFT JOIN system_refs r ON r.agent_id=a.id AND r.project_id=a.project_id
 WHERE a.project_id=? AND a.kind='user' AND substr(a.name,1,14)<>'__environment_' ORDER BY a.id`, pid)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var missing []*Agent
	for rs.Next() {
		a := &Agent{ProjectID: pid, Kind: "user"}
		var key string
		if err := rs.Scan(&a.ID, &a.UserID, &a.Name, &a.Directive, &a.Mode, &a.Proactivity, &a.Config, &a.Status, &key); err != nil {
			return nil, err
		}
		if key == "" {
			missing = append(missing, a)
		} else {
			st.Rows[key] = a
		}
	}
	if err = rs.Err(); err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		// A move leaves the agent row alive. Reclaim its former alias before
		// assigning an alias to another agent in the original project.
		if _, err = tx.Exec("DELETE FROM system_refs WHERE project_id=? AND agent_id NOT IN (SELECT id FROM agents WHERE project_id=?)", pid, pid); err != nil {
			return nil, err
		}
	}
	for _, a := range missing {
		k := systemAlias(a.Name, func(k string) bool { return st.Rows[k] != nil || takenByGroup(d, k) })
		if _, err = tx.Exec("INSERT INTO system_refs(project_id,agent_id,alias) VALUES(?,?,?)", pid, a.ID, k); err != nil {
			return nil, err
		}
		st.Rows[k] = a
	}
	for k := range d.Agents {
		if st.Rows[k] == nil {
			delete(d.Agents, k)
		}
	}
	if err := st.readInventory(tx, pid); err != nil {
		return nil, err
	}
	for _, k := range slices.Sorted(maps.Keys(st.Rows)) {
		if err := st.readAgent(tx, k, st.Rows[k]); err != nil {
			return nil, err
		}
	}
	if err := st.readTriggers(tx, pid); err != nil {
		return nil, err
	}
	if len(d.Bindings.Models)+len(d.Bindings.Capabilities)+len(d.Bindings.People) == 0 {
		d.Bindings = nil
	}
	pruneSystemRefs(d)
	d.Settle()
	if st.teamChanged() {
		if err = st.save(tx, pid, uid, reason); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// takenByGroup keeps names such as drone-7 for the agents of a group.
func takenByGroup(d *spec.System, k string) bool {
	if g, ok := d.Groups[k]; ok {
		return g.Member != nil
	}
	i := strings.LastIndex(k, "-")
	return i > 0 && d.Groups[k[:i]].Member != nil && spec.MemberName(k[:i], k) != k
}

func pruneSystemRefs(d *spec.System) {
	absent := func(k string) bool { _, ok := d.Agents[k]; return !ok }
	gone := func(k string) bool { _, ok := d.Groups[k]; return !ok && absent(k) && !d.IsPerson(k) }
	if d.EvaluationAccess != nil {
		d.EvaluationAccess.Architects = slices.DeleteFunc(d.EvaluationAccess.Architects, absent)
	}
	for k, x := range d.Interfaces {
		if absent(x.Agent) {
			delete(d.Interfaces, k)
		}
	}
	for k, g := range d.Groups {
		g.Agents = slices.DeleteFunc(g.Agents, absent)
		d.Groups[k] = g
	}
	members := map[string]spec.Agent{}
	for k, g := range d.Groups {
		if g.Member != nil {
			members[k] = *g.Member
		}
	}
	for _, set := range []map[string]spec.Agent{d.Agents, d.Templates, members} {
		for k, a := range set {
			if c := a.Communication; c != nil {
				c.Send = slices.DeleteFunc(c.Send, gone)
				c.Request = slices.DeleteFunc(c.Request, gone)
				c.Delegate = slices.DeleteFunc(c.Delegate, gone)
			}
			if a.SpendsFor != "" && absent(a.SpendsFor) {
				a.SpendsFor = ""
				set[k] = a
			}
		}
	}
}

func (s *Store) systemCheckpoint(pid string, uid int64, reason string) (*systemState, error) {
	tx, e := s.dbBegin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	st, e := checkpointSystem(tx, pid, uid, reason)
	if e != nil {
		return nil, e
	}
	return st, tx.Commit()
}

func (s *Store) recordAgentSystemChange(id int64, reason string) {
	var pid string
	if err := s.dbQueryRow("SELECT project_id FROM agents WHERE id=? AND kind='user'", id).Scan(&pid); err == nil {
		s.recordSystemChange(pid, 0, reason)
	}
}
func (s *Store) recordSystemChange(pid string, actor int64, reason string) {
	if pid == "" || strings.HasPrefix(pid, "rt_env_") {
		return
	}
	if _, err := s.systemCheckpoint(pid, actor, reason); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("system revision capture: %v", err)
	}
}
