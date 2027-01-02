package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/apteva/server/apps/framework"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// The definition can let an agent add others without a question: more of the
// same to a group, such as one agent for each client, or one with a new role
// that never gets more rights than its creator. Everything else is a proposal.

const (
	addAgentTool    = "system_add_agent"
	removeAgentTool = "system_remove_agent"
)

type hireInput struct {
	Agent        string   `json:"agent"`
	Name         string   `json:"name"`
	About        string   `json:"about"`
	Instructions string   `json:"instructions"`
	Capabilities []string `json:"capabilities"`
	Reason       string   `json:"reason"`
	Note         string   `json:"_reason"`
	Project      string   `json:"project_id"`
}

func hireTools() []toolDef {
	str := func(desc string) toolParam { return toolParam{Type: "string", Description: desc} }
	return []toolDef{
		{Name: addAgentTool, Description: "Add an agent that stays, without a question to the owner. Look first whether one that exists can do it. It starts at once and waits for your first message. " + noApprovalNeeded + ".",
			InputSchema: toolSchema{Type: "object", Required: []string{"name"}, Properties: map[string]toolParam{
				"name":         str("Its name, in lower case letters, digits and hyphens, such as acme."),
				"agent":        str("The group that gets one more of the same."),
				"about":        str("With agent: what this one is for, such as \"Client: Acme\"."),
				"instructions": str("Without agent: the complete instructions of the new role."),
				"capabilities": {Type: "array", Items: &toolParam{Type: "string"}, Description: "Without agent: which of your own capabilities it gets."},
			}}},
		{Name: removeAgentTool, Description: "Remove an agent that you added, with its history. " + noApprovalNeeded + ".",
			InputSchema: toolSchema{Type: "object", Required: []string{"agent"}, Properties: map[string]toolParam{"agent": str("Its name."), "reason": str("Why it is not needed any more.")}}},
	}
}

// showHire keeps the tools for new agents only where the definition allows them.
func showHire(list []toolDef, doc spec.System, me string, sim bool) []toolDef {
	c := doc.Agents[me].Creation
	allowed := !sim && c != nil && c.MaxChildren > 0 && (len(c.Agents) > 0 || c.AnyInstructions)
	list = slices.DeleteFunc(list, func(t toolDef) bool {
		return !allowed && (t.Name == addAgentTool || t.Name == removeAgentTool)
	})
	i := slices.IndexFunc(list, func(t toolDef) bool { return t.Name == addAgentTool })
	if i < 0 {
		return list
	}
	more := fmt.Sprintf(" You may have up to %d at the same time.", c.MaxChildren)
	if len(c.Agents) > 0 {
		more += " Groups: " + strings.Join(c.Agents, ", ") + "."
	}
	if c.AnyInstructions {
		more += " A new role is allowed. It can write only to you."
	} else {
		more += " Only these groups are allowed, so always set agent."
	}
	list[i].Description += more
	return list
}

func (s *Server) hiringRule(st *systemState, actor interactionActor) (string, spec.Creation, error) {
	if actor.sim != nil {
		return "", spec.Creation{}, invalidRoute("a test cannot add or remove agents")
	}
	me := ""
	if actor.agent != nil {
		me = st.alias(actor.agent.ID)
	}
	c := st.Doc.Agents[me].Creation
	if me == "" || c == nil || len(c.Agents) == 0 && !c.AnyInstructions || slices.Contains(st.Doc.EvolutionPolicy().Protected, "create_agent") {
		return "", spec.Creation{}, deniedRoute()
	}
	return me, *c, nil
}

func (s *Server) hire(ctx context.Context, pid string, actor interactionActor, in hireInput) (map[string]any, error) {
	in.Name, in.Agent, in.Instructions = strings.TrimSpace(in.Name), strings.TrimSpace(in.Agent), strings.TrimSpace(in.Instructions)
	if !scenarioKey.MatchString(in.Name) || len(in.Name) > 64 {
		return nil, invalidRoute("choose a name in lower case letters, digits and hyphens, such as acme")
	}
	agentAdmissionMu.Lock()
	defer agentAdmissionMu.Unlock()
	row, warnings, err := s.hireLocked(ctx, pid, actor, in)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"agent": in.Name, "next_step": "It waits for your first message. Give it work with system_delegate."}
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	if row == nil {
		out["already_there"] = true
		return out, nil
	}
	if err := s.startHired(row); err != nil {
		log.Printf("[LIFECYCLE] start added agent=%d: %v", row.ID, err)
		out["next_step"] = "It exists but did not start: " + err.Error() + ". It gets its messages once it runs. Tell the owner."
	}
	return out, nil
}

func (s *Server) hireLocked(ctx context.Context, pid string, actor interactionActor, in hireInput) (*Agent, []string, error) {
	st, err := s.store.systemCheckpoint(pid, actor.agent.UserID, "Before an agent adds another")
	if err != nil {
		return nil, nil, err
	}
	me, rule, err := s.hiringRule(st, actor)
	if err != nil {
		return nil, nil, err
	}
	creator := st.Rows[me]
	if prior := st.Rows[in.Name]; prior != nil {
		if own, err := s.hiredBy(prior.ID, creator.ID); err != nil || !own {
			return nil, nil, invalidRoute("another agent already has the name " + in.Name)
		}
		return nil, nil, nil
	}
	if _, taken := st.Doc.Groups[in.Name]; taken || takenByGroup(&st.Doc, in.Name) {
		return nil, nil, invalidRoute("this name belongs to a group. Choose another one")
	}
	count, err := s.store.agentChildCount(creator.ID)
	if err != nil {
		return nil, nil, err
	}
	if count >= rule.MaxChildren {
		return nil, nil, routeError{409, fmt.Sprintf("you already have %d agents that you added, and that is the limit. Remove one that is not needed any more, or ask %s", count, spec.Owner)}
	}
	depth, err := s.store.agentSpawnDepth(creator.ID)
	if err != nil {
		return nil, nil, err
	}
	deepest := agentSpawnMaxDepth()
	if p := st.Doc.Policies; p != nil {
		if p.MaxAgents != nil && len(st.Rows) >= *p.MaxAgents {
			return nil, nil, routeError{409, fmt.Sprintf("this system may have up to %d agents, and it has them", *p.MaxAgents)}
		}
		if p.MaxCreationDepth != nil {
			deepest = min(deepest, *p.MaxCreationDepth)
		}
	}
	if depth+1 > deepest {
		return nil, nil, deniedRoute()
	}
	// The document is a copy, so that a refused plan changes nothing.
	target, err := spec.Parse([]byte(systemJSON(st.Doc)))
	if err != nil {
		return nil, nil, err
	}
	var child spec.Agent
	if in.Agent != "" {
		if !slices.Contains(rule.Agents, in.Agent) || target.Groups[in.Agent].Member == nil {
			return nil, nil, invalidRoute("you can add agents only to " + strings.Join(rule.Agents, ", "))
		}
		if in.Instructions != "" || len(in.Capabilities) > 0 {
			return nil, nil, invalidRoute("an agent of a group has the instructions and capabilities of the group. Say what it is for with about")
		}
		child = target.Member(in.Agent, in.Name, in.About)
		g := target.Groups[in.Agent]
		g.Agents = append(slices.Clone(g.Agents), in.Name)
		target.Groups[in.Agent] = g
	} else {
		if !rule.AnyInstructions {
			return nil, nil, invalidRoute("you can add agents only to " + strings.Join(rule.Agents, ", ") + ". Name one with agent")
		}
		if in.Instructions == "" {
			return nil, nil, invalidRoute("a new role needs complete instructions")
		}
		if child, err = newRole(target, me, in); err != nil {
			return nil, nil, err
		}
	}
	target.Agents[in.Name] = child
	allowHired(&target, me, in.Name)
	connections, err := s.provisionMemberConnections(creator.UserID, pid, target, in.Name)
	committed := false
	defer func() {
		if !committed {
			for _, id := range connections {
				if e := s.store.DeleteConnection(creator.UserID, id); e != nil {
					log.Printf("rollback of member connection %d failed: %v", id, e)
				}
			}
		}
	}()
	if err != nil {
		return nil, nil, err
	}
	plan := s.planSystem(ctx, pid, creator.UserID, st, target)
	if len(plan.Problems) > 0 {
		return nil, nil, routeError{409, "the agent cannot be added: " + strings.Join(plan.Problems, "; ")}
	}
	plan.rest, plan.hiredBy = true, creator.ID
	next, err := s.applySystem(ctx, pid, creator.UserID, st, plan, me+" added "+in.Name)
	if err != nil {
		return nil, nil, err
	}
	committed = true
	return next.Rows[in.Name], plan.Warnings, nil
}

// newRole is an agent with instructions that its creator wrote. It gets nothing
// that the creator does not have, and it knows only the creator.
func newRole(d spec.System, me string, in hireInput) (spec.Agent, error) {
	parent := d.Resolve(me)
	child := spec.Agent{Name: in.Name, Instructions: in.Instructions, Model: parent.Model, Mode: parent.Mode, SpendsFor: me,
		Communication: &spec.Communication{Send: []string{me}, Request: []string{me}}}
	for _, k := range in.Capabilities {
		if !slices.Contains(parent.Capabilities, k) {
			return child, invalidRoute("you can pass on only what you have yourself: " + strings.Join(parent.Capabilities, ", "))
		}
		if b, _ := d.Binding(me, k); d.Bindings.Capabilities[k] != b {
			return child, invalidRoute(k + " is a connection of your own, which another agent cannot use")
		}
		if slices.Contains(child.Capabilities, k) {
			continue
		}
		child.Capabilities = append(child.Capabilities, k)
		if p, ok := parent.Permissions[k]; ok {
			if child.Permissions == nil {
				child.Permissions = map[string]spec.PermissionSet{}
			}
			child.Permissions[k] = p
		}
	}
	return child, nil
}

// allowHired lets the creator write to the agent and give it work.
func allowHired(d *spec.System, me, name string) {
	a := d.Agents[me]
	c := spec.Communication{}
	if a.Communication != nil {
		c = *a.Communication
	}
	for action, list := range map[string]*[]string{"send": &c.Send, "request": &c.Request, "delegate": &c.Delegate} {
		if !d.CanInitiate(me, action, name) {
			*list = append(slices.Clone(*list), name)
		}
	}
	a.Communication = &c
	d.Agents[me] = a
}

func (s *Server) hiredBy(agent, creator int64) (bool, error) {
	var own bool
	err := s.store.dbQueryRow("SELECT EXISTS(SELECT 1 FROM agent_meta WHERE agent_id=? AND created_via=? AND created_by_agent_id=?)", agent, agentOriginAgent, creator).Scan(&own)
	return own, err
}

func (s *Server) dismiss(ctx context.Context, pid string, actor interactionActor, in hireInput) (map[string]any, error) {
	agentAdmissionMu.Lock()
	defer agentAdmissionMu.Unlock()
	st, err := s.store.systemCheckpoint(pid, actor.agent.UserID, "Before an agent removes another")
	if err != nil {
		return nil, err
	}
	me, _, err := s.hiringRule(st, actor)
	if err != nil {
		return nil, err
	}
	row := st.Rows[in.Agent]
	if row == nil {
		return nil, routeError{404, "there is no agent " + in.Agent}
	}
	if own, err := s.hiredBy(row.ID, st.Rows[me].ID); err != nil || !own {
		return nil, routeError{403, "you can remove only agents that you added"}
	}
	if n, err := s.store.agentChildCount(row.ID); err != nil || n > 0 {
		return nil, routeError{409, in.Agent + " added agents of its own. It has to remove them first"}
	}
	if err := s.removeAgent(row, row.UserID); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = strings.TrimSpace(in.Note)
	}
	s.nativeActivity(pid, "agent.deleted", row.ID, 0, "", sdk.NativeActivity{ActorAgentID: actor.agent.ID, Operation: truncateText(reason, 200)})
	if _, err := s.store.systemCheckpoint(pid, row.UserID, me+" removed "+in.Agent); err != nil {
		return nil, err
	}
	return map[string]any{"removed": in.Agent}, nil
}

// Only explicit system hires are dependents. An agent credited as the
// author of a proposal does not own every agent the operator approved.
func (s *Server) removeAgentFamily(root *Agent, uid int64) error {
	agentAdmissionMu.Lock()
	defer agentAdmissionMu.Unlock()
	seen := map[int64]bool{}
	var order []*Agent
	var visit func(*Agent) error
	visit = func(a *Agent) error {
		if seen[a.ID] {
			return errors.New("cycle in system dependents")
		}
		seen[a.ID] = true
		rows, err := s.store.dbQuery(`SELECT d.child FROM system_dependents d JOIN agents a ON a.id=d.child AND a.project_id=d.project_id WHERE d.project_id=? AND d.creator=? ORDER BY d.child`, root.ProjectID, a.ID)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			x, err := s.store.GetAgentByID(id)
			if err != nil {
				return err
			}
			if x == nil || x.ProjectID != root.ProjectID {
				return errors.New("invalid dependent")
			}
			if err = visit(x); err != nil {
				return err
			}
		}
		order = append(order, a)
		return nil
	}
	if err := visit(root); err != nil {
		return err
	}
	for _, a := range order {
		if err := s.removeAgent(a, uid); err != nil {
			return err
		}
		if a != root {
			s.nativeActivity(root.ProjectID, "agent.deleted", a.ID, uid, "", sdk.NativeActivity{ActorUserID: uid, Operation: "creator removed"})
		}
	}
	return nil
}

// removeAgent stops an agent and deletes what belongs to it. Apps hear about it
// after the process has ended and before the rows are gone.
func (s *Server) removeAgent(inst *Agent, uid int64) error {
	var info *framework.InstanceInfo
	if s.apps != nil && s.agents != nil {
		info = s.buildInstanceInfo(inst.ID)
	}
	if s.agents != nil {
		s.stopAgentWithConfigLock(inst.ID)
	}
	if s.apps != nil && info != nil {
		s.apps.NotifyInstanceDetach(*info)
	}
	if err := s.store.DeleteAgent(uid, inst.ID); err != nil {
		log.Printf("[LIFECYCLE] DB cascade delete failed agent=%d err=%v", inst.ID, err)
		return err
	}
	if s.agents != nil {
		s.removeAgentFiles(inst.ID)
	}
	return nil
}

// startHired is a start without a person who watches.
func (s *Server) startHired(inst *Agent) error {
	if s.agents == nil {
		return errors.New("no agent can run here")
	}
	env, err := s.GetAllProviderEnvVars(inst.UserID, inst.ProjectID)
	if err != nil {
		return err
	}
	pool := s.GetProviderPool(inst.UserID, inst.ProjectID)
	if len(pool) == 0 {
		return errors.New("no model provider is connected")
	}
	if _, err = s.startManagedAgent(inst, env, pool, s.loadChannelConfigs(inst.ID)...); err != nil && !errors.Is(err, errAgentAlreadyRunning) {
		return err
	}
	s.notifyAgentSubscriptionStartup(inst)
	return s.store.UpdateAgent(inst)
}

// Member-specific bindings are opt-in through the group's {{member}}
// template. Provision only catalog services that explicitly require no
// credentials. An OAuth or API-key binding needs its own authorized account.
func (s *Server) provisionMemberConnections(uid int64, pid string, doc spec.System, name string) (created []int64, err error) {
	if doc.Bindings == nil || doc.GroupOf(name) == "" {
		return nil, nil
	}
	for _, k := range doc.Resolve(name).Capabilities {
		template := doc.Bindings.Capabilities[k]
		if !template.EachMember() || template.Type != "connection" || template.Scope == "global" {
			continue
		}
		b, ok := doc.Binding(name, k)
		if !ok {
			continue
		}
		var count int
		if err = s.store.dbQueryRow("SELECT COUNT(*) FROM connections WHERE project_id=? AND user_id=? AND app_slug=? AND name=?", pid, uid, b.Service, b.Name).Scan(&count); err != nil {
			return
		}
		if count > 0 {
			continue
		} // planSystem validates authorization and uniqueness.
		if s.catalog == nil {
			return created, invalidRoute("missing connection catalog")
		}
		app := s.catalog.Get(b.Service)
		if app == nil || !slices.Equal(app.Auth.Types, []string{"none"}) || len(app.Auth.CredentialFields) != 0 {
			return created, invalidRoute("authorize a separate connection for " + b.Name)
		}
		encrypted, e := Encrypt(s.secret, "{}")
		if e != nil {
			return created, e
		}
		// The group binding already declares this connection. Registering it
		// separately would change the revision in the middle of this hire.
		conn, e := s.store.CreateConnectionExt(ConnectionInput{
			UserID: uid, ProjectID: pid, AppSlug: b.Service, AppName: app.Name, Name: b.Name,
			AuthType: "none", EncryptedCreds: encrypted, CreatedVia: "system_member",
		})
		if e != nil {
			return created, e
		}
		created = append(created, conn.ID)
		if _, err = s.connectionMCPServer(uid, conn.ID, pid, true); err != nil {
			return
		}
	}
	return
}
