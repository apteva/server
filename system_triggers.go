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
	// Parts are the subscriptions of an event trigger by agent. A group shares
	// one, without a name, unless each of its agents has its own connection.
	Parts map[string]string
	// Own means that a definition created the address, so it can change it.
	Own bool
}
type triggerPart struct {
	ID    string // Empty for a new one.
	Agent string // Empty for a group.
	// Source is the app installation or the connection that reports the events.
	Source int64
}
type triggerChange struct {
	Key string
	// Row is the existing trigger, Next its new state. Without Row the trigger
	// is created, without Next it is removed.
	Row   *triggerRow
	Next  *spec.Trigger
	Parts []triggerPart
	Drop  []string // Subscriptions of agents that left the group.
	// User owns a time trigger.
	User int64
}

func (c triggerChange) schedule() bool {
	return c.Next != nil && c.Next.Schedule != nil || c.Next == nil && c.Row.Trigger.Schedule != nil
}

// eventTrigger is what a subscription keeps about the message that it sends.
type eventTrigger struct {
	Key              string `json:"key"`
	Group            string `json:"group,omitempty"`
	Message          string `json:"message,omitempty"`
	Title            string `json:"title,omitempty"`
	Conversation     string `json:"conversation,omitempty"`
	ConversationName string `json:"conversation_name,omitempty"`
	Urgent           bool   `json:"urgent,omitempty"`
	Expires          string `json:"expires,omitempty"`
	Own              bool   `json:"own,omitempty"`
}

// sameSource reports whether two triggers wait for the same events. The rest
// may change without a new subscription.
func sameSource(a, b spec.Trigger) bool {
	source := func(t spec.Trigger) spec.Trigger {
		return spec.Trigger{Capability: t.Capability, Events: t.Events, Match: t.Match, Schedule: t.Schedule}
	}
	return systemJSON(source(a)) == systemJSON(source(b))
}

// sameTrigger ignores what does not tell two triggers of an agent apart.
func sameTrigger(a, b spec.Trigger) bool { return a.Agent == b.Agent && sameSource(a, b) }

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
 COALESCE(c.name,''),COALESCE(c.app_slug,''),COALESCE(c.project_id,''),COALESCE(b.trigger_json,'')
 FROM subscriptions b LEFT JOIN connections c ON c.id=b.connection_id AND b.connection_id>0
 WHERE (b.agent_id IN (SELECT id FROM agents WHERE project_id=?) AND COALESCE(b.project_id,'') IN ('',?) OR b.agent_id=0 AND b.project_id=? AND COALESCE(b.trigger_json,'')<>'')
 AND COALESCE(b.kind,'user')<>'ephemeral' AND COALESCE(b.expires_at,'')='' AND COALESCE(b.delete_on_match,0)=0 ORDER BY b.created_at,b.id`, pid, pid, pid)
	if err != nil {
		return err
	}
	defer rows.Close()
	type found struct {
		row  triggerRow
		name string
		key  string
	}
	var all []found
	for rows.Next() {
		var x found
		var agent, install int64
		var enabled int
		var events, match, slug, source, app, scope, connection, service, connectionScope, more string
		if err := rows.Scan(&x.row.ID, &x.row.User, &agent, &x.name, &x.row.Trigger.Description, &enabled, &events, &match, &slug, &source, &app, &scope, &install, &connection, &service, &connectionScope, &more); err != nil {
			return err
		}
		t := &x.row.Trigger
		t.Agent, t.Paused = aliases[agent], enabled == 0
		member := t.Agent
		if more != "" {
			var v eventTrigger
			if err := json.Unmarshal([]byte(more), &v); err != nil {
				return fmt.Errorf("%s: invalid stored trigger", x.name)
			}
			t.Message, t.Title, t.Conversation, t.Urgent, t.Expires = v.Message, v.Title, v.Conversation, v.Urgent, v.Expires
			t.ConversationName = v.ConversationName
			x.key, x.row.Own = v.Key, v.Own
			if _, ok := st.Doc.Groups[v.Group]; ok {
				t.Agent = v.Group
			}
		}
		if t.Agent == "" {
			continue
		}
		x.row.Parts = map[string]string{member: x.row.ID}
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
		t.Capability = systemBinding(b, &st.Doc, member)
		*t = normalTrigger(*t)
		if x.key != "" {
			// The subscriptions of one trigger belong together.
			if row, ok := st.triggers[x.key]; !ok {
				st.triggers[x.key] = x.row
			} else if row.Trigger.Schedule == nil && row.Parts != nil {
				row.Parts[member] = x.row.ID
			}
			continue
		}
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
// can be connected here, and a connection whose service has no way to register
// a webhook gets an address of its own. Other services need a registration at
// the provider, so such a trigger only changes what it says.
func (s *Server) planTriggers(uid int64, pid string, st *systemState, p *systemPlan, target *spec.System) {
	if target.Triggers == nil {
		// Nothing is said about triggers. New agents of a group still need theirs.
		target.Triggers = st.Doc.Triggers
		for _, k := range slices.Sorted(maps.Keys(st.triggers)) {
			row := st.triggers[k]
			if _, group := target.Groups[row.Trigger.Agent]; group && row.Trigger.Schedule == nil {
				t := row.Trigger
				s.planEvents(uid, pid, st, p, target, k, &row, &t)
			}
		}
		return
	}
	used := map[string]bool{}
	next, live := map[string]spec.Trigger{}, map[string]*triggerRow{}
	keys := slices.Sorted(maps.Keys(target.Triggers))
	for _, k := range keys {
		next[k] = normalTrigger(target.Triggers[k])
		if row, ok := st.triggers[k]; ok && next[k].Schedule == nil && row.Trigger.Schedule == nil {
			own := row.Own || systemAgentBindingMap(st.Doc)[row.Trigger.Capability].Type == "app"
			if sameSource(row.Trigger, next[k]) || own && row.Trigger.Capability == next[k].Capability {
				live[k], used[k] = &row, true
			}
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
		s.planEvents(uid, pid, st, p, target, k, live[k], &t)
	}
	for _, k := range slices.Sorted(maps.Keys(st.triggers)) {
		if used[k] {
			continue
		}
		row := st.triggers[k]
		if row.Trigger.Schedule == nil && !row.Own && systemAgentBindingMap(st.Doc)[row.Trigger.Capability].Type != "app" {
			p.problem("triggers.%s: remove the webhook on the page of the agent, or set paused", k)
			continue
		}
		change := triggerChange{Key: k, Row: &row}
		for _, part := range slices.Sorted(maps.Keys(row.Parts)) {
			change.Drop = append(change.Drop, row.Parts[part])
		}
		p.Triggers = append(p.Triggers, change)
	}
	target.Triggers = next
}

// planEvents plans one event trigger with the subscriptions that it needs.
func (s *Server) planEvents(uid int64, pid string, st *systemState, p *systemPlan, target *spec.System, k string, row *triggerRow, t *spec.Trigger) {
	b, ok := systemAgentBindingMap(*target)[t.Capability]
	agents := []string{t.Agent}
	if g, group := target.Groups[t.Agent]; group {
		agents = []string{""}
		if b.EachMember() {
			agents = g.Agents
		}
	}
	change := triggerChange{Key: k, Next: t, Row: row}
	spare := ""
	if row != nil {
		for _, agent := range slices.Sorted(maps.Keys(row.Parts)) {
			switch {
			case slices.Contains(agents, agent):
			case len(agents) == 1 && len(row.Parts) == 1:
				spare = row.Parts[agent] // Its address goes on for another agent.
			default:
				change.Drop = append(change.Drop, row.Parts[agent])
			}
		}
	}
	fresh := 0
	for _, agent := range agents {
		part := triggerPart{Agent: agent}
		if row != nil {
			part.ID = row.Parts[agent]
		}
		if part.ID == "" {
			part.ID = spare
		}
		if part.ID == "" {
			if !ok {
				p.problem("triggers.%s: missing binding for %s", k, t.Capability)
				return
			}
			owner := uid
			name := agent
			if a := st.Rows[agent]; a != nil {
				owner = a.UserID
			} else if agent == "" {
				name = t.Agent
			}
			own, _ := target.Binding(agent, t.Capability)
			id, err := s.eventSource(owner, pid, own)
			if err != nil {
				p.problem("triggers.%s: %s: %v", k, name, err)
				return
			}
			part.Source = id
			fresh++
		}
		change.Parts = append(change.Parts, part)
	}
	if fresh > 0 && b.Type == "connection" {
		p.Warnings = append(p.Warnings, fmt.Sprintf("triggers.%s: %s does not register webhooks by itself. Copy the address of the trigger from the page of the agent into that service. Whoever knows the address can send events", k, b.Service))
	}
	if row == nil || fresh > 0 || spare != "" || len(change.Drop) > 0 || systemJSON(row.Trigger) != systemJSON(*t) {
		p.Triggers = append(p.Triggers, change)
	}
}

// eventSource is the app installation or connection behind a binding, if a
// definition can connect its events.
func (s *Server) eventSource(uid int64, pid string, b spec.Binding) (int64, error) {
	id, err := s.resolveSystemBinding(uid, pid, b)
	if err != nil || b.Type == "app" {
		return id, err
	}
	record, _, err := s.store.GetMCPServer(uid, id)
	if err != nil || record == nil || record.ConnectionID == 0 {
		return 0, fmt.Errorf("the connection %s is unavailable", b.Name)
	}
	if s.catalog != nil {
		if app := s.catalog.Get(b.Service); app != nil && app.Webhooks != nil {
			return 0, errors.New("events of this connection need a webhook at the provider. Create it on the page of the agent, then it appears here")
		}
	}
	return record.ConnectionID, nil
}

func (p *systemPlan) applyTriggers(tx *sql.Tx, pid string, rows map[string]*Agent) error {
	for _, c := range p.Triggers {
		if c.schedule() {
			var agent *Agent
			group := ""
			if c.Next != nil {
				agent = rows[c.Next.Agent]
				if _, ok := p.Target.Groups[c.Next.Agent]; ok {
					group = c.Next.Agent
				}
			}
			if err := applySchedule(tx, pid, c, agent, group, time.Now()); err != nil {
				return err
			}
			continue
		}
		for _, id := range c.Drop {
			if _, err := tx.Exec("DELETE FROM subscriptions WHERE id=?", id); err != nil {
				return err
			}
		}
		if c.Next == nil {
			continue
		}
		b := p.Target.Bindings.Capabilities[c.Next.Capability]
		more := eventTrigger{Key: c.Key, Message: c.Next.Message, Title: c.Next.Title, Conversation: c.Next.Conversation, ConversationName: c.Next.ConversationName, Urgent: c.Next.Urgent, Expires: c.Next.Expires}
		more.Own = c.Row == nil && b.Type != "app" || c.Row != nil && c.Row.Own
		if _, ok := p.Target.Groups[c.Next.Agent]; ok {
			more.Group = c.Next.Agent
		}
		match := ""
		if len(c.Next.Match) > 0 {
			match = systemJSON(c.Next.Match)
		}
		for _, part := range c.Parts {
			user, id := c.Next.Agent, int64(0)
			if part.Agent != "" {
				user = part.Agent
			} else if g := p.Target.Groups[c.Next.Agent].Agents; len(g) > 0 {
				user = g[0]
			}
			agent := rows[user]
			if agent == nil && part.Agent != "" {
				return errSystemConflict
			}
			owner := p.user
			if agent != nil {
				owner = agent.UserID
			}
			if part.Agent != "" {
				id = agent.ID
			}
			if part.ID == "" {
				var sub *Subscription
				var err error
				if b.Type == "app" {
					sub, err = insertAppEventSubscription(tx.Exec, appEventSubscriptionSpec{UserID: owner, AgentID: id, Name: c.Key, Slug: b.Name + ":*",
						ThreadID: "main", ProjectID: pid, SourceInstallID: part.Source})
				} else {
					sub = &Subscription{ID: generateID()}
					_, err = tx.Exec(`INSERT INTO subscriptions(id,user_id,agent_id,connection_id,name,slug,description,webhook_path,encrypted_hmac_secret,thread_id,project_id)
 VALUES(?,?,?,?,?,?,'',?,'','main',?)`, sub.ID, owner, id, part.Source, c.Key, b.Service, generateToken(16), pid)
				}
				if err != nil {
					return err
				}
				part.ID = sub.ID
			}
			if _, err := tx.Exec("UPDATE subscriptions SET agent_id=?,enabled=?,description=?,events=?,match_json=?,trigger_json=? WHERE id=?",
				id, boolToInt(!c.Next.Paused), c.Next.Description, storedEvents(b, c.Next.Events), match, systemJSON(more), part.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// storedEvents keeps an empty list for a webhook that takes everything, as its
// page does.
func storedEvents(b spec.Binding, events []string) string {
	if b.Type != "app" && slices.Equal(events, []string{"*"}) {
		return ""
	}
	return systemJSON(events)
}

// triggerSubscriptions are the triggers of a tested definition, in the form
// that live matching uses. A draft can so be tested before it is applied.
func (r *simulationRun) triggerSubscriptions(agent string) []*Subscription {
	var out []*Subscription
	for _, k := range slices.Sorted(maps.Keys(r.st.Doc.Triggers)) {
		t := r.st.Doc.Triggers[k]
		b, ok := systemAgentBindingMap(r.st.Doc)[t.Capability]
		if t.Agent != agent && !slices.Contains(r.st.Doc.Groups[t.Agent].Agents, agent) || t.Paused || !ok {
			continue
		}
		sub := &Subscription{ID: "trigger-" + k, Name: k, ProjectID: r.pid, Enabled: true, Events: t.Events, Filters: t.Match, Source: "webhook", Slug: b.Service}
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
