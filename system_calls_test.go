package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func toolNamed(t *testing.T, list []toolDef, name string) toolDef {
	t.Helper()
	i := slices.IndexFunc(list, func(x toolDef) bool { return x.Name == name })
	if i < 0 {
		t.Fatal("missing", name)
	}
	return list[i]
}

func TestToolsNamePermittedTeammates(t *testing.T) {
	doc := spec.System{Agents: map[string]spec.Agent{
		"manager": {Communication: &spec.Communication{Delegate: []string{"files"}, Request: []string{"legal"}}},
		"files":   {Name: "File Manager", Capabilities: []string{"storage"}},
		"legal":   {},
		"secret":  {Name: "Not for the manager"},
	}, Policies: &spec.Policies{Communication: "deny"}}
	show := func(me string) (delegate, request, send string) {
		list := showTeam(slices.Clone(systemCatalogs[participantTools].list), doc, me)
		to := func(name string) string { return toolNamed(t, list, name).InputSchema.Properties["to"].Description }
		return to("system_delegate"), to("system_request"), to("system_send")
	}
	delegate, request, send := show("manager")
	if !strings.Contains(delegate, `started: files ("File Manager"; uses storage). Call`) {
		t.Fatal(delegate)
	}
	if !strings.Contains(request, "started: legal. Call") || strings.Contains(request, "files") {
		t.Fatal(request)
	}
	if strings.Contains(delegate+request+send, "secret") || strings.Contains(send, "started") {
		t.Fatal(delegate, request, send)
	}
	// Nobody else gets the names, and the shared catalog stays as it was.
	for _, me := range []string{"files", "", "unknown"} {
		if delegate, _, _ = show(me); delegate != "Recipient agent key." {
			t.Fatal(me, delegate)
		}
	}
	// A large team does not fill the context.
	var many []string
	for i := range shownTeammates + 5 {
		key := fmt.Sprintf("helper-%02d", i)
		doc.Agents[key] = spec.Agent{}
		many = append(many, key)
	}
	doc.Agents["manager"].Communication.Delegate = many
	if delegate, _, _ = show("manager"); !strings.Contains(delegate, "helper-19; and 5 more.") || strings.Contains(delegate, "helper-20") {
		t.Fatal(delegate)
	}
}

func TestOnlySuccessfulReplyLetsAgentRest(t *testing.T) {
	for _, role := range []systemAudience{participantTools, architectTools, sandboxTools} {
		for _, def := range systemCatalogs[role].list {
			var wire struct {
				Meta map[string]any `json:"_meta"`
			}
			if err := json.Unmarshal([]byte(systemJSON(def)), &wire); err != nil {
				t.Fatal(err)
			}
			reply := def.Name == "system_reply"
			quiet := wire.Meta["io.apteva/wakeOnResult"] == "on_error"
			receipt := wire.Meta["io.apteva/toolReceipt"] == true
			if quiet != reply || receipt != reply {
				t.Fatal(role, def.Name, wire.Meta)
			}
		}
	}
	toolNamed(t, systemCatalogs[participantTools].list, "system_reply")
}

func TestAppliedAgentsWaitForTheirFirstMessage(t *testing.T) {
	s, pid, c := systemFixture(t)
	useTeamCore(t, s, pid)
	applyOffice(t, c, pid, officeTest)
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	pace := func(a *Agent) string {
		if e := s.agents.Start(a, nil, s.port, nil, s.instanceSecret); e != nil {
			t.Fatal(e)
		}
		raw, e := os.ReadFile(filepath.Join(s.agents.InstanceDir(a.ID), "config.json"))
		var cfg map[string]any
		if e != nil || json.Unmarshal(raw, &cfg) != nil {
			t.Fatal(e, string(raw))
		}
		s.agents.Stop(a.ID)
		return systemJSON(cfg[firstWait])
	}
	manager := st.Rows["manager"]
	var first struct {
		Sleep string    `json:"sleep"`
		Wake  time.Time `json:"next_wake_at"`
	}
	if x := pace(manager); json.Unmarshal([]byte(x), &first) != nil || first.Sleep != "24h" || time.Until(first.Wake) < 23*time.Hour || time.Until(first.Wake) > 24*time.Hour {
		t.Fatal(x)
	}
	// What Core has saved since then wins at the next start.
	if e = s.writeStoppedConfigAtomic(manager.ID, func(cfg map[string]any) error {
		cfg[firstWait] = map[string]any{"sleep": "10m"}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if x := pace(manager); x != `{"sleep":"10m"}` {
		t.Fatal(x)
	}
	// Any other agent still plans its own routine when it starts.
	other, e := s.store.CreateAgent(1, "other", "Check the mail every hour.", "autonomous", "{}", pid)
	if e != nil {
		t.Fatal(e)
	}
	if x := pace(other); x != "null" {
		t.Fatal(x)
	}
}

func TestImportedAndRestoredAgentsStillPlan(t *testing.T) {
	s, pid, c := systemFixture(t)
	v := applyOffice(t, c, pid, officeTest)
	waits := func(pid, key string) bool {
		t.Helper()
		st, e := s.store.systemCheckpoint(pid, 1, "")
		if e != nil || st.Rows[key] == nil {
			t.Fatal(key, e)
		}
		return strings.Contains(st.Rows[key].Config, firstWait)
	}
	if !waits(pid, "files") {
		t.Fatal("an applied agent plans its work")
	}
	st, e := s.store.systemCheckpoint(pid, 1, "")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.store.DeleteAgent(1, st.Rows["files"].ID); e != nil {
		t.Fatal(e)
	}
	r := spec.Request{Restore: v.Revision}
	plan, e := c.Diff(t.Context(), pid, r)
	if e != nil || len(plan.Problems) > 0 {
		t.Fatal(plan, e)
	}
	r.Base, r.Plan = plan.Base, plan.Plan
	if _, e = c.Apply(t.Context(), pid, r); e != nil {
		t.Fatal(e)
	}
	if waits(pid, "files") {
		t.Fatal("a restored agent lost its routine")
	}
	copied, e := s.store.CreateProject(1, "Copy", "", "")
	if e != nil {
		t.Fatal(e)
	}
	doc, e := spec.Parse([]byte(officeTest))
	if e != nil {
		t.Fatal(e)
	}
	if _, p, e := s.applyPackage(t.Context(), copied.ID, 1, spec.Package{System: doc}, nil); e != nil {
		t.Fatal(e, p)
	}
	if waits(copied.ID, "files") {
		t.Fatal("an imported agent lost its routine")
	}
}
