package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// The product without apps: a real server and real Core on an empty database,
// no access to an app store or any other outside address, and a scripted local
// model. A new user signs up, creates an agent, chats, lets it delegate,
// answers its question, gets scheduled work and reaches a budget.
func TestUsableWithoutApps(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and launches the server and Core")
	}
	bin := t.TempDir()
	build := func(dir, name, target string) {
		cmd := exec.Command("go", "build", "-o", filepath.Join(bin, name), target)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("build %s: %v\n%s", name, err, out)
		}
	}
	var builds sync.WaitGroup
	builds.Go(func() { build(".", "apteva-server", ".") })
	builds.Go(func() { build(filepath.Join("..", "core"), "apteva-core", "./cmd/apteva-core") })
	builds.Wait()
	if t.Failed() {
		t.FailNow()
	}

	// Everything that is not local goes to a proxy that refuses it.
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "this server has no internet access", http.StatusBadGateway)
	}))
	defer outside.Close()
	model := &scriptedModel{done: map[string]bool{}, waits: map[string]string{}}
	llm := httptest.NewServer(model)
	defer llm.Close()

	home := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	const setup = "setup-token-of-this-test"
	logPath := filepath.Join(home, "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	server := exec.Command(filepath.Join(bin, "apteva-server"))
	server.Dir = home
	server.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "APTEVA_HOME=" + home,
		"PORT=" + port, "CORE_CMD=" + filepath.Join(bin, "apteva-core"), "APTEVA_SETUP_TOKEN=" + setup,
		"HTTP_PROXY=" + outside.URL, "HTTPS_PROXY=" + outside.URL, "NO_PROXY=127.0.0.1,localhost",
		// The model runs on this machine.
		"APTEVA_ALLOW_PRIVATE_INTEGRATION_HOSTS=1"}
	server.Stdout, server.Stderr = logFile, logFile
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		exited := make(chan struct{})
		go func() { _ = server.Wait(); close(exited) }()
		select {
		case <-exited:
		case <-time.After(20 * time.Second):
			_ = server.Process.Kill()
		}
		if t.Failed() {
			if raw, err := os.ReadFile(logPath); err == nil {
				t.Logf("server log:\n%s", raw[max(0, len(raw)-12000):])
			}
			t.Logf("model saw:\n%s", model.log())
		}
	}()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 30 * time.Second}
	base := "http://127.0.0.1:" + port + "/api"
	try := func(method, path string, in, out any) (int, string) {
		raw, _ := json.Marshal(in)
		req, _ := http.NewRequest(method, base+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Setup-Token", setup)
		res, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if out != nil && res.StatusCode < 300 {
			if err := json.Unmarshal(body, out); err != nil {
				return 0, fmt.Sprintf("%v: %s", err, body)
			}
		}
		return res.StatusCode, string(body)
	}
	call := func(method, path string, in, out any) {
		t.Helper()
		if code, body := try(method, path, in, out); code < 200 || code > 299 {
			t.Fatalf("%s %s: %d %s", method, path, code, body)
		}
	}
	eventually := func(what string, limit time.Duration, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(limit); !ok(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("timeout: %s", what)
			}
		}
	}

	// Sign up.
	eventually("server start", 60*time.Second, func() bool { code, _ := try("GET", "/health", nil, nil); return code == 200 })
	account := map[string]string{"email": "owner@example.test", "password": "a-long-test-password"}
	call("POST", "/auth/register", account, nil)
	call("POST", "/auth/login", account, nil)
	var status struct {
		Project  string `json:"project_id"`
		Provider bool   `json:"provider_configured"`
	}
	call("GET", "/auth/onboarding/status", nil, &status)
	call("POST", "/connections", map[string]any{"source": "local", "app_slug": "ollama", "name": "Local model", "auth_type": "none", "project_id": status.Project, "auto_mcp": false, "credentials": map[string]string{"host": llm.URL}}, nil)
	call("GET", "/auth/onboarding/status", nil, &status)
	if !status.Provider {
		t.Fatal("the local model is not a provider")
	}
	call("POST", "/auth/onboarding/complete", map[string]string{"interface_level": "business"}, nil)

	// Create two agents and let the first hand work to the second.
	create := func(name, job string) int64 {
		var a struct{ ID int64 }
		call("POST", "/agents", map[string]any{"name": name, "directive": job, "mode": "autonomous", "project_id": status.Project, "start": true, "include_channels": false}, &a)
		return a.ID
	}
	ada, ben := create("Ada", "Help the owner. Ben counts things."), create("Ben", "Count things.")
	system := "/projects/" + url.PathEscape(status.Project) + "/system"
	change := func(edit func(doc map[string]any, key map[int64]string)) {
		t.Helper()
		var now struct {
			Revision   int
			Definition map[string]any
			AgentIDs   map[string]int64 `json:"agent_ids"`
		}
		call("GET", system, nil, &now)
		keys := map[int64]string{}
		for k, id := range now.AgentIDs {
			keys[id] = k
		}
		edit(now.Definition, keys)
		raw, _ := json.Marshal(now.Definition)
		in := map[string]any{"document": string(raw)}
		var plan struct {
			Base     int
			Plan     string
			CanApply bool `json:"can_apply"`
			Problems []string
		}
		call("POST", system+"/diff", in, &plan)
		if !plan.CanApply || len(plan.Problems) > 0 {
			t.Fatalf("%+v", plan)
		}
		in["base"], in["plan"] = plan.Base, plan.Plan
		call("POST", system+"/apply", in, nil)
	}
	var lead, mate string
	change(func(doc map[string]any, key map[int64]string) {
		lead, mate = key[ada], key[ben]
		agents := doc["agents"].(map[string]any)
		agents[lead].(map[string]any)["communication"] = map[string]any{"delegate": []string{mate}}
		doc["triggers"] = map[string]any{"report": map[string]any{"agent": lead, "title": "Weekly report", "message": "Write the report",
			"schedule": map[string]any{"every": "week", "on": []string{"monday"}, "at": "09:00", "timezone": "Europe/Paris"}}}
	})
	model.team(mate)
	eventually("agents run", 60*time.Second, func() bool {
		var list []struct{ Status string }
		call("GET", "/agents?project_id="+url.QueryEscape(status.Project), nil, &list)
		return !slices.ContainsFunc(list, func(a struct{ Status string }) bool { return a.Status != "running" })
	})

	n := 0
	say := func(text string) spec.Interaction {
		t.Helper()
		n++
		var x spec.Interaction
		call("POST", system+"/interactions?agent_id="+fmt.Sprint(ada), map[string]any{"action": "receive", "key": fmt.Sprintf("message-%d", n), "agent": lead, "message": text}, &x)
		return x
	}
	// The chat reads the conversation of one person with one agent.
	chat := func() []spec.Interaction {
		var page spec.History
		call("GET", system+"/interactions?mine=1&agent_id="+fmt.Sprint(ada), nil, &page)
		return page.Interactions
	}
	replied := func(parent, text string) func() bool {
		return func() bool {
			return slices.ContainsFunc(chat(), func(x spec.Interaction) bool {
				return x.Action == "reply" && x.Parent == parent && strings.Contains(x.Message, text)
			})
		}
	}
	var asked struct{ Requests []spec.Interaction }
	question := func(text string) func() bool {
		return func() bool {
			call("GET", system+"/requests", nil, &asked)
			return len(asked.Requests) == 1 && strings.Contains(asked.Requests[0].Message, text)
		}
	}

	eventually("chat answer", 20*time.Second, replied(say("Hello").ID, "I am Ada"))
	eventually("the agent writes by itself", 30*time.Second, func() bool {
		var news spec.History
		call("GET", system+"/news", nil, &news)
		return len(news.Interactions) == 1 && news.Interactions[0].Message == "One thing you should know"
	})
	eventually("delegated work", 20*time.Second, replied(say("Count the files").ID, "Ben counted three"))

	// Ben is stopped when the work is sent, and Ada when his answer comes.
	run := func(id int64, action string) {
		t.Helper()
		call("POST", fmt.Sprintf("/agents/%d/%s", id, action), nil, nil)
	}
	counted := func(status, problem string) func() bool {
		return func() bool {
			var work struct{ Items []spec.WorkItem }
			call("GET", system+"/work", nil, &work)
			return len(work.Items) > 0 && work.Items[0].Title == "Count" && work.Items[0].Status == status && work.Items[0].Problem == problem
		}
	}
	run(ben, "stop")
	late := say("Count the files")
	eventually("work waits for Ben", 20*time.Second, counted("open", waitsForAgent))
	run(ada, "stop")
	run(ben, "start")
	eventually("Ben gets the work and answers", 60*time.Second, counted("done", ""))
	if replied(late.ID, "Ben counted three")() {
		t.Fatal("Ada answered while she was stopped")
	}
	run(ada, "start")
	eventually("Ada gets the answer", 60*time.Second, replied(late.ID, "Ben counted three"))

	choice := say("Pick a color")
	eventually("question", 20*time.Second, question("Which color?"))
	call("POST", system+"/requests", map[string]string{"id": asked.Requests[0].ID, "message": "Blue"}, nil)
	eventually("answer used", 20*time.Second, replied(choice.ID, "Blue it is"))

	// Let the weekly time come now. The server finds it by itself.
	db, err := sql.Open("sqlite", filepath.Join(home, "apteva.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if res, err := db.Exec("UPDATE agent_schedules SET next_at=?", time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	} else if rows, _ := res.RowsAffected(); rows != 1 {
		t.Fatal("no saved schedule")
	}
	eventually("scheduled work", 90*time.Second, func() bool {
		var work struct{ Items []spec.WorkItem }
		call("GET", system+"/work", nil, &work)
		return slices.ContainsFunc(work.Items, func(w spec.WorkItem) bool {
			return w.Title == "Weekly report" && w.Status == "done" && strings.Contains(w.Result, "Report done")
		})
	})

	// The model reported tokens for every call, so this budget is used up.
	change(func(doc map[string]any, _ map[int64]string) {
		doc["policies"] = map[string]any{"budget": map[string]any{"tokens": 1000, "period": "day"}}
	})
	var held *spec.Interaction
	eventually("budget question", 90*time.Second, func() bool {
		call("GET", system+"/requests", nil, &asked)
		if len(asked.Requests) > 0 {
			held = &asked.Requests[0]
		}
		return held != nil
	})
	if !strings.Contains(strings.ToLower(held.Message), "budget") {
		t.Fatalf("%+v", held)
	}
	call("POST", system+"/requests", map[string]string{"id": held.ID, "message": held.Choices[0]}, nil)
	eventually("work after the budget question", 20*time.Second, replied(say("Hello again").ID, "I am Ada"))

	// No app was needed, installed or silently added.
	var installs []struct{ Name string }
	call("GET", "/apps?project_id="+url.QueryEscape(status.Project), nil, &installs)
	if len(installs) != 0 {
		t.Fatalf("installed apps: %+v", installs)
	}
}

// scriptedModel speaks the chat completions protocol. It reads the messages the
// server delivers and calls the team tools like a model would.
type scriptedModel struct {
	mu    sync.Mutex
	mate  string
	done  map[string]bool
	waits map[string]string // The message that open work belongs to.
	seen  strings.Builder
}

func (m *scriptedModel) team(mate string) { m.mu.Lock(); m.mate = mate; m.mu.Unlock() }
func (m *scriptedModel) log() string      { m.mu.Lock(); defer m.mu.Unlock(); return m.seen.String() }

func (m *scriptedModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/tags" {
		writeJSON(w, map[string]any{"models": []any{map[string]string{"name": "local-test", "model": "local-test"}}})
		return
	}
	if r.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, r)
		return
	}
	var in struct{ Messages []struct{ Content any } }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var calls []any
	use := func(tool string, args map[string]any) {
		args["key"] = fmt.Sprintf("model-%d", m.seen.Len())
		raw, _ := json.Marshal(args)
		fmt.Fprintf(&m.seen, "call %s %s\n", tool, raw)
		calls = append(calls, map[string]any{"index": len(calls), "id": args["key"], "type": "function", "function": map[string]any{"name": systemMCPName + "_" + tool, "arguments": string(raw)}})
	}
	reply := func(parent, text string) {
		use("system_reply", map[string]any{"parent_id": parent, "message": text})
	}
	for _, msg := range in.Messages {
		text, _ := json.Marshal(msg.Content)
		var plain string
		if json.Unmarshal(text, &plain) != nil {
			plain = string(text)
		}
		for _, part := range strings.Split(plain, "[system interaction] ")[1:] {
			var x struct {
				ID, Action, Message string
			}
			if json.NewDecoder(strings.NewReader(part)).Decode(&x) != nil || m.done[x.ID] {
				continue
			}
			m.done[x.ID] = true
			fmt.Fprintf(&m.seen, "got %s %s\n", x.Action, x.Message)
			switch {
			case x.Action == "reply" && x.Message == "Blue":
				reply(m.waits["color"], "Blue it is")
			case x.Action == "reply" && x.Message == "three":
				reply(m.waits["count"], "Ben counted three")
			case x.Action == "delegate":
				reply(x.ID, "three")
			case x.Message == "Count the files":
				m.waits["count"] = x.ID
				use("system_delegate", map[string]any{"to": m.mate, "parent_id": x.ID, "title": "Count", "message": "Count them"})
			case x.Message == "Pick a color":
				m.waits["color"] = x.ID
				use("system_request", map[string]any{"to": spec.Owner, "parent_id": x.ID, "message": "Which color?", "choices": []string{"Red", "Blue"}})
			case x.Message == "Write the report":
				reply(x.ID, "Report done")
			case x.Message == "Hello":
				reply(x.ID, "I am Ada")
				use("system_send", map[string]any{"to": spec.Owner, "message": "One thing you should know"})
			case x.Action == "receive":
				reply(x.ID, "I am Ada")
			}
		}
	}
	delta, finish := map[string]any{"content": "Done."}, "stop"
	if len(calls) > 0 {
		delta, finish = map[string]any{"tool_calls": calls}, "tool_calls"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		"usage": map[string]any{"prompt_tokens": 400, "completion_tokens": 20, "total_tokens": 420}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
}
