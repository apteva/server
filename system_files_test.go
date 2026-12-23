package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// tool calls a system tool as an agent does, with the thread that Core names.
func (h *handoffTest) tool(a *Agent, thread, name string, args map[string]any) (string, bool) {
	h.Helper()
	h.s.port = "5280"
	args["_apteva_caller_thread"] = thread
	body := systemJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	req := httptest.NewRequest("POST", systemMCPPath+"?mcp_token="+h.s.systemToken(a), strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Apteva-Caller-Agent", itoa64(a.ID))
	w := httptest.NewRecorder()
	h.s.handleSystemMCP(w, req)
	var out struct {
		Result struct {
			Content []struct{ Type, Text, Data string }
			IsError bool
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Result.Content) == 0 {
		return w.Body.String(), false
	}
	last := out.Result.Content[len(out.Result.Content)-1]
	return last.Text + last.Data, !out.Result.IsError
}

func (h *handoffTest) sent(text string, ok bool) spec.Interaction {
	h.Helper()
	var list []spec.Interaction
	if !ok || json.Unmarshal([]byte(text), &list) != nil || len(list) != 1 {
		h.Fatal(text)
	}
	return list[0]
}

func (h *handoffTest) count(query string, args ...any) (n int) {
	h.Helper()
	if e := h.s.store.db.QueryRow(query, args...).Scan(&n); e != nil {
		h.Fatal(e)
	}
	return
}

func (h *handoffTest) download(ref, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/projects/"+h.pid+"/"+filesPath+strings.TrimPrefix(ref, sdk.FileReferencePrefix)+query, nil)
	req.Header.Set("X-User-ID", "1")
	w := httptest.NewRecorder()
	h.s.handleProject(w, req)
	return w
}

func TestFilesGoWithWork(t *testing.T) {
	h := newHandoffTest(t)
	source, err := h.s.storeServerBlob(t.Context(), fileCaller{agentID: h.manager.ID, threadID: "main"}, "figures.csv", "text/csv", []byte("month,total\nMay,12"))
	if err != nil {
		t.Fatal(err)
	}
	// Knowing a handle is not enough to read it.
	if text, ok := h.tool(h.files, "main", systemReadTool, map[string]any{"file": source.Ref}); ok {
		t.Fatal(text)
	}
	args := map[string]any{"key": "a", "to": "files", "title": "Report", "message": "Use the figures", "files": []string{source.Ref}}
	job := h.sent(h.tool(h.manager, "main", "system_delegate", args))
	if len(job.Files) != 1 || job.Files[0].Filename != "figures.csv" || job.Files[0].Size != 18 {
		t.Fatal(job)
	}
	if again := h.sent(h.tool(h.manager, "main", "system_delegate", args)); again.ID != job.ID || !again.Duplicate {
		t.Fatal(again)
	}
	given := job.Files[0].Ref
	if prompt := h.wire.calls[len(h.wire.calls)-1]; !strings.Contains(systemJSON(prompt), strings.TrimPrefix(given, sdk.FileReferencePrefix)) {
		t.Fatal(prompt)
	}
	// Another thread of the recipient may do the work.
	for _, thread := range []string{"main", "helper"} {
		if text, ok := h.tool(h.files, thread, systemReadTool, map[string]any{"file": given}); !ok || !strings.Contains(text, "May,12") {
			t.Fatal(text)
		}
	}
	// Core fills in the bytes of files that only it holds. A handle that came
	// with the work can go back too.
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG picture"))
	reply := h.sent(h.tool(h.files, "main", "system_reply", map[string]any{"key": "b", "parent_id": job.ID, "message": "Done",
		"files": []any{map[string]any{"_binary": true, "base64": png, "mimeType": "image/png", "filename": "../chart.png"}, given}}))
	if len(reply.Files) != 2 || reply.Files[0].Filename != ".._chart.png" || reply.Files[1].Ref != given {
		t.Fatal(reply)
	}
	if data, ok := h.tool(h.manager, "main", systemReadTool, map[string]any{"file": reply.Files[0].Ref}); !ok || data != png {
		t.Fatal(data)
	}
	w := h.work(job.ID)
	if w.Status != spec.WorkDone || len(w.Files) != 1 || len(w.ResultFiles) != 2 {
		t.Fatal(w)
	}
	// Events carry no file names.
	if strings.Contains(string(interactionEvent(h.pid, reply).Data), "chart") {
		t.Fatal("private file name in an event")
	}

	// People download it. The browser never runs what an agent wrote.
	if r := h.download(given, ""); r.Code != 200 || r.Body.String() != "month,total\nMay,12" || !strings.HasPrefix(r.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal(r.Code, r.Header(), r.Body)
	}
	if r := h.download(given, "?view=1"); !strings.HasPrefix(r.Header().Get("Content-Disposition"), "inline") || !strings.HasPrefix(r.Header().Get("Content-Type"), "text/plain") || !strings.Contains(r.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatal(r.Header())
	}
	if r := h.download(source.Ref, ""); r.Code != 404 {
		t.Fatal("a file outside of messages was served", r.Code)
	}

	// The copies go with the messages. The original stays where it was.
	h.exec("UPDATE system_interactions SET updated_at=?,status='completed'", handoffTime(time.Now().AddDate(0, 0, -40)))
	if e := h.s.store.cleanSystemHistory(time.Now(), 30*24*time.Hour); e != nil {
		t.Fatal(e)
	}
	if n, m, kept := h.count("SELECT count(*) FROM system_files"), h.count("SELECT count(*) FROM system_interaction_files"), h.count("SELECT count(*) FROM server_blobs"); n != 0 || m != 0 || kept != 1 {
		t.Fatal(n, m, kept)
	}
	if r := h.download(given, ""); r.Code != 404 {
		t.Fatal(r.Code)
	}
}

func TestFilesStayWithTheirExchange(t *testing.T) {
	h := newHandoffTest(t)
	file := func(name string) []any {
		return []any{map[string]any{"_binary": true, "base64": base64.StdEncoding.EncodeToString([]byte(name)), "mimeType": "text/plain", "filename": name}}
	}
	note := h.sent(h.tool(h.manager, "main", "system_send", map[string]any{"key": "o", "to": spec.Owner, "message": "For you", "files": file("private.txt")}))
	if text, ok := h.tool(h.files, "main", systemReadTool, map[string]any{"file": note.Files[0].Ref}); ok {
		t.Fatal("a teammate read a file for the owner", text)
	}
	if r := h.download(note.Files[0].Ref, ""); r.Code != 200 {
		t.Fatal(r.Code)
	}
	other, err := h.s.store.CreateProject(1, "Other", "", "")
	if err != nil {
		t.Fatal(err)
	}
	home := h.pid
	h.pid = other.ID
	if r := h.download(note.Files[0].Ref, ""); r.Code != 404 {
		t.Fatal("another project served the file", r.Code)
	}
	h.pid = home
	// An app thread can belong to another person, so only the exact thread reads.
	app := seedInstallWithBindings(t, h.s, "desk", sdk.Manifest{Schema: sdk.SchemaCurrent, Name: "desk"}, nil)
	h.exec("UPDATE app_installs SET project_id=?,status='running' WHERE id=?", h.pid, app)
	h.exec("INSERT INTO app_agent_bindings(install_id,agent_id,enabled) VALUES(?,?,1)", app, h.manager.ID)
	for _, thread := range []string{"chat-a", "chat-b"} {
		h.exec("INSERT INTO agent_thread_scopes(agent_id,thread_id,project_id,source_install_id) VALUES(?,?,?,?)", h.manager.ID, thread, h.pid, app)
	}
	mine := h.sent(h.tool(h.manager, "chat-a", "system_delegate", map[string]any{"key": "c", "to": "files", "message": "Look", "files": file("a.txt")}))
	for thread, want := range map[string]bool{"chat-a": true, "chat-b": false} {
		if text, ok := h.tool(h.manager, thread, systemReadTool, map[string]any{"file": mine.Files[0].Ref}); ok != want {
			t.Fatal(thread, text)
		}
	}
	// Bad input changes nothing.
	before := h.count("SELECT count(*) FROM system_interactions")
	many := []any{}
	for i := range spec.MaxFiles + 1 {
		many = append(many, file(itoa64(int64(i)))[0])
	}
	for name, files := range map[string]any{"many": many, "text": []string{"report.pdf"}, "unknown": []string{sdk.FileReferencePrefix + strings.Repeat("ab", 24)}, "broken": []any{map[string]any{"_binary": true, "base64": "%"}}} {
		if text, ok := h.tool(h.manager, "main", "system_send", map[string]any{"key": name, "to": "files", "message": "x", "files": files}); ok {
			t.Fatal(name, text)
		}
	}
	if _, e := h.s.interact(t.Context(), h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "files", Key: "u", Message: "x", Files: []string{mine.Files[0].Ref}}); e == nil {
		t.Fatal("a person attached a file by its handle")
	}
	if n := h.count("SELECT count(*) FROM system_interactions"); n != before {
		t.Fatal(n, before)
	}
	// Files make a call large. Nothing else does.
	if text, ok := h.tool(h.manager, "main", "system_history", map[string]any{"trace_id": strings.Repeat("x", maxSystemCall)}); ok || !strings.Contains(text, "too large") {
		t.Fatal(text)
	}
}

func TestReadFileParts(t *testing.T) {
	h := newHandoffTest(t)
	content := strings.Repeat("é", maxReadText)
	read := func(name, media, data string, offset int) (map[string]any, bool) {
		text, ok := h.tool(h.manager, "main", systemReadTool, map[string]any{"offset": offset, "file": map[string]any{"_binary": true, "base64": base64.StdEncoding.EncodeToString([]byte(data)), "mimeType": media, "filename": name}})
		var v map[string]any
		_ = json.Unmarshal([]byte(text), &v)
		return v, ok
	}
	all, offset := "", 0
	for range 3 {
		v, ok := read("a.md", "", content, offset)
		if !ok {
			t.Fatal(v)
		}
		all += v["text"].(string)
		next, more := v["next_offset"].(float64)
		if !more {
			break
		}
		offset = int(next)
	}
	if all != content {
		t.Fatal(len(all), len(content))
	}
	for name, data := range map[string]string{"a.pdf": "%PDF-1.7", "a.zip": "PK\x03\x04\x00"} {
		if v, ok := read(name, "", data, 0); ok {
			t.Fatal(v)
		}
	}
}

func TestFilesInTestRuns(t *testing.T) {
	pid, c, _ := primitivesFixture(t, `CALL apteva-system_system_send {"key": "f", "to": "@owner", "message": "Here", "files": [{"_binary": true, "base64": "YSxi", "filename": "rows.csv"}]}`)
	const steps = `input: {agent: lead, message: Report please, files: [{name: brief.txt, text: Short}]}
script:
 - {agent: lead, action: delegate, id: w, to: desk, message: Write it, files: [{name: rows.csv, text: "a,b"}]}
 - {agent: desk, action: reply, parent: w, message: Done, files: [{name: Report.pdf}]}
 - {agent: lead, action: reply, parent: input, message: Here it is, files: [{name: Report.pdf}]}
expect:
 - agent_delegated: {from: lead, to: desk, file: rows}
 - work: {owner: desk, status: done, file: .pdf}
 - response_received: {from: lead, to: "@operator", file: FILE}
`
	for file, want := range map[string]bool{"report": true, "invoice": false} {
		run := simulate(t, c, pid, spec.SimulationRequest{Mode: "scripted", Document: strings.Replace(steps, "FILE", file, 1)})
		if run.Passed != want {
			t.Fatalf("%s %s %+v", file, run.Error, run.Checks)
		}
	}
	run := simulate(t, c, pid, spec.SimulationRequest{Document: "input: {agent: desk, message: Send the rows}\nexpect:\n  - message_sent: {from: desk, to: \"@owner\", file: rows.csv}\n"})
	if !run.Passed {
		t.Fatalf("%s %+v %+v", run.Error, run.Checks, run.Trace)
	}
	if v := fillFiles(map[string]any{"file": map[string]any{"_binary": true, "filename": "a.csv", "text": "a,b"}}).(map[string]any)["file"].(map[string]any); v["base64"] != "YSxi" || v["mimeType"] != "text/csv" {
		t.Fatal(v)
	}
}

func TestFilesOfTestRunsAreRemoved(t *testing.T) {
	s, pid, c := systemFixture(t)
	s.environments = NewEnvironmentManager(t.TempDir())
	s.environments.server = s
	applyOffice(t, c, pid, officeTest)
	run := simulate(t, c, pid, spec.SimulationRequest{Mode: "scripted", Document: "input: {agent: files, message: Go, files: [{name: a.txt, text: x}]}\nscript:\n - {agent: files, action: reply, parent: input, message: Done}\nexpect:\n - response_received: {from: files}\n"})
	var n int
	for range 100 {
		if e := s.store.db.QueryRow("SELECT count(*) FROM system_files").Scan(&n); e != nil {
			t.Fatal(e)
		}
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !run.Passed || n != 0 || len(run.Trace) == 0 || len(run.Trace[0].Files) != 1 {
		t.Fatal(run.Error, n, run.Trace)
	}
}
