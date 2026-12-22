// Loaded only by TestInteractionCoreRoundTrip through a temporary go overlay.
package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Use Core's normal tracked inbox, recording provider, outbox and HTTP MCP
// client. The fixture chooses the reply deterministically without inference.
func TestSystemCorePeer(t *testing.T) {
	t.Chdir(t.TempDir())
	provider := newRecordingThreadEventProvider()
	thinker := NewThinker("", provider, &Config{path: configFile, Directive: "Test incoming messages."})
	defer thinker.Stop()
	defer thinker.threads.KillAll()
	api := &APIServer{thinker: thinker}
	thread := os.Getenv("TEST_APP_THREAD")
	if thread != "" {
		useThreadEventProvider(thinker, provider)
		res := postThreadForTest(t, api, thread, map[string]any{"events": []any{map[string]any{"id": "previous", "message": "Earlier conversation"}}})
		if res.Code != 200 {
			t.Fatal(res.Body.String())
		}
		if _, ok := messageContaining(waitThreadEventRequest(t, provider), "Earlier conversation"); !ok {
			t.Fatal("missing earlier message")
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/event", api.postEvent)
	mux.HandleFunc("/event-lifecycle", api.eventLifecycle)
	listener := httptest.NewServer(mux)
	defer listener.Close()
	client, e := connectMCPHTTP("apteva-system", os.Getenv("TEST_SYSTEM_MCP"))
	if e != nil {
		t.Fatal(e)
	}
	defer client.Close()
	tools, e := client.ListTools()
	if e != nil || len(tools) == 0 {
		t.Fatal("missing tools", e)
	}
	dir := os.Getenv("TEST_SYSTEM_DIR")
	if e = os.WriteFile(filepath.Join(dir, "ready"), []byte(listener.URL), 0600); e != nil {
		t.Fatal(e)
	}
	// Start after delivery to exercise durable queued work.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, e := os.Stat(filepath.Join(dir, "sent")); e == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("input never delivered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if thread == "" {
		go thinker.Run()
	}
	messages := waitThreadEventRequest(t, provider)
	if thread != "" {
		if _, found := messageContaining(messages, "Earlier conversation"); !found {
			t.Fatal("lost prior conversation")
		}
	}
	msg, ok := messageContaining(messages, "List project files")
	if !ok {
		t.Fatal("input missing")
	}
	_, body, ok := strings.Cut(msg.Content, "[system interaction] ")
	var envelope struct {
		ID string `json:"id"`
	}
	if !ok || json.NewDecoder(strings.NewReader(body)).Decode(&envelope) != nil || envelope.ID == "" {
		t.Fatal("missing interaction identity", msg.Content)
	}
	waitForLifecycleTypes(t, thinker.eventLifecycle, eventSettled)
	if e = os.WriteFile(filepath.Join(dir, "settled"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	if thread == "" {
		thread = "main"
	}
	reply, e := client.CallTool("system_reply", map[string]string{"parent_id": envelope.ID, "key": "verified", "message": "Three files", "_apteva_caller_thread": thread})
	if e != nil || reply.IsError || !strings.Contains(reply.Text, "delivered") {
		t.Fatal(e, reply.Text)
	}
	for range 500 {
		if len(thinker.eventLifecycle.PendingTransitions()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("outbox not acknowledged")
}
