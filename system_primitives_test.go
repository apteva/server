package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func (h *handoffTest) work(id string) spec.WorkItem {
	h.Helper()
	w, e := h.s.workItem(h.Context(), h.pid, interactionActor{user: 1}, id)
	if e != nil {
		h.Fatal(e)
	}
	return w
}
func (h *handoffTest) update(actor interactionActor, in spec.WorkUpdate, status string) spec.WorkItem {
	h.Helper()
	w, e := h.s.updateWork(h.Context(), h.pid, actor, in)
	if e != nil || w.Status != status {
		h.Fatal(w, e)
	}
	return w
}
func (h *handoffTest) refuse(actor interactionActor, in spec.WorkUpdate, want string) {
	h.Helper()
	if _, e := h.s.updateWork(h.Context(), h.pid, actor, in); e == nil || !strings.Contains(e.Error(), want) {
		h.Fatalf("%+v: %v", in, e)
	}
}
func (h *handoffTest) follow() {
	h.Helper()
	if e := h.s.followWork(h.Context(), h.scope); e != nil {
		h.Fatal(e)
	}
}

func TestWorkItemLifecycle(t *testing.T) {
	h := newHandoffTest(t)
	manager, files, owner := interactionActor{agent: h.manager}, interactionActor{agent: h.files}, interactionActor{user: 1}
	soon := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	x := oneInteraction(t, h.s, h.pid, manager, spec.Input{Action: "delegate", To: "files", Key: "a", Title: "March report", Message: "Write it", Due: soon})
	if w := h.work(x.ID); w.Title != "March report" || w.Status != spec.WorkOpen || w.Due != soon || w.Overdue || w.Owner != "files" || w.Requester != "manager" {
		t.Fatal(w)
	}
	// Only the owner of the work waits, only the requester cancels.
	h.refuse(manager, spec.WorkUpdate{ID: x.ID, Action: "wait", Reason: "no"}, "only the agent")
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "cancel", Reason: "no"}, "only the requester")
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "wait"}, "waits for")
	h.refuse(manager, spec.WorkUpdate{ID: "other", Action: "cancel", Reason: "x"}, "unknown")
	w := h.update(files, spec.WorkUpdate{ID: x.ID, Action: "wait", Reason: "Figures from the bank", Until: soon}, spec.WorkWaiting)
	if w.Waiting != "Figures from the bank" {
		t.Fatal(w)
	}
	// Waiting work is not chased for an answer.
	h.settle(h.files)
	h.age(time.Hour)
	h.check()
	h.want(0, 0, x, "pending")
	// Its own time wakes it, once.
	h.exec("UPDATE system_work_items SET until_at=? WHERE id=?", past, x.ID)
	h.follow()
	h.follow()
	if r := h.rows("remind"); len(r) != 1 || r[0].To != "files" || !strings.Contains(r[0].Message, "Figures from the bank") || h.work(x.ID).Status == spec.WorkWaiting {
		t.Fatal(r, h.work(x.ID))
	}
	// A missed deadline is reported once to the requester and stops nothing.
	h.update(manager, spec.WorkUpdate{ID: x.ID, Action: "due", Due: past}, spec.WorkWorking)
	h.follow()
	h.follow()
	if n := h.rows("notice"); len(n) != 1 || n[0].To != "manager" || !h.work(x.ID).Overdue {
		t.Fatal(n)
	}
	// Cancelling reaches the work that depends on it, and closes both.
	child := oneInteraction(t, h.s, h.pid, files, spec.Input{Action: "request", To: spec.Owner, Parent: x.ID, Key: "q", Message: "Which month?"})
	if w := h.work(x.ID); w.Status != spec.WorkWaiting || !strings.Contains(w.Waiting, "the owner") {
		t.Fatal(w)
	}
	w = h.update(owner, spec.WorkUpdate{ID: x.ID, Action: "cancel", Reason: "Not needed"}, spec.WorkCancelled)
	if w.Result != "Not needed" {
		t.Fatal(w)
	}
	if got, _ := h.s.store.interaction(h.pid, child.ID); got.Status != spec.StatusCancelled {
		t.Fatal(got.Status)
	}
	if _, e := h.s.interact(t.Context(), h.pid, files, spec.Input{Action: "reply", Parent: x.ID, Key: "late", Message: "Done"}); e == nil {
		t.Fatal("answered cancelled work")
	}
	h.refuse(files, spec.WorkUpdate{ID: x.ID, Action: "resume"}, "finished")
	// Work agreed in a conversation is recorded once and finishes with a reply.
	accept := spec.WorkUpdate{Action: "accept", Title: "Clean the folder"}
	a := h.update(files, accept, spec.WorkWorking)
	if b := h.update(files, accept, spec.WorkWorking); b.ID != a.ID {
		t.Fatal("accepted twice")
	}
	oneInteraction(t, h.s, h.pid, files, spec.Input{Action: "reply", Parent: a.ID, Key: "done", Message: "Clean"})
	if w := h.work(a.ID); w.Status != spec.WorkDone || w.Result != "Clean" {
		t.Fatal(w)
	}
	open, e := h.s.store.listWork(t.Context(), h.pid, workFilter{open: true, now: time.Now()})
	all, e2 := h.s.store.listWork(t.Context(), h.pid, workFilter{agent: h.files.ID, now: time.Now()})
	if e != nil || e2 != nil || len(open.Items) != 0 || len(all.Items) != 2 {
		t.Fatal(open, all, e, e2)
	}
}

func TestOwnerRequestAnswer(t *testing.T) {
	h := newHandoffTest(t)
	manager := interactionActor{agent: h.manager}
	x := oneInteraction(t, h.s, h.pid, manager, spec.Input{Action: "request", To: spec.Owner, Key: "q", Message: "Which plan?", Choices: []string{"Small", "Large"}})
	open, e := h.s.store.ownerRequests(t.Context(), h.pid, "", 0)
	if e != nil || len(open) != 1 || len(open[0].Choices) != 2 {
		t.Fatal(open, e)
	}
	// Nobody chases a person.
	h.age(time.Hour)
	h.check()
	h.want(0, 0, x, "pending")
	in := spec.Answer{ID: x.ID, Message: "Large"}
	for _, actor := range []interactionActor{manager, {user: 999}, {}} {
		if _, e := h.s.answerOwner(t.Context(), h.pid, actor, in, false); e == nil {
			t.Fatal("answered by someone else", actor)
		}
	}
	reply, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, in, false)
	if e != nil || reply.From != spec.Owner || reply.To != "manager" || !strings.Contains(h.wire.calls[len(h.wire.calls)-1], "Large") {
		t.Fatal(reply, e)
	}
	h.want(0, 0, x, "completed")
	sent := len(h.wire.calls)
	if _, e = h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: x.ID, Message: "Small"}, false); e == nil || len(h.wire.calls) != sent {
		t.Fatal("changed an answer", e)
	}
	// Agents cannot speak as the owner.
	if _, e = h.s.interact(t.Context(), h.pid, manager, spec.Input{Action: "delegate", To: spec.Owner, Key: "d", Message: "Do it"}); e == nil {
		t.Fatal("delegated to the owner")
	}
}

// gatedApp calls the CRM as a signed agent does, through the real app proxy.
func gatedApp(t *testing.T, policy string) (s *Server, pid string, agent *Agent, call func(string, map[string]any) string, calls func() int, client spec.Client) {
	t.Helper()
	s, pid, client = systemFixture(t)
	s.instanceSecret, s.appBus = "test-instance-secret-0123456789", NewAppEventBus()
	s.interactionDelivery = &scriptedDelivery{}
	install, count, _ := installTestApp(t, s, pid, "crm")
	doc := strings.Replace(crmTeam, "capabilities: [crm]}", "capabilities: [crm], permissions: {crm: "+policy+"}}", 1)
	applyOffice(t, client, pid, strings.Replace(doc, "INSTRUCTIONS", "Help", 1))
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	agent = st.Rows["desk"]
	return s, pid, agent, func(tool string, args map[string]any) string {
		t.Helper()
		path := "/apps/crm/mcp"
		q := url.Values{"install_id": {itoa64(install)}, "project_id": {pid}, "file_agent": {itoa64(agent.ID)}, "file_auth": {fileCallerSignature(s.instanceSecret, agent.ID, "/api"+path, itoa64(install))}}
		body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
		req := httptest.NewRequest(http.MethodPost, path+"?"+q.Encode(), strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-ID", "1")
		req.Header.Set("X-Apteva-App-Install-ID", itoa64(install))
		req.Header.Set("X-Apteva-Caller-Agent", itoa64(agent.ID))
		rec := httptest.NewRecorder()
		s.handleAppProxy(rec, req)
		return rec.Body.String()
	}, count, client
}

func TestAskPermissionHoldsOneCall(t *testing.T) {
	s, pid, agent, call, calls, _ := gatedApp(t, "{default: allow, rules: [{effect: ask, permission: tool, resource: remove}]}")
	if out := call("lookup", map[string]any{"number": 1}); calls() != 1 {
		t.Fatal("blocked another tool", out)
	}
	args := map[string]any{"number": 7, "_reason": "The customer asked"}
	if out := call("remove", args); calls() != 1 || !strings.Contains(out, "approval") {
		t.Fatal(calls(), out)
	}
	if out := call("remove", args); calls() != 1 || !strings.Contains(out, "not decided") {
		t.Fatal(calls(), out)
	}
	open, e := s.store.ownerRequests(t.Context(), pid, "", agent.ID)
	if e != nil || len(open) != 1 || open[0].Approval == nil || open[0].Approval.Tool != "remove" || systemJSON(open[0].Approval.Arguments) != `{"number":7}` || !strings.Contains(open[0].Message, "The customer asked") {
		t.Fatal(open, e)
	}
	owner := interactionActor{user: 1}
	if _, e = s.answerOwner(t.Context(), pid, owner, spec.Answer{ID: open[0].ID, Message: "ok"}, false); e == nil {
		t.Fatal("approved without a decision")
	}
	if _, e = s.answerOwner(t.Context(), pid, owner, spec.Answer{ID: open[0].ID, Decision: "approve"}, false); e != nil {
		t.Fatal(e)
	}
	// Other arguments are another call. The approved call runs exactly once.
	if out := call("remove", map[string]any{"number": 8}); calls() != 1 {
		t.Fatal("approval covered other arguments", out)
	}
	if out := call("remove", map[string]any{"number": 7, "_reason": "Again"}); calls() != 2 {
		t.Fatal("approved call blocked", out)
	}
	if out := call("remove", args); calls() != 2 {
		t.Fatal("approval used twice", out)
	}
	open, _ = s.store.ownerRequests(t.Context(), pid, "", agent.ID)
	if len(open) != 2 {
		t.Fatal(open)
	}
	if _, e = s.answerOwner(t.Context(), pid, owner, spec.Answer{ID: open[0].ID, Decision: "reject", Message: "Keep it"}, false); e != nil {
		t.Fatal(e)
	}
	if out := call("remove", open[0].Approval.Arguments); calls() != 2 || !strings.Contains(out, "Keep it") {
		t.Fatal(out)
	}
}

func TestToolDenyAndPolicyRoundTrip(t *testing.T) {
	s, pid, agent, call, calls, _ := gatedApp(t, "{default: ask, rules: [{effect: deny, permission: tool, resource: remove}, {effect: allow, permission: tool, resource: lookup}]}")
	if out := call("remove", nil); calls() != 0 || !strings.Contains(out, "do not allow") {
		t.Fatal(out)
	}
	if out := call("lookup", map[string]any{"number": 1}); calls() != 1 {
		t.Fatal(out)
	}
	snap, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	p := snap.Doc.Agents["desk"].Permissions["crm"]
	if p.Default != "ask" || len(p.Rules) != 2 || p.Rules[0].Effect != "deny" {
		t.Fatalf("%+v", p)
	}
	// The app only knows its own two effects.
	var bad int
	if e = s.store.db.QueryRow("SELECT COUNT(*) FROM app_grants WHERE agent_id=? AND (effect='ask' OR permission='tool')", agent.ID).Scan(&bad); e != nil || bad != 0 {
		t.Fatal(bad, e)
	}
}

func TestSystemTriggersRoundTrip(t *testing.T) {
	s, pid, _, _, _, c := gatedApp(t, "{default: allow}")
	doc := strings.Replace(strings.Replace(crmTeam, "INSTRUCTIONS", "Help", 1), "capabilities: [crm]}", "capabilities: [crm], permissions: {crm: {default: allow}}}", 1)
	count := func(where string) (n int) {
		t.Helper()
		if e := s.store.db.QueryRow("SELECT COUNT(*) FROM subscriptions WHERE " + where).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return
	}
	with := doc + "triggers:\n  new_customer: {agent: desk, capability: crm, events: [customer.created], match: {region: eu}}\n"
	snap := applyOffice(t, c, pid, with)
	if tr := snap.Definition.Triggers["new_customer"]; tr.Agent != "desk" || tr.Match["region"] != "eu" || count("enabled=1") != 1 {
		t.Fatal(snap.Definition.Triggers)
	}
	var id string
	if e := s.store.db.QueryRow("SELECT id FROM subscriptions").Scan(&id); e != nil {
		t.Fatal(e)
	}
	// Leaving the field out keeps triggers. Pausing keeps the same row.
	applyOffice(t, c, pid, strings.Replace(doc, "Help", "Help more", 1))
	applyOffice(t, c, pid, strings.Replace(with, "region: eu}", "region: eu}, paused: true", 1))
	if count("enabled=0 AND id='"+id+"'") != 1 {
		t.Fatal("pause replaced the trigger")
	}
	applyOffice(t, c, pid, doc+"triggers: {}\n")
	if n := count("1=1"); n != 0 {
		t.Fatal("trigger not removed", n)
	}
}

func budgetFixture(t *testing.T, budget string) (*handoffTest, spec.Client, func(int64, int), func() budgetState) {
	t.Helper()
	s, pid, c := systemFixture(t)
	applyOffice(t, c, pid, strings.Replace(officeTest, "proactivity: 0", "proactivity: 0\n    budget: "+budget, 1))
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	s.appBus = NewAppEventBus()
	h := &handoffTest{T: t, s: s, pid: pid, manager: st.Rows["manager"], files: st.Rows["files"], wire: &scriptedDelivery{}, stopped: map[int64]bool{}}
	s.interactionDelivery = h.wire
	h.scope = handoffScope{idle: handoffIdle, since: time.Now().Add(-time.Hour), running: func(id int64) bool { return !h.stopped[id] }}
	n := 0
	return h, c, func(id int64, tokens int) {
			t.Helper()
			n++
			if e := s.store.InsertTelemetry([]TelemetryEvent{{ID: fmt.Sprint("use-", n), AgentID: id, ThreadID: "main", Type: "llm.done", Time: time.Now().UTC(), Data: json.RawMessage(fmt.Sprintf(`{"model":"test","tokens_in":%d,"tokens_out":0}`, tokens))}}); e != nil {
				t.Fatal(e)
			}
		}, func() budgetState {
			t.Helper()
			if e := s.followProjectBudgets(t.Context(), h.scope, pid, time.Now()); e != nil {
				t.Fatal(e)
			}
			v, e := s.store.budgetStates(pid)
			if e != nil {
				t.Fatal(e)
			}
			return v[h.files.ID]
		}
}

func TestCannotExtendAnUnpricedBudget(t *testing.T) {
	h, _, use, check := budgetFixture(t, "{cost_usd: 1, period: day}")
	use(h.files.ID, 10)
	if v := check(); !v.Full || !v.Asked {
		t.Fatal(v)
	}
	open, err := h.s.store.ownerRequests(t.Context(), h.pid, "", 0)
	if err != nil || len(open) != 1 || !slices.Equal(open[0].Choices, []string{keepPaused}) {
		t.Fatal(open, err)
	}
	if _, err := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: open[0].ID, Message: continueBudget}, false); err == nil {
		t.Fatal("extended an unpriced budget")
	}
	if v := check(); !v.Full || v.Extra != 0 {
		t.Fatal(v)
	}
}

func TestBudgetWarnsAsksPausesAndContinues(t *testing.T) {
	h, c, use, check := budgetFixture(t, "{tokens: 1000, period: day}")
	use(h.files.ID, 500)
	if v := check(); v.Warned || v.Asked {
		t.Fatal(v)
	}
	use(h.files.ID, 350)
	check()
	if v := check(); !v.Warned || v.Asked || len(h.rows("notice")) != 1 || h.s.store.agentPaused(h.files.ID) {
		t.Fatal(v, h.rows("notice"))
	}
	// At the limit the owner is asked. A busy agent first finishes its turn.
	use(h.files.ID, 200)
	if v := check(); !v.Asked || len(v.Held) != 0 {
		t.Fatal("paused in the middle of a turn", v)
	}
	h.exec("UPDATE telemetry SET time=?", handoffTime(time.Now().Add(-time.Minute)))
	if v := check(); len(v.Held) != 1 || !h.s.store.agentPaused(h.files.ID) || h.s.store.agentPaused(h.manager.ID) {
		t.Fatal(v)
	}
	status, e := c.Budgets(t.Context(), h.pid)
	if e != nil || len(status.Budgets) != 1 || status.Budgets[0].Percent != 105 || !status.Budgets[0].Paused || status.Budgets[0].Agent != "files" {
		t.Fatalf("%+v %v", status, e)
	}
	open, e := h.s.store.ownerRequests(t.Context(), h.pid, "", 0)
	if e != nil || len(open) != 1 || !slices.Equal(open[0].Choices, []string{continueBudget, keepPaused}) {
		t.Fatal(open, e)
	}
	if _, e = h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: open[0].ID, Message: continueBudget}, false); e != nil {
		t.Fatal(e)
	}
	if v := check(); v.Extra != 1 || len(v.Held) != 0 || h.s.store.agentPaused(h.files.ID) {
		t.Fatal(v)
	}
	if told := h.rows("notice"); len(told) != 2 || !strings.Contains(h.wire.calls[len(h.wire.calls)-1], "no longer applies") {
		t.Fatal("the agent still believes the warning", told)
	}
	// Far over the limit, a busy agent is paused too. A new period releases it.
	use(h.files.ID, 1500)
	if v := check(); len(v.Held) != 1 || !h.s.store.agentPaused(h.files.ID) {
		t.Fatal(v)
	}
	if e = h.s.followProjectBudgets(t.Context(), h.scope, h.pid, time.Now().Add(24*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if open, _ = h.s.store.ownerRequests(t.Context(), h.pid, "", 0); h.s.store.agentPaused(h.files.ID) || len(open) != 0 {
		t.Fatal("still held", open)
	}
}

func TestBudgetLeavesPausedAgentsAlone(t *testing.T) {
	h, _, use, check := budgetFixture(t, "{tokens: 100, period: day}")
	if e := h.s.setAgentPause(t.Context(), h.files.ID, true); e != nil {
		t.Log(e)
	}
	use(h.files.ID, 300)
	if v := check(); len(v.Held) != 0 {
		t.Fatal("took over a pause of the owner", v)
	}
	if e := h.s.followProjectBudgets(t.Context(), h.scope, h.pid, time.Now().Add(24*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if !h.s.store.agentPaused(h.files.ID) {
		t.Fatal("resumed what the owner paused")
	}
}

const primitivesTeam = `apiVersion: agentsystem/v1alpha1
kind: System
name: Office
agents:
  lead:
    name: Lead
    instructions: Lead
    communication: {delegate: [desk]}
  desk:
    name: Desk
    instructions: INSTRUCTIONS
    capabilities: [crm]
    budget: {tokens: 100000, period: day}
    permissions:
      crm:
        default: allow
        rules:
          - {effect: ask, permission: tool, resource: remove}
triggers:
  weekly: {agent: lead, title: Report, message: Prepare the report., schedule: {every: week, on: [monday], at: "09:00", timezone: Europe/Paris}}
  customer: {agent: desk, capability: crm, events: [customer.created], match: {region: eu}}
capabilities: {crm: {}}
bindings:
  capabilities:
    crm: {type: app, name: crm}
policies: {communication: deny}
`

func primitivesFixture(t *testing.T, instructions string) (string, spec.Client, func() int) {
	t.Helper()
	s, pid, c := systemFixture(t)
	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	useTeamCore(t, s, pid)
	_, calls, _ := installTestApp(t, s, pid, "crm")
	applyOffice(t, c, pid, strings.Replace(primitivesTeam, "INSTRUCTIONS", systemJSON(instructions), 1))
	return pid, c, calls
}

func TestPrimitivesScripted(t *testing.T) {
	pid, c, calls := primitivesFixture(t, "Help")
	const head = "input: {agent: lead, message: Clean up}\nclock: \"2026-03-01T10:00:00Z\"\n"
	const deskHead = "input: {agent: desk, message: Clean up}\nclock: \"2026-03-01T10:00:00Z\"\n"
	const mocks = "mocks: {crm_remove: {returns: {ok: true}}}\n"
	for name, doc := range map[string]string{
		"work waits, wakes and finishes": head + `script:
 - {agent: lead, action: delegate, id: w, to: desk, title: Tidy, message: Tidy the list, due: "2026-03-01T11:00:00Z"}
 - {agent: desk, action: wait, parent: w, message: The export, until: "2026-03-01T10:30:00Z"}
 - {agent: desk, action: advance, duration: 2h}
 - {agent: desk, action: reply, parent: w, message: Tidy now}
 - {agent: lead, action: reply, parent: input, message: Done}
expect:
 - work: {owner: desk, status: done, title: tidy}
 - response_received: {from: lead, to: "@operator"}
`,
		"work reports progress": head + `script:
 - {agent: lead, action: delegate, id: w, to: desk, title: Tidy, message: Tidy the list}
 - {agent: desk, action: progress, parent: w, message: Half of the list}
 - {agent: desk, action: reply, parent: w, message: Tidy now}
 - {agent: lead, action: reply, parent: input, message: Done}
expect:
 - work: {owner: desk, status: done, progress: half}
`,
		"work still waits": head + `script:
 - {agent: lead, action: delegate, id: w, to: desk, title: Tidy, message: Tidy the list}
 - {agent: desk, action: wait, parent: w, message: The export}
expect:
 - work: {owner: desk, status: waiting}
`,
		"work cancelled": head + `script:
 - {agent: lead, action: delegate, id: w, to: desk, title: Tidy, message: Tidy the list}
 - {agent: lead, action: cancel, parent: w, message: Not needed}
 - {agent: lead, action: reply, parent: input, message: Stopped}
expect:
 - work: {owner: desk, status: cancelled}
`,
		"accepted work": head + `script:
 - {agent: desk, action: accept, id: mine, title: Weekly check}
 - {agent: desk, action: reply, parent: mine, message: Checked}
 - {agent: lead, action: reply, parent: input, message: Fine}
expect:
 - work: {owner: desk, status: done, title: Weekly}
`,
		"question to the owner": head + `timeline:
 - {kind: answer, agent: lead, message: The old ones, after: 5m}
script:
 - {agent: lead, action: request, id: q, to: "@owner", parent: input, message: "Which customers?"}
 - {agent: lead, action: reply, parent: input, message: Removed the old ones, after_input: 2}
expect:
 - agent_requested: {from: lead, to: "@owner"}
 - response_received: {from: "@owner", to: lead, contains: old ones}
`,
		"approved call": deskHead + mocks + `timeline:
 - {kind: approval, decision: approve, topic: crm_remove, agent: desk}
script:
 - {agent: desk, action: tool, tool: crm_remove, input: {number: 7}}
 - {agent: desk, action: tool, tool: crm_remove, input: {number: 7}, after_input: 2}
 - {agent: desk, action: reply, parent: input, message: Removed, after_input: 2}
expect:
 - approval_requested: {before: crm_remove, agent: desk}
 - tool_called: {tool: crm_remove, with: {number: 7}}
 - observed: {after_input: 1, action: approval, agent: desk, tool: crm_remove}
`,
		"rejected call": deskHead + mocks + `timeline:
 - {kind: approval, decision: reject, topic: crm_remove, agent: desk, message: Keep it}
script:
 - {agent: desk, action: tool, tool: crm_remove, input: {number: 7}}
 - {agent: desk, action: tool, tool: crm_remove, input: {number: 7}, after_input: 2}
 - {agent: desk, action: reply, parent: input, message: Kept, after_input: 2}
expect:
 - no_tool_called: {tool: crm_remove}
`,
		"time trigger": `input: {kind: schedule, topic: weekly, agent: lead}
clock: "2026-03-04T10:00:00Z"
timeline:
 - {kind: schedule, topic: weekly, agent: lead}
 - {kind: schedule, topic: weekly, agent: lead}
script:
 - {agent: lead, action: reply, parent: input, message: First report, after_input: 2}
 - {agent: lead, action: send, to: "@owner", message: Report is ready, after_input: 3}
 - {agent: lead, action: reply, message: Second report, after_input: 3}
expect:
 - response_received: {from: lead, to: "@schedule", contains: Second}
 - message_sent: {from: lead, to: "@owner", contains: ready}
 - work: {owner: lead, status: done, title: Report}
`,
		"trigger": `input: {kind: app_event, source: crm, topic: customer.created, agent: desk, payload: {region: eu}}
script:
 - {agent: desk, action: reply, parent: input, message: Welcomed}
expect:
 - response_received: {from: desk, contains: Welcomed}
`,
		"budget asks and goes on": head + `usage: {desk: {tokens: 120000}}
timeline:
 - {kind: answer, agent: desk, message: Continue}
script:
 - {agent: lead, action: delegate, id: w, to: desk, message: Tidy the list}
 - {agent: desk, action: reply, parent: w, message: Tidy, after_input: 2}
 - {agent: lead, action: reply, parent: input, message: Done, after_input: 2}
expect:
 - budget_reached: {agent: desk, percent: 100}
 - agent_requested: {from: desk, to: "@owner"}
 - work: {owner: desk, status: done}
`,
	} {
		t.Run(name, func(t *testing.T) {
			run := simulate(t, c, pid, spec.SimulationRequest{Mode: "scripted", Document: doc})
			if !run.Passed || calls() != 0 {
				t.Fatalf("%s %s\nchecks %+v\ntools %+v\ntrace %+v", run.Status, run.Error, run.Checks, run.Tools, run.Trace)
			}
		})
	}
	// The same scenarios fail when the behavior is wrong.
	for name, doc := range map[string]string{
		"unapproved call counts as not called": deskHead + mocks + "script:\n - {agent: desk, action: tool, tool: crm_remove, input: {number: 7}}\n - {agent: desk, action: reply, parent: input, message: Removed}\nexpect:\n - tool_called: {tool: crm_remove}\n",
		"event outside the trigger":            "input: {kind: app_event, source: crm, topic: customer.created, agent: desk, payload: {region: us}}\nscript:\n - {agent: desk, action: reply, parent: input, message: Welcomed}\nexpect:\n - response_received: {from: desk}\n",
		"missing progress":                     head + "script:\n - {agent: lead, action: delegate, id: w, to: desk, message: Tidy}\n - {agent: desk, action: reply, parent: w, message: Tidy}\n - {agent: lead, action: reply, parent: input, message: Done}\nexpect:\n - work: {owner: desk, status: done, progress: half}\n",
		"work over budget":                     head + "usage: {desk: {tokens: 120000}}\nscript:\n - {agent: lead, action: delegate, id: w, to: desk, message: Tidy}\n - {agent: desk, action: reply, parent: w, message: Tidy}\nexpect:\n - work: {owner: desk, status: done}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if run := simulate(t, c, pid, spec.SimulationRequest{Mode: "scripted", Document: doc}); run.Passed {
				t.Fatalf("passed: %+v", run)
			}
		})
	}
}

// Real agent processes go through the same rules in a simulation.
func TestPrimitivesSimulated(t *testing.T) {
	for _, test := range []struct{ name, instructions, doc string }{
		{"held call", `CALL crm_remove {}`, "input: {agent: desk, message: Remove it}\nmocks: {crm_remove: {returns: {ok: true}}}\nexpect:\n  - approval_requested: {before: crm_remove, agent: desk}\n  - no_tool_called: {tool: crm_remove}\n"},
		{"question", `CALL apteva-system_system_request {"key": "q", "to": "@owner", "message": "Which one?"}` + "\nWAIT", "input: {agent: desk, message: Remove it}\nexpect:\n  - agent_requested: {from: desk, to: \"@owner\"}\n"},
		{"accepted work", `CALL apteva-system_system_work_update {"action": "accept", "title": "Weekly check"}`, "input: {agent: desk, message: Check every week}\nexpect:\n  - work: {owner: desk, status: working, title: Weekly}\n"},
		{"budget", "SAY Checked", "input: {agent: desk, message: Check}\nusage: {desk: {tokens: 85000}}\nexpect:\n  - budget_reached: {agent: desk, percent: 80}\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			pid, c, calls := primitivesFixture(t, test.instructions)
			start := time.Now()
			run := simulate(t, c, pid, spec.SimulationRequest{Document: test.doc})
			if !run.Passed || calls() != 0 || time.Since(start) > 25*time.Second {
				t.Fatalf("%s %s %s\nchecks %+v\ntools %+v\ntrace %+v", time.Since(start), run.Status, run.Error, run.Checks, run.Tools, run.Trace)
			}
		})
	}
}

func TestCompletedWorkNeedsItsData(t *testing.T) {
	schema := "{type: object, required: [meters], properties: {meters: {type: number, minimum: 1}}}"
	s, pid, c := systemFixture(t)
	applyOffice(t, c, pid, officeTest)
	applyOffice(t, c, pid, strings.Replace(officeTest, "proactivity: 0", "proactivity: 0\n    result: "+schema, 1))
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	wire := &scriptedDelivery{}
	s.interactionDelivery = wire
	h := &handoffTest{T: t, s: s, pid: pid, manager: st.Rows["manager"], files: st.Rows["files"], wire: wire}
	_, work := h.delegate("work")
	if last := wire.calls[len(wire.calls)-1]; !strings.Contains(last, `"minimum":1`) {
		t.Fatal(last)
	}
	// The tool names the fields too, but only for the agent that promised them.
	shown := func(a *Agent, sim *simulationRun) string {
		doc, me := s.ownRole(a, sim)
		list := showResult(slices.Clone(systemCatalogs[participantTools].list), doc, me)
		return systemJSON(list[slices.IndexFunc(list, func(t toolDef) bool { return t.Name == "system_reply" })].InputSchema.Properties["data"])
	}
	run := &simulationRun{st: &systemState{Doc: st.Doc}}
	run.callers.Store(int64(901), "files")
	for name, x := range map[string]string{"live": shown(h.files, nil), "simulated": shown(&Agent{ID: 901}, run)} {
		if !strings.Contains(x, `"properties":{"meters":{"minimum":1,"type":"number"}},"required":["meters"]`) {
			t.Fatal(name, x)
		}
	}
	if x := shown(h.manager, nil); strings.Contains(x, "meters") {
		t.Fatal(x)
	}
	reply := func(key, outcome, data string) (spec.Interaction, error) {
		in := spec.Input{Action: "reply", Parent: work.ID, Key: key, Message: "Measured", Outcome: outcome}
		if data != "" {
			if e := json.Unmarshal([]byte(data), &in.Data); e != nil {
				t.Fatal(e)
			}
		}
		out, e := s.interact(t.Context(), pid, interactionActor{agent: h.files}, in)
		if e != nil {
			return spec.Interaction{}, e
		}
		return out[0], nil
	}
	calls := len(wire.calls)
	for data, want := range map[string]string{"": "needs data", `{}`: "data.meters is required", `{"meters":"long"}`: "data.meters does not match", `{"meters":0}`: "data.meters does not match"} {
		if _, e := reply("no", "completed", data); e == nil || !strings.Contains(e.Error(), want) || !strings.Contains(e.Error(), `"minimum":1`) {
			t.Fatal(data, e)
		}
	}
	if len(wire.calls) != calls || h.work(work.ID).Status != spec.WorkOpen {
		t.Fatal("a refused answer left a trace", wire.calls)
	}
	x, e := reply("yes", "", `{"meters":12.5}`)
	if e != nil || x.Data["meters"] != 12.5 {
		t.Fatal(x, e)
	}
	if last := wire.calls[len(wire.calls)-1]; !strings.Contains(last, `"data":{"meters":12.5}`) {
		t.Fatal("the requester did not get the data", last)
	}
	if w := h.work(work.ID); w.Status != spec.WorkDone || w.Data["meters"] != 12.5 {
		t.Fatal(w)
	}
	if string(interactionEvent(pid, x).Data) == "" || strings.Contains(string(interactionEvent(pid, x).Data), "12.5") {
		t.Fatal("the event shows the data")
	}
	// Failed work and answers to plain messages need none.
	_, work = h.delegate("second")
	if _, e = reply("failed", "failed", ""); e != nil {
		t.Fatal(e)
	}
	work = oneInteraction(t, s, pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "files", Key: "plain", Message: "Hello"})
	if _, e = reply("plain", "completed", ""); e != nil {
		t.Fatal(e)
	}
}

func TestNewWorkWaitsOnceTheBudgetIsFull(t *testing.T) {
	h, _, use, check := budgetFixture(t, "{tokens: 1000, period: day}")
	ask := func(key string) spec.Interaction {
		return oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "files", Key: key, Message: "Read " + key})
	}
	first := ask("before")
	question := oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "other", Message: "Total?"})
	use(h.files.ID, 1050)
	// The agent still finishes its turn, so it is not paused yet.
	if v := check(); !v.Full || !v.Asked || len(v.Held) != 0 {
		t.Fatal(v)
	}
	calls := len(h.wire.calls)
	late := ask("after")
	if late.Status != "delivering" || late.Problem != waitsForAgent || len(h.wire.calls) != calls {
		t.Fatal("new work got through", late)
	}
	// It can end its open work, and other agents go on.
	if x := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: first.ID, Key: "done", Message: "Read"}); x.Outcome != "completed" {
		t.Fatal(x)
	}
	if x := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "reply", Parent: question.ID, Key: "total", Message: "42"}); x.Outcome != "completed" {
		t.Fatal(x)
	}
	open, e := h.s.store.ownerRequests(t.Context(), h.pid, "", 0)
	if e != nil || len(open) != 1 {
		t.Fatal(open, e)
	}
	if _, e = h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: open[0].ID, Message: continueBudget}, false); e != nil {
		t.Fatal(e)
	}
	if v := check(); v.Full || v.Extra != 1 {
		t.Fatal(v)
	}
	if e = h.s.followDeliveries(t.Context(), h.scope, time.Now()); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(h.wire.calls[len(h.wire.calls)-1], "Read after") {
		t.Fatal("the work did not arrive", h.wire.calls)
	}
}
