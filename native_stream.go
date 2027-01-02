package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Stream only the top-level message of a reply addressed to an authenticated
// person's input. Never infer a recipient from the last active tab or thread.
type previewOwner struct {
	project string
	user    int64
}
type previewKey struct {
	agent                 int64
	thread, request, call string
}
type previewBuffer struct {
	raw                        []byte
	at                         time.Time
	owner                      previewOwner
	parent, conversation, text string
	complete                   bool
}
type chatStreams struct {
	mu       sync.Mutex
	calls    map[previewKey]*previewBuffer
	watchers map[chan struct{}]previewOwner
}

func (h *chatStreams) watch(o previewOwner) (<-chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchers == nil {
		h.watchers = make(map[chan struct{}]previewOwner)
	}
	ch := make(chan struct{}, 1)
	h.watchers[ch] = o
	return ch, func() { h.mu.Lock(); delete(h.watchers, ch); h.mu.Unlock() }
}

// A named SSE event only wakes the right person's tabs. Text never goes to
// the project bus, app replay buffers or a stale authenticated connection.
// Fetching the current snapshot rechecks access after reconnect or switching.
func (h *chatStreams) snapshots(o previewOwner, agent int64, conversation string) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	h.prune()
	for k, b := range h.calls {
		if k.agent == agent && b.owner == o && b.conversation == conversation && b.text != "" {
			out[b.parent] = b.text
		}
	}
	return out
}
func (h *chatStreams) prune() {
	for k, b := range h.calls {
		if time.Since(b.at) > 90*time.Second {
			delete(h.calls, k)
		}
	}
}
func (h *chatStreams) forget(parent string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, b := range h.calls {
		if b.parent == parent {
			delete(h.calls, k)
		}
	}
}

type replyChunk struct {
	Tool, ID, Chunk string
	Request         string   `json:"request_id"`
	Executions      []string `json:"execution_ids"`
	Offset          *int
}

func (s *Server) ingestChat(events []TelemetryEvent) {
	h := &s.chatStreams
	changed := map[previewKey]replyChunk{}
	for _, ev := range events {
		if ev.Type != "llm.tool_chunk" || ev.AgentID <= 0 || ev.ThreadID == "" {
			continue
		}
		var c replyChunk
		if json.Unmarshal(ev.Data, &c) != nil || c.Tool != systemReplyTool || c.ID == "" || c.Request == "" || c.Offset == nil || len(c.Executions) == 0 || len(c.Executions) > 64 {
			continue
		}
		k := previewKey{ev.AgentID, ev.ThreadID, c.Request, c.ID}
		h.mu.Lock()
		b := h.calls[k]
		if b == nil && *c.Offset == 0 {
			if h.calls == nil {
				h.calls = make(map[previewKey]*previewBuffer)
			}
			h.prune()
			if len(h.calls) < 128 {
				b = &previewBuffer{}
				h.calls[k] = b
			}
		}
		if b != nil && !b.complete && *c.Offset == len(b.raw) && len(b.raw)+len(c.Chunk) <= 64<<10 {
			b.raw = append(b.raw, c.Chunk...)
			b.at = time.Now()
			changed[k] = c
		}
		h.mu.Unlock()
	}
	for k, c := range changed {
		s.publishPreview(k, c.Executions)
	}
}

func (s *Server) publishPreview(k previewKey, executions []string) {
	h := &s.chatStreams
	h.mu.Lock()
	b := h.calls[k]
	if b == nil || b.complete {
		h.mu.Unlock()
		return
	}
	parent, text, complete := replyPrefix(b.raw)
	if parent == "" || text == "" || b.text == text || (b.parent != "" && b.parent != parent) {
		h.mu.Unlock()
		return
	}
	size := len(b.raw)
	h.mu.Unlock()

	// A resumed turn may belong to a response to a question or approval
	// in the original trace. Require an execution from that exact trace.
	args := []any{parent, k.agent, k.thread, spec.User}
	for _, id := range executions {
		if id == "" {
			return
		}
		args = append(args, id)
	}
	var o previewOwner
	var conversation string
	err := s.store.dbQueryRow(`SELECT x.project_id,json_extract(x.envelope,'$.user_id'),coalesce(json_extract(x.envelope,'$.conversation'),'')
 FROM system_interactions x WHERE x.id=? AND x.recipient_id=? AND x.recipient_thread=? AND x.sender_id=0
 AND x.action='receive' AND x.status='pending' AND json_extract(x.envelope,'$.from')=?
 AND json_extract(x.envelope,'$.simulation_id') IS NULL AND x.work_id=''
 AND EXISTS (SELECT 1 FROM system_interactions y WHERE y.project_id=x.project_id AND y.trace_id=x.trace_id
 AND y.recipient_id=x.recipient_id AND y.recipient_thread=x.recipient_thread AND y.execution_id IN (?`+strings.Repeat(",?", len(executions)-1)+`))`, args...).Scan(&o.project, &o.user, &conversation)
	if err != nil || o.user <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls[k] != b || len(b.raw) != size {
		return
	}
	for old, v := range h.calls {
		if old != k && v.parent == parent {
			if v.at.After(b.at) {
				return
			}
			delete(h.calls, old)
		}
	}
	b.owner, b.parent, b.conversation, b.text, b.complete = o, parent, conversation, text, complete
	for ch, owner := range h.watchers {
		if owner == o {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

// Decode whole fields with the standard JSON parser. Only the unfinished
// string at the message key may be truncated. Withhold split escapes.
func replyPrefix(raw []byte) (parent, text string, complete bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, e := d.Token(); e != nil || tok != json.Delim('{') {
		return
	}
	seen := map[string]bool{}
	for d.More() {
		tok, e := d.Token()
		name, ok := tok.(string)
		if e != nil || !ok || seen[name] {
			return "", "", false
		}
		seen[name] = true
		start := d.InputOffset()
		var field json.RawMessage
		if d.Decode(&field) != nil {
			if name != "message" || parent == "" {
				return "", "", false
			}
			tail := bytes.TrimSpace(raw[start:])
			if len(tail) == 0 || tail[0] != ':' {
				return "", "", false
			}
			tail = bytes.TrimLeft(tail[1:], " \t\r\n")
			if len(tail) == 0 || tail[0] != '"' {
				return "", "", false
			}
			// Discard only an incomplete final escape or UTF-16 surrogate pair.
			n := len(tail)
			for i := 1; i < n; i++ {
				if tail[i] == '"' {
					return "", "", false
				}
				if tail[i] != '\\' {
					continue
				}
				if i+1 == n {
					n = i
					break
				}
				if tail[i+1] == 'u' {
					if i+6 > n || (i+12 > n && (tail[i+2] == 'd' || tail[i+2] == 'D') && strings.ContainsRune("89abAB", rune(tail[i+3]))) {
						n = i
						break
					}
					i += 5
				} else {
					i++
				}
			}
			if json.Unmarshal(append(tail[:n:n], '"'), &text) != nil {
				return "", "", false
			}
			return parent, text, false
		}
		switch name {
		case "parent_id":
			if json.Unmarshal(field, &parent) != nil {
				return "", "", false
			}
		case "message":
			if json.Unmarshal(field, &text) != nil {
				return "", "", false
			}
			complete = true
		}
	}
	return
}

func (s *Server) stopChat(w http.ResponseWriter, r *http.Request, pid string, uid, agent int64, id, conversation string) {
	x, err := s.store.interaction(pid, id)
	if err != nil || x.UserID != uid || x.From != spec.User || x.Action != "receive" || x.SimulationID != "" || x.RecipientID != agent || x.Conversation != conversation || x.WorkID != "" {
		writeRouteError(w, deniedRoute())
		return
	}
	conflict := func() { http.Error(w, "No isolated response is currently generating.", 409) }
	if x.Status != "pending" || x.ExecutionID == "" || s.agents == nil {
		conflict()
		return
	}
	port := s.agents.GetPort(agent)
	if port == 0 {
		conflict()
		return
	}
	body, _ := json.Marshal(map[string]string{"execution_id": x.ExecutionID, "thread_id": x.recipientThread})
	req, err := http.NewRequestWithContext(r.Context(), "POST", fmt.Sprintf("http://127.0.0.1:%d/events/stop", port), bytes.NewReader(body))
	if err != nil {
		conflict()
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.agents.GetCoreAPIKey(agent))
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		conflict()
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 204 {
		conflict()
		return
	}
	// Core settles with generation_stopped. Reflect that immediately even
	// when the durable event relay is catching up. Never clobber a final reply.
	_, err = s.store.dbExec("UPDATE system_interactions SET status='cancelled',updated_at=? WHERE project_id=? AND id=? AND status='pending' AND execution_id=?", systemNow(), pid, id, x.ExecutionID)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	if row, e := s.store.interaction(pid, id); e == nil {
		s.notifyInteraction(pid, row.Interaction, false)
	}
	writeJSON(w, map[string]string{"conversation": conversation})
}
