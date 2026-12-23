package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// An app can act for a local agent only while its signed MCP invocation is
// live. Agent IDs and caller headers echoed by the app are never authority.
type systemCaller struct {
	ctx             context.Context
	install, agent  int64
	project, thread string
	mu              sync.Mutex
	key             string
	epoch           int64
}

func (s *Server) beginSystemCall(ctx context.Context, install int64, project string, agent int64, thread string) string {
	if thread == "" {
		thread = "main"
	}
	var epoch int64
	if thread != "main" {
		var err error
		_, epoch, err = s.store.asyncSubscriptionCursor(agent, thread)
		if err != nil {
			return ""
		}
	}
	token := rand.Text()
	s.systemCallers.Store(token, &systemCaller{epoch: epoch, ctx: ctx, install: install, project: project, agent: agent, thread: thread})
	return token
}

func (s *Server) claimSystemCall(token, pid string, install int64, key string) (*systemCaller, error) {
	v, ok := s.systemCallers.Load(token)
	if !ok {
		return nil, deniedRoute()
	}
	c := v.(*systemCaller)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.install != install || c.project != pid || c.agent <= 0 || key == "" || (c.key != "" && c.key != key) {
		return nil, deniedRoute()
	}
	c.key = key
	return c, nil
}

// Preserve the original Receive namespace, including the default sender
// thread. The destination thread and sender are immutable delivery inputs.
func appExchangeOwner(pid string, install int64, key string) string {
	return systemDigest([]any{pid, int64(0), int64(0), install, "main", key})
}
func appExchangeKey(pid string, install int64, key string) string {
	return appExchangeOwner(pid, install, key) + "-0"
}

func legacyExchange(tx *sql.Tx, pid string, install int64, key string) (bool, error) {
	var legacy bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agent_event_executions WHERE project_id=? AND source_install_id=? AND source_event_id=?)`, pid, install, key).Scan(&legacy)
	return legacy, err
}

// Keep delivery metadata private to the ledger. It must not be copied to
// AppBus, history, prompts, or simulation exports.
type appRoute struct {
	Notify      bool  `json:"notify,omitempty"`
	TargetEpoch int64 `json:"target_epoch,omitempty"`
	SenderEpoch int64 `json:"sender_epoch,omitempty"`
}

type interactionEnvelope struct {
	spec.Interaction
	appRoute
}

func (s *Server) appThreadEpoch(pid string, install, agent int64, thread string) (int64, error) {
	if thread == "main" {
		return 0, nil
	}
	meta, err := s.appMetadata(install)
	if err != nil {
		return 0, err
	}
	if !validTrustedMCPIdentity(thread) || thread != strings.TrimSpace(thread) || strings.Contains(thread, "/") || !meta.permissions[sdk.PermThreadsWrite] {
		return 0, deniedRoute()
	}
	var epoch int64
	err = s.store.dbQueryRow(`SELECT COALESCE(e.epoch,0) FROM agent_thread_scopes t
 LEFT JOIN async_thread_epochs e ON e.agent_id=t.agent_id AND e.thread_id=t.thread_id
 WHERE t.agent_id=? AND t.thread_id=? AND t.project_id=? AND t.source_install_id=?`, agent, thread, pid, install).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, deniedRoute()
	}
	return epoch, err
}

func (s *Server) appParticipant(r *http.Request, pid string, install, agent int64) (*Agent, error) {
	a, err := s.callbackAgentForInstall(r, install, agent)
	if err != nil || a.ProjectID != pid || a.Kind != "user" {
		return nil, deniedRoute()
	}
	ok, err := s.store.agentAttachedToInstall(agent, install)
	if err != nil || !ok {
		return nil, deniedRoute()
	}
	return a, nil
}

// Recheck both participants and thread generations on reads, replies and
// queued notifications. A deleted thread ID may have been reused.
func (s *Server) checkAppExchange(pid string, install int64, x interactionRow) error {
	if isAppQuestion(x) {
		return s.checkAppQuestion(pid, install, x)
	}
	meta, err := s.appMetadata(install)
	if err != nil {
		return err
	}
	if x.InstallID != install || install <= 0 || (x.Action != "receive" && x.Action != "delegate") || x.SimulationID != "" || !meta.permissions[sdk.PermInstancesWrite] {
		return deniedRoute()
	}
	var allowed bool
	err = s.store.dbQueryRow(`SELECT EXISTS(SELECT 1 FROM app_installs i
 WHERE i.id=? AND (COALESCE(i.project_id,'')='' OR i.project_id=?)
 AND (SELECT COUNT(*) FROM app_agent_bindings b JOIN agents a ON a.id=b.agent_id
      WHERE b.install_id=i.id AND b.enabled=1 AND a.project_id=? AND a.id IN (?,?))=?)`, install, pid, pid, x.SenderID, x.RecipientID, 1+boolToInt(x.SenderID > 0)).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return deniedRoute()
	}
	epoch, err := s.appThreadEpoch(pid, install, x.RecipientID, x.recipientThread)
	if err != nil {
		return err
	}
	if epoch != x.route.TargetEpoch {
		return deniedRoute()
	}
	if x.SenderID > 0 && x.senderThread != "main" {
		_, epoch, err := s.store.asyncSubscriptionCursor(x.SenderID, x.senderThread)
		if err != nil {
			return err
		}
		if epoch != x.route.SenderEpoch {
			return deniedRoute()
		}
	}
	return nil
}

func (s *Server) resolveAppExchange(r *http.Request, pid string, install int64, key string) (sdk.Exchange, error) {
	var out sdk.Exchange
	if len(key) == 0 || len(key) > 1024 || strings.ContainsAny(key, "\r\n\x00") || key != strings.TrimSpace(key) {
		return out, invalidRoute("invalid exchange key")
	}
	tx, err := s.store.dbBeginTx(r.Context(), nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	x, err := scanInteraction(tx.QueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND source_key=?", pid, appExchangeKey(pid, install, key)))
	if errors.Is(err, sql.ErrNoRows) {
		legacy, e := legacyExchange(tx, pid, install, key)
		if legacy {
			out.Owner = sdk.LegacyExchange
		}
		return out, e
	}
	if err != nil {
		return out, err
	}
	if err = tx.Commit(); err != nil {
		return out, err
	}
	if err = s.checkAppExchange(pid, install, x); err != nil {
		return out, err
	}
	return sdk.Exchange{Owner: sdk.SystemExchange, ID: x.ID}, nil
}

func (s *Server) authorizeSystemReply(install int64, pid string, ev sdk.Event) error {
	meta, err := s.appMetadata(install)
	if err != nil {
		return err
	}
	reply, ok := sdk.DecodeSystemReply(ev)
	if !ok || reply.InstallID != install || ev.ProjectID != pid || !meta.permissions[sdk.PermEventsSubscribe] {
		return deniedRoute()
	}
	root, err := s.store.interaction(pid, reply.Parent)
	if err != nil {
		return err
	}
	if !root.route.Notify || root.TraceID != reply.TraceID || root.RecipientID != reply.SenderID {
		return deniedRoute()
	}
	return s.checkAppExchange(pid, install, root)
}
