package main

import (
	"crypto/rand"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	spec "github.com/apteva/app-sdk/agentsystem"
)

const chatPrefix = "apteva-chat="

type chatSummary struct {
	Conversation string `json:"conversation"`
	Title        string `json:"title"`
	Archived     bool   `json:"archived"`
	Unread       int    `json:"unread"`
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
	if err != nil || a == nil || a.ProjectID != pid || a.Kind != "user" {
		writeRouteError(w, deniedRoute())
		return
	}
	scope, args := historyScope(pid, agent, uid)
	ctx := r.Context()
	if r.Method == "GET" {
		search := strings.TrimSpace(q.Get("q"))
		if len(search) > 400 {
			writeRouteError(w, invalidRoute("search text too long"))
			return
		}
		// Include empty chats and the original unnamed history. Count incoming
		// messages only, never internal tool/delegation events or outgoing answers.
		rows, e := s.store.dbQueryContext(ctx, `WITH visible AS (
    SELECT coalesce(json_extract(envelope,'$.conversation'),'') AS name, seq,
    sender_id=? AND recipient_id=0 AND action IN ('reply','send','request') AS incoming,
    instr(lower(json_extract(envelope,'$.message')),lower(?))>0 AS matches`+scope+`
  ), prefs AS (SELECT conversation,title,archived,seen FROM system_chat_preferences WHERE project_id=? AND agent_id=? AND user_id=?),
  names AS (SELECT '' AS name UNION SELECT name FROM visible UNION SELECT conversation FROM prefs)
  SELECT n.name,coalesce(p.title,''),coalesce(p.archived,0),
   sum(CASE WHEN v.incoming AND v.seq>coalesce(p.seen,0) THEN 1 ELSE 0 END)
   FROM names n LEFT JOIN prefs p ON p.conversation=n.name LEFT JOIN visible v ON v.name=n.name
   GROUP BY n.name HAVING ?='' OR max(v.matches) OR instr(lower(coalesce(nullif(p.title,''),n.name)),lower(?))>0
   ORDER BY max(v.seq) DESC,n.name`, append(append([]any{agent, search}, args...), pid, agent, uid, search, search)...)
		if e != nil {
			writeRouteError(w, e)
			return
		}
		defer rows.Close()
		chats := []chatSummary{}
		for rows.Next() {
			var c chatSummary
			if e = rows.Scan(&c.Conversation, &c.Title, &c.Archived, &c.Unread); e != nil {
				writeRouteError(w, e)
				return
			}
			chats = append(chats, c)
		}
		if e = rows.Err(); e != nil {
			writeRouteError(w, e)
			return
		}
		writeJSON(w, chats)
		return
	}
	var in struct{ Action, Conversation, Title, Message string }
	if !decodeInteraction(w, r, &in) {
		return
	}
	name := in.Conversation
	if name != "" && !spec.ValidConversation(name) {
		writeRouteError(w, invalidRoute("invalid conversation"))
		return
	}
	title := strings.TrimSpace(in.Title)
	if (in.Action == "create" || in.Action == "rename") && (title == "" || utf8.RuneCountInString(title) > 120) {
		writeRouteError(w, invalidRoute("choose a title of 1 to 120 characters"))
		return
	}
	var update string
	var archived, creator bool
	var seen int64
	switch in.Action {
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
	_, err = s.store.dbExecContext(ctx, `INSERT INTO system_chat_preferences(project_id,agent_id,user_id,conversation,title,archived,seen,creator) VALUES(?,?,?,?,?,?,?,?)`+update, pid, agent, uid, name, title, archived, seen, creator)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, map[string]string{"conversation": name})
}
