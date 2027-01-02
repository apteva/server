package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

func (t toolRules) validateReview(r *spec.ToolReview) error {
	if r == nil {
		return nil
	}
	if r.Reviewer != "" {
		if t.tool(r.ReviewTool).Name == "" || !slices.ContainsFunc(t.tools, func(x sdk.MCPToolSpec) bool { return x.Name == r.ReviewTool }) {
			return fmt.Errorf("unknown review tool %q", r.ReviewTool)
		}
		if !r.Advisory && !t.tool(r.ReviewTool).ReadOnly {
			return fmt.Errorf("only declared reads can delegate approval. Choose advice for changes")
		}
	}
	for _, c := range r.Conditions {
		if !slices.ContainsFunc(t.tools, func(x sdk.MCPToolSpec) bool { return x.Name == c.Tool }) || strings.TrimSpace(c.Argument) == "" || strings.HasPrefix(c.Argument, "_") || !json.Valid([]byte(c.Value)) || (c.Effect != "deny" && c.Effect != "ask") {
			return fmt.Errorf("choose a known tool, argument, JSON value and ask or deny")
		}
	}
	return nil
}

// An exception is local even when a project definition is copied or an
// agent is cloned. Changing the tool contract invalidates the exception.
func (t toolRules) binding(agent int64, tool string) string {
	// Keep exact grants valid when a catalog adds the public-read classification.
	contract := t.tool(tool)
	contract.PublicRead = false
	scope := []any{t.project, agent, t.kind, t.id, t.name, contract}
	if app := t.connection; app != nil {
		for _, def := range app.Tools {
			if def.Name == tool {
				def.PublicRead = false
				scope = append(scope, app.Slug, app.BaseURL, def)
				break
			}
		}
	}
	return systemDigest(scope)
}
func publicBinding(binding string) string { return systemDigest([]string{"public_read", binding}) }

func conversationScope(thread string) string {
	if !isTalkThread(thread) && !strings.HasPrefix(thread, "chat-") {
		return ""
	}
	return systemDigest(thread)
}
func (t *toolRules) reviewEffect(p spec.PermissionSet, agent int64, thread, tool string, args map[string]any) (string, error) {
	t.learn, t.rememberedID = false, ""
	effect, err := t.effect(p, tool, args)
	r := p.Review
	if err != nil || r == nil || effect == "deny" {
		return effect, err
	}
	for _, check := range r.Conditions {
		if check.Tool != tool {
			continue
		}
		var value any
		if json.Unmarshal([]byte(check.Value), &value) != nil {
			return "deny", deniedRoute()
		}
		actual, ok := args[check.Argument]
		if ok && systemJSON(value) == systemJSON(actual) {
			if check.Effect != "ask" {
				return "deny", nil
			}
			effect = "ask"
		}
	}
	if effect != "allow" {
		return effect, nil
	}
	switch r.Mode {
	case "", "autonomous":
		return effect, nil
	case "cautious", "learn":
		if !t.tool(tool).ReadOnly {
			return "ask", nil
		}
		if r.Mode == "cautious" {
			return effect, nil
		}
	default:
		return "deny", deniedRoute()
	}
	// Calls with a project override never inherit a local read exception.
	if _, ok := args["project_id"]; ok {
		return "ask", nil
	}
	if t.crossProject {
		return "ask", nil
	}
	t.learn = true
	for _, g := range r.Remembered {
		if g.Tool != tool || g.Approval == "" {
			continue
		}
		binding := t.binding(agent, tool)
		// Older grants have an exact contract digest. New broad grants also
		// require the catalog to keep declaring public access.
		if g.Binding != binding && !(g.Arguments == "" && t.tool(tool).PublicRead && g.Binding == publicBinding(binding)) {
			continue
		}
		if g.Thread != "" && g.Thread != conversationScope(thread) {
			continue
		}
		if g.Arguments != "" && g.Arguments != systemDigest(visibleArguments(args)) {
			continue
		}
		if g.Expires != "" {
			end, e := time.Parse(time.RFC3339, g.Expires)
			if e != nil || !time.Now().Before(end) {
				continue
			}
		}
		t.rememberedID = g.Approval
		return "allow", nil
	}
	return "ask", nil
}

func (t toolRules) describeReview(s *Server, pid string, actor interactionActor, a *spec.Approval) {
	a.TargetKind, a.TargetID, a.Generation = t.kind, t.id, t.generation
	tool := t.tool(a.Tool)
	a.Rememberable = t.learn && a.ReadOnly && tool.ReadOnly && !tool.HumanApproval && !a.Truncated
	a.AllowAnyArguments = a.Rememberable && tool.PublicRead
	if a.Rememberable {
		a.Binding = t.binding(actor.agent.ID, a.Tool)
		a.ThreadScope = conversationScope(actor.thread)
	}
	r := t.review
	if r.Reviewer == "" || r.ReviewTool != a.Tool {
		return
	}
	st, e := s.store.routingState(pid)
	if e != nil {
		return
	}
	reviewer := st.Rows[r.Reviewer]
	if reviewer == nil || reviewer.ID == actor.agent.ID || reviewer.Kind == "platform_helper" {
		return
	}
	a.ReviewAgent, a.ReviewID = r.Reviewer, reviewer.ID
	a.Advisory = r.Advisory || !a.Rememberable
}

// A request may have been queued before public_read was introduced. Recheck
// the current manifest against the original call binding, both when offering
// the option and when saving it. Never upgrade an existing grant.
func (s *Server) publicReadForApproval(pid string, agent int64, a *spec.Approval) bool {
	if !a.Rememberable || !a.ReadOnly || a.Truncated || a.Binding == "" || a.TargetID <= 0 {
		return false
	}
	var rules toolRules
	switch a.TargetKind {
	case policyConnection:
		var slug string
		if s.catalog == nil || s.store.dbQueryRow("SELECT app_slug FROM connections WHERE id=?", a.TargetID).Scan(&slug) != nil {
			return false
		}
		app := s.catalog.Get(slug)
		if app == nil {
			return false
		}
		rules = connectionToolRules(a.TargetID, a.Capability, app)
	case policyApp:
		m, err := s.loadInstallManifest(a.TargetID)
		if err != nil {
			return false
		}
		rules = appToolRules(a.TargetID, a.Capability, m)
	default:
		return false
	}
	rules.project = pid
	tool := rules.tool(a.Tool)
	return tool.PublicRead && tool.ReadOnly && !tool.HumanApproval && rules.binding(agent, a.Tool) == a.Binding
}

type rememberEdit struct {
	ID           string `json:"id"`
	Scope        string `json:"scope"`
	Expires      string `json:"expires,omitempty"`
	AnyArguments bool   `json:"any_arguments,omitempty"`
}

// Build the diff from the server-issued request. Only the operator who
// approved the call can apply this shortcut, through normal project review.
func (s *Server) rememberAccess(pid string, uid int64, change accessEdit, p *spec.PermissionSet, apply bool) error {
	m := change.Remember
	x, _, err := s.ownerRequestForAction(pid, interactionActor{user: uid}, m.ID)
	if err != nil {
		return err
	}
	a := x.Approval
	if a == nil || !a.Rememberable || a.Truncated || !a.ReadOnly || x.SenderID != change.AgentID || p.Review == nil || p.Review.Mode != "learn" || s.effectiveRoleOnProject(uid, pid) != ProjectOwner {
		return deniedRoute()
	}
	t := toolRules{kind: policyApp, id: change.InstallID}
	if change.ConnectionID != 0 {
		t.kind, t.id = policyConnection, change.ConnectionID
	}
	if a.TargetID != t.id || a.TargetKind != t.kind || (m.AnyArguments && !s.publicReadForApproval(pid, x.SenderID, a)) {
		return deniedRoute()
	}
	generation, err := s.accessGeneration(context.Background(), x.SenderID, t)
	if err != nil || a.Generation != generation {
		return conflictRoute()
	}
	var status string
	var decidedBy int64
	if err = s.store.dbQueryRow("SELECT status,decided_by FROM system_approvals WHERE project_id=? AND id=?", pid, m.ID).Scan(&status, &decidedBy); err != nil {
		return err
	}
	if !(status == spec.ApprovalApproved && decidedBy == uid || !apply && status == spec.ApprovalWaiting) {
		return conflictRoute()
	}
	g := spec.RememberedCall{Tool: a.Tool, Binding: a.Binding, Approval: x.ID, Created: x.CreatedAt}
	if m.AnyArguments {
		g.Binding = publicBinding(a.Binding)
	} else {
		g.Arguments = systemDigest(visibleArguments(a.Arguments))
	}
	switch m.Scope {
	case "conversation":
		if a.ThreadScope == "" {
			return deniedRoute()
		}
		g.Thread = a.ThreadScope
	case "until":
		end, e := time.Parse(time.RFC3339, m.Expires)
		if e != nil || !end.After(time.Now()) {
			return invalidRoute("choose a future expiry")
		}
		g.Expires = m.Expires
	case "project":
	default:
		return invalidRoute("choose a permission duration")
	}
	if slices.ContainsFunc(p.Review.Remembered, func(old spec.RememberedCall) bool { return old.Approval == m.ID }) {
		return conflictRoute()
	}
	p.Review.Remembered = append(p.Review.Remembered, g)
	return nil
}
