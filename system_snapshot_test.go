package main

import (
	"encoding/json"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http"
	"testing"
)

func TestSystemSnapshotLiveAgentKeys(t *testing.T) {
	s, pid, _, manager, files, _ := runtimeFixture(t)
	live, err := s.store.systemCheckpoint(pid, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	v := live.snapshot()
	if len(v.AgentIDs) != 2 || v.AgentIDs["manager"] != manager.ID || v.AgentIDs["files"] != files.ID {
		t.Fatalf("bad live mapping: %v", v.AgentIDs)
	}
	archived := (&systemState{Revision: v.Revision, Doc: v.Definition}).snapshot()
	if len(archived.AgentIDs) != 0 || archived.YAML != v.YAML {
		t.Fatal("instance identity leaked into portable definition")
	}
}

func TestSystemSidebarHealthDoesNotCreateRevision(t *testing.T) {
	s, pid, c := systemFixture(t)
	get := func() spec.SystemHealth {
		t.Helper()
		res, err := http.Get(c.BaseURL + "/api/projects/" + pid + "/system/health?summary=1")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var h spec.SystemHealth
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&h) != nil {
			t.Fatal(res.Status)
		}
		return h
	}
	if h := get(); h.Revision != 0 {
		t.Fatalf("new project has revision %d", h.Revision)
	}
	if st, err := s.store.routingState(pid); err != nil || st.Revision != 0 {
		t.Fatalf("sidebar checkpointed project %v", err)
	}
	v := applyOffice(t, c, pid, officeTest)
	if len(v.AgentIDs) != 2 {
		t.Fatalf("missing instance ids in API: %v", v.AgentIDs)
	}
	if h := get(); h.Revision != v.Revision || len(h.History) != 0 {
		t.Fatal(h)
	}
}
