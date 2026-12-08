package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"sync"
	"time"
)

// The project change stream tells a dashboard tab when one of the lists it
// shows has changed, so the tab re-reads that list then instead of every few
// seconds.
//
// One watcher runs per project while at least one tab is subscribed. Each
// second it reads a small fingerprint of each list and tells every subscriber
// which ones moved. The fingerprint is taken from stored and runtime state,
// not from hooks at every write, so no change can be missed by a code path
// that forgot to announce it. The cost grows with the number of projects
// being watched, not with the number of open tabs.

const (
	projectChangeAgents = "agents"
	projectChangeApps   = "apps"

	projectChangeInterval = time.Second
	projectChangePing     = 20 * time.Second
)

type projectChange struct {
	Topic string `json:"topic"`
}

type projectChangeHub struct {
	mu       sync.Mutex
	watchers map[string]*projectChangeWatcher
}

type projectChangeWatcher struct {
	subs   map[chan projectChange]struct{}
	cancel context.CancelFunc
}

// subscribe returns a channel of changes in the project and a function that
// ends the subscription. The first subscriber starts the project's watcher
// and the last one leaving stops it.
func (h *projectChangeHub) subscribe(s *Server, projectID string) (<-chan projectChange, func()) {
	ch := make(chan projectChange, 8)
	h.mu.Lock()
	if h.watchers == nil {
		h.watchers = map[string]*projectChangeWatcher{}
	}
	w := h.watchers[projectID]
	if w == nil {
		ctx, cancel := context.WithCancel(context.Background())
		w = &projectChangeWatcher{subs: map[chan projectChange]struct{}{}, cancel: cancel}
		h.watchers[projectID] = w
		go h.watch(ctx, s, projectID, w)
	}
	w.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(w.subs, ch)
		if len(w.subs) == 0 && h.watchers[projectID] == w {
			delete(h.watchers, projectID)
			w.cancel()
		}
	}
}

func (h *projectChangeHub) watch(ctx context.Context, s *Server, projectID string, w *projectChangeWatcher) {
	ticker := time.NewTicker(projectChangeInterval)
	defer ticker.Stop()
	last := map[string][32]byte{}
	first := true
	for {
		for topic, read := range map[string]func(context.Context, string) ([32]byte, error){
			projectChangeAgents: s.agentListFingerprint,
			projectChangeApps:   s.appListFingerprint,
		} {
			sum, err := read(ctx, projectID)
			if err != nil {
				continue // keep the last good fingerprint; try again next tick
			}
			if !first && sum != last[topic] {
				h.publish(w, projectChange{Topic: topic})
			}
			last[topic] = sum
		}
		first = false
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *projectChangeHub) publish(w *projectChangeWatcher, change projectChange) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range w.subs {
		select {
		case ch <- change:
		default:
			// A subscriber this far behind already has the same topic
			// queued; one re-read covers both.
		}
	}
}

func fingerprintRows(h hash.Hash, rows interface {
	Next() bool
	Columns() ([]string, error)
	Scan(...any) error
}) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(cols))
	targets := make([]any, len(cols))
	for i := range values {
		targets[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		for _, v := range values {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			fmt.Fprintf(h, "%v\x1f", v)
		}
		h.Write([]byte{'\x1e'})
	}
	return nil
}

// agentListFingerprint covers what the agent lists show: which agents the
// project has, their names and modes, and whether each is running, failed to
// start, or lost its provider.
func (s *Server) agentListFingerprint(ctx context.Context, projectID string) ([32]byte, error) {
	h := sha256.New()
	rows, err := s.store.dbQueryContext(ctx,
		`SELECT id, name, COALESCE(mode,''), COALESCE(kind,''), COALESCE(core_version,'')
		 FROM agents WHERE COALESCE(project_id,'') = ? ORDER BY id`, projectID)
	if err != nil {
		return [32]byte{}, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		var name, mode, kind, version string
		if err := rows.Scan(&id, &name, &mode, &kind, &version); err != nil {
			rows.Close()
			return [32]byte{}, err
		}
		ids = append(ids, id)
		fmt.Fprintf(h, "%d\x1f%s\x1f%s\x1f%s\x1f%s\x1e", id, name, mode, kind, version)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return [32]byte{}, err
	}
	for _, id := range ids {
		running := s.agents.IsRunning(id)
		unavailable := false
		if info, ok := s.agents.CachedCoreRuntimeInfo(id); ok {
			unavailable = info.ProviderUnavailable != nil
		}
		fmt.Fprintf(h, "%d\x1f%t\x1f%t\x1f%t\x1e", id, running, unavailable, s.agents.LastStartError(id) != nil)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// appListFingerprint covers what the app lists show: the project's and the
// global installations with their state and version, and the project's
// connections, which the app list also draws from.
func (s *Server) appListFingerprint(ctx context.Context, projectID string) ([32]byte, error) {
	h := sha256.New()
	for _, q := range []string{
		`SELECT id, COALESCE(status,''), COALESCE(status_message,''), COALESCE(error_message,''),
			COALESCE(version,''), COALESCE(has_pending_options,0), COALESCE(pending_manifest_json,'') != '',
			COALESCE(installation_name,''), COALESCE(is_default,0), COALESCE(integration_bindings,''),
			COALESCE(default_for_new_agents,0)
		 FROM app_installs WHERE COALESCE(project_id,'') IN (?, '') ORDER BY id`,
		`SELECT id, COALESCE(status,''), name FROM connections WHERE COALESCE(project_id,'') IN (?, '') ORDER BY id`,
	} {
		rows, err := s.store.dbQueryContext(ctx, q, projectID)
		if err != nil {
			return [32]byte{}, err
		}
		err = fingerprintRows(h, rows)
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return [32]byte{}, err
		}
		h.Write([]byte{'\x1d'})
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// GET /api/changes/stream?project_id=…
//
// Server-sent events, one per changed list: data: {"topic":"agents"}. The
// stream carries no data to merge: a client re-reads the list the topic
// names, and re-reads every list when the stream (re)connects.
func (s *Server) handleProjectChangeStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	projectID := r.URL.Query().Get("project_id")
	if _, _, ok := s.requireProjectAccess(w, r, projectID, ProjectViewer); !ok {
		return
	}
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")

	changes, cancel := s.projectChanges.subscribe(s, projectID)
	defer cancel()
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	ping := time.NewTicker(projectChangePing)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
		case change := <-changes:
			raw, _ := json.Marshal(change)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
				return
			}
		}
		flusher.Flush()
	}
}
