package main

import (
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestReviewPolicyPrecedence(t *testing.T) {
	rules := toolRules{kind: policyConnection, id: 44, name: "Weather", tools: []sdk.MCPToolSpec{{Name: "read", ReadOnly: true, Requires: "tool", ResourceFrom: "read"}, {Name: "change", Requires: "tool", ResourceFrom: "change"}}}
	r := &spec.ToolReview{Mode: "learn"}
	p := spec.PermissionSet{Default: "allow", Review: r}
	thread := talkThread("one")
	check := func(id int64, chat, tool, city, want string) {
		t.Helper()
		got, err := rules.reviewEffect(p, id, chat, tool, map[string]any{"city": city})
		if err != nil || got != want {
			t.Fatalf("%v %s %s got %s, expected %s %v", id, chat, city, got, want, err)
		}
	}
	check(1, thread, "read", "Paris", "ask")
	g := spec.RememberedCall{Tool: "read", Binding: rules.binding(1, "read"), Thread: conversationScope(thread), Approval: "a", Arguments: systemDigest(map[string]any{"city": "Paris"})}
	r.Remembered = []spec.RememberedCall{g}
	check(1, thread, "read", "Paris", "allow")
	check(1, thread, "read", "Madrid", "ask")
	check(2, thread, "read", "Paris", "ask")
	rules.project = "another"
	check(1, thread, "read", "Paris", "ask")
	rules.project = ""
	check(1, talkThread("two"), "read", "Paris", "ask")
	check(1, thread, "change", "Paris", "ask")
	r.Remembered[0].Expires = time.Now().Add(-time.Second).Format(time.RFC3339)
	check(1, thread, "read", "Paris", "ask")
	r.Remembered[0] = g
	r.Conditions = []spec.ArgumentCheck{{Tool: "read", Argument: "city", Effect: "ask", Value: `"Paris"`}}
	check(1, thread, "read", "Paris", "ask")
	r.Conditions[0].Effect = "deny"
	check(1, thread, "read", "Paris", "deny")
	r.Conditions = nil
	p.Rules = []spec.PermissionRule{{Permission: "tool", Resource: "*", Effect: "ask"}, {Permission: "tool", Resource: "read", Effect: "allow"}}
	check(1, thread, "read", "Paris", "ask")
	p.Rules[0].Effect = "deny"
	check(1, thread, "read", "Paris", "deny")
	p.Rules = nil
	r.Mode = "cautious"
	check(1, thread, "read", "Rome", "allow")
	check(1, thread, "change", "Rome", "ask")
	r.Mode = "autonomous"
	check(1, thread, "change", "Rome", "allow")
}

func TestRememberedReadFollowsToolContract(t *testing.T) {
	app := &AppTemplate{Slug: "sample", BaseURL: "https://example.test", Tools: []AppToolDef{{Name: "read", Method: "GET", Path: "/one"}}}
	rules := connectionToolRules(1, "sample", app)
	rules.project = "p"
	g := spec.RememberedCall{Tool: "read", Approval: "approved", Binding: rules.binding(7, "read")}
	p := spec.PermissionSet{Default: "allow", Review: &spec.ToolReview{Mode: "learn", Remembered: []spec.RememberedCall{g}}}
	check := func(want string) {
		t.Helper()
		if got, err := rules.reviewEffect(p, 7, "main", "read", nil); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	check("allow")
	rules.crossProject = true
	check("ask")
	if rules.learn {
		t.Fatal("cross-project request was eligible")
	}
	rules.crossProject = false
	app.Tools[0].Path = "/two"
	check("ask")
}

func TestRememberManagedApp(t *testing.T) {
	s, pid, agent, call, calls, c := gatedApp(t, "{default: allow, review: {mode: learn}}")
	// Make the fixture's live catalog declare a read.
	st, err := s.store.systemCheckpoint(pid, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.Doc.Binding("desk", "crm")
	id, err := s.resolveSystemBinding(1, pid, b)
	if err != nil {
		t.Fatal(err)
	}
	app := s.installedApps.Get(id)
	app.Manifest.Provides.MCPTools[0].ReadOnly = true
	args := map[string]any{"number": 42}
	out := call("lookup", args)
	rows, err := s.store.ownerRequests(t.Context(), pid, "", agent.ID)
	if err != nil || len(rows) != 1 || !rows[0].Approval.Rememberable || calls() != 0 {
		t.Fatal(out, err, rows)
	}
	x := rows[0]
	change := accessEdit{AgentID: agent.ID, InstallID: id, Remember: &rememberEdit{ID: x.ID, Scope: "project"}, applyRemember: true}
	if _, err := s.accessDocument(pid, 1, st, []accessEdit{change}); err == nil {
		t.Fatal("remembered before a decision")
	}
	if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: x.ID, Decision: "approve"}, false); err != nil {
		t.Fatal(err)
	}
	change.Remember.Scope = "conversation"
	if _, err := s.accessDocument(pid, 1, st, []accessEdit{change}); err == nil {
		t.Fatal("main thread treated as conversation")
	}
	change.Remember.Scope = "project"
	change.Remember.AnyArguments = true
	if _, err := s.accessDocument(pid, 1, st, []accessEdit{change}); err == nil {
		t.Fatal("private app allowed a broad grant")
	}
	change.Remember.AnyArguments = false
	doc, err := s.accessDocument(pid, 1, st, []accessEdit{change})
	if err != nil {
		t.Fatal(err)
	}
	if preview, e := c.Diff(t.Context(), pid, spec.Request{Document: doc}); e != nil || len(preview.Problems) == 0 {
		t.Fatal("imported grant accepted", e)
	}
	target, e := spec.Parse([]byte(doc))
	if e != nil {
		t.Fatal(e)
	}
	plan := s.planSystem(t.Context(), pid, 1, st, target)
	if len(plan.Problems) > 0 {
		t.Fatal(plan.Problems)
	}
	if _, e = s.applySystem(t.Context(), pid, 1, st, plan, "Remember"); e != nil {
		t.Fatal(e)
	}
	checkHistory := func(want int64) {
		t.Helper()
		_, a, err := scanApproval(s.store.dbQueryRow("SELECT "+approvalColumns+" FROM system_approvals WHERE id=?", x.ID))
		if err != nil || a.RememberedCalls != want || (a.LastRememberedAt != "") != (want > 0) || a.UsedAt != "" || a.UsedSpanID != "" {
			t.Fatalf("want %d remembered calls and no one-time use, got %+v, %v", want, a, err)
		}
	}
	generation, err := s.accessGeneration(t.Context(), agent.ID, appToolRules(id, "crm", &app.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordRememberedCall(t.Context(), pid, agent.ID, generation, "other", x.ID); err == nil {
		t.Fatal("attributed a different tool to this approval")
	}
	checkHistory(0)
	for i := 1; i <= 2; i++ {
		if out := call("lookup", args); calls() != i {
			t.Fatal(out)
		}
	}
	checkHistory(2)
	if _, err := s.store.db.Exec("INSERT INTO users(id,email,password_hash,role) VALUES(2,'editor@local','hash','user')"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.AddProjectMember(pid, 2, ProjectEditor, 1); err != nil {
		t.Fatal(err)
	}
	owner := chatRequest(t, s, pid, agent.ID, 1, "approvals", "", "", 200)
	editor := chatRequest(t, s, pid, agent.ID, 2, "approvals", "", "", 200)
	if !strings.Contains(owner, `"remembered_calls":2`) || !strings.Contains(owner, "last_remembered_at") ||
		!strings.Contains(editor, x.ID) || strings.Contains(editor, "remembered_calls") || strings.Contains(editor, "last_remembered_at") {
		t.Fatal("only the owner should see subsequent activity under a grant")
	}
	if out := call("lookup", map[string]any{"number": 43}); calls() != 2 || !strings.Contains(out, "approval") {
		t.Fatal(out)
	}
	if _, err := s.accessDocument(pid, 1, st, []accessEdit{change}); err == nil {
		t.Fatal("stale approval accepted")
	}
	if e = s.store.savedPermissions(pid, map[string]*spec.Approval{x.ID: x.Approval}); e != nil || x.Approval.SavedPermission == nil || x.Approval.SavedPermission.AnyArguments || x.Approval.SavedPermission.Scope != "project" {
		t.Fatal("missing or incorrect saved permission", e)
	}
	st, e = s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	undo := accessEdit{AgentID: agent.ID, InstallID: id, Revoke: x.ID, Default: "allow"}
	if _, e = s.accessDocument(pid, 1, st, []accessEdit{undo}); e == nil {
		t.Fatal("mixed revoke accepted")
	}
	undo.Default = ""
	doc, e = s.accessDocument(pid, 1, st, []accessEdit{undo})
	if e != nil {
		t.Fatal(e)
	}
	target, e = spec.Parse([]byte(doc))
	if e != nil {
		t.Fatal(e)
	}
	plan = s.planSystem(t.Context(), pid, 1, st, target)
	if _, e = s.applySystem(t.Context(), pid, 1, st, plan, "Undo"); e != nil {
		t.Fatal(e)
	}
	if out := call("lookup", args); calls() != 2 || !strings.Contains(out, "approval") {
		t.Fatal(out)
	}
	if err := s.store.recordRememberedCall(t.Context(), pid, agent.ID, generation, "lookup", x.ID); err == nil {
		t.Fatal("recorded a call using a revoked generation")
	}
	checkHistory(2)
}

func TestReviewerDecisions(t *testing.T) {
	for _, choice := range []string{"approve", "reject", "escalate", "advice"} {
		t.Run(choice, func(t *testing.T) {
			s, pid, c := systemFixture(t)
			s.instanceSecret, s.appBus = "test-instance-secret-0123456789", NewAppEventBus()
			transport := &scriptedDelivery{}
			s.interactionDelivery = transport
			id, _, _ := installTestApp(t, s, pid, "crm")
			app := s.installedApps.Get(id)
			app.Manifest.Provides.MCPTools[0].ReadOnly = true
			if _, e := s.store.db.Exec("UPDATE app_installs SET manifest_json=? WHERE id=?", systemJSON(app.Manifest), id); e != nil {
				t.Fatal(e)
			}
			policy := `{default: allow, review: {mode: learn, reviewer: auditor, review_tool: lookup, advisory: ` + systemJSON(choice == "advice") + `}}`
			doc := strings.Replace(crmTeam, "INSTRUCTIONS", "Help", 1)
			doc = strings.Replace(doc, "  desk:", "  auditor: {name: Auditor, instructions: Review}\n  desk:", 1)
			doc = strings.Replace(doc, "capabilities: [crm]}", "capabilities: [crm], permissions: {crm: "+policy+"}}", 1)
			applyOffice(t, c, pid, doc)
			st, e := s.store.routingState(pid)
			if e != nil {
				t.Fatal(e)
			}
			desk, reviewer := st.Rows["desk"], st.Rows["auditor"]
			gate := func() error {
				return s.gateTool(t.Context(), desk.ID, "main", appToolRules(id, "crm", &app.Manifest), "lookup", map[string]any{"number": 3})
			}
			if err := gate(); err == nil {
				t.Fatal("initial call passed")
			}
			pending, err := s.store.ownerRequests(t.Context(), pid, "", desk.ID)
			if err != nil || len(pending) != 1 {
				t.Fatal(err, pending)
			}
			x := pending[0]
			if x.Approval.ReviewID != reviewer.ID {
				t.Fatal(x.Approval)
			}
			review := func(who *Agent, thread, decision string) error {
				_, e := s.reviewCall(t.Context(), pid, interactionActor{agent: who, thread: thread}, x.ID, decision, "Reviewed scope")
				return e
			}
			th := reviewThread(x.ID)
			if review(desk, th, "approve") == nil || review(reviewer, "main", "approve") == nil {
				t.Fatal("wrong identity or thread")
			}
			decision := choice
			if choice == "advice" {
				decision = "approve"
			}
			if err := review(reviewer, th, decision); err != nil {
				t.Fatal(err)
			}
			opposite := "reject"
			if decision == "reject" {
				opposite = "approve"
			}
			if review(reviewer, th, opposite) == nil {
				t.Fatal("conflicting decision")
			}
			resumptions := func() int {
				transport.mu.Lock()
				defer transport.mu.Unlock()
				return strings.Count(strings.Join(transport.calls, "\n"), approvedReadGuide)
			}
			if choice == "advice" || choice == "escalate" {
				if resumptions() != 0 {
					t.Fatal("recommendation prompted tool execution")
				}
				if gate() == nil {
					t.Fatal("advice authorized a call")
				}
				if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: x.ID, Decision: "approve"}, false); err != nil {
					t.Fatal(err)
				}
			}
			if n := resumptions(); choice == "reject" && n != 0 || choice != "reject" && n != 1 {
				t.Fatalf("unexpected instructions to resume an approved read: %d", n)
			}
			if ok := gate() == nil; ok != (choice != "reject") {
				t.Fatal("unexpected gate result", ok)
			}
			if gate() == nil {
				t.Fatal("second use passed")
			}
		})
	}
}

func TestManifestHumanApproval(t *testing.T) {
	s, pid, _, call, count, _ := gatedApp(t, "{default: allow}")
	st, err := s.store.routingState(pid)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.Doc.Binding("desk", "crm")
	id, err := s.resolveSystemBinding(1, pid, b)
	if err != nil {
		t.Fatal(err)
	}
	app := s.installedApps.Get(id)
	app.Manifest.Provides.MCPTools[1].HumanApproval = true
	args := map[string]any{"revision": 7}
	out := call("remove", args)
	rows, err := s.store.ownerRequests(t.Context(), pid, "", 0)
	if err != nil || count() != 0 || len(rows) != 1 || rows[0].Approval.Rememberable {
		t.Fatalf("%v %v %v", err, rows, out)
	}
	if _, err = s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: rows[0].ID, Decision: "approve"}, false); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("decision called the app")
	}
	call("remove", args)
	call("remove", args)
	if count() != 1 {
		t.Fatal("expected one forwarded app call", count())
	}
}

func TestPublicReadRemember(t *testing.T) {
	for _, kind := range []string{policyApp, policyConnection} {
		t.Run(kind, func(t *testing.T) {
			r := &spec.ToolReview{Mode: "learn"}
			p := spec.PermissionSet{Default: "allow", Review: r}
			tool := sdk.MCPToolSpec{Name: "read", ReadOnly: true, PublicRead: true}
			rules := toolRules{kind: kind, id: 44, project: "p", review: r, tools: []sdk.MCPToolSpec{tool}}
			actor := interactionActor{agent: &Agent{ID: 1}, thread: talkThread("one")}
			check := func(thread, want string, remember, anyArgs bool) spec.Approval {
				t.Helper()
				effect, e := rules.reviewEffect(p, 1, thread, "read", map[string]any{"city": "Berlin"})
				a := spec.Approval{Tool: "read", ReadOnly: rules.tools[0].ReadOnly}
				if effect == "ask" {
					rules.describeReview(nil, "p", actor, &a)
				}
				if effect != want || e != nil || a.Rememberable != remember || a.AllowAnyArguments != anyArgs {
					t.Fatalf("got %s %+v %v", effect, a, e)
				}
				return a
			}
			a := check(actor.thread, "ask", true, true)
			r.Remembered = []spec.RememberedCall{{Approval: "x", Tool: "read", Binding: publicBinding(a.Binding), Thread: a.ThreadScope}}
			check(actor.thread, "allow", false, false)
			check(talkThread("two"), "ask", true, true)
			rules.tools[0].PublicRead = false
			check(actor.thread, "ask", true, false)
			rules.tools[0] = tool
			rules.tools[0].HumanApproval = true
			check(actor.thread, "ask", false, false)
			rules.tools[0] = tool
			rules.tools[0].ReadOnly = false
			check(actor.thread, "ask", false, false)
			rules.tools[0] = tool
			p.Rules = []spec.PermissionRule{{Permission: "tool", Resource: "*", Effect: "ask"}}
			check(actor.thread, "ask", false, false)
			p.Rules[0].Effect = "deny"
			check(actor.thread, "deny", false, false)
		})
	}
}

func TestPendingApprovalBeforePublicRead(t *testing.T) {
	s, pid, agent, call, calls, _ := gatedApp(t, "{default: allow, review: {mode: learn}}")
	st, err := s.store.systemCheckpoint(pid, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.Doc.Binding("desk", "crm")
	id, err := s.resolveSystemBinding(1, pid, b)
	if err != nil {
		t.Fatal(err)
	}
	app := s.installedApps.Get(id)
	tool := &app.Manifest.Provides.MCPTools[0]
	tool.ReadOnly = true
	call("lookup", map[string]any{"number": 42})
	rows, err := s.store.ownerRequests(t.Context(), pid, "", agent.ID)
	if err != nil || len(rows) != 1 {
		t.Fatal(err, rows)
	}
	x := rows[0]
	if x.Approval.AllowAnyArguments || !x.Approval.Rememberable {
		t.Fatal("expected legacy exact scope")
	}
	update := func() {
		t.Helper()
		if _, err := s.store.db.Exec("UPDATE app_installs SET manifest_json=? WHERE id=?", systemJSON(app.Manifest), id); err != nil {
			t.Fatal(err)
		}
	}
	tool.PublicRead = true
	update()
	x.Approval.Status = spec.ApprovalWaiting
	if e := s.decisionAccess(pid, 1, []spec.Interaction{x.Interaction}); e != nil || !x.Approval.AllowAnyArguments {
		t.Fatal("pending public lookup remained exact", e)
	}
	change := accessEdit{AgentID: agent.ID, InstallID: id, Remember: &rememberEdit{ID: x.ID, Scope: "project", AnyArguments: true}}
	if _, e := s.accessDocument(pid, 1, st, []accessEdit{change}); e != nil {
		t.Fatal(e)
	}
	if _, e := s.answerOwner(t.Context(), pid, interactionActor{user: 1}, spec.Answer{ID: x.ID, Decision: "approve"}, false); e != nil {
		t.Fatal(e)
	}
	change.applyRemember = true
	if _, e := s.accessDocument(pid, 1, st, []accessEdit{change}); e != nil {
		t.Fatal(e)
	}
	tool.PublicRead = false
	update()
	if _, e := s.accessDocument(pid, 1, st, []accessEdit{change}); e == nil {
		t.Fatal("private tool accepted broad scope")
	}
	tool.PublicRead = true
	tool.Requires = "changed"
	update()
	if _, e := s.accessDocument(pid, 1, st, []accessEdit{change}); e == nil {
		t.Fatal("changed tool accepted stale scope")
	}
	if calls() != 0 {
		t.Fatal("decision executed the tool")
	}
}
