package main

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const chatPrefix = "apteva-chat="

type chatSummary struct {
	LastMessageAt string   `json:"last_message_at,omitempty"`
	Collaborators []string `json:"collaborators,omitempty"`
	Conversation  string   `json:"conversation"`
	Title         string   `json:"title"`
	Archived      bool     `json:"archived"`
	Unread        int      `json:"unread"`
	Active        bool     `json:"active,omitempty"`
}

// Only the label, archive flag and read cursor are personal metadata. Messages,
// including ones initiated by triggers, always come from the interaction ledger.
func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request, pid string, uid int64) {
	q := r.URL.Query()
	agent, err := strconv.ParseInt(q.Get("agent_id"), 10, 64)
	if err != nil || agent <= 0 || uid <= 0 || len(q["agent_id"]) != 1 {
		writeRouteError(w, invalidRoute("choose an agent"))
		return
	}
	a, err := s.store.GetAgentByID(agent)
	if err != nil || a == nil || (a.ProjectID != pid || a.Kind != "user") && !(a.Kind == "platform_helper" && a.UserID == uid && platformHelperActivated(a)) {
		writeRouteError(w, deniedRoute())
		return
	}
	scope, args := historyScope(pid, agent, uid)
	ctx := r.Context()
	if r.Method == "GET" {
		if q.Get("preview") == "1" {
			writeJSON(w, s.chatStreams.snapshots(previewOwner{pid, uid}, agent, q.Get("conversation")))
			return
		}
		search := strings.TrimSpace(q.Get("q"))
		if len(search) > 400 {
			writeRouteError(w, invalidRoute("search text too long"))
			return
		}
		// Include empty chats and the original unnamed history. Count incoming
		// messages only, never internal tool/delegation events or outgoing answers.
		rows, e := s.store.dbQueryContext(ctx, `WITH visible AS (
    SELECT coalesce(json_extract(envelope,'$.conversation'),'') AS name, seq, CASE WHEN action='receive' AND sender_id=0 THEN substr(json_extract(envelope,'$.message'),1,72) END AS first_text,
 action='receive' AND status IN ('pending','delivering') AND lifecycle NOT IN ('event.settled','event.error') AS active,
    CASE WHEN (sender_id=0 OR recipient_id=0) AND action IN ('receive','reply','send','request')
      AND NOT (action='request' AND status='cancelled') THEN json_extract(envelope,'$.created_at') END AS sent_at,
    CASE WHEN sender_id>0 AND recipient_id>0 AND action IN ('request','delegate','send','reply')
      THEN CASE WHEN sender_id=? THEN recipient_id ELSE sender_id END END AS peer,
    sender_id=? AND recipient_id=0 AND action IN ('reply','send','request') AND status<>'cancelled' AS incoming,
    instr(lower(json_extract(envelope,'$.message')),lower(?))>0 AS matches`+scope+helperVisibility+`
  ), prefs AS (SELECT conversation,title,archived,seen FROM system_chat_preferences WHERE project_id=? AND agent_id=? AND user_id=?),
  names AS (SELECT '' AS name UNION SELECT name FROM visible UNION SELECT conversation FROM prefs)
  SELECT n.name,coalesce(nullif(p.title,''),CASE WHEN n.name LIKE 'apteva-chat=%' THEN (SELECT first_text FROM visible WHERE name=n.name AND first_text IS NOT NULL ORDER BY seq LIMIT 1) END,''),coalesce(p.archived,0),coalesce(max(v.active),0),
   sum(CASE WHEN v.incoming AND v.seq>coalesce(p.seen,0) THEN 1 ELSE 0 END),
   coalesce(max(v.sent_at),''),json_group_array(DISTINCT a.name) FILTER (WHERE a.id IS NOT NULL)
   FROM names n LEFT JOIN prefs p ON p.conversation=n.name LEFT JOIN visible v ON v.name=n.name
   LEFT JOIN agents a ON a.id=v.peer AND a.project_id=? AND a.kind='user' AND a.id<>?
   WHERE NOT EXISTS(SELECT 1 FROM system_chat_retired r WHERE r.project_id=? AND r.agent_id=? AND r.user_id=? AND r.conversation=n.name)
   GROUP BY n.name HAVING ?='' OR max(v.matches) OR instr(lower(coalesce(nullif(p.title,''),n.name)),lower(?))>0
   ORDER BY max(CASE WHEN v.sent_at IS NOT NULL THEN v.seq END) DESC,n.name`, append(append([]any{agent, agent, search}, args...), uid, pid, agent, uid, pid, agent, pid, agent, uid, search, search)...)
		if e != nil {
			writeRouteError(w, e)
			return
		}
		defer rows.Close()
		chats := []chatSummary{}
		for rows.Next() {
			var c chatSummary
			var collaborators string
			if e = rows.Scan(&c.Conversation, &c.Title, &c.Archived, &c.Active, &c.Unread, &c.LastMessageAt, &collaborators); e != nil {
				writeRouteError(w, e)
				return
			}
			if e = json.Unmarshal([]byte(collaborators), &c.Collaborators); e != nil {
				writeRouteError(w, e)
				return
			}
			c.Title = strings.Join(strings.Fields(c.Title), " ")
			chats = append(chats, c)
		}
		if e = rows.Err(); e != nil {
			writeRouteError(w, e)
			return
		}
		writeJSON(w, chats)
		return
	}
	var in struct {
		Action, Conversation, Title, Message string
		Confirm                              bool `json:"confirm"`
	}
	if !decodeInteraction(w, r, &in) {
		return
	}
	name := in.Conversation
	if name != "" && !spec.ValidConversation(name) {
		writeRouteError(w, invalidRoute("invalid conversation"))
		return
	}
	title := strings.TrimSpace(in.Title)
	if (in.Action == "create" || in.Action == "rename") && ((title == "" && (in.Action == "rename" || in.Title != "")) || utf8.RuneCountInString(title) > 120) {
		writeRouteError(w, invalidRoute("choose a title of 1 to 120 characters"))
		return
	}
	var update string
	var archived, creator bool
	var seen int64
	switch in.Action {
	case "clear", "delete":
		if !in.Confirm {
			writeRouteError(w, invalidRoute("confirm this conversation action"))
			return
		}
		next, e := s.retireChat(ctx, pid, a, uid, name, in.Action == "clear")
		if e != nil {
			writeRouteError(w, e)
			return
		}
		writeJSON(w, map[string]string{"conversation": next})
		return
	case "stop":
		s.stopChat(w, r, pid, uid, agent, in.Message, name)
		return
	case "create":
		name = chatPrefix + rand.Text()
		creator = true
	case "rename":
		update = "title=excluded.title"
	case "archive", "restore":
		archived = in.Action == "archive"
		update = "archived=excluded.archived"
	case "read":
		err = s.store.dbQueryRowContext(ctx, "SELECT seq"+scope+` AND id=? AND coalesce(json_extract(envelope,'$.conversation'),'')=?`, append(args, in.Message, name)...).Scan(&seen)
		if err != nil {
			writeRouteError(w, deniedRoute())
			return
		}
		update = "seen=max(seen,excluded.seen)"
	default:
		writeRouteError(w, invalidRoute("unknown chat action"))
		return
	}
	if !creator && seen == 0 && name != "" {
		var exists bool
		err = s.store.dbQueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+scope+` AND json_extract(envelope,'$.conversation')=?) OR EXISTS(SELECT 1 FROM system_chat_preferences WHERE project_id=? AND agent_id=? AND user_id=? AND conversation=?)`, append(args, name, pid, agent, uid, name)...).Scan(&exists)
		if err != nil || !exists {
			writeRouteError(w, deniedRoute())
			return
		}
	}
	if !creator {
		update = " ON CONFLICT(project_id,agent_id,user_id,conversation) DO UPDATE SET " + update
	}
	if !creator && in.Action != "rename" {
		title = ""
	}
	result, err := s.store.dbExecContext(ctx, `INSERT INTO system_chat_preferences(project_id,agent_id,user_id,conversation,title,archived,seen,creator)
 SELECT ?,?,?,?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM system_chat_retired WHERE project_id=? AND agent_id=? AND user_id=? AND conversation=?)`+update, pid, agent, uid, name, title, archived, seen, creator, pid, agent, uid, name)
	if err == nil {
		if n, _ := result.RowsAffected(); n == 0 {
			err = conflictRoute()
		}
	}
	if err != nil {
		writeRouteError(w, err)
		return
	}
	if s.appBus != nil {
		s.appBus.Publish("apteva-server", pid, 0, "system.conversations", []byte("{}"))
	}
	writeJSON(w, map[string]string{"conversation": name})
}
