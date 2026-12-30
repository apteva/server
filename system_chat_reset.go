package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Clear rotates the conversation ID as well as the Core thread. That isolates
// model history, system_history, file grants, delayed replies and session drafts
// together. Never reset "main" or reuse a thread after clearing it.
func (s *Server) retireChat(ctx context.Context, pid string, agent *Agent, uid int64, name string, clear bool) (string, error) {
	tx, err := s.store.dbBeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	id := agent.ID
	scope, args := historyScope(pid, id, uid)
	scope += helperVisibility + ` AND coalesce(json_extract(envelope,'$.conversation'),'')=?`
	args = append(args, uid, name)
	var title string
	var archived, creator bool
	err = tx.QueryRow(`SELECT title,archived,creator FROM system_chat_preferences WHERE project_id=? AND agent_id=? AND user_id=? AND conversation=?`, pid, id, uid, name).Scan(&title, &archived, &creator)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if name != "" && !creator {
		var visible bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1"+scope+")", args...).Scan(&visible); err != nil {
			return "", err
		}
		if !visible || strings.HasPrefix(name, chatPrefix) {
			return "", deniedRoute()
		}
	}
	// Only the operator's own turns are eligible for erasure. Shared messages,
	// scheduled runs, work and approval records keep their independent lifetimes.
	const owned = `project_id=? AND action='receive' AND recipient_id=? AND sender_id=0
 AND json_extract(envelope,'$.user_id')=? AND json_extract(envelope,'$.from') IN ('` + spec.User + `','` + formerUser + `')
 AND json_extract(envelope,'$.simulation_id') IS NULL AND coalesce(json_extract(envelope,'$.conversation'),'')=?`
	keys := []any{pid, id, uid, name}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM system_interactions WHERE `+owned+` AND work_id='' AND
 status IN ('pending','delivering','unknown') AND lifecycle NOT IN ('event.settled','event.error'))`, keys...).Scan(&busy)
	if err != nil {
		return "", err
	}
	if busy {
		return "", routeError{409, "Stop the active reply or wait for it to finish first."}
	}
	if clear && title == "" {
		switch {
		case name == "":
			title = "General"
		case !strings.HasPrefix(name, chatPrefix):
			title = name
		default:
			err = tx.QueryRow(`SELECT substr(json_extract(envelope,'$.message'),1,72) FROM system_interactions WHERE `+owned+` ORDER BY seq LIMIT 1`, keys...).Scan(&title)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			title = strings.Join(strings.Fields(title), " ")
		}
	}
	result, err := tx.Exec(`INSERT OR IGNORE INTO system_chat_retired(project_id,agent_id,user_id,conversation) VALUES(?,?,?,?)`, keys...)
	if err != nil {
		return "", err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return "", conflictRoute()
	}
	if _, err = tx.Exec(`DELETE FROM system_chat_preferences WHERE project_id=? AND agent_id=? AND user_id=? AND conversation=?`, keys...); err != nil {
		return "", err
	}

	// Materialize the roots before deleting any row. Keep the entire linked
	// exchange when it backs a work item, an approval, or an app delivery.
	if _, err = tx.Exec(`WITH roots AS MATERIALIZED (SELECT trace_id FROM system_interactions WHERE `+owned+`)
 DELETE FROM system_interactions AS m WHERE m.project_id=? AND m.trace_id IN (SELECT trace_id FROM roots)
 AND coalesce(json_extract(m.envelope,'$.conversation'),'')=?
 AND NOT EXISTS(SELECT 1 FROM system_work_items w WHERE w.project_id=m.project_id AND w.trace_id=m.trace_id)
 AND NOT EXISTS(SELECT 1 FROM system_approvals a WHERE a.project_id=m.project_id AND a.trace_id=m.trace_id)
 AND NOT EXISTS(SELECT 1 FROM system_interactions t WHERE t.project_id=m.project_id AND t.trace_id=m.trace_id
 AND (t.work_id<>'' OR coalesce(json_extract(t.envelope,'$.install_id'),0)>0))`, append(keys, pid, name)...); err != nil {
		return "", err
	}

	// A deleted chat leaves no entry, even under Archived. Only provision an
	// empty destination when deleting the last available conversation.
	var next string
	if !clear {
		err = tx.QueryRow(`SELECT name FROM (SELECT '' name UNION SELECT conversation FROM system_chat_preferences
 WHERE project_id=? AND agent_id=? AND user_id=?)
 WHERE NOT EXISTS(SELECT 1 FROM system_chat_retired WHERE project_id=? AND agent_id=? AND user_id=? AND conversation=name)
 AND NOT EXISTS(SELECT 1 FROM system_chat_preferences WHERE project_id=? AND agent_id=? AND user_id=? AND conversation=name AND archived=1)
 ORDER BY name LIMIT 1`, pid, id, uid, pid, id, uid, pid, id, uid).Scan(&next)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	if clear || errors.Is(err, sql.ErrNoRows) {
		next = chatPrefix + rand.Text()
		if !clear {
			title = ""
			archived = false
		}
		if _, err = tx.Exec(`INSERT INTO system_chat_preferences(project_id,agent_id,user_id,conversation,title,archived,creator) VALUES(?,?,?,?,?,?,1)`, pid, id, uid, next, title, archived); err != nil {
			return "", err
		}
	}

	// Kill only a private native thread with no surviving work, audit or
	// delivery references. Rotation already prevents reuse if Core is offline.
	thread := ""
	if agent.Kind == "platform_helper" {
		thread = helperThread(pid, name)
	} else if creator && strings.HasPrefix(name, chatPrefix) {
		thread = talkThread(name)
	}
	if thread != "" {
		var referenced bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND
    ((recipient_id=? AND recipient_thread=?) OR (sender_id=? AND sender_thread=?)))`, pid, id, thread, id, thread).Scan(&referenced); err != nil {
			return "", err
		}
		if referenced {
			thread = ""
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if s.appBus != nil {
		s.appBus.Publish("apteva-server", pid, 0, "system.conversations", []byte("{}"))
	}
	if thread != "" && s.agents != nil {
		if inst := s.buildInstanceInfo(id); inst != nil {
			if e := s.resolver().KillThread(*inst, thread); e != nil {
				log.Printf("[CHAT] retire agent %d thread: %v", id, e)
			}
		}
	}
	return next, nil
}
