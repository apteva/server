package main

import (
	"fmt"
	"testing"
)

// appListAgents returns the attached_agents ids of one apps_list row, with its
// count, failing when the app is not listed or the field is missing.
func appListAgents(t *testing.T, f appCapabilityFixture, projectID string, install int64, args map[string]any) (ids []int64, count int, row map[string]any) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	out, err := handleGatewayAppTool("apps_list", args, projectID, f.client, f.s.store)
	if err != nil {
		t.Fatalf("apps_list: %v", err)
	}
	for _, value := range out.(map[string]any)["apps"].([]any) {
		candidate := value.(map[string]any)
		if id, _ := parseIntArg(candidate["install_id"]); id == install {
			row = candidate
		}
	}
	if row == nil {
		t.Fatalf("install %d not in apps_list: %#v", install, out)
	}
	return attachedAgentIDs(t, row)
}

func attachedAgentIDs(t *testing.T, row map[string]any) ([]int64, int, map[string]any) {
	t.Helper()
	agents, ok := row["attached_agents"].([]map[string]any)
	if !ok {
		t.Fatalf("attached_agents missing or wrong type: %#v", row)
	}
	count, ok := row["attached_agent_count"].(int)
	if !ok {
		t.Fatalf("attached_agent_count missing: %#v", row)
	}
	ids := []int64{}
	for _, agent := range agents {
		ids = append(ids, agent["id"].(int64))
	}
	return ids, count, row
}

func (f appCapabilityFixture) bind(t *testing.T, install, agent int64, enabled int) {
	t.Helper()
	if _, err := f.s.store.db.Exec(`INSERT INTO app_agent_bindings(install_id,agent_id,enabled) VALUES(?,?,?)`, install, agent, enabled); err != nil {
		t.Fatal(err)
	}
}

// The question that started this: "does any agent have app X". One apps_list
// call answers it, before and after a real attach and detach, and agrees with
// what agents_get reports for the agent.
func TestAppsListNamesAttachedAgents(t *testing.T) {
	f := newAppCapabilityFixture(t)

	ids, count, row := appListAgents(t, f, f.agent.ProjectID, f.install, nil)
	if count != 0 || len(ids) != 0 {
		t.Fatalf("unattached app: count=%d agents=%v", count, ids)
	}
	if _, truncated := row["attached_agents_truncated"]; truncated {
		t.Fatalf("empty list marked truncated: %#v", row)
	}

	f.update(t, map[string]any{"bound_app_install_ids": []any{float64(f.install)}})

	ids, count, row = appListAgents(t, f, f.agent.ProjectID, f.install, map[string]any{"query": "processes"})
	if count != 1 || len(ids) != 1 || ids[0] != f.agent.ID {
		t.Fatalf("attached app: count=%d agents=%v", count, ids)
	}
	listed := row["attached_agents"].([]map[string]any)[0]
	if listed["name"] != "Stopped executor" || listed["status"] != "stopped" {
		t.Fatalf("agent summary=%#v", listed)
	}
	if len(listed) != 3 {
		t.Fatalf("agent summary carries more than id, name and status: %#v", listed)
	}

	// apps_get says the same.
	detail, err := handleGatewayAppTool("apps_get", map[string]any{"install_id": f.install}, f.agent.ProjectID, f.client, f.s.store)
	if err != nil {
		t.Fatal(err)
	}
	if ids, count, _ := attachedAgentIDs(t, detail.(map[string]any)); count != 1 || len(ids) != 1 || ids[0] != f.agent.ID {
		t.Fatalf("apps_get: count=%d agents=%v", count, ids)
	}

	// And it agrees with the agent's own verified capabilities.
	capabilities, err := gatewayAgentCapabilities(f.agent.ID, f.client, f.s.store)
	if err != nil {
		t.Fatal(err)
	}
	apps := capabilities["apps"].([]map[string]any)
	if len(apps) != 1 || apps[0]["install_id"] != f.install {
		t.Fatalf("agents_get capabilities disagree with apps_list: %#v", apps)
	}

	f.update(t, map[string]any{"bound_app_install_ids": []any{float64(f.install)}, "mcp_action": "remove"})

	if ids, count, _ := appListAgents(t, f, f.agent.ProjectID, f.install, nil); count != 0 || len(ids) != 0 {
		t.Fatalf("detached app still lists agents: count=%d agents=%v", count, ids)
	}
	capabilities, err = gatewayAgentCapabilities(f.agent.ID, f.client, f.s.store)
	if err != nil {
		t.Fatal(err)
	}
	if apps := capabilities["apps"].([]map[string]any); len(apps) != 0 {
		t.Fatalf("agents_get still shows the app after detach: %#v", apps)
	}
}

// A global install is used from many projects. Listing it from one project
// names that project's agents only, and never a disabled attachment.
func TestAppsListAttachedAgentsStayInTheListedProject(t *testing.T) {
	f := newAppCapabilityFixture(t)
	global := seedAppWithTools(t, f.s, "storage", "", []string{"files_list"})
	other, err := f.s.store.CreateAgent(1, "Other project agent", "d", "cautious", `{}`, "other-project")
	if err != nil {
		t.Fatal(err)
	}
	off, err := f.s.store.CreateAgent(1, "Detached agent", "d", "cautious", `{}`, f.agent.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	f.bind(t, global, f.agent.ID, 1)
	f.bind(t, global, other.ID, 1)
	f.bind(t, global, off.ID, 0)

	ids, count, _ := appListAgents(t, f, f.agent.ProjectID, global, nil)
	if count != 1 || len(ids) != 1 || ids[0] != f.agent.ID {
		t.Fatalf("cap-project view: count=%d agents=%v, want only agent %d", count, ids, f.agent.ID)
	}
	ids, count, _ = appListAgents(t, f, "other-project", global, map[string]any{"project_id": "other-project"})
	if count != 1 || len(ids) != 1 || ids[0] != other.ID {
		t.Fatalf("other-project view: count=%d agents=%v, want only agent %d", count, ids, other.ID)
	}

	// The project's own install is unaffected by the global one's agents.
	if ids, count, _ := appListAgents(t, f, f.agent.ProjectID, f.install, nil); count != 0 || len(ids) != 0 {
		t.Fatalf("project install picked up another app's agents: count=%d agents=%v", count, ids)
	}
}

// apps_list stays compact when many agents share an app: the names stop at the
// cap, the count stays exact, and apps_get returns everyone.
func TestAppsListCapsAgentNamesButCountsAll(t *testing.T) {
	f := newAppCapabilityFixture(t)
	total := gatewayAppListAgentCap + 5
	for i := 0; i < total; i++ {
		agent, err := f.s.store.CreateAgent(1, fmt.Sprintf("Worker %02d", i), "d", "cautious", `{}`, f.agent.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		f.bind(t, f.install, agent.ID, 1)
	}

	ids, count, row := appListAgents(t, f, f.agent.ProjectID, f.install, nil)
	if count != total || len(ids) != gatewayAppListAgentCap || row["attached_agents_truncated"] != true {
		t.Fatalf("apps_list: count=%d names=%d truncated=%v", count, len(ids), row["attached_agents_truncated"])
	}

	detail, err := handleGatewayAppTool("apps_get", map[string]any{"install_id": f.install}, f.agent.ProjectID, f.client, f.s.store)
	if err != nil {
		t.Fatal(err)
	}
	ids, count, row = attachedAgentIDs(t, detail.(map[string]any))
	if count != total || len(ids) != total {
		t.Fatalf("apps_get: count=%d names=%d", count, len(ids))
	}
	if _, truncated := row["attached_agents_truncated"]; truncated {
		t.Fatalf("apps_get marked truncated: %#v", row["attached_agents_truncated"])
	}
}

// A caller who cannot see a project's agents gets no agent names from it.
func TestAppsListFailsClosedWhenAgentsCannotBeListed(t *testing.T) {
	f := newAppCapabilityFixture(t)
	f.bind(t, f.install, f.agent.ID, 1)
	if _, err := f.s.store.db.Exec(`INSERT INTO users (id,email,password_hash,role) VALUES (2,'viewer@test.local','hash','user')`); err != nil {
		t.Fatal(err)
	}
	outsider := f.client
	outsider.userID = 2
	out, err := handleGatewayAppTool("apps_list", map[string]any{}, f.agent.ProjectID, outsider, f.s.store)
	if err == nil {
		t.Fatalf("a user outside the project received an app list: %#v", out)
	}
}
