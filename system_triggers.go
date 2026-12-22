package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Event triggers are the project's lasting subscriptions, described by capability
// instead of by install. The subscriptions table stays the only live record.
// Waits that expire or fire once belong to a running task and are left out.

type triggerRow struct {
	ID      string
	User    int64
	Trigger spec.Trigger
}
type triggerChange struct {
	Key string
	// Row is the existing subscription, Next its new state. Without Row the
	// trigger is created, without Next it is removed.
	Row     *triggerRow
	Next    *spec.Trigger
	Install int64
	// User owns a time trigger.
	User int64
}

func (c triggerChange) schedule() bool {
	return c.Next != nil && c.Next.Schedule != nil || c.Next == nil && c.Row.Trigger.Schedule != nil
}

// sameTrigger ignores what may change without a new subscription.
func sameTrigger(a, b spec.Trigger) bool {
	a.Paused, b.Paused, a.Description, b.Description = false, false, "", ""
	return systemJSON(a) == systemJSON(b)
}

func normalTrigger(t spec.Trigger) spec.Trigger {
	t.Events = slices.Clone(t.Events)
	slices.Sort(t.Events)
	t.Events = slices.Compact(t.Events)
	if len(t.Match) == 0 {
		t.Match = nil
	}
	if t.Schedule != nil {
		v := *t.Schedule
		v.On = nil
		for _, day := range spec.Weekdays {
			if slices.Contains(t.Schedule.On, day) {
				v.On = append(v.On, day)
			}
		}
		t.Schedule, t.Events = &v, nil
	}
	return t
}

func (st *systemState) readTriggers(tx *sql.Tx, pid string) error {
	prior := st.Doc.Triggers
	st.Doc.Triggers, st.triggers = nil, map[string]triggerRow{}
	if err := st.readSchedules(tx, pid); err != nil {
		return err
	}
	aliases := map[int64]string{}
	for k, a := range st.Rows {
		aliases[a.ID] = k
	}
	rows, err := tx.Query(`SELECT b.id,b.user_id,b.agent_id,b.name,COALESCE(b.description,''),b.enabled,COALESCE(b.events,''),COALESCE(b.match_json,''),b.slug,COALESCE(b.source,'webhook'),
 COALESCE((SELECT a.name FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE i.id=b.source_install_id),''),
 COALESCE((SELECT i.project_id FROM app_installs i WHERE i.id=b.source_install_id),''),COALESCE(b.source_install_id,0),
 COALESCE(c.name,''),COALESCE(c.app_slug,''),COALESCE(c.project_id,'')
 FROM subscriptions b LEFT JOIN connections c ON c.id=b.connection_id AND b.connection_id>0
 WHERE b.agent_id IN (SELECT id FROM agents WHERE project_id=?) AND COALESCE(b.project_id,'') IN ('',?)
 AND COALESCE(b.kind,'user')<>'ephemeral' AND COALESCE(b.expires_at,'')='' AND COALESCE(b.delete_on_match,0)=0 ORDER BY b.created_at,b.id`, pid, pid)
	if err != nil {
		return err
	}
	defer rows.Close()
	type found struct {
		row  triggerRow
		name string
	}
	var all []found
	for rows.Next() {
		var x found
		var agent, install int64
		var enabled int
		var events, match, slug, source, app, scope, connection, service, connectionScope string
		if err := rows.Scan(&x.row.ID, &x.row.User, &agent, &x.name, &x.row.Trigger.Description, &enabled, &events, &match, &slug, &source, &app, &scope, &install, &connection, &service, &connectionScope); err != nil {
			return err
		}
		t := &x.row.Trigger
		t.Agent, t.Paused = aliases[agent], enabled == 0
		if t.Agent == "" {
			continue
		}
		if events != "" && json.Unmarshal([]byte(events), &t.Events) != nil || match != "" && json.Unmarshal([]byte(match), &t.Match) != nil {
			return fmt.Errorf("%s: invalid stored trigger", t.Agent)
		}
		b := spec.Binding{Scope: "project"}
		if source == "app_event" {
			name, pattern, ok := splitAppEventSlug(slug)
			if !ok {
				continue
			}
			if len(t.Events) == 0 {
				t.Events = []string{pattern}
			}
			if app == "" {
				// An older subscription names the app only.
				app = name
				if err := tx.QueryRow(`SELECT COALESCE(i.project_id,'') FROM app_installs i JOIN apps a ON a.id=i.app_id
 WHERE a.name=? AND COALESCE(i.project_id,'') IN ('',?) ORDER BY i.project_id DESC LIMIT 1`, name, pid).Scan(&scope); errors.Is(err, sql.ErrNoRows) {
					continue
				} else if err != nil {
					return err
				}
			}
			b.Type, b.Name = "app", app
			if scope == "" {
				b.Scope = "global"
			}
		} else {
			if connection == "" {
				continue // A plain webhook address belongs to this server.
			}
			b.Type, b.Name, b.Service = "connection", connection, service
			if connectionScope == "" {
				b.Scope = "global"
			}
			if len(t.Events) == 0 {
				t.Events = []string{"*"}
			}
		}
		t.Capability = systemBinding(b, &st.Doc)
		*t = normalTrigger(*t)
		all = append(all, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Known triggers keep their key, whatever their order.
	keys := slices.Sorted(maps.Keys(prior))
	for i, x := range all {
		for _, k := range keys {
			if _, used := st.triggers[k]; !used && sameTrigger(normalTrigger(prior[k]), x.row.Trigger) {
				all[i].name = ""
				if strings.TrimSpace(x.row.Trigger.Description) == "" {
					x.row.Trigger.Description = prior[k].Description
				}
				st.triggers[k] = x.row
				break
			}
		}
	}
	for _, x := range all {
		if x.name != "" {
			k := systemAlias(x.name, func(k string) bool { _, ok := st.triggers[k]; return ok || slices.Contains(keys, k) })
			st.triggers[k] = x.row
		}
	}
	for k, x := range st.triggers {
		if st.Doc.Triggers == nil {
			st.Doc.Triggers = map[string]spec.Trigger{}
		}
		st.Doc.Triggers[k] = x.Trigger
	}
	return nil
}

// planTriggers compares the wanted triggers with the live ones. An app event
// can be connected here. A webhook also needs a registration at the provider,
// so its trigger can only be paused, continued or described.
func (s *Server) planTriggers(uid int64, pid string, st *systemState, p *systemPlan, target *spec.System) {
	if target.Triggers == nil {
		target.Triggers = st.Doc.Triggers
		return
	}
	used := map[string]bool{}
	next, live := map[string]spec.Trigger{}, map[string]*triggerRow{}
	keys := slices.Sorted(maps.Keys(target.Triggers))
	for _, k := range keys {
		next[k] = normalTrigger(target.Triggers[k])
		if row, ok := st.triggers[k]; ok && sameTrigger(row.Trigger, next[k]) {
			live[k], used[k] = &row, true
		}
	}
	for _, k := range keys {
		if next[k].Schedule != nil {
			used[k] = s.planSchedule(uid, st, p, k, next[k]) || used[k]
			continue
		}
		// A renamed key is still the same trigger.
		for _, other := range slices.Sorted(maps.Keys(st.triggers)) {
			if row := st.triggers[other]; live[k] == nil && !used[other] && sameTrigger(row.Trigger, next[k]) {
				live[k], used[other] = &row, true
			}
		}
		t := next[k]
		change := triggerChange{Key: k, Next: &t, Row: live[k]}
		if row := change.Row; row != nil {
			if row.Trigger.Paused != t.Paused || row.Trigger.Description != t.Description {
				p.Triggers = append(p.Triggers, change)
			}
			continue
		}
		b, ok := systemAgentBindingMap(*target)[t.Capability]
		switch {
		case !ok:
			p.problem("triggers.%s: missing binding for %s", k, t.Capability)
			continue
		case b.Type != "app":
			p.problem("triggers.%s: events of a connection need a webhook at the provider. Create it on the page of the agent, then it appears here", k)
			continue
		}
		owner := uid
		if a := st.Rows[t.Agent]; a != nil {
			owner = a.UserID
		}
		id, err := s.resolveSystemBinding(owner, pid, b)
		if err != nil {
			p.problem("triggers.%s: %v", k, err)
			continue
		}
		change.Install = id
		p.Triggers = append(p.Triggers, change)
	}
	for _, k := range slices.Sorted(maps.Keys(st.triggers)) {
		if used[k] {
			continue
		}
		row := st.triggers[k]
		if row.Trigger.Schedule == nil && systemAgentBindingMap(st.Doc)[row.Trigger.Capability].Type != "app" {
			p.problem("triggers.%s: remove the webhook on the page of the agent, or set paused", k)
			continue
		}
		p.Triggers = append(p.Triggers, triggerChange{Key: k, Row: &row})
	}
	target.Triggers = next
}

func (p *systemPlan) applyTriggers(tx *sql.Tx, pid string, rows map[string]*Agent) error {
	for _, c := range p.Triggers {
		var err error
		switch {
		case c.schedule():
			var agent *Agent
			if c.Next != nil {
				agent = rows[c.Next.Agent]
			}
			err = applySchedule(tx, pid, c, agent, time.Now())
		case c.Next == nil:
			_, err = tx.Exec("DELETE FROM subscriptions WHERE id=?", c.Row.ID)
		case c.Row != nil:
			_, err = tx.Exec("UPDATE subscriptions SET enabled=?,description=? WHERE id=?", boolToInt(!c.Next.Paused), c.Next.Description, c.Row.ID)
		default:
			agent := rows[c.Next.Agent]
			if agent == nil {
				return errSystemConflict
			}
			match := ""
			if len(c.Next.Match) > 0 {
				match = systemJSON(c.Next.Match)
			}
			app := p.Target.Bindings.Capabilities[c.Next.Capability].Name
			var sub *Subscription
			sub, err = insertAppEventSubscription(tx.Exec, appEventSubscriptionSpec{UserID: agent.UserID, AgentID: agent.ID, Name: c.Key, Slug: app + ":*", Description: c.Next.Description,
				ThreadID: "main", ProjectID: pid, Events: c.Next.Events, SourceInstallID: c.Install, Options: subscriptionDeliveryOptions{MatchJSON: match}})
			if err == nil && c.Next.Paused {
				_, err = tx.Exec("UPDATE subscriptions SET enabled=0 WHERE id=?", sub.ID)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// triggerSubscriptions are the triggers of a tested definition, in the form
// that live matching uses. A draft can so be tested before it is applied.
func (r *simulationRun) triggerSubscriptions(agent string) []*Subscription {
	var out []*Subscription
	for _, k := range slices.Sorted(maps.Keys(r.st.Doc.Triggers)) {
		t := r.st.Doc.Triggers[k]
		b, ok := systemAgentBindingMap(r.st.Doc)[t.Capability]
		if t.Agent != agent || t.Paused || !ok {
			continue
		}
		sub := &Subscription{ID: "trigger-" + k, ProjectID: r.pid, Enabled: true, Events: t.Events, Filters: t.Match, Source: "webhook", Slug: b.Service}
		if b.Type == "app" {
			sub.Source, sub.Slug = "app_event", b.Name+":*"
		}
		if len(t.Match) > 0 {
			sub.MatchJSON = systemJSON(t.Match)
		}
		out = append(out, sub)
	}
	return out
}
