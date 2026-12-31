package main

import (
	"context"
	"net/http"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const inboxCardSQL = "coalesce(json_extract(envelope,'$.data.card.type'),'') IN ('report','alert')"
const conversationSQL = "coalesce(json_extract(system_interactions.envelope,'$.conversation'),'')"

type inboxNews struct {
	CanOpenWork bool            `json:"can_open_work"`
	Problems    []spec.WorkItem `json:"problems,omitempty"`

	Interactions []spec.Interaction          `json:"interactions"`
	Read         map[string]bool             `json:"read"`
	Dismissed    map[string]bool             `json:"dismissed"`
	Unread       map[int64]int               `json:"unread"`
	Icons        map[int64]string            `json:"icons"`
	Names        map[int64]string            `json:"names"`
	Titles       map[int64]map[string]string `json:"titles"`
}

// One audience check for both the feed and receipts. No change to a notice
// can answer a question, approve a tool or alter another reader's transcript.
func (s *Server) handleInboxNews(w http.ResponseWriter, r *http.Request, pid string, uid int64, own []string) {
	if uid <= 0 {
		writeRouteError(w, deniedRoute())
		return
	}
	scope, args := newsScope(pid, own, uid, true)
	scope += ` AND status<>'cancelled' AND (work_id='' OR ` + inboxCardSQL + `)
 AND coalesce(json_extract(envelope,'$.data.card.type'),'')<>'proposal'
 AND NOT EXISTS(SELECT 1 FROM system_chat_retired t WHERE t.project_id=system_interactions.project_id AND t.user_id=? AND t.agent_id=system_interactions.sender_id AND t.conversation=` + conversationSQL + `)`
	args = append(args, uid)
	if r.Method == http.MethodPost {
		var in struct {
			ID      string `json:"id"`
			Dismiss bool   `json:"dismiss"`
			Request bool   `json:"request"`
		}
		if !decodeInteraction(w, r, &in) {
			return
		}
		// Opening a review only sets the reader's receipt. All decisions
		// still go through the authenticated request handlers.
		if in.Request {
			if in.Dismiss {
				writeRouteError(w, deniedRoute())
				return
			}
			if _, _, err := s.ownerRequestForAction(pid, interactionActor{user: uid}, in.ID); err != nil {
				writeRouteError(w, err)
				return
			}
			scope = " FROM system_interactions WHERE project_id=?"
			args = []any{pid}
		}
		result, err := s.store.dbExecContext(r.Context(), `INSERT INTO system_notice_reads(message_id,user_id,dismissed)
 SELECT id,?,?`+scope+` AND id=? ON CONFLICT(message_id,user_id) DO UPDATE SET dismissed=max(dismissed,excluded.dismissed)`,
			append(append([]any{uid, in.Dismiss}, args...), in.ID)...)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		if n, _ := result.RowsAffected(); n == 0 {
			writeRouteError(w, deniedRoute())
			return
		}
		if s.appBus != nil {
			s.appBus.Publish("apteva-server", pid, 0, "system.conversations", []byte("{}"))
		}
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	v, err := s.store.inboxNews(r.Context(), pid, uid, own == nil, scope, args)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, v)
}

func (s *Store) inboxNews(ctx context.Context, pid string, uid int64, editor bool, scope string, args []any) (inboxNews, error) {
	out := inboxNews{Interactions: []spec.Interaction{}, Read: map[string]bool{}, Dismissed: map[string]bool{}, Unread: map[int64]int{}, Icons: map[int64]string{}, Names: map[int64]string{}, Titles: map[int64]map[string]string{}}
	// A chat read archives its reports and alerts for this reader. Keep
	// those cards for History. Expanding one in Inbox only marks it read.
	// Requests and approvals have their own explicit decision lifecycle.
	rows, err := s.dbQueryContext(ctx, `WITH notices AS (SELECT `+interactionColumns+`,
 (SELECT dismissed FROM system_notice_reads WHERE message_id=system_interactions.id AND user_id=?) AS receipt,
 seq<=coalesce((SELECT seen FROM system_chat_preferences p WHERE p.user_id=? AND p.project_id=system_interactions.project_id AND p.agent_id=system_interactions.sender_id AND p.conversation=`+conversationSQL+`),0) AS seen`+scope+`)
 SELECT `+interactionColumns+`,(receipt IS NOT NULL OR seen),(seen OR coalesce(receipt,0)) FROM notices
 WHERE (receipt IS NULL AND NOT seen) OR `+inboxCardSQL+` ORDER BY seq DESC`, append([]any{uid, uid}, args...)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var read, dismissed bool
		x, e := scanInteraction(extraColumns{rows, []any{&read, &dismissed}})
		if e != nil {
			return out, e
		}
		if read {
			out.Read[x.ID] = true
		}
		if dismissed {
			out.Dismissed[x.ID] = true
		}
		out.Interactions = append(out.Interactions, x.Interaction)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	rows, err = s.dbQueryContext(ctx, `SELECT message_id FROM system_notice_reads n JOIN system_interactions m ON m.id=n.message_id WHERE n.user_id=? AND m.project_id=?
 AND ((m.action='request' AND m.status<>'cancelled') OR json_extract(m.envelope,'$.data.card.type')='proposal')`, uid, pid)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return out, err
		}
		out.Read[id] = true
	}
	if err = rows.Err(); err != nil || !editor {
		return out, err
	}
	rows.Close()
	// Use the same audience and read cursor as handleConversations, including
	// ordinary replies that do not raise a bell notification.
	rows, err = s.dbQueryContext(ctx, `SELECT sender_id,a.name,coalesce(appearance.icon,'robot'),`+conversationSQL+`,coalesce(p.title,''),sum(sender_thread NOT LIKE '`+workPrefix+`%' AND system_interactions.seq>coalesce(p.seen,0))
 FROM system_interactions JOIN agents a ON a.id=sender_id LEFT JOIN agent_appearances appearance ON appearance.agent_id=a.id
 LEFT JOIN system_chat_preferences p ON p.project_id=system_interactions.project_id AND p.agent_id=sender_id AND p.user_id=? AND p.conversation=`+conversationSQL+`
 WHERE system_interactions.project_id=? AND recipient_id=0 AND action IN ('reply','send','request') AND system_interactions.status<>'cancelled'
 AND json_extract(envelope,'$.simulation_id') IS NULL AND coalesce(p.archived,0)=0
 AND ((a.kind='user' AND a.project_id=system_interactions.project_id) OR (a.kind='platform_helper' AND a.user_id=?))`+operatorScope("system_interactions.sender_id")+helperVisibility+`
 GROUP BY sender_id,`+conversationSQL, uid, pid, uid, uid, uid, uid)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name, icon, conversation, title string
		var count int
		if e := rows.Scan(&id, &name, &icon, &conversation, &title, &count); e != nil {
			return out, e
		}
		out.Names[id] = name
		out.Icons[id] = icon
		out.Unread[id] += count
		if title != "" {
			if out.Titles[id] == nil {
				out.Titles[id] = map[string]string{}
			}
			out.Titles[id][conversation] = title
		}
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	out.CanOpenWork = true
	f := workFilter{problems: true, now: interactionActor{user: uid}.now()}
	for {
		page, err := s.listWork(ctx, pid, f)
		if err != nil {
			return out, err
		}
		out.Problems = append(out.Problems, page.Items...)
		if page.Next == "" {
			break
		}
		f.before = page.Next
	}
	return out, nil
}
