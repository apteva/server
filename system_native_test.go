package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func TestNativeWork(t *testing.T) {
	h := newTeamTest(t, "")
	ctx := t.Context()
	req := spec.WorkUpdate{Action: "create", Title: "Memo", Key: "memo-1", Uploads: []spec.Upload{{Filename: "brief.txt", MIMEType: "text/plain", Data: []byte("Monday")}}}
	var wg sync.WaitGroup
	ids := make(chan string, 6)
	for range 6 {
		wg.Go(func() {
			item, e := h.c.UpdateWork(ctx, h.pid, req)
			if e != nil {
				t.Error(e)
				return
			}
			ids <- item.ID
		})
	}
	wg.Wait()
	close(ids)
	item, e := h.c.UpdateWork(ctx, h.pid, req)
	if e != nil || len(item.Files) != 1 || item.Owner != "" || len(item.Events) != 1 || item.Events[0].UserID != 1 || len(h.wire.calls) != 0 {
		t.Fatal(item, e)
	}
	for id := range ids {
		if item.ID != id {
			t.Fatal(id, item.ID)
		}
	}
	if f := h.download(item.Files[0].Ref, ""); f.Code != 200 || f.Body.String() != "Monday" {
		t.Fatal(f.Code, f.Body)
	}
	req.Title = "Changed"
	if _, e := h.c.UpdateWork(ctx, h.pid, req); e == nil {
		t.Fatal("key reuse")
	}
	if _, e := h.c.UpdateWork(ctx, h.pid, spec.WorkUpdate{Action: "assign", ID: item.ID, Agent: "guard"}); e != nil {
		t.Fatal(e)
	}
	if view, err := h.s.workItem(ctx, h.pid, h.as("guard", "main"), item.ID); err != nil || len(view.Events) == 0 || view.Events[0].UserID != 0 {
		t.Fatal("agent history must omit operator IDs", view.Events, err)
	}
	if text, ok := h.tool(h.rows["guard"], "main", systemReadTool, map[string]any{"file": item.Files[0].Ref}); !ok || !strings.Contains(text, "Monday") {
		t.Fatal(text)
	}
	req.Key = "memo-2"
	req.Agent = "guard"
	for range 2 {
		if _, e := h.c.UpdateWork(ctx, h.pid, req); e != nil {
			t.Fatal(e)
		}
	}
	if len(h.wire.calls) != 2 {
		t.Fatal("duplicate delivery", len(h.wire.calls))
	}
	a := spec.WorkUpdate{Action: "accept", Key: "one", Title: "Same"}
	who := h.as("guard", "main")
	w := h.update(who, a, spec.WorkWorking)
	if v := h.update(who, a, spec.WorkWorking); w.ID != v.ID {
		t.Fatal("duplicate")
	}
	a.Key = "two"
	if v := h.update(who, a, spec.WorkWorking); w.ID == v.ID {
		t.Fatal("merged commitments")
	}
}

func TestNativeTrack(t *testing.T) {
	h := newTeamTest(t, "")
	ctx := t.Context()
	x, e := h.c.ReceiveWithFiles(ctx, h.pid, spec.Input{Action: "receive", Key: "chat", Agent: "guard", Message: "Review it"}, []spec.Upload{{Filename: "memo.txt", Data: []byte("read this")}})
	if e != nil || len(x.Files) != 1 {
		t.Fatal(x, e)
	}
	req := spec.WorkUpdate{Action: "create", SourceID: x.ID, Key: "track"}
	w, e := h.c.UpdateWork(ctx, h.pid, req)
	if e != nil || w.SourceID != x.ID || w.Owner != "guard" || w.TraceID != x.TraceID || len(w.Files) != 1 {
		t.Fatal(w, e)
	}
	if _, e = h.s.updateWork(ctx, h.pid, interactionActor{user: 2}, req); e == nil {
		t.Fatal("other user tracked input")
	}
	again, e := h.c.UpdateWork(ctx, h.pid, req)
	if e != nil || again.ID != w.ID || len(h.wire.calls) != 1 {
		t.Fatal(again, e)
	}
	page, e := h.c.Interactions(ctx, h.pid, x.TraceID, "")
	if e != nil || len(page.Interactions) != 1 || page.Interactions[0].TrackedWorkID != w.ID || page.Interactions[0].WorkID != "" || page.Interactions[0].Status != x.Status {
		t.Fatal(page, e)
	}
	h.update(h.as("guard", "main"), spec.WorkUpdate{Action: "finish", ID: w.ID, Reason: "Ready"}, spec.WorkDone)
	if h.row(x.ID).Status != x.Status {
		t.Fatal("changed the question")
	}
}

func TestNativePerson(t *testing.T) {
	h := newTeamTest(t, "")
	anna, e := h.s.store.CreateUser("anna@example.test", "test")
	if e != nil {
		t.Fatal(e)
	}
	h.exec("INSERT INTO project_members(project_id,user_id,role) VALUES(?,?,'viewer')", h.pid, anna.ID)
	applyOffice(t, h.c, h.pid, siteTest+"bindings: {people: {anna: {email: anna@example.test}}}\n")
	guard := h.as("guard", "main")
	h.do(guard, spec.Input{Action: "request", To: spec.Owner, Message: "Owner only"})
	q := h.do(guard, spec.Input{Action: "request", To: "@anna", Message: "Which gate?"})
	r := httptest.NewRequest("GET", "/projects/"+h.pid+"/system/requests", nil)
	r.Header.Set("X-User-ID", itoa64(anna.ID))
	w := httptest.NewRecorder()
	h.s.handleProject(w, r)
	var result spec.Requests
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Requests) != 1 || result.Requests[0].ID != q.ID || result.Requests[0].CanAnswer == nil || !*result.Requests[0].CanAnswer {
		t.Fatal(w.Code, w.Body)
	}
}

func TestNativeSetupReview(t *testing.T) {
	valid := agentCard("Writer", "Draft a plan", "")
	if e := validateNativeCard(valid); e != nil {
		t.Fatal(e)
	}
	extra := agentCard("Writer", "Draft a plan", "")
	extra.Fields = append(extra.Fields, cardField{Key: "apps", Type: "text", Label: "Apps"})
	for _, invalid := range []messageCard{extra, agentCard("", "invalid", ""), agentCard("Writer", " ", "")} {
		if validateNativeCard(invalid) == nil {
			t.Fatal("unsafe or incomplete proposal", invalid)
		}
	}

}
