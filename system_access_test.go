package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"strings"
	"testing"
)

func TestSystemInventoryBeforeAssignment(t *testing.T) {
	s, pid, c := systemFixture(t)
	s.catalog = createTestCatalog(t)
	conn := seedProjectConnection(t, s, pid, "pushover")
	st, err := s.store.routingState(pid)
	if err != nil || st.Doc.Bindings == nil || len(st.Doc.Bindings.Capabilities) != 1 {
		t.Fatal("missing automatic connection revision", err)
	}
	if err = s.store.UpdateConnectionStatus(conn.ID, "pending"); err != nil {
		t.Fatal(err)
	}
	st, err = s.store.routingState(pid)
	if err != nil || len(st.Doc.Capabilities) != 0 {
		t.Fatal("pending connection still listed", err)
	}
	if err = s.store.UpdateConnectionStatus(conn.ID, "active"); err != nil {
		t.Fatal(err)
	}
	st, err = s.store.routingState(pid)
	if err != nil || len(st.Doc.Capabilities) != 1 {
		t.Fatal("activation did not register the integration", err)
	}
	app := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	seedProjectConnection(t, s, "another", "other")
	addPrivateInstall(t, s, app, pid, "private")
	snapshot := func() spec.Snapshot {
		v, e := c.Export(t.Context(), pid)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	v := snapshot()
	if len(v.Definition.Agents) != 0 || len(v.Definition.Capabilities) != 2 || len(v.Definition.Bindings.Capabilities) != 2 || strings.Contains(v.YAML, "private") || strings.Contains(v.YAML, "other") || strings.Contains(v.YAML, "token") {
		t.Fatal(v.YAML)
	}
	if v.Revision != snapshot().Revision {
		t.Fatal("inventory changes on read")
	}
	var key string
	for k, b := range v.Definition.Bindings.Capabilities {
		if b.Name == conn.Name {
			key = k
		}
	}
	if _, err = s.store.db.Exec("UPDATE connections SET name='Work' WHERE id=?", conn.ID); err != nil {
		t.Fatal(err)
	}
	v = snapshot()
	if key == "" || v.Definition.Bindings.Capabilities[key].Name != "Work" || len(v.Definition.Capabilities) != 2 {
		t.Fatal(v.YAML)
	}
	if err = s.store.DeleteConnection(1, conn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.store.db.Exec("DELETE FROM app_installs WHERE id=?", app); err != nil {
		t.Fatal(err)
	}
	if v = snapshot(); len(v.Definition.Capabilities) != 0 {
		t.Fatal(v.YAML)
	}
}

func TestSystemAccessSharedBindings(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, &spec.Evolution{Mode: "approval"})
	useTeamCore(t, s, pid)
	app := seedAppWithTools(t, s, "storage", pid, []string{"list"})
	if err := s.registerAppMCP(app); err != nil {
		t.Fatal(err)
	}
	s.catalog = createTestCatalog(t)
	conn := seedProjectConnection(t, s, pid, "pushover")
	read := func() *systemState {
		st, e := s.store.systemCheckpoint(pid, 1, "test")
		if e != nil {
			t.Fatal(e)
		}
		return st
	}
	edit := accessEdit{AgentID: m.ID, ConnectionID: conn.ID}
	if _, err := s.accessDocument(pid, 1, read(), []accessEdit{edit}); err == nil {
		t.Fatal("unexposed connection")
	}
	if _, err := s.connectionMCPServer(1, conn.ID, pid, true); err != nil {
		t.Fatal(err)
	}
	ask := []spec.PermissionRule{{Permission: "tool", Resource: "*", Effect: "ask"}}
	if _, err := s.accessDocument(pid, 2, read(), []accessEdit{edit}); err == nil {
		t.Fatal("a different user could bind this connection")
	}
	edit.Rules = ask
	grant := accessEdit{AgentID: m.ID, InstallID: app, Rules: ask}
	change := func(n int, edits ...accessEdit) {
		doc, e := s.accessDocument(pid, 1, read(), edits)
		if e != nil {
			t.Fatal(e)
		}
		applyOffice(t, c, pid, doc)
		st := read()
		a := st.Doc.Agents["manager"]
		if len(st.Doc.Capabilities) != 2 || len(a.Capabilities) != n || len(a.Permissions) != n {
			t.Fatal(systemJSON(st.Doc))
		}
		for _, p := range a.Permissions {
			if len(p.Rules) != 1 || p.Rules[0] != ask[0] {
				t.Fatal(p)
			}
		}
	}
	change(2, grant, edit)
	change(1, accessEdit{AgentID: m.ID, InstallID: app, Remove: true})
	change(0, accessEdit{AgentID: m.ID, ConnectionID: conn.ID, Remove: true})
	other := seedProjectConnection(t, s, "another", "other")
	if _, e := s.connectionMCPServer(1, other.ID, "another", true); e != nil {
		t.Fatal(e)
	}
	if _, e := s.accessDocument(pid, 1, read(), []accessEdit{grant, {AgentID: m.ID, ConnectionID: other.ID}}); e == nil {
		t.Fatal("cross-project edit")
	}
}

func TestSystemAccessHelperReview(t *testing.T) {
	s, pid, c, m := managedToolFixture(t, nil)
	helper, e := s.store.GetOrCreatePlatformHelper(1, platformHelperSystemPrompt)
	if e != nil {
		t.Fatal(e)
	}
	s.catalog = createTestCatalog(t)
	conn := seedProjectConnection(t, s, pid, "pushover")
	if _, e = s.connectionMCPServer(1, conn.ID, pid, true); e != nil {
		t.Fatal(e)
	}
	args := map[string]any{"id": m.ID, "access": map[string]any{"connection_id": conn.ID, "rules": []spec.PermissionRule{{Permission: "tool", Resource: "*", Effect: "ask"}}}}
	result := managedToolCall(t, s, helper, "agents_update", args, "")
	q, e := c.Proposal(t.Context(), pid, result["proposal_id"].(string))
	if e != nil || q.Automatic || len(q.Candidate.Agents["manager"].Permissions) != 1 {
		t.Fatal(e, q)
	}
	st, _ := s.store.routingState(pid)
	if len(st.Doc.Agents["manager"].Capabilities) != 0 {
		t.Fatal("proposal granted live access")
	}
	args["access"] = map[string]any{"connection_id": conn.ID, "default": "allow"}
	managedToolCall(t, s, helper, "agents_update", args, "invalid access change")
}
