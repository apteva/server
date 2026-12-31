package main

import (
	"context"
	"encoding/json"
	"fmt"
	spec "github.com/apteva/app-sdk/agentsystem"
	"maps"
	"reflect"
	"slices"
	"strings"
)

type systemUpdate struct {
	Permissions map[int64]spec.PermissionSet
	// Connections holds the rules per connection ID.
	Connections     map[int64]spec.PermissionSet
	Key             string
	ID              int64
	Config          string
	Installs        []int64
	ReplaceBindings bool
	LiveAccess      bool
}
type systemPlan struct {
	spec.Plan
	user int64
	// hiredBy is the agent that adds the new agents of this plan.
	hiredBy  int64
	proposal *spec.Proposal
	// rest lets new agents wait for their first message instead of a first
	// call to plan their work. Only an applied definition asks for it: its
	// schedules are triggers. Other agents may keep a routine in their instructions.
	rest     bool
	Target   spec.System
	Updates  []systemUpdate
	Triggers []triggerChange
}

func (p *systemPlan) problem(format string, args ...any) {
	p.Problems = append(p.Problems, fmt.Sprintf(format, args...))
}

// Limit the review to fields of portable definitions. Raw runtime configs and
// resolved provider credentials must never be serialized into this response.
func (p *systemPlan) change(action, target string, before, after any, fields ...string) {
	selectFields := func(input any) map[string]any {
		var m map[string]any
		_ = json.Unmarshal([]byte(systemJSON(input)), &m)
		for k := range m {
			if !slices.Contains(fields, k) {
				delete(m, k)
			}
		}
		return m
	}
	p.Changes = append(p.Changes, spec.Change{Action: action, Target: target, Fields: fields, Before: selectFields(before), After: selectFields(after)})
}

func systemKeysChanged[T any](a, b T) []string {
	var old, new map[string]json.RawMessage
	_ = json.Unmarshal([]byte(systemJSON(a)), &old)
	_ = json.Unmarshal([]byte(systemJSON(b)), &new)
	all := map[string]bool{}
	for k, v := range old {
		if string(v) != string(new[k]) {
			all[k] = true
		}
	}
	for k := range new {
		if _, ok := old[k]; !ok {
			all[k] = true
		}
	}
	return slices.Sorted(maps.Keys(all))
}

// Resolve only a single exact local match. Never create a connection, expose
// an app-owned credential or choose a global fallback on behalf of an import.
func (s *Server) resolveSystemBinding(uid int64, pid string, b spec.Binding) (int64, error) {
	scope := pid
	if b.Scope == "global" {
		scope = ""
	}
	var count int
	var id int64
	var err error
	if b.Type == "app" {
		err = s.store.dbQueryRow(`SELECT COUNT(*),COALESCE(MIN(i.id),0) FROM app_installs i JOIN apps a ON i.app_id=a.id WHERE a.name=? AND COALESCE(i.project_id,'')=? AND i.private=0 AND i.status='running'`, b.Name, scope).Scan(&count, &id)
	} else {
		err = s.store.dbQueryRow(`SELECT COUNT(*),COALESCE(MIN(c.id),0) FROM connections c WHERE c.user_id=? AND c.name=? AND c.app_slug=? AND COALESCE(c.project_id,'')=? AND c.status='active'`, uid, b.Name, b.Service, scope).Scan(&count, &id)
	}
	if err != nil {
		return 0, err
	}
	if count != 1 {
		return 0, fmt.Errorf("%s %q needs exactly one available match in %s scope (found %d)", b.Type, b.Name, b.Scope, count)
	}
	if b.Type == "connection" {
		record, e := s.connectionMCPServer(uid, id, pid, false)
		if e != nil || record == nil || record.Source != "local" {
			return 0, fmt.Errorf("connection %q needs an existing authorized MCP attachment", b.Name)
		}
		id = record.ID
	}
	return id, nil
}

func systemAgentBindings(d spec.System, key string, a spec.Agent) map[string]spec.Binding {
	out := map[string]spec.Binding{}
	if d.Bindings != nil {
		for _, k := range a.Capabilities {
			out[k], _ = d.Binding(key, k)
		}
	}
	return out
}
func systemAgentModel(d spec.System, a spec.Agent) spec.Model {
	if d.Bindings != nil {
		return d.Bindings.Models[a.Model]
	}
	return spec.Model{}
}

func (s *Server) planSystem(ctx context.Context, pid string, uid int64, st *systemState, target spec.System) *systemPlan {
	return s.planCandidate(ctx, pid, uid, st, target, false)
}
func (s *Server) planCandidate(ctx context.Context, pid string, uid int64, st *systemState, target spec.System, draft bool) *systemPlan {
	p := &systemPlan{user: uid, Plan: spec.Plan{Base: st.Revision, Changes: []spec.Change{}, Warnings: slices.Clone(st.Warnings)}}
	old := st.Doc
	for _, k := range slices.Sorted(maps.Keys(st.Rows)) {
		if _, ok := target.Agents[k]; !ok {
			if g := st.Doc.GroupOf(k); g != "" {
				p.problem("%s would have fewer agents. Remove %q in Agents first, because its history goes with it, then lower the count", g, k)
				continue
			}
			p.problem("missing existing agent %q. Keep its key or remove it separately in Agents", k)
		}
	}
	st.reconcileInventory(&target)
	bindings := systemAgentBindingMap(target)
	seenBindings := map[spec.Binding]string{}
	for _, k := range slices.Sorted(maps.Keys(bindings)) {
		b := bindings[k]
		if b.Scope == "" {
			b.Scope = "project"
			target.Bindings.Capabilities[k] = b
		}
		if alias, ok := seenBindings[b]; ok {
			p.problem("%s and %s refer to the same capability binding", alias, k)
		}
		seenBindings[b] = k
	}
	added := 0
	for _, k := range slices.Sorted(maps.Keys(target.Agents)) {
		a := target.Resolve(k)
		if a.Mode == "" {
			a.Mode = "cautious"
		}
		if a.Proactivity == nil {
			level := defaultAgentProactivity
			a.Proactivity = &level
		}
		if a.Reasoning != nil && a.Reasoning.Effort == "auto" {
			a.Reasoning = nil
		}
		if len(a.Capabilities) == 0 {
			a.Capabilities = nil
		}
		slices.Sort(a.Capabilities)

		if strings.HasPrefix(a.Name, "__environment_") {
			p.problem("%s: reserved internal agent name", k)
		}
		if withoutAgentControls(a.Instructions) != a.Instructions {
			p.problem("%s: reserved control section in instructions", k)
		}
		before := old.Agents[k]
		// A definition can revoke exceptions, but cannot mint, widen or
		// resurrect them. Only a verified owner decision can add one.
		for capability, policy := range a.Permissions {
			if policy.Review == nil {
				continue
			}
			previous := before.Permissions[capability].Review
			for _, grant := range policy.Review.Remembered {
				if !st.newGrants[grant] && (previous == nil || !slices.Contains(previous.Remembered, grant)) {
					p.problem("%s: remove the unverified saved permission for %s and approve a fresh request", k, capability)
				}
			}
		}
		if a.Memory == "" {
			// An older or partial definition keeps the live level.
			a.Memory = before.Memory
		}
		target.Agents[k] = a
		if st.Linked[k] && (a.Template != before.Template || !reflect.DeepEqual(old.Templates[before.Template], target.Templates[a.Template])) {
			p.problem("%s: change or detach the linked template in Agents before replacing its definition", k)
		}
		agent := st.Rows[k]
		update := systemUpdate{Key: k}
		cfg := map[string]any{"include_apteva_server": false, "include_channels": false}
		fields := systemKeysChanged(before, a)
		newModel := systemAgentModel(target, a)
		modelChange := newModel != systemAgentModel(old, before) || a.Model != before.Model
		bindingChange := !reflect.DeepEqual(systemAgentBindings(old, k, before), systemAgentBindings(target, k, a))
		update.ReplaceBindings = !reflect.DeepEqual(before.Permissions, a.Permissions) || bindingChange || !slices.Equal(before.Capabilities, a.Capabilities)
		action := "create"
		if agent == nil {
			added++
			agent = &Agent{UserID: uid, ProjectID: pid, Kind: "user"}
		} else {
			if modelChange && !slices.Contains(fields, "model") {
				fields = append(fields, "model binding")
			}
			if bindingChange && !slices.Contains(fields, "capabilities") {
				fields = append(fields, "capability bindings")
			}
			if len(fields) == 0 {
				continue
			}
			action = "update"
			if agent.UserID != uid && s.store.GetPlatformRole(uid) != PlatformAdmin {
				p.problem("%s: cannot change another owner's agent", k)
			}
			// Routes and proposal overrides are read from the project head on
			// every request. Neither needs a Core rewrite or restart.
			if !slices.ContainsFunc(fields, func(k string) bool { return k != "communication" && k != "creation" && k != "budget" }) {
				p.change(action, k, before, a, fields...)
				continue
			}
			// Only tool attachments and their policies can be changed through
			// Core's live MCP update. Mixed edits retain the stopped-agent guard.
			update.LiveAccess = update.ReplaceBindings && !slices.ContainsFunc(fields, func(field string) bool {
				switch field {
				case "capabilities", "permissions", "capability bindings", "communication", "creation", "budget":
					return false
				}
				return true
			})
			if !update.LiveAccess && (agent.Status != "stopped" || s.agents != nil && s.agents.IsRunning(agent.ID)) {
				if draft {
					p.Warnings = append(p.Warnings, k+": stop before deploying configuration changes")
				} else {
					p.problem("%s: stop this agent before applying configuration changes", k)
				}
			}
			update.ID = agent.ID
			if json.Unmarshal([]byte(agent.Config), &cfg) != nil || cfg == nil {
				p.problem("%s: invalid stored settings", k)
				continue
			}
		}
		if s.agentModeAllowedFor(agent.UserID, a.Mode) != a.Mode {
			p.problem("%s: autonomous scheduling is disabled", k)
		}
		if a.Model != "" && newModel.Provider == "" {
			p.problem("%s: missing model binding for %s", k, a.Model)
		}
		if modelChange || !reflect.DeepEqual(a.Reasoning, before.Reasoning) {
			delete(cfg, "default_provider")
			delete(cfg, "model_override")
			delete(cfg, "reasoning")
			if newModel.Provider != "" || a.Reasoning != nil {
				pool, provider, model, e := runtimeProviderPool(s.GetProviderPool(agent.UserID, pid), newModel.Provider, newModel.Model)
				if e != nil {
					p.problem("%s: %v", k, e)
				} else {
					if newModel.Provider != "" {
						gatewayApplyCreateModelSelection(cfg, &gatewayModelSelection{Provider: provider, Model: newModel.Model})
					}
					if a.Reasoning != nil {
						effort := a.Reasoning.Effort
						if agent.ID != 0 {
							if err := prepareInitialReasoning(ctx, pool, cfg, provider, model, effort); err != nil {
								p.problem("%s: %v", k, err)
							}
						}
						cfg["reasoning"] = effort
					}
				}
			}
		}
		for grant := range before.Permissions {
			if _, present := a.Permissions[grant]; !present && slices.Contains(a.Capabilities, grant) {
				p.problem("%s: set an explicit permission default for %s instead of removing its restrictions", k, grant)
			}
		}
		if update.ReplaceBindings {
			if err := s.systemAttachments(uid, pid, agent, target, &a, cfg, &update); err != nil {
				p.problem("%s: %v", k, err)
			} else if len(a.Permissions) > len(target.Agents[k].Permissions) {
				target.Agents[k] = a

				if !slices.Contains(fields, "permissions") {
					fields = append(fields, "permissions")
				}

				p.Warnings = append(p.Warnings, k+": existing local app permission rules will apply")
			}
		}
		if a.Memory != before.Memory && update.ID != 0 {
			if s.agents == nil || !s.agents.memoryLevelCores.supports(CoreVersion) {
				p.problem("%s: this Core has no memory levels", k)
			} else {
				block := savedMemory(cfg)
				if block == nil {
					block = &coreMemorySettings{}
				}
				// Overrides belonged to the previous level.
				block.Level, block.Write, block.Read = a.Memory, nil, nil
				setMemoryConfig(cfg, block)
			}
		}
		if _, ok := cfg["directive"]; ok {
			cfg["directive"] = a.Instructions
		}
		update.Config = systemJSON(cfg)
		if update.ID == 0 {
			var memory *coreMemorySettings
			if s.agents != nil {
				memory = s.newAgentMemory(nil)
			}
			if memory != nil && a.Memory != "" {
				memory.Level = a.Memory
			} else if memory == nil && a.Memory != "" {
				p.problem("%s: this Core has no memory levels", k)
			}
			if memory != nil {
				a.Memory = memory.Level
				target.Agents[k] = a
			}
			initial, err := s.initialAgentConfig(ctx, uid, pid, update.Config, false, memory, nil)
			if err != nil {
				p.problem("%s: %v", k, err)
			} else {
				update.Config = initial
				if provider := configuredAgentDefaultProvider(initial); a.Model == "" && provider != "" {
					if target.Bindings == nil {
						target.Bindings = &spec.Bindings{}
					}
					if target.Bindings.Models == nil {
						target.Bindings.Models = map[string]spec.Model{}
					}
					a.Model = systemModel(spec.Model{Provider: provider, Model: configuredAgentModelOverride(initial, provider)}, &target)
					target.Agents[k] = a
				}
			}
		}
		p.change(action, k, before, a, fields...)
		p.Updates = append(p.Updates, update)
	}
	if _, exceeded, err := s.agentCapacity(uid, pid, added); err != nil {
		p.problem("access policy unavailable")
	} else if exceeded {
		p.problem("project agent limit exceeded")
	}
	target.Settle()
	s.planTriggers(uid, pid, st, p, &target)
	s.planPeople(pid, p, target)
	if target.Bindings != nil && len(target.Bindings.Models)+len(target.Bindings.Capabilities)+len(target.Bindings.People) == 0 {
		target.Bindings = nil
	}
	if parallelLimit(old) != parallelLimit(target) {
		for _, row := range st.Rows {
			if row.Status != "stopped" || s.agents != nil && s.agents.IsRunning(row.ID) {
				p.problem("stop the project agents before changing the simultaneous turn limit")
				break
			}
		}
	}
	p.Target = target
	old.Agents = nil
	target.Agents = nil
	if fields := systemKeysChanged(old, target); len(fields) > 0 {
		p.change("update", "project", old, target, fields...)
	}
	target, updates := p.reviewed()
	p.Plan.Plan = systemDigest([]any{pid, uid, p.Base, st.Tests, target, updates, p.Triggers})
	return p
}

// reviewed is the plan as its digests see it. The server learns that Core has
// memory levels when it first runs, often between a draft and its deployment.
// A new agent then gets the default level, which is no change to review.
func (p *systemPlan) reviewed() (spec.System, []systemUpdate) {
	target, updates := p.Target, slices.Clone(p.Updates)
	target.Agents = maps.Clone(target.Agents)
	for i, u := range updates {
		a := target.Agents[u.Key]
		if u.ID != 0 || a.Memory != "" && a.Memory != defaultMemoryLevel {
			continue
		}
		a.Memory = ""
		target.Agents[u.Key] = a
		var cfg map[string]any
		if json.Unmarshal([]byte(u.Config), &cfg) == nil {
			delete(cfg, "memory")
			setBackgroundMemoryConfig(cfg, false)
			updates[i].Config = systemJSON(cfg)
		}
	}
	return target, updates
}
func systemAgentBindingMap(d spec.System) map[string]spec.Binding {
	if d.Bindings == nil {
		return nil
	}
	return d.Bindings.Capabilities
}

func (s *Server) systemAttachments(uid int64, pid string, agent *Agent, d spec.System, a *spec.Agent, cfg map[string]any, u *systemUpdate) error {
	var connections []int64
	for _, k := range a.Capabilities {
		if strings.Contains(k, ".") {
			return fmt.Errorf("operation-specific grants require a supported adapter. Refusing to grant all of %s", k)
		}
		b, ok := d.Binding(u.Key, k)
		if !ok {
			return fmt.Errorf("missing binding for %s", k)
		}
		id, err := s.resolveSystemBinding(agent.UserID, pid, b)
		if err != nil {
			return err
		}
		if b.Type == "app" {
			if perm, has := a.Permissions[k]; has {
				if b.Scope == "global" && s.store.GetPlatformRole(uid) != PlatformAdmin {
					return fmt.Errorf("only administrators can configure global app grants")
				}
				if err := s.checkSystemGrants(u, id, perm); err != nil {
					return err
				}
			} else {
				tx, e := s.store.dbBegin()
				if e != nil {
					return fmt.Errorf("cannot inspect local app permissions")
				}
				inherited, e := systemPermissions(tx, agent.ID, id)
				tx.Rollback()
				if e != nil {
					return fmt.Errorf("cannot inspect local app permissions")
				}
				if inherited != nil {
					a.Permissions = maps.Clone(a.Permissions)
					if a.Permissions == nil {
						a.Permissions = map[string]spec.PermissionSet{}
					}
					a.Permissions[k] = *inherited
				}
			}
			u.Installs = append(u.Installs, id)
		} else {
			if perm, has := a.Permissions[k]; has {
				t, err := s.capabilityRules(agent.UserID, pid, b)
				if err == nil {
					err = checkConnectionRules(t, perm)
				}
				if err != nil {
					return fmt.Errorf("permissions of %s: %w", k, err)
				}
				if u.Connections == nil {
					u.Connections = map[int64]spec.PermissionSet{}
				}
				u.Connections[t.id] = perm
			}
			connections = append(connections, id)
		}
	}
	if err := s.validateAllowedAppInstalls(uid, u.Installs); err != nil {
		return err
	}
	if err := s.validateAllowedAppInstalls(agent.UserID, u.Installs); err != nil {
		return err
	}
	_, apps, err := s.appMCPConfigsForInstallIDs(agent.UserID, agent, u.Installs)
	if err != nil {
		return err
	}
	conns, err := s.resolveAgentMCPConfigs(agent.UserID, agent, connections)
	if err != nil {
		return err
	}
	// Keep local-only attachments. They are never imported from a file.
	var next []map[string]any
	existing := mcpMaps(cfg["mcp_servers"])
	if agent.ID != 0 && s.agents != nil {
		existing, err = s.currentAgentMCPServers(agent, 0)
		if err != nil {
			return fmt.Errorf("cannot read saved tools")
		}
	}
	for _, m := range existing {
		if m["name"] == systemMCPName {
			continue
		}
		_, local := localMCPServerIDFromConfig(m)
		if install := appInstallIDFromMCPConfig(m); install != 0 {
			var private bool
			if err := s.store.dbQueryRow("SELECT private FROM app_installs WHERE id=?", install).Scan(&private); err != nil {
				return fmt.Errorf("cannot safely replace an unresolved app attachment")
			}
			if private {
				next = append(next, m)
			}
			continue
		}
		if !local {
			next = append(next, m)
		}
	}
	next = append(next, apps...)
	next = append(next, conns...)
	names := map[any]bool{}
	for _, m := range next {
		name, _ := m["name"].(string)
		if name == "" || names[name] {
			return fmt.Errorf("duplicate or empty MCP name")
		}
		names[name] = true
	}
	cfg["mcp_servers"] = mcpMapsAsAny(next)
	return nil
}
