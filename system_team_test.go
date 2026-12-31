package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// A site with a guard, a swarm of three drones, an operator and an agency desk.
const siteTest = `apiVersion: agentsystem/v1alpha1
kind: System
name: Site
people:
  anna: {name: Anna, description: Operator of the site}
agents:
  guard:
    instructions: Watch the site.
    communication: {send: [drone, "@anna"], request: [drone, "@anna"], delegate: [drone]}
    creation: {agents: [client], any_instructions: true, max_children: 2}
    budget: {tokens: 1000, period: day}
  drone:
    count: 3
    instructions: Fly where you are told.
    communication: {send: [drone, guard]}
  client:
    count: 0
    instructions: Look after one client.
`

type teamTest struct {
	*handoffTest
	c    spec.Client
	rows map[string]*Agent
}

func newTeamTest(t *testing.T, more string) *teamTest {
	s, pid, c := systemFixture(t)
	applyOffice(t, c, pid, siteTest+more)
	s.appBus = NewAppEventBus()
	h := &teamTest{handoffTest: &handoffTest{T: t, s: s, pid: pid, wire: &scriptedDelivery{}, stopped: map[int64]bool{}}, c: c}
	h.scope = handoffScope{since: time.Now().Add(-time.Hour), running: func(id int64) bool { return !h.stopped[id] }}
	s.interactionDelivery = stoppedDelivery{h.handoffTest}
	h.load()
	return h
}
func (h *teamTest) load() *systemState {
	h.Helper()
	st, e := h.s.store.systemCheckpoint(h.pid, 1, "")
	if e != nil {
		h.Fatal(e)
	}
	h.rows = st.Rows
	return st
}
func (h *teamTest) as(agent, thread string) interactionActor {
	if h.rows[agent] == nil {
		h.Fatal("no agent " + agent)
	}
	return interactionActor{agent: h.rows[agent], thread: thread}
}
func (h *teamTest) do(actor interactionActor, in spec.Input) spec.Interaction {
	h.Helper()
	if in.Key == "" {
		in.Key = generateToken(8)
	}
	return oneInteraction(h.T, h.s, h.pid, actor, in)
}
func (h *teamTest) thread(id string) string { return h.row(id).recipientThread }

func TestGroupsShareWork(t *testing.T) {
	h := newTeamTest(t, "")
	st := h.load()
	if len(h.rows) != 4 || !slices.Equal(st.Doc.Groups["drone"].Agents, []string{"drone-1", "drone-2", "drone-3"}) {
		t.Fatal(st.Doc.Groups)
	}
	// People write and read one entry, and applying it again changes nothing.
	text, e := st.Doc.YAML()
	if e != nil || !strings.Contains(text, "count: 3") || strings.Contains(text, "drone-1") {
		t.Fatal(text, e)
	}
	if plan, e := h.c.Diff(t.Context(), h.pid, spec.Request{Document: text}); e != nil || len(plan.Changes)+len(plan.Problems) > 0 {
		t.Fatalf("%+v %v", plan, e)
	}
	guard := h.as("guard", "main")
	got := map[string]bool{}
	var first spec.Interaction
	for i := range 3 {
		x := h.do(guard, spec.Input{Action: "delegate", To: "drone", Message: "Look", Key: fmt.Sprint("look-", i)})
		if x.Group != "drone" {
			t.Fatal(x)
		}
		if got[x.To] = true; i == 0 {
			first = x
		}
	}
	if len(got) != 3 {
		t.Fatal("work is not shared", got)
	}
	// The same call again reaches the same agent.
	if again := h.do(guard, spec.Input{Action: "delegate", To: "drone", Message: "Look", Key: "look-0"}); again.ID != first.ID {
		t.Fatal(again)
	}
	// Who has finished is free again.
	h.do(h.as(first.To, "main"), spec.Input{Action: "reply", Parent: first.ID, Message: "Clear"})
	if x := h.do(guard, spec.Input{Action: "request", To: "drone", Message: "Where?"}); x.To != first.To {
		t.Fatal(x.To, first.To)
	}
	// A message reaches all others, also from inside.
	for from, want := range map[string]int{"guard": 3, "drone-2": 2} {
		list, e := h.s.interact(t.Context(), h.pid, h.as(from, "main"), spec.Input{Action: "send", To: "drone", Key: "all", Message: "Come back"})
		if e != nil || len(list) != want {
			t.Fatal(from, list, e)
		}
	}
	if _, e := h.s.interact(t.Context(), h.pid, h.as("drone-1", "main"), spec.Input{Action: "delegate", To: "drone", Key: "no", Message: "You go"}); e == nil {
		t.Fatal("not permitted")
	}
	// Tools name the group once.
	list := showTeam(slices.Clone(systemCatalogs[participantTools].list), st.Doc, "guard")
	i := slices.IndexFunc(list, func(x toolDef) bool { return x.Name == "system_request" })
	if to := list[i].InputSchema.Properties["to"].Description; !strings.Contains(to, "drone (a group of 3 alike") || !strings.Contains(to, "@anna (Operator") || strings.Contains(to, "drone-1 (") {
		t.Fatal(to)
	}
}

func TestConversationsStayApart(t *testing.T) {
	h := newTeamTest(t, "")
	in := func(customer string) spec.Interaction {
		return h.do(interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "guard", Message: "Hello", Conversation: customer})
	}
	one, two := in("customer=1"), in("customer=2")
	t1, t2 := h.thread(one.ID), h.thread(two.ID)
	if !isTalkThread(t1) || t1 == t2 || h.thread(in("customer=1").ID) != t1 {
		t.Fatal(t1, t2)
	}
	// What the agent sends stays there, with or without a parent, and so does the answer.
	guard := h.as("guard", t1)
	ask := h.do(guard, spec.Input{Action: "request", To: "drone", Message: "See 1?"})
	if ask.Conversation != "customer=1" || h.thread(ask.ID) != t1 {
		t.Fatal(ask)
	}
	other := h.do(h.as("guard", t2), spec.Input{Action: "request", To: "drone", Message: "See 2?", Parent: two.ID})
	if other.To == ask.To {
		t.Fatal("the busy drone got it")
	}
	if again := h.do(guard, spec.Input{Action: "request", To: "drone", Message: "And now?", Parent: one.ID}); again.To != ask.To {
		t.Fatal("another drone in the same conversation")
	}
	reply := h.do(h.as(ask.To, t1), spec.Input{Action: "reply", Parent: ask.ID, Message: "Yes"})
	if reply.Conversation != "customer=1" || h.thread(reply.ID) != t1 {
		t.Fatal(reply)
	}
	for name, in := range map[string]spec.Input{
		"another conversation": {Action: "send", To: "drone", Message: "x", Conversation: "customer=2"},
		"another parent":       {Action: "reply", Parent: two.ID, Message: "x"},
	} {
		in.Key = "bad"
		if _, e := h.s.interact(t.Context(), h.pid, guard, in); e == nil {
			t.Fatal(name)
		}
	}
	if _, e := h.s.interact(t.Context(), h.pid, h.as("guard", "talk-unknown"), spec.Input{Action: "send", To: "drone", Message: "x", Key: "k"}); e == nil {
		t.Fatal("unknown thread")
	}
	v, e := h.s.store.filteredInteractionHistory(t.Context(), h.pid, "", "", h.rows["guard"].ID, 0, "customer=1")
	if e != nil || len(v.Interactions) != 5 {
		t.Fatal(len(v.Interactions), e)
	}
}

func TestUrgentAndExpired(t *testing.T) {
	h := newTeamTest(t, "")
	drone := h.rows["drone-1"]
	h.stopped[drone.ID] = true
	guard := h.as("guard", "main")
	slow := h.do(guard, spec.Input{Action: "send", To: "drone-1", Message: "Photo"})
	late := h.do(guard, spec.Input{Action: "delegate", To: "drone-1", Message: "Follow the car", Expires: "10m"})
	fast := h.do(guard, spec.Input{Action: "send", To: "drone-1", Message: "Land now", Urgent: true})
	h.deliver(time.Now().Add(5 * time.Minute))
	if h.row(late.ID).Status != "delivering" {
		t.Fatal("dropped too early")
	}
	h.stopped[h.rows["guard"].ID] = true // The sender hears of it later.
	h.deliver(time.Now().Add(11 * time.Minute))
	if x := h.row(late.ID); x.Status != spec.StatusCancelled || !strings.Contains(x.Problem, "in time") {
		t.Fatal(x)
	}
	h.stopped = map[int64]bool{}
	h.deliver(time.Now().Add(12 * time.Minute))
	h.deliver(time.Now().Add(13 * time.Minute))
	calls := strings.Join(h.wire.calls, "\n")
	if a, b := strings.Index(calls, "Land now"), strings.Index(calls, "Photo"); a < 0 || a > b || strings.Contains(calls, fmt.Sprintf("%d:main:%s", drone.ID, late.ID)) || h.heard(slow.ID)+h.heard(fast.ID) != 2 {
		t.Fatal(calls)
	}
	if !strings.Contains(calls, "did not reach drone-1 in time") || !strings.Contains(calls, "This is urgent") {
		t.Fatal(calls)
	}
	// What follows from an urgent message is urgent too.
	root := h.do(interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "guard", Message: "Fire", Urgent: true})
	if x := h.do(guard, spec.Input{Action: "request", To: "drone", Message: "Go", Parent: root.ID}); !x.Urgent {
		t.Fatal(x)
	}
	if _, e := h.s.interact(t.Context(), h.pid, guard, spec.Input{Action: "send", To: "drone-1", Key: "x", Message: "x", Expires: "soon"}); e == nil {
		t.Fatal("no length of time")
	}
	// An answer never gets too old.
	work := h.do(guard, spec.Input{Action: "delegate", To: "drone-1", Message: "Count"})
	h.stopped[h.rows["guard"].ID] = true
	reply := h.do(h.as("drone-1", "main"), spec.Input{Action: "reply", Parent: work.ID, Message: "Seven"})
	h.deliver(time.Now().Add(9 * 24 * time.Hour))
	h.stopped = map[int64]bool{}
	h.deliver(time.Now().Add(9 * 24 * time.Hour))
	if h.heard(reply.ID) != 1 {
		t.Fatal(h.row(reply.ID))
	}
}

func TestPeopleAnswerForThemselves(t *testing.T) {
	h := newTeamTest(t, "")
	member := func(email string) int64 {
		u, e := h.s.store.CreateUser(email, "x")
		if e != nil {
			t.Fatal(e)
		}
		h.exec("INSERT INTO project_members(project_id,user_id,role) VALUES(?,?,'viewer')", h.pid, u.ID)
		return u.ID
	}
	anna, bob := member("anna@example.test"), member("bob@example.test")
	q := h.do(h.as("guard", "main"), spec.Input{Action: "request", To: "@anna", Message: "Open the gate?", Choices: []string{"Yes", "No"}})
	secret := h.do(h.as("guard", "main"), spec.Input{Action: "request", To: spec.Owner, Message: "Buy a camera?"})
	if q.Status != "pending" || q.RecipientID != 0 {
		t.Fatal(q)
	}
	if _, e := h.s.interact(t.Context(), h.pid, h.as("drone-1", "main"), spec.Input{Action: "request", To: "@anna", Message: "Me too?", Key: "k"}); e == nil {
		t.Fatal("a drone may not ask her")
	}
	answer := func(user int64, id string) error {
		_, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: user}, spec.Answer{ID: id, Message: "Yes"}, false)
		return e
	}
	if answer(anna, q.ID) == nil {
		t.Fatal("nobody has the role yet")
	}
	doc := siteTest + "bindings: {people: {anna: {email: Anna@example.test}}}\n"
	applyOffice(t, h.c, h.pid, doc)
	for name, e := range map[string]error{"another member": answer(bob, q.ID), "a question for the owner": answer(anna, secret.ID)} {
		if e == nil {
			t.Fatal(name)
		}
	}
	list := func(user int64) (out []string) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		h.s.handleOwnerRequests(w, r, h.pid, user)
		for _, x := range []spec.Interaction{q, secret} {
			if strings.Contains(w.Body.String(), x.ID) {
				out = append(out, x.To)
			}
		}
		return out
	}
	if a, b, o := list(anna), list(bob), list(1); !slices.Equal(a, []string{"@anna"}) || len(b) != 0 || len(o) != 2 {
		t.Fatal(a, b, o)
	}
	if e := answer(anna, q.ID); e != nil {
		t.Fatal(e)
	}
	if last := h.wire.calls[len(h.wire.calls)-1]; !strings.Contains(last, `"from":"@anna"`) {
		t.Fatal(last)
	}
	if e := answer(1, secret.ID); e != nil {
		t.Fatal(e)
	}
	// Accounts are local. They leave neither with a package nor with a warning.
	if v, e := h.s.exportPackage(t.Context(), h.pid, 1, false); e != nil || strings.Contains(systemJSON(v), "example.test") {
		t.Fatal(systemJSON(v), e)
	}
}

func TestApprovalOfAPerson(t *testing.T) {
	h := newTeamTest(t, "")
	rules := toolRules{kind: policyConnection, id: 1, name: "gate"}
	call := func(thread, approver string) error {
		_, e := h.s.requireApproval(t.Context(), h.pid, h.as("drone-1", thread), rules, approver, "open", map[string]any{"gate": 1})
		return e
	}
	if e := call("main", "@anna"); e == nil || !strings.Contains(e.Error(), "approval of @anna") {
		t.Fatal(e)
	}
	list, _ := h.s.store.ownerRequests(t.Context(), h.pid, "", 0)
	if len(list) != 1 || list[0].To != "@anna" || list[0].Approval == nil {
		t.Fatal(list)
	}
	if _, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: list[0].ID, Decision: "approve"}, false); e != nil {
		t.Fatal(e)
	}
	// It counts once, and only for the conversation that asked.
	if e := call("chat-7", "@anna"); e == nil {
		t.Fatal("another chat used the approval")
	}
	if e := call("main", "@anna"); e != nil {
		t.Fatal(e)
	}
	if e := call("main", "@nobody"); e == nil || !strings.Contains(e.Error(), "the owner") {
		t.Fatal(e)
	}
}

func TestHiredAgents(t *testing.T) {
	h := newTeamTest(t, "")
	guard := h.as("guard", "main")
	add := func(in hireInput) error { _, e := h.s.hire(t.Context(), h.pid, guard, in); return e }
	if e := add(hireInput{Agent: "client", Name: "acme", About: "Client: Acme"}); e != nil {
		t.Fatal(e)
	}
	if e := add(hireInput{Agent: "client", Name: "acme", About: "Client: Acme"}); e != nil {
		t.Fatal("a repeated call", e)
	}
	st := h.load()
	acme := st.Doc.Agents["acme"]
	if !slices.Equal(st.Doc.Groups["client"].Agents, []string{"acme"}) || !strings.Contains(acme.Instructions, "Look after one client.") || !strings.Contains(acme.Instructions, "Client: Acme") {
		t.Fatalf("%+v %+v", acme, st.Doc.Groups)
	}
	work := h.do(guard, spec.Input{Action: "delegate", To: "acme", Message: "Say hello"})
	for name, in := range map[string]hireInput{
		"another group":      {Agent: "drone", Name: "spare"},
		"a name of a group":  {Agent: "client", Name: "drone-9"},
		"a taken name":       {Agent: "client", Name: "guard"},
		"own instructions":   {Agent: "client", Name: "b", Instructions: "Do more"},
		"foreign capability": {Name: "b", Instructions: "Do more", Capabilities: []string{"mail"}},
		"no instructions":    {Name: "b"},
	} {
		if add(in) == nil {
			t.Fatal(name)
		}
	}
	if e := add(hireInput{Name: "scribe", Instructions: "Write the log."}); e != nil {
		t.Fatal(e)
	}
	if e := add(hireInput{Agent: "client", Name: "third"}); e == nil || !strings.Contains(e.Error(), "limit") {
		t.Fatal(e)
	}
	st = h.load()
	if x := st.Doc.Agents["scribe"]; x.SpendsFor != "guard" || x.Creation != nil || !st.Doc.CanInitiate("scribe", "request", "guard") || st.Doc.CanInitiate("scribe", "send", "drone") {
		t.Fatalf("%+v", x)
	}
	// The creator pays.
	for _, b := range projectBudgets(st) {
		if b.alias == "guard" && !slices.Contains(b.members, h.rows["scribe"].ID) {
			t.Fatal(b)
		}
	}
	if e := h.s.store.saveBudget(h.pid, h.rows["guard"].ID, budgetState{Full: true}); e != nil {
		t.Fatal(e)
	}
	x := h.do(interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "scribe", Message: "Write"})
	if x.Status != "delivering" {
		t.Fatal(x)
	}
	// Only its creator removes it.
	if _, e := h.s.dismiss(t.Context(), h.pid, guard, hireInput{Agent: "drone-1"}); e == nil {
		t.Fatal("removed an agent of the owner")
	}
	if _, e := h.s.dismiss(t.Context(), h.pid, h.as("scribe", "main"), hireInput{Agent: "acme"}); e == nil {
		t.Fatal("scribe may not")
	}
	if _, e := h.s.dismiss(t.Context(), h.pid, guard, hireInput{Agent: "acme", Reason: "The contract ended"}); e != nil {
		t.Fatal(e)
	}
	st = h.load()
	if _, ok := st.Doc.Agents["acme"]; ok || st.Doc.CanInitiate("guard", "send", "acme") || len(st.Doc.Groups["client"].Agents) != 0 {
		t.Fatal(st.Doc.Groups)
	}
	h.check()
	if got := h.work(work.ID); spec.WorkFinal(got.Status) || !strings.Contains(got.Problem, "no longer exists") {
		t.Fatal(got)
	}
	text, _ := st.Doc.YAML()
	if !strings.Contains(text, "count: 0") {
		t.Fatal(text)
	}
	// The tools are there for the guard only.
	for me, want := range map[string]int{"guard": 2, "drone-1": 0} {
		n := 0
		for _, tool := range showHire(slices.Clone(systemCatalogs[participantTools].list), st.Doc, me, false) {
			if strings.HasSuffix(tool.Name, "_agent") {
				n++
			}
		}
		if n != want {
			t.Fatal(me, n)
		}
	}
}

func TestScheduleOfAGroup(t *testing.T) {
	const patrol = "triggers:\n  patrol: {agent: drone, schedule: {every: 5m}, message: Look around, expires: 2m}\n"
	h := newTeamTest(t, patrol)
	one := strings.Replace(patrol, "expires: 2m", "title: Patrol", 1)
	ago := int64(30)
	fire := func() []interactionRow {
		ago += 5 // Each time counts once.
		h.exec("UPDATE agent_schedules SET next_at=?", time.Now().Unix()-ago)
		if e := h.s.followSchedules(t.Context(), h.scope, time.Now()); e != nil {
			t.Fatal(e)
		}
		return h.handoffTest.rows("receive")
	}
	if got := fire(); len(got) != 3 || got[0].From != spec.Scheduler || got[0].ExpiresAt == "" {
		t.Fatal(got)
	}
	// Too late is too late: nobody ran for the two minutes.
	h.exec("UPDATE agent_schedules SET next_at=?", time.Now().Unix()-300)
	if e := h.s.followSchedules(t.Context(), h.scope, time.Now()); e != nil {
		t.Fatal(e)
	}
	if got := h.handoffTest.rows("receive"); len(got) != 3 {
		t.Fatal(len(got))
	}
	applyOffice(t, h.c, h.pid, siteTest+one)
	h.load()
	if got := fire(); len(got) != 4 || got[3].Group != "drone" || !got[3].handsOver() {
		t.Fatal(got)
	}
	if got := fire(); len(got) != 4 {
		t.Fatal("the work before is still open")
	}
}

func TestOldSchedulesMove(t *testing.T) {
	h := newTeamTest(t, "triggers:\n  daily: {agent: guard, schedule: {every: day, at: \"08:00\", timezone: UTC}, message: Report}\n")
	h.exec(strings.Replace(`DROP INDEX agent_schedules_due; CREATE TABLE old AS SELECT id,project_id,agent_id,user_id,name,data,enabled,next_at,last_at,skipped_at FROM agent_schedules; DROP TABLE agent_schedules; ALTER TABLE old RENAME TO agent_schedules`, "\n", " ", -1))
	for range 2 {
		if e := h.s.store.migrateSchedules(); e != nil {
			t.Fatal(e)
		}
	}
	if st := h.load(); st.Doc.Triggers["daily"].Agent != "guard" {
		t.Fatal(st.Doc.Triggers)
	}
}

// eventSystem gives agents a connection whose service cannot register webhooks.
func eventSystem(t *testing.T, each bool) (*teamTest, string) {
	h := newTeamTest(t, "")
	h.s.catalog = &AppCatalog{apps: map[string]*AppTemplate{"radio": {Slug: "radio", Name: "Radio", Tools: []AppToolDef{{Name: "say", Method: "POST"}}}}}
	names := []string{"radio"}
	if each {
		names = []string{"radio-1", "radio-2", "radio-3"}
	}
	for _, name := range names {
		c, e := h.s.store.CreateConnection(1, "radio", "Radio", name, "none", "", h.pid)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = h.s.connectionMCPServer(1, c.ID, h.pid, true); e != nil {
			t.Fatal(e)
		}
	}
	name := "radio"
	if each {
		name = `"radio-{{member}}"`
	}
	doc := strings.Replace(siteTest, "    instructions: Fly where", "    capabilities: [radio]\n    instructions: Fly where", 1)
	return h, doc + "capabilities: {radio: {}}\nbindings: {capabilities: {radio: {type: connection, name: " + name + ", service: radio}}}\n"
}
func (h *teamTest) paths() map[int64]string {
	rows, e := h.s.store.db.Query("SELECT agent_id,webhook_path FROM subscriptions ORDER BY agent_id")
	if e != nil {
		h.Fatal(e)
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var path string
		if e = rows.Scan(&id, &path); e != nil {
			h.Fatal(e)
		}
		out[id] = path
	}
	return out
}
func (h *teamTest) post(path, query, body string) string {
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(context.Background(), "POST", "/webhooks/"+path+query, strings.NewReader(body))
	h.s.handleWebhook(w, r)
	if w.Code != http.StatusOK {
		h.Fatal(w.Code, w.Body)
	}
	return w.Body.String()
}

func TestEventsOfAGroup(t *testing.T) {
	h, doc := eventSystem(t, false)
	const call = "triggers:\n  call: {agent: drone, capability: radio, events: [call], match: {kind: car}, message: Answer it., title: Radio call, conversation: customer}\n"
	applyOffice(t, h.c, h.pid, doc+call)
	path := h.paths()[0]
	if path == "" || len(h.paths()) != 1 {
		t.Fatal(h.paths())
	}
	st := h.load()
	if x := st.Doc.Triggers["call"]; x.Agent != "drone" || x.Conversation != "customer" || x.Title != "Radio call" {
		t.Fatalf("%+v", x)
	}
	h.stopped[h.rows["drone-1"].ID] = true // An event waits for whoever gets it.
	h.post(path, "?event=call", `{"kind":"car","customer":42}`)
	h.post(path, "?event=call", `{"kind":"car","customer":7}`)
	h.post(path, "?event=call", `{"kind":"car","customer":42}`)
	h.post(path, "?event=other", `{"kind":"car","customer":42}`)
	h.post(path, "?event=call", `{"kind":"bus","customer":42}`)
	got := h.handoffTest.rows("receive")
	if len(got) != 3 || got[0].Conversation != "customer=42" || got[0].To != got[2].To || got[0].To == got[1].To || got[0].From != spec.Events || !got[0].handsOver() ||
		!strings.HasPrefix(got[0].Message, "Answer it.") || !strings.Contains(got[0].Message, `"customer":42`) {
		t.Fatal(got)
	}
	// Without the customer nobody can say whose conversation it is.
	h.post(path, "?event=call", `{"kind":"car"}`)
	news, e := h.s.store.ownerNews(t.Context(), h.pid, nil)
	if e != nil || len(news.Interactions) != 1 || !strings.Contains(news.Interactions[0].Message, "customer") {
		t.Fatal(news, e)
	}
	// Another text keeps the address, and so do other events.
	applyOffice(t, h.c, h.pid, doc+strings.Replace(strings.Replace(call, "[call]", "[call, alarm]", 1), "Answer it.", "Help.", 1))
	if h.paths()[0] != path {
		t.Fatal("new address")
	}
	h.post(path, "?event=alarm", `{"kind":"car","customer":9}`)
	if got = h.handoffTest.rows("receive"); len(got) != 4 || !strings.HasPrefix(got[3].Message, "Help.") {
		t.Fatal(got)
	}
	// Without a title, all of them hear it.
	applyOffice(t, h.c, h.pid, doc+strings.Replace(strings.Replace(call, ", title: Radio call", "", 1), ", conversation: customer", "", 1))
	h.post(path, "", `{"kind":"car"}`)
	if got = h.handoffTest.rows("receive"); len(got) != 7 || h.paths()[0] != path {
		t.Fatal(len(got))
	}
	applyOffice(t, h.c, h.pid, doc+"triggers: {}\n")
	if len(h.paths()) != 0 {
		t.Fatal(h.paths())
	}
}

func TestEventsOfEachMember(t *testing.T) {
	h, doc := eventSystem(t, true)
	applyOffice(t, h.c, h.pid, doc+"triggers:\n  call: {agent: drone, capability: radio, events: [call], message: Answer it.}\n")
	paths := h.paths()
	if len(paths) != 3 {
		t.Fatal(paths)
	}
	st := h.load()
	if len(st.Doc.Triggers) != 1 || st.Doc.Triggers["call"].Agent != "drone" {
		t.Fatal(st.Doc.Triggers)
	}
	h.post(paths[h.rows["drone-2"].ID], "", `{"a":1}`)
	if got := h.handoffTest.rows("receive"); len(got) != 1 || got[0].To != "drone-2" {
		t.Fatal(got)
	}
	// The same document changes nothing.
	text, _ := st.Doc.YAML()
	if plan, e := h.c.Diff(t.Context(), h.pid, spec.Request{Document: text}); e != nil || len(plan.Changes)+len(plan.Problems) > 0 {
		t.Fatalf("%+v %v\n%s", plan, e, text)
	}
	// Agents are removed on purpose, not by a number. Then the address goes too.
	if plan, e := h.c.Diff(t.Context(), h.pid, spec.Request{Document: strings.Replace(text, "count: 3", "count: 2", 1)}); e != nil || len(plan.Problems) != 1 || !strings.Contains(plan.Problems[0], "drone-3") {
		t.Fatalf("%+v %v", plan, e)
	}
	if e := h.s.removeAgent(h.rows["drone-3"], 1); e != nil {
		t.Fatal(e)
	}
	applyOffice(t, h.c, h.pid, strings.Replace(text, "count: 3", "count: 2", 1))
	h.load()
	if now := h.paths(); len(now) != 2 || now[h.rows["drone-1"].ID] != paths[h.rows["drone-1"].ID] {
		t.Fatal(now)
	}
}

func TestUntitledEventsEnd(t *testing.T) {
	h, doc := eventSystem(t, false)
	applyOffice(t, h.c, h.pid, doc+"triggers:\n  call: {agent: drone-1, capability: radio, events: ['*']}\n")
	h.load()
	path := h.paths()[h.rows["drone-1"].ID]
	h.post(path, "", `{"a":1}`)
	x := h.handoffTest.rows("receive")[0]
	if x.Status != "pending" {
		t.Fatal(x.Status)
	}
	h.exec("UPDATE system_interactions SET status='settled' WHERE id=?", x.ID)
	// The result can follow later, once.
	h.do(h.as("drone-1", "main"), spec.Input{Action: "reply", Parent: x.ID, Message: "Done", Key: "r"})
	if _, e := h.s.interact(t.Context(), h.pid, h.as("drone-1", "main"), spec.Input{Action: "reply", Parent: x.ID, Message: "Again", Key: "r2"}); e == nil {
		t.Fatal("two answers")
	}
}

func TestAStartedAgentGetsWhatWaited(t *testing.T) {
	s := newTestServer(t)
	s.agentStarted = make(chan struct{}, 1)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.followHandoffs(ctx); close(done) }()
	s.agentStarted <- struct{}{}
	for i := 0; len(s.agentStarted) > 0; i++ {
		if i > 100 {
			t.Fatal("the start woke nobody")
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	<-done
}

func TestOwnerRemovesOnlyHiredDependents(t *testing.T) {
	h := newTeamTest(t, "")
	_, err := h.s.hire(t.Context(), h.pid, h.as("guard", "main"), hireInput{Agent: "client", Name: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	st := h.load()
	if err = h.s.removeAgentFamily(st.Rows["guard"], st.Rows["guard"].UserID); err != nil {
		t.Fatal(err)
	}
	for alias, a := range st.Rows {
		var exists bool
		if err = h.s.store.dbQueryRow("SELECT EXISTS(SELECT 1 FROM agents WHERE id=?)", a.ID).Scan(&exists); err != nil || exists == (alias == "guard" || alias == "acme") {
			t.Fatal(alias, exists, err)
		}
	}
}

func TestEventSchemaRejectsBeforeDelivery(t *testing.T) {
	h, doc := eventSystem(t, false)
	doc = strings.Replace(doc, "radio: {}", "radio: {events: {message.created: {payload: {type: object, required: [name], properties: {name: {type: string}}}}}}", 1)
	applyOffice(t, h.c, h.pid, doc+"triggers:\n  call: {agent: drone, capability: radio, events: [message.created], conversation: customer, conversation_name: shop-a, title: Review}\n")
	path := h.paths()[0]
	req := httptest.NewRequest("POST", "/webhooks/"+path+"?event=message.created", strings.NewReader(`{"customer":42,"name":["secret"]}`))
	w := httptest.NewRecorder()
	h.s.handleWebhook(w, req)
	if w.Code != 422 || len(h.handoffTest.rows("receive")) != 0 {
		t.Fatal(w.Code, w.Body)
	}
	notices := h.handoffTest.rows("send")
	if len(notices) != 1 || notices[0].To != spec.Owner || strings.Contains(notices[0].Message, "secret") {
		t.Fatal(notices)
	}
	h.post(path, "?event=message.created", `{"customer":42,"name":"report"}`)
	got := h.handoffTest.rows("receive")
	if len(got) != 1 || got[0].Conversation != "shop-a=42" {
		t.Fatal(got)
	}
}

func TestMemberProvisioning(t *testing.T) {
	h := newTeamTest(t, "")
	h.s.catalog = &AppCatalog{apps: map[string]*AppTemplate{"radio": {Slug: "radio", Name: "Radio", Auth: AppAuthConfig{Types: []string{"none"}}, Tools: []AppToolDef{{Name: "say", Method: "POST"}}}}}
	doc := strings.Replace(siteTest, "    instructions: Look after", "    capabilities: [radio]\n    instructions: Look after", 1)
	applyOffice(t, h.c, h.pid, doc+`capabilities: {radio: {}}
bindings: {capabilities: {radio: {type: connection, name: "radio-{{member}}", service: radio}}}
`)
	guard := h.as("guard", "main")
	before := h.load().Revision
	if _, err := h.s.hire(t.Context(), h.pid, guard, hireInput{Agent: "client", Name: "acme"}); err != nil {
		t.Fatal(err)
	}
	st := h.load()
	if st.Revision != before+1 || len(st.Doc.Capabilities) != 1 || st.Doc.Bindings == nil || len(st.Doc.Bindings.Capabilities) != 1 {
		t.Fatalf("expected a single revision using the group binding, got revision %d with %v", st.Revision, st.Doc.Capabilities)
	}
	b, ok := st.Doc.Binding("acme", "radio")
	if !ok || b.Name != "radio-acme" {
		t.Fatal(b)
	}
	if _, err := h.s.resolveSystemBinding(1, h.pid, b); err != nil {
		t.Fatal(err)
	}
	h.s.catalog.Get("radio").Auth.Types = []string{"oauth2"}
	if _, err := h.s.hire(t.Context(), h.pid, guard, hireInput{Agent: "client", Name: "other"}); err == nil {
		t.Fatal("created without authorization")
	}
}

func TestRuntimeNegotiationAndProjectLimit(t *testing.T) {
	h := newTeamTest(t, "policies: {parallel: 2}\n")
	a := spec.Attachment{ProjectID: h.pid, Required: []string{"conversation_names", "approvals"}}
	r, err := h.c.Attach(t.Context(), a)
	if err != nil || r.Parallel != 2 || r.AgentIDs["guard"] == 0 {
		t.Fatal(r, err)
	}
	if n, err := h.s.store.projectParallel(h.pid); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	a.Required = []string{"parallel"}
	if _, err := h.c.Attach(t.Context(), a); err == nil {
		t.Fatal("server without compatible Core advertised parallelism")
	}
}
func TestDrainLeavesToolUntilCoreStops(t *testing.T) {
	entered := make(chan context.Context, 1)
	finished := make(chan struct{})
	d := newRequestDrain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- r.Context()
		<-r.Context().Done()
		close(finished)
	}))
	req := httptest.NewRequest("POST", "/mcp/tool", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	go d.ServeHTTP(httptest.NewRecorder(), req)
	ctx := <-entered
	d.begin()
	if ctx.Err() != nil {
		t.Fatal("tool cancelled before Core shutdown")
	}
	d.finishTools()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("tool did not stop")
	}
}

func TestConversationOperations(t *testing.T) {
	for _, role := range []systemAudience{participantTools, architectTools, sandboxTools} {
		catalog := systemCatalogs[role]
		for name, op := range catalog.byName {
			switch name {
			case "system_history", "system_reply", "system_work", "system_work_update", "system_send", "system_request", "system_delegate", "system_receive", "system_relationships", systemReadTool:
				if !op.conversationAllowed() {
					t.Errorf("conversation lost %s", name)
				}
			default:
				if op.conversationAllowed() {
					t.Errorf("conversation may use project operation %s", name)
				}
			}
		}
	}
}
