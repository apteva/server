package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/apteva/app-sdk"
)

// Separate replay buffers prevent project events from entering legacy agent
// subscriptions. History and delivery still use the telemetry cursor protocol.
func (s *Server) activityBroadcaster() *TelemetryBroadcaster {
	s.activityOnce.Do(func() { s.activityBus = NewTelemetryBroadcaster() })
	return s.activityBus
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request, install int64) {
	if r.Method != http.MethodGet {
		http.Error(w, "read-only activity", http.StatusMethodNotAllowed)
		return
	}
	p, ok := s.telemetryPrincipal(w, r, install)
	if !ok {
		return
	}
	if p.project == "" {
		http.Error(w, "project required", 400)
		return
	}
	if !p.observer {
		http.Error(w, "observation required", 403)
		return
	}
	var providers []sdk.ActivityProvider
	for _, name := range []string{"agent", "tool", "app", "integration", "event"} {
		providers = append(providers, sdk.ActivityProvider{ActivityContract: sdk.ActivityContract{Contract: name, Version: 1}})
	}
	// Discover from the same installed manifest used at AppBus commit time.
	rows, err := s.store.dbQueryContext(r.Context(), `SELECT i.id,a.name,COALESCE(NULLIF(i.manifest_json,''),a.manifest_json)
 FROM app_installs i JOIN apps a ON a.id=i.app_id JOIN users u ON u.id=i.installed_by
 WHERE i.status='running' AND i.private=0 AND (COALESCE(i.project_id,'')='' OR i.project_id=?)
 AND (u.role='admin' OR EXISTS(SELECT 1 FROM project_members pm WHERE pm.project_id=? AND pm.user_id=u.id AND pm.role IN ('owner','editor','viewer'))) ORDER BY i.id`, p.project, p.project)
	if err != nil {
		http.Error(w, "activity discovery unavailable", 503)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var app, raw string
		if err := rows.Scan(&id, &app, &raw); err != nil {
			http.Error(w, "activity discovery unavailable", 503)
			return
		}
		var manifest sdk.Manifest
		if json.Unmarshal([]byte(raw), &manifest) != nil || manifest.Name != app || sdk.ValidateManifest(&manifest) != nil {
			continue
		}
		for _, c := range manifest.Provides.ActivityContracts() {
			providers = append(providers, sdk.ActivityProvider{ActivityContract: c, ActivityView: manifest.Provides.ActivityView, InstallID: id, App: app})
		}
	}
	if rows.Err() != nil {
		http.Error(w, "activity discovery unavailable", 503)
		return
	}
	writeJSON(w, providers)
}

const insertActivity = `INSERT INTO project_activity(id,project_id,agent_id,peer_id,type,time,data) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`

func activityArgs(ev TelemetryEvent) []any {
	return []any{ev.ID, ev.activityProject, ev.AgentID, ev.activityPeer, ev.Type, ev.Time.Format(time.RFC3339Nano), string(ev.Data)}
}

// Native observations originate in Server. App-derived records can only be
// written inside the accepted AppBus event's transaction below.
func (s *Server) saveNativeActivity(ctx context.Context, at time.Time, project, kind string, agent, peer int64, m sdk.ActivityMetadata) error {
	s.activityWipeMu.RLock()
	defer s.activityWipeMu.RUnlock()
	if !at.After(s.activityWipedAt) {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ev := TelemetryEvent{ID: rand.Text(), Time: at, Type: kind, AgentID: agent, activityPeer: peer, activityProject: project, Data: b}
	if _, err := s.store.dbExecContext(ctx, insertActivity, activityArgs(ev)...); err != nil {
		return err
	}
	s.activityBroadcaster().Broadcast([]TelemetryEvent{ev})
	return nil
}

// An invalid mapping or a failing snapshot write must not lose an accepted
// business event. Stage the projection atomically, then broadcast after commit.
func stageAppActivity(tx *sql.Tx, ev AppEvent, key string, manifest sdk.Manifest, staged *TelemetryEvent) error {
	if ev.ProjectID == "" || manifest.Name != ev.App {
		return nil
	}
	projected, err := manifest.Provides.ProjectActivity(ev.App, ev.Topic, ev.Data)
	if err != nil || projected == nil {
		return err
	}
	var allowed int
	err = tx.QueryRow(`SELECT 1 FROM app_installs i JOIN users u ON u.id=i.installed_by
 WHERE i.id=? AND (COALESCE(i.project_id,'')='' OR i.project_id=?)
 AND (u.role='admin' OR EXISTS(SELECT 1 FROM project_members pm WHERE pm.project_id=? AND pm.user_id=u.id AND pm.role IN ('owner','editor','viewer')))`, ev.InstallID, ev.ProjectID, ev.ProjectID).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("publisher scope: %w", err)
	}
	for _, id := range []int64{projected.AgentID, projected.PeerID} {
		if id != 0 && tx.QueryRow("SELECT 1 FROM agents WHERE id=? AND project_id=? AND kind='user'", id, ev.ProjectID).Scan(&allowed) != nil {
			return fmt.Errorf("invalid project agent")
		}
	}
	m := projected.Metadata
	m.Source, m.InstallID = "app", ev.InstallID
	// Never expose raw publisher keys, which may contain private identifiers.
	m.EventID = fmt.Sprintf("bus_%x", sha256.Sum256([]byte(key)))
	if ev.activityTrace != "" {
		m.TraceID = ev.activityTrace
	} else if m.TraceID == "" {
		m.TraceID = m.EventID
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	row := TelemetryEvent{ID: m.EventID, Time: ev.Time, Type: projected.Type, AgentID: projected.AgentID, activityPeer: projected.PeerID, activityProject: ev.ProjectID, Data: b}
	if _, err = tx.Exec("SAVEPOINT app_activity"); err != nil {
		return err
	}
	defer tx.Exec("RELEASE app_activity")
	res, err := tx.Exec(insertActivity, activityArgs(row)...)
	if err == nil {
		var n int64
		n, err = res.RowsAffected()
		if err == nil && n == 0 {
			return nil
		}
	}
	if err == nil && m.Snapshot != nil {
		var raw []byte
		raw, err = json.Marshal(m.Snapshot)
		if err == nil {
			_, err = tx.Exec(`INSERT INTO project_activity_snapshots(project_id,install_id,revision,updated_at,snapshot)
 VALUES(?,?,?,?,?) ON CONFLICT(project_id,install_id) DO UPDATE SET revision=excluded.revision,updated_at=excluded.updated_at,snapshot=excluded.snapshot WHERE excluded.revision>project_activity_snapshots.revision`, ev.ProjectID, ev.InstallID, m.Snapshot.Revision, ev.Time.Format(time.RFC3339Nano), string(raw))
		}
	}
	if err != nil {
		if _, rollbackErr := tx.Exec("ROLLBACK TO app_activity"); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	*staged = row
	return nil
}

// Activity recording must never turn a completed provider call into a retry.
func (s *Server) nativeActivity(project, kind string, agent, install int64, trace string, n sdk.NativeActivity) {
	if project == "" || s.store == nil || s.store.db == nil {
		return
	}
	if s.installedApps != nil {
		for _, id := range []int64{install, n.TargetInstallID} {
			if id > 0 {
				if a := s.installedApps.Get(id); a != nil && (a.ProjectID != "" && a.ProjectID != project) {
					return
				}
			}
		}
	}
	if !telemetryIdentifier(n.Operation) {
		n.Operation = ""
	}
	if !telemetryIdentifier(n.Service) {
		n.Service = ""
	}
	if !telemetryIdentifier(trace) {
		trace = ""
	}
	m := sdk.ActivityMetadata{Source: "server", InstallID: install, Native: &n}
	m.Contract, _, _ = strings.Cut(kind, ".")
	m.Version = 1
	m.TraceID = trace
	at := time.Now().UTC()
	write := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		return s.saveNativeActivity(ctx, at, project, kind, agent, n.ActorAgentID, m)
	}
	if s.activityWriter != nil {
		s.activityWriter.submit(write)
	} else {
		_ = write()
	}
}

func (s *Server) beginActivity(project, family string, agent, install int64, trace string, n sdk.NativeActivity) func(bool) {
	n.CallID = rand.Text()
	if trace == "" {
		trace = n.CallID
	}
	s.nativeActivity(project, family+".started", agent, install, trace, n)
	started := time.Now()
	return func(success bool) {
		n.DurationMS = time.Since(started).Milliseconds()
		outcome := ".failed"
		if success {
			outcome = ".completed"
		}
		s.nativeActivity(project, family+outcome, agent, install, trace, n)
	}
}

func (s *Server) agentActivityActor(r *http.Request) sdk.NativeActivity {
	var n sdk.NativeActivity
	if r != nil {
		n.ActorAgentID = s.internalCallerAgent(r)
		if n.ActorAgentID == 0 {
			n.ActorAgentID = gatewayCallerAgent(r.Context())
		}
		if n.ActorAgentID == 0 {
			n.ActorUserID = getUserID(r)
		}
	}

	return n
}
func (s *Server) agentActivity(r *http.Request, agent *Agent, kind, operation string, target int64) {
	n := s.agentActivityActor(r)
	n.Operation, n.TargetInstallID = operation, target
	s.nativeActivity(agent.ProjectID, "agent."+kind, agent.ID, 0, "", n)
}

func (s *Server) configActivity(r *http.Request, a *Agent, before map[int64]bool) {
	n := s.agentActivityActor(r)
	n.Operation = "config"
	s.agentChangeActivity(a, "updated", n, "", before)
}

// Publish only after commit. A nil baseline means that bindings didn't change.
func (s *Server) agentChangeActivity(a *Agent, kind string, n sdk.NativeActivity, trace string, before map[int64]bool) {
	s.nativeActivity(a.ProjectID, "agent."+kind, a.ID, 0, trace, n)
	if before == nil {
		return
	}
	after, err := s.store.agentAppInstallIDs(a.ID)
	if err != nil {
		return
	}
	n.Operation = "app"
	for id := range before {
		if !after[id] {
			n.TargetInstallID = id
			s.nativeActivity(a.ProjectID, "agent.attachment.removed", a.ID, 0, trace, n)
		}
	}
	for id := range after {
		if !before[id] {
			n.TargetInstallID = id
			s.nativeActivity(a.ProjectID, "agent.attachment.added", a.ID, 0, trace, n)
		}
	}
}

func (s *Server) integrationActivity(r *http.Request, conn *Connection, install int64, operation, environment string) func(bool) {
	if environment != "" || conn == nil {
		return func(bool) {}
	}
	agent, _ := s.fileReferenceAgent(r)
	project := conn.ProjectID
	if project == "" && install != 0 && s.installedApps != nil {
		if a := s.installedApps.Get(install); a != nil {
			project = a.ProjectID
		}
	}
	if agent > 0 {
		a, err := s.store.GetAgentByIDContext(r.Context(), agent)
		if err != nil || project != "" && a.ProjectID != project {
			agent = 0
		} else {
			project = a.ProjectID
		}
	}
	return s.beginActivity(project, "integration.call", agent, install, r.Header.Get(sdk.HeaderActivityTrace), sdk.NativeActivity{Service: conn.AppSlug, ConnectionID: conn.ID, Operation: operation})
}

func (s *Server) eventActivity(ev AppEvent, action string, target int64) {
	trace := ev.activityTrace
	if trace == "" {
		trace = fmt.Sprintf("event-%d-%d-%d", ev.InstallID, ev.Time.UnixNano(), ev.Seq)
	}
	s.nativeActivity(ev.ProjectID, "event."+action, 0, ev.InstallID, trace, sdk.NativeActivity{Operation: ev.Topic, TargetInstallID: target})
}

func appActivityContext(r *http.Request) context.Context {
	trace := r.Header.Get(sdk.HeaderActivityTrace)
	if !telemetryIdentifier(trace) {
		trace = rand.Text()
	}
	return sdk.WithActivityTrace(r.Context(), trace)
}

// Inspect small MCP envelopes without buffering the proxy response or
// retaining any arguments, content or error messages in telemetry.
type toolActivityResponse struct {
	io.ReadCloser
	prefix          []byte
	complete, large bool
}

func (o *toolActivityResponse) Read(b []byte) (int, error) {
	n, err := o.ReadCloser.Read(b)
	if len(o.prefix)+n > 64<<10 {
		o.large = true
		o.prefix = nil
	}
	if !o.large {
		o.prefix = append(o.prefix, b[:n]...)
	}
	if err == io.EOF {
		o.complete = true
	}
	return n, err
}
func (o *toolActivityResponse) success() bool {
	return o.complete && (o.large || appCallProtocolError(o.prefix) == nil)
}

// Native observations are best effort. A slow SQLite writer must not hold
// the request path, particularly for batches, or cause a caller to retry.
type activityWriter struct {
	mu      sync.Mutex
	queue   chan func() error
	done    chan struct{}
	dropped atomic.Uint64
}

func (s *Server) startActivityWriter() *activityWriter {
	w := &activityWriter{queue: make(chan func() error, 1024), done: make(chan struct{})}
	queue := w.queue
	go func() {
		defer close(w.done)
		for write := range queue {
			if err := write(); err != nil {
				w.drop()
			}
		}
	}()
	return w
}
func (w *activityWriter) drop() {
	if n := w.dropped.Add(1); n == 1 || n%1000 == 0 {
		log.Printf("[ACTIVITY] %d observations dropped", n)
	}
}
func (w *activityWriter) submit(write func() error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.queue <- write:
	default:
		w.drop()
	}
}
func (w *activityWriter) close() {
	w.mu.Lock()
	close(w.queue)
	w.queue = nil
	w.mu.Unlock()
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		log.Print("[ACTIVITY] shutdown flush timed out")
	}
}

// Current views are separate from retained history. A cleared view keeps its
// revision as a tombstone so reconnect and out-of-order reports are safe.
func (s *Server) handleActivitySnapshots(w http.ResponseWriter, r *http.Request, install int64) {
	if r.Method != "GET" {
		http.Error(w, "read only", 405)
		return
	}
	p, ok := s.telemetryPrincipal(w, r, install)
	if !ok {
		return
	}
	if !p.observer || p.project == "" && !p.fleet {
		http.Error(w, "project observation required", 403)
		return
	}
	query := `SELECT v.project_id,v.install_id,v.updated_at,v.snapshot FROM project_activity_snapshots v
 JOIN app_installs i ON i.id=v.install_id AND (COALESCE(i.project_id,'')='' OR i.project_id=v.project_id) WHERE i.status='running' AND i.private=0`
	var args []any
	if !p.fleet {
		query += " AND v.project_id=?"
		args = append(args, p.project)
	}
	rows, err := s.store.dbQueryContext(r.Context(), query+" ORDER BY v.project_id,v.install_id", args...)
	if err != nil {
		http.Error(w, "snapshots unavailable", 503)
		return
	}
	defer rows.Close()
	list := []sdk.InstalledActivitySnapshot{}
	for rows.Next() {
		var item sdk.InstalledActivitySnapshot
		var at, raw string
		if rows.Scan(&item.ProjectID, &item.InstallID, &at, &raw) != nil || json.Unmarshal([]byte(raw), &item.Snapshot) != nil {
			http.Error(w, "invalid snapshot", 500)
			return
		}
		item.UpdatedAt, _ = time.Parse(time.RFC3339Nano, at)
		list = append(list, item)
	}
	if rows.Err() != nil {
		http.Error(w, "snapshots unavailable", 503)
		return
	}
	if p.fleet {
		visible := list[:0]
		var last string
		var allowed bool
		for _, item := range list {
			if item.ProjectID != last {
				last = item.ProjectID
				allowed = s.effectiveRoleOnProject(p.userID, last).Rank() >= ProjectViewer.Rank()
			}
			if allowed {
				visible = append(visible, item)
			}
		}
		list = visible
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, list)
}
