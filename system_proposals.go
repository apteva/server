package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	spec "github.com/apteva/app-sdk/agentsystem"
	"maps"
	"slices"
	"strings"
)

// A draft refers to a real system revision. Only applySystem allocates its
// deployed revision. Candidate and evidence stay separate from the live head.
const proposalSchema = `
CREATE TABLE IF NOT EXISTS system_proposals(
 id TEXT PRIMARY KEY,project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 version INTEGER NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS system_proposal_project ON system_proposals(project_id);
UPDATE system_proposals SET version=version+1,
 data=json_set(data,'$.status','interrupted','$.version',version+1,'$.active_run','','$.error','Server restarted')
 WHERE json_extract(data,'$.status')='testing';`

func proposalEvent(q *spec.Proposal, status string, uid int64, note string) {
	q.UpdatedAt = systemNow()
	q.Status = status
	q.Events = append(q.Events, spec.ProposalEvent{At: q.UpdatedAt, Status: status, UserID: uid, Note: note})
}
func (st *Store) proposal(pid, id string) (spec.Proposal, error) {
	var q spec.Proposal
	var raw string
	e := st.dbQueryRow("SELECT data FROM system_proposals WHERE project_id=? AND id=?", pid, id).Scan(&raw)
	if e == nil {
		e = json.Unmarshal([]byte(raw), &q)
	}
	return q, e
}
func (st *Store) proposals(pid string) ([]spec.Proposal, error) {
	rows, e := st.dbQuery(`SELECT json_remove(data,'$.candidate','$.changes','$.events','$.comparisons') FROM system_proposals WHERE project_id=? ORDER BY rowid DESC LIMIT 100`, pid)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []spec.Proposal{}
	for rows.Next() {
		var raw string
		var q spec.Proposal
		if e = rows.Scan(&raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &q); e != nil {
			return nil, e
		}
		list = append(list, q)
	}
	return list, rows.Err()
}
func writeProposal(tx *sql.Tx, q *spec.Proposal) error {
	old := q.Version
	q.Version++
	q.UpdatedAt = systemNow()
	var result sql.Result
	var e error
	if old == 0 {
		result, e = tx.Exec("INSERT INTO system_proposals(id,project_id,version,data) VALUES(?,?,?,?)", q.ID, q.ProjectID, q.Version, systemJSON(q))
	} else {
		result, e = tx.Exec("UPDATE system_proposals SET version=?,data=? WHERE project_id=? AND id=? AND version=?", q.Version, systemJSON(q), q.ProjectID, q.ID, old)
	}
	if e != nil {
		return e
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return errSystemConflict
	}
	return nil
}
func (s *Server) saveProposal(q *spec.Proposal) error {
	tx, e := s.store.dbBegin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = writeProposal(tx, q); e != nil {
		return e
	}
	if e = tx.Commit(); e == nil {
		s.notifyProposal(q)
	}
	return e
}
func (s *Server) notifyProposal(q *spec.Proposal) {
	if s.appBus != nil {
		s.appBus.Publish("apteva-server", q.ProjectID, 0, spec.ProposalTopic, json.RawMessage(systemJSON(map[string]any{"id": q.ID, "status": q.Status, "base": q.Base, "deployed": q.Deployed, "version": q.Version})))
	}
}

// An absent override inherits the project. Resolve it at request time, never
// write derived permissions into snapshots or grant direct agent creation.
func (st *systemState) specialistRule(parent string) spec.Creation {
	a, ok := st.Doc.Agents[parent]
	if !ok {
		return spec.Creation{}
	}
	if a.Creation != nil {
		return *a.Creation
	}
	return spec.Creation{
		AllowGenerated: true,
		Templates:      slices.Sorted(maps.Keys(st.Doc.Templates)),
		MaxChildren:    agentSpawnMaxChildren(),
	}
}

func (s *Server) creationCheck(st *systemState, parent string, child spec.Agent) error {
	row := st.Rows[parent]
	rule := st.specialistRule(parent)
	if row == nil || rule.MaxChildren == 0 {
		return invalidRoute("specialist proposals are disabled for this parent")
	}
	if child.Template == "" {
		if !rule.AllowGenerated {
			return invalidRoute("this parent's permission is limited to selected templates")
		}
		if strings.TrimSpace(child.Instructions) == "" {
			return invalidRoute("provide specialist instructions or a template")
		}
	} else if !slices.Contains(rule.Templates, child.Template) {
		return invalidRoute("parent may not create this template")
	}
	if e := s.agentSpawnCheck(row); e != nil {
		return invalidRoute(e.Error())
	}
	count, e := s.store.agentChildCount(row.ID)
	if e != nil {
		return e
	}
	if count >= rule.MaxChildren {
		return invalidRoute("max_children reached")
	}
	if p := st.Doc.Policies; p != nil {
		if p.MaxAgents != nil && len(st.Rows) >= *p.MaxAgents {
			return invalidRoute("max_agents reached")
		}
		depth, e := s.store.agentSpawnDepth(row.ID)
		if e != nil {
			return e
		}
		if p.MaxCreationDepth != nil && depth+1 > *p.MaxCreationDepth {
			return invalidRoute("max_creation_depth reached")
		}
	}
	if agentModeRank(child.Mode) > agentModeRank(row.Mode) {
		return invalidRoute("specialist cannot receive a more permissive mode")
	}
	var installs []int64
	for _, cap := range child.Capabilities {
		a := st.Doc.Agents[parent]
		b := systemAgentBindingMap(st.Doc)[cap]
		if !slices.Contains(a.Capabilities, cap) || b.Type != "app" || systemJSON(a.Permissions[cap]) != systemJSON(child.Permissions[cap]) {
			return deniedRoute()
		}
		id, e := s.resolveSystemBinding(row.UserID, row.ProjectID, b)
		if e != nil {
			return deniedRoute()
		}
		installs = append(installs, id)
	}
	if e := s.agentGrantCheck(row, installs, child.Mode); e != nil {
		return deniedRoute()
	}
	return nil
}
func (s *Server) specialist(st *systemState, d *spec.System, c *spec.CreateSpecialist, q *spec.Proposal) error {
	if _, exists := d.Agents[c.Key]; exists || !scenarioKey.MatchString(c.Key) {
		return invalidRoute("provide an unused agent key")
	}
	if st.Rows[c.Parent] == nil {
		return invalidRoute("unknown creator")
	}
	if q.Origin == agentOriginAgent && q.ActorID != st.Rows[c.Parent].ID {
		return deniedRoute()
	}
	parent := d.Agents[c.Parent]
	if (c.Template == "") == (c.Instructions == "") {
		return invalidRoute("choose either an approved template or specialist instructions")
	}
	child := spec.Agent{Template: c.Template, Name: c.Name, Capabilities: c.Capabilities, Instructions: strings.TrimSpace(c.Instructions)}
	if child.Template == "" {
		// The proposer controls only the role. Never copy creation authority,
		// communication grants, or a more permissive execution mode.
		child.Model = parent.Model
	}
	if parent.Mode == "learn" && d.Templates[child.Template].Mode == "" {
		child.Mode = "learn"
	}
	for _, key := range child.Capabilities {
		if p, ok := parent.Permissions[key]; ok {
			if child.Permissions == nil {
				child.Permissions = map[string]spec.PermissionSet{}
			}
			child.Permissions[key] = p
		}
	}
	d.Agents[c.Key] = child
	if parent.Communication == nil {
		parent.Communication = &spec.Communication{}
	}
	parent.Communication.Delegate = append(parent.Communication.Delegate, c.Key)
	if guidance := strings.TrimSpace(c.DelegationInstructions); guidance != "" {
		if len(q.Policy.AllowedChanges) > 0 && !slices.Contains(q.Policy.AllowedChanges, "instructions") {
			return invalidRoute("allow instructions in the evolution policy before changing the parent's role")
		}
		parent.Instructions = d.Resolve(c.Parent).Instructions + "\n\n" + guidance
	}
	d.Agents[c.Parent] = parent
	if strings.TrimSpace(c.HandoffMessage) != "" {
		if q.Policy.Verification.Mode == "scripted" {
			q.Policy.Verification.Mode = "simulated"
		}
		addHandoffScenario(d, c)
	} else if c.ExpectedReply != "" {
		return invalidRoute("expected_reply requires a handoff_message")
	}
	q.Child = c.Key
	q.ParentID = st.Rows[c.Parent].ID
	return nil
}

// Check the normalized diff against the policy on the base, never a policy
// supplied by the proposer. Creation grants are independently checked.
// modelsOfNewAgents reports that only model entries for created agents were
// added. The planner writes down the model a new agent starts on, which is
// part of creating it and not a separate change to the project's bindings.
func modelsOfNewAgents(old, target spec.System) bool {
	before, after := spec.Bindings{}, spec.Bindings{}
	if old.Bindings != nil {
		before = *old.Bindings
	}
	if target.Bindings != nil {
		after = *target.Bindings
	}
	added := maps.Clone(after.Models)
	for k, m := range before.Models {
		if after.Models[k] != m {
			return false
		}
		delete(added, k)
	}
	before.Models, after.Models = nil, nil
	if systemJSON(before) != systemJSON(after) {
		return false
	}
	for k := range added {
		used := false
		for alias, a := range target.Agents {
			if a.Model != k {
				continue
			}
			if _, existing := old.Agents[alias]; existing {
				return false
			}
			used = true
		}
		if !used {
			return false
		}
	}
	return len(added) > 0
}
func classifyProposal(st *systemState, p *systemPlan, q *spec.Proposal) error {
	policy := q.Policy
	kinds := map[string]bool{}
	intrinsic := false
	for _, change := range p.Changes {
		if change.Action == "create" {
			kinds["create_agent"] = true
			if len(p.Target.Agents[change.Target].Capabilities) > 0 {
				kinds["capabilities"] = true
			}
			if p.Target.Agents[change.Target].Creation != nil {
				return invalidRoute("creation authority requires owner configuration")
			}
			continue
		}
		for _, field := range change.Fields {
			switch field {
			case "scenarios":
				if slices.Contains(policy.Protected, field) {
					return invalidRoute("protected change: scenarios")
				}
				if !q.TeamPlan {
					return invalidRoute("change scenarios separately or submit an additive team plan")
				}
				continue
			case "evaluations", "evaluation_access":
				if (q.Origin != agentOriginHelper && q.ActorID != 0) || q.InstallID != 0 || q.TeamPlan || q.EvaluationID != "" || systemJSON(st.Doc.AccessForEvaluations()) != systemJSON(p.Target.AccessForEvaluations()) {
					return deniedRoute()
				}
				kinds["evaluations"] = true
				continue
			case "quality", "evolution", "policies", "creation":
				return invalidRoute("change verification or creation policy separately in the owner definition")
			case "name", "description":
				field = "metadata"
			case "model binding":
				field = "model"
			case "bindings":
				if modelsOfNewAgents(st.Doc, p.Target) {
					intrinsic = true
					continue
				}
			case "capability bindings":
				field = "bindings"
			case "template":
				field = "templates"
			}
			kinds[field] = true
		}
	}
	if kinds["evaluations"] && len(kinds) != 1 {
		return invalidRoute("propose evaluations separately from team changes")
	}
	if len(kinds) == 0 && intrinsic {
		kinds["bindings"] = true
	}
	if len(kinds) == 0 {
		return invalidRoute("the proposal makes no changes")
	}
	q.Categories = slices.Sorted(maps.Keys(kinds))
	for _, kind := range q.Categories {
		if slices.Contains(policy.Protected, kind) {
			return invalidRoute("protected change: " + kind)
		}
		if len(policy.AllowedChanges) > 0 && !slices.Contains(policy.AllowedChanges, kind) {
			// Delegation to this one child is intrinsic to the constrained create operation.
			if !(kind == "communication" && q.Child != "") {
				return invalidRoute("change is outside allowed_changes: " + kind)
			}
		}
	}
	if q.Origin == agentOriginAgent && q.Child == "" && st.Doc.Evolution == nil {
		return deniedRoute()
	}
	// Grants, provider bindings and broad access changes always need an owner.
	q.Automatic = !q.TeamPlan && q.EvaluationID == "" && policy.Mode == "automatic" && q.Restore == 0 && q.InstallID == 0
	for _, k := range q.Categories {
		switch k {
		case "metadata":
		case "communication", "groups":
			// Group changes can grant access to more peers. Only the single
			// parent-to-child delegation is implicit in a specialist request.
			if q.Child == "" || k == "groups" {
				q.Automatic = false
			}
		case "create_agent", "instructions", "model", "reasoning":
			if policy.Verification.Mode == "scripted" || q.NamedOnly && !q.RequiresModels {
				q.Automatic = false
			}
		default:
			q.Automatic = false
		}
	}
	// Original roles and bundled role changes always require owner review.
	if q.Child != "" && (p.Target.Agents[q.Child].Template == "" || kinds["instructions"]) {
		q.Automatic = false
	}
	if q.Automatic && q.Child == "" && kinds["create_agent"] {
		q.Automatic = false
	}
	if policy.Mode == "automatic" && !q.Automatic {
		q.Warnings = append(q.Warnings, "Owner review required for this change or verification mode.")
	}
	return nil
}

// requireModelRuns replaces routing checks when a change can alter what an
// agent decides. A scripted replay never asks the model anything.
func requireModelRuns(d spec.System, q *spec.Proposal) {
	v := q.Policy.Verification
	if !slices.ContainsFunc(q.Categories, spec.Behavioral) || !q.NamedOnly && v.Mode != "scripted" {
		return
	}
	for _, key := range v.Evaluations {
		if d.EvaluationDefinitions()[key].WithDefaults().Mode != "scripted" {
			return
		}
	}
	if q.EvaluationID != "" && d.EvaluationDefinitions()[q.EvaluationKey].WithDefaults().Mode != "scripted" {
		return
	}
	if v.Mode == "scripted" {
		v.Mode = "simulated"
	}
	q.NamedOnly, q.RequiresModels = false, true
	q.Warnings = append(q.Warnings, "This change affects how agents decide, so it is tested with the real model. A routing check alone cannot show the effect.")
}
func proposalDigest(p *systemPlan) string {
	target, updates := p.reviewed()
	return systemDigest([]any{p.Base, target, updates})
}
func (s *Server) propose(ctx context.Context, pid string, uid int64, actor *Agent, in spec.ProposalInput) (spec.Proposal, error) {
	return s.proposeFrom(ctx, pid, uid, actor, nil, in, nil)
}

type proposalApp struct {
	installID, agentID int64
	name               string
}

func (s *Server) proposeFrom(ctx context.Context, pid string, uid int64, actor *Agent, app *proposalApp, in spec.ProposalInput, edit *agentToolChange) (spec.Proposal, error) {
	q := spec.Proposal{ID: rand.Text(), ProjectID: pid, Reason: strings.TrimSpace(in.Reason), CreatedAt: systemNow(), Origin: agentOriginUser, Author: uid, Base: in.Base, Restore: in.Restore}
	if edit != nil && edit.requestID != "" {
		q.ID = edit.requestID
	}
	if q.Reason == "" || len(q.Reason) > 2048 {
		return q, invalidRoute("provide a reason of at most 2048 bytes")
	}
	st, e := s.store.systemCheckpoint(pid, uid, "Before proposal")
	if e != nil {
		return q, e
	}
	if edit != nil && edit.targetID != 0 && st.alias(edit.targetID) != edit.key {
		return q, errSystemConflict
	}
	if st.Revision != in.Base {
		return q, errSystemConflict
	}
	if in.EvaluationID != "" {
		report, err := s.store.evaluation(pid, in.EvaluationID)
		if err != nil || report.Revision != st.Revision || report.Status != "failed" {
			return q, invalidRoute("choose a failed evaluation on the current revision")
		}
		q.EvaluationID = in.EvaluationID
		q.EvaluationKey = evaluationKey(report.Key)
	}
	q.TestsVersion = st.Tests
	q.Policy = st.Doc.EvolutionPolicy()
	v := q.Policy.Verification
	q.NamedOnly = len(v.Evaluations) > 0 && st.Doc.Evolution.Verification.Scenarios == ""
	for _, key := range v.Evaluations {
		if st.Doc.EvaluationDefinitions()[key].WithDefaults().Mode != "scripted" {
			q.RequiresModels = true
		}
	}
	if q.EvaluationID != "" {
		p := st.Doc.EvaluationDefinitions()[q.EvaluationKey].WithDefaults()
		q.RequiresModels = q.RequiresModels || p.Mode != "scripted"
		if st.Doc.Evolution == nil || st.Doc.Evolution.Verification == nil || st.Doc.Evolution.Verification.Mode == "" {
			q.Policy.Verification.Mode = p.Mode
		}
	}
	if actor != nil || app != nil {
		if q.Policy.Mode == "manual" {
			return q, routeError{403, "Manual evolution requires an operator to submit the proposal in Testing → Changes"}
		}
		if app != nil {
			target := in.Agent
			if in.Create != nil {
				target = in.Create.Parent
			}
			row := st.Rows[target]
			if row == nil || row.ID != app.agentID || in.Document != "" || in.Restore != 0 || st.Doc.Evolution == nil || len(q.Policy.AllowedChanges) == 0 {
				return q, deniedRoute()
			}
			q.Origin = "app"
			q.Actor = app.name
			q.InstallID = app.installID
			if ok, err := s.store.agentAttachedToInstall(row.ID, q.InstallID); err != nil || !ok {
				return q, deniedRoute()
			}
		} else if actor.Kind == "platform_helper" {
			q.ActorID = actor.ID
			q.Origin = agentOriginHelper
			q.Actor = "Helper"
		} else {
			q.ActorID = actor.ID
			q.Actor = st.alias(actor.ID)
			q.Origin = agentOriginAgent
			if actor.Kind != "user" || q.Actor == "" || actor.ProjectID != pid || in.Document != "" || in.Restore != 0 || in.Agent != "" && in.Agent != q.Actor && !(in.EvaluationID != "" && s.architect(actor, pid)) {
				return q, deniedRoute()
			}
		}
	}
	options := 0
	for _, use := range []bool{in.Document != "", in.Restore != 0, in.Create != nil, in.Agent != ""} {
		if use {
			options++
		}
	}
	if options != 1 || in.Restore < 0 || in.Agent == "" && (in.Instructions != "" || in.Model != "" || in.Reasoning != "") {
		return q, invalidRoute("choose a document, rollback revision, agent edit or specialist")
	}
	var d spec.System
	if e = json.Unmarshal([]byte(systemJSON(st.Doc)), &d); e != nil {
		return q, e
	}
	switch {
	case in.Document != "":
		d, e = spec.Parse([]byte(in.Document))
		if e != nil {
			return q, invalidRoute(e.Error())
		}
	case in.Restore > 0:
		if in.Restore >= in.Base {
			return q, invalidRoute("choose an earlier revision")
		}
		old, e := s.store.systemVersion(pid, in.Restore)
		if e != nil {
			return q, e
		}
		d = old.Doc
		// A restore cannot roll back its own verification or evolution controls.
		d.Scenarios = st.Doc.Scenarios
		d.Evaluations = st.Doc.Evaluations
		d.EvaluationAccess = st.Doc.EvaluationAccess
		d.Quality = st.Doc.Quality
		d.Evolution = st.Doc.Evolution
		d.Policies = st.Doc.Policies
	case in.Create != nil:
		if e = s.specialist(st, &d, in.Create, &q); e != nil {
			return q, e
		}
	default:
		a, ok := d.Agents[in.Agent]
		if !ok {
			return q, invalidRoute("unknown agent")
		}
		if in.Instructions != "" {
			a.Instructions = in.Instructions
		}
		if in.Model != "" {
			a.Model = in.Model
		}
		if in.Reasoning != "" {
			a.Reasoning = &spec.Reasoning{Effort: in.Reasoning}
		}
		d.Agents[in.Agent] = a
	}
	if edit != nil {
		if e = edit.apply(&d); e != nil {
			return q, e
		}
	}
	if q.Child != "" {
		child := d.Resolve(q.Child)
		if child.Mode == "" {
			child.Mode = "cautious"
		}
		if e = s.creationCheck(st, in.Create.Parent, child); e != nil {
			return q, e
		}
	}
	if e = d.Validate(); e != nil {
		return q, invalidRoute(e.Error())
	}
	if in.Restore == 0 {
		defaultNewReviews(st.Doc, &d)
	}
	p := s.planCandidate(ctx, pid, uid, st, d, true)
	if len(p.Problems) > 0 {
		return q, invalidRoute(strings.Join(p.Problems, "\n"))
	}
	if err := p.Target.Validate(); err != nil {
		return q, invalidRoute(err.Error())
	}
	q.Candidate = &p.Target
	mode := in.PlanMode
	if mode != "" && (in.Document == "" || app != nil || (actor != nil && actor.Kind != "platform_helper") || in.EvaluationID != "") {
		return q, invalidRoute("a team plan requires an operator or Helper and a full definition")
	}
	if in.Create != nil && strings.TrimSpace(in.Create.HandoffMessage) != "" {
		// Use the owner's mode for the server-generated case. The parent
		// cannot supply a full document or select a weaker verification mode.
		mode = v.Mode
	}
	if mode != "" {
		if err := prepareTeamPlan(st.Doc, p.Target, &q, mode); err != nil {
			return q, err
		}
	}
	if len(q.NewScenarios) > 0 && q.Policy.Verification.Mode != "scripted" {
		q.RequiresModels = true
	}
	q.Changes = p.Changes
	q.Warnings = append(q.Warnings, p.Warnings...)
	if e = classifyProposal(st, p, &q); e != nil {
		return q, e
	}
	// A project with model-only cases has no implicit scripts to replay.
	// Only infer a mode in the absence of an owner verification policy.
	if slices.Equal(q.Categories, []string{"evaluations"}) && (st.Doc.Evolution == nil || st.Doc.Evolution.Verification == nil) {
		for _, c := range st.Doc.Scenarios {
			if c.Snapshot != "" || len(c.Seeds) > 0 {
				q.Policy.Verification.Mode = "sandbox"
				break
			}
			if len(c.Script) == 0 || c.Judge != "" {
				q.Policy.Verification.Mode = "simulated"
			}
		}
	}
	requireModelRuns(st.Doc, &q)
	q.Digest = proposalDigest(p)
	proposalEvent(&q, "draft", uid, q.Reason)
	e = s.saveProposal(&q)
	return q, e
}

func (s *Server) deployProposal(ctx context.Context, q *spec.Proposal, uid int64, automatic bool) error {
	if q.Status != "verified" || len(q.Comparisons) == 0 || automatic && !q.Automatic {
		return invalidRoute("verification required")
	}
	if s.effectiveRoleOnProject(uid, q.ProjectID) != ProjectOwner {
		return deniedRoute()
	}
	agentAdmissionMu.Lock()
	defer agentAdmissionMu.Unlock()
	st, e := s.store.systemCheckpoint(q.ProjectID, uid, "Before deployment")
	if e != nil {
		return e
	}
	if q.Base != st.Revision {
		return errSystemConflict
	}
	if q.TestsVersion != st.Tests {
		return routeError{409, "The tests changed since this proposal was verified. Verify it again, then deploy."}
	}
	if q.Origin == agentOriginAgent && st.alias(q.ActorID) != q.Actor {
		return deniedRoute()
	}
	if q.ParentID > 0 {
		if e = s.creationCheck(st, st.alias(q.ParentID), q.Candidate.Agents[q.Child]); e != nil {
			return e
		}
	}
	p := s.planSystem(ctx, q.ProjectID, uid, st, *q.Candidate)
	if len(p.Problems) > 0 {
		return invalidRoute(strings.Join(p.Problems, "\n"))
	}
	if proposalDigest(p) != q.Digest || len(p.Changes) == 0 {
		return errSystemConflict
	}
	p.proposal = q
	reason := "Approved proposal " + q.ID
	if automatic {
		reason = "Automatically applied proposal " + q.ID
	}
	if q.Restore > 0 {
		reason = fmt.Sprintf("Restored revision %d via proposal %s", q.Restore, q.ID)
	}
	_, e = s.applySystem(ctx, q.ProjectID, uid, st, p, reason)
	if e != nil {
		return e
	}
	s.notifyProposal(q)
	return nil
}
func proposalProblem(e error) error {
	if errors.Is(e, errSystemConflict) {
		return routeError{409, "Revision or proposal changed. Refresh and review again."}
	}
	if errors.Is(e, sql.ErrNoRows) {
		return routeError{404, "Proposal or revision not found"}
	}
	var p routeError
	if errors.As(e, &p) {
		return p
	}
	return routeError{500, "Proposal service unavailable"}
}

// Preserve ordinary creation on legacy projects. Managed agent creators use
// a verified specialist proposal so template and child limits cannot be skipped.
func (s *Server) requireVersionedCreation(actor *Agent, pid string) error {
	for _, project := range slices.Compact([]string{pid, actor.ProjectID}) {
		if project == "" {
			continue
		}
		st, e := s.store.routingState(project)
		if e != nil {
			return deniedRoute()
		}
		if st.requiresVersionedCreation(actor.ID) {
			if st.Doc.EvolutionPolicy().Mode == "manual" {
				return routeError{403, "Manual evolution requires an operator to propose changes in Testing → Changes"}
			}
			return routeError{403, "Direct creation is disabled. Use agents_create in the managed project to submit a proposal, or system_propose for coordinated team changes."}
		}
	}
	return nil
}

func (st *systemState) requiresVersionedCreation(actorID int64) bool {
	p := st.Doc.Policies
	return st.Doc.Evolution != nil || p != nil && (p.MaxCreationDepth != nil || p.MaxAgents != nil) || st.Doc.Agents[st.alias(actorID)].Creation != nil
}

// Managed create/update calls stay discoverable and become proposals.
// Only operations without a safe conversion are omitted from the catalog.
func (st *systemState) hideDirectTool(tool string, actorID int64) bool {
	return tool != "agents_create" && tool != "agents_update" && st.requiresProposal(tool, actorID)
}

func (st *systemState) requiresProposal(tool string, actorID int64) bool {
	switch tool {
	case "agents_create":
		return st.requiresVersionedCreation(actorID)
	case "agents_update", "agents_delete":
		return st.Doc.Evolution != nil
	case "system_scenario_create":
		return st.Doc.Quality != nil || st.Doc.Evolution != nil || len(st.Doc.Evaluations) > 0 || st.Doc.EvaluationAccess != nil
	}
	return false
}
