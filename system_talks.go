package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// A conversation, such as customer=42, has a thread of its own in each agent
// that works in it. So an agent answers one customer without the messages of
// another in front of it, and one customer does not wait for the other.
const talkPrefix = "talk-"

const talkSchema = `
-- Only per-reader state. The original interaction remains the sole message.
CREATE TABLE IF NOT EXISTS system_notice_reads(
 message_id TEXT NOT NULL REFERENCES system_interactions(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL, dismissed INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(message_id,user_id));

CREATE TABLE IF NOT EXISTS system_chat_preferences(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL, conversation TEXT NOT NULL,
 title TEXT NOT NULL DEFAULT '', archived INTEGER NOT NULL DEFAULT 0,
 seen INTEGER NOT NULL DEFAULT 0, creator INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(project_id,agent_id,user_id,conversation));

-- A retired conversation cannot be recreated by a stale tab, a late delivery,
-- or a link from an independent work item. No transcript is stored here.
CREATE TABLE IF NOT EXISTS system_chat_retired(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
 user_id INTEGER NOT NULL, conversation TEXT NOT NULL,
 PRIMARY KEY(project_id,agent_id,user_id,conversation));

CREATE INDEX IF NOT EXISTS system_conversations ON system_interactions(project_id,json_extract(envelope,'$.conversation'),seq) WHERE json_extract(envelope,'$.conversation') IS NOT NULL;
CREATE INDEX IF NOT EXISTS system_received ON system_interactions(recipient_id,seq) WHERE recipient_id>0;
`

const chatReminderGuide = `
For a one-time reminder or timed follow-up in Chat, call pace with the requested delay now (one minute = sleep "60s"). Preserve the deadline on early wakes. Deliver once when due with the original parent_id. Use system_reply for a delayed answer. For reminders include data.card with type alert, title and severity info (warn for warnings, error for failures).
Exception to ordinary tool pacing: a successful system_reply does not wake you. If confirming now, call BOTH system_reply and pace in the SAME step. Never promise a reminder without setting the timer. On wake use system_send to @owner only for an authorized follow-up after confirmation.`

// Only new human chat inputs get this guidance. A decision or a wake
// must never prompt an automatic retry of a rejected request.
const chatReadGuide = `
A rejection ends that request. Never retry it on your own or try another route. If this new user message explicitly requests a read again, even in identical words, make a fresh call through the normal tool under current permissions. Respect standing restrictions. A new message never grants approval or authorizes repeating a change.`

// Only attach to individual inputs where @owner reaches the person chatting.
// A shared thread can receive inputs from more than one user.
const chatClarificationGuide = `
In Chat, use ` + systemReplyTool + ` on the original input for ordinary conversation, including questions and “ask me first”. Ask briefly, then let the user respond in a new message. When you can help with the context available, give a useful answer now, state assumptions and make refinements optional.
Use ` + systemMCPName + `_system_request to @owner only if the user explicitly wants an Inbox question or a critical decision must be recorded before work can safely proceed. Missing preferences or extra precision do not qualify. For a free-text answer use a plain message without a card or choices. Ask once with the original parent_id, wait, then system_reply on that input. Never duplicate the question or treat an answer as tool approval. Keep required reviews and approvals intact.`

const chatConfirmationGuide = `
For a one-time reminder, confirm now unless asked to wait silently. You may send the requested follow-up to @owner in this conversation. Keep private content private.`

const talkDirective = `

---
[CONVERSATION]
This thread handles one conversation. Its name is in the field conversation of the messages you get, for example customer=42. Your other conversations have threads of their own.
- Use only what belongs to this conversation. Never repeat here what another customer, case or device told you.
- Answer with ` + systemReplyTool + ` and the parent_id of the message. What you send to teammates stays in this conversation.
- Do not pass the messages of this thread to the main thread or other threads.
- With nothing left to do, call pace to sleep until the next message.
` + chatReminderGuide + `[END CONVERSATION]`

func talkThread(conversation string) string { return talkPrefix + systemDigest(conversation)[:32] }
func isTalkThread(thread string) bool       { return strings.HasPrefix(thread, talkPrefix) }

// openTalkThread makes sure that the thread exists. Core forgets nothing, but
// it knows a thread only after its first message.
func (s *Server) openTalkThread(a *Agent, thread string) error {
	info := s.buildInstanceInfo(a.ID)
	if info == nil || info.Port == 0 {
		return errors.New("agent is not running")
	}
	names, err := s.resolver().ListMCPNames(*info)
	if err != nil {
		return err
	}
	// Only the main thread has a page of its own to write to.
	names = slices.DeleteFunc(names, func(k string) bool { return k == "agent-output" || k == "apteva-agent-output" })
	guide := talkDirective
	tools := []string{"pace"}
	// Prompt-only providers have no native tool manifest for the current
	// turn. Give the worker exact grants for the protocol it must use to
	// answer. These calls still pass through the authenticated MCP handlers.
	if slices.Contains(names, systemMCPName) {
		tools = append(tools, systemReplyTool, systemMCPName+"_system_request")
		if isWorkThread(thread) {
			tools = append(tools, systemMCPName+"_system_work_update")
		}
	}
	if isWorkThread(thread) {
		guide = workDirective
	}
	if a.Kind == "platform_helper" {
		guide += nativeHelperGuide
	}
	_, err = s.resolver().EnsureOpaqueThread(*info, thread, guide, tools, names, false, nil, systemDigest([]any{guide, tools, names})[:32])
	return err
}

// threadWork is what an agent works on in a thread, for a message that names
// no parent. A thread of a conversation has one for good. Elsewhere it is only
// known while exactly one thing is open.
func (s *Store) threadWork(pid, run string, agent int64, thread string) (interactionRow, error) {
	if isWorkThread(thread) {
		w, e := s.assignedWork(pid, agent, thread)
		if e != nil {
			return interactionRow{}, e
		}
		return w.asMessage(), nil
	}
	if isTalkThread(thread) {
		x, err := scanInteraction(s.dbQueryRow(`SELECT `+interactionColumns+` FROM system_interactions WHERE project_id=? AND recipient_id=? AND recipient_thread=?
 ORDER BY seq DESC LIMIT 1`, pid, agent, thread))
		if errors.Is(err, sql.ErrNoRows) {
			return x, deniedRoute()
		}
		if err != nil {
			return x, err
		}
		open := x.Status == "pending"
		if x.handsOver() {
			w, err := s.work(pid, x.WorkID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return x, err
			}
			open = err == nil && !spec.WorkFinal(w.Status)
		}
		x.Urgent = x.Urgent && open
		// The last message may be about something else than the open work.
		x.WorkID = ""
		if id := s.openExchange(pid, run, agent, thread); id != "" {
			current, err := s.openItem(pid, id)
			if err != nil {
				return x, err
			}
			x.WorkID = current.WorkID
		}
		return x, nil
	}
	id := s.openExchange(pid, run, agent, thread)
	if id == "" {
		return interactionRow{}, nil
	}
	x, err := s.openItem(pid, id)
	x.Conversation = ""
	return x, err
}

// openItem reads what openExchange found: a question, or work.
func (s *Store) openItem(pid, id string) (interactionRow, error) {
	w, err := s.work(pid, id)
	if errors.Is(err, sql.ErrNoRows) {
		return s.interaction(pid, id)
	}
	return w.asMessage(), err
}

// chooseMember picks who of a group gets a piece of work: in a conversation the
// agent that already knows it, else one that runs, has the least open work and
// did not get any for the longest time.
func (s *Server) chooseMember(ctx context.Context, pid string, st *systemState, run, key, conversation string, members []string) (string, error) {
	const inRun = " AND coalesce(json_extract(envelope,'$.simulation_id'),'')=?"
	ids := map[int64]string{}
	for _, k := range members {
		if a := st.Rows[k]; a != nil {
			ids[a.ID] = k
		}
	}
	last := func(where string, args ...any) (string, error) {
		rows, err := s.store.dbQueryContext(ctx, "SELECT recipient_id FROM system_interactions WHERE project_id=? AND "+where+" ORDER BY seq DESC LIMIT 1000", append([]any{pid}, args...)...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return "", err
			}
			if k := ids[id]; k != "" {
				return k, nil
			}
		}
		return "", rows.Err()
	}
	// A repeated call goes to the same agent.
	if k, err := last("source_key=?", key); k != "" || err != nil {
		return k, err
	}
	if conversation != "" {
		if k, err := last("json_extract(envelope,'$.conversation')=? AND recipient_id>0"+inRun, conversation, run); k != "" || err != nil {
			return k, err
		}
	}
	type load struct{ open, last int64 }
	loads := map[string]load{}
	for id, k := range ids {
		var v load
		if err := s.store.dbQueryRowContext(ctx, `SELECT coalesce(sum(`+openQuestion+`),0)+(SELECT count(*) FROM system_work_items WHERE worker_id=? AND project_id=? AND run_id=? AND `+workOpenStatus+`),coalesce(max(seq),0) FROM system_interactions
 WHERE recipient_id=? AND project_id=? AND action IN ('receive','request','delegate')`+inRun, id, pid, run, id, pid, run).Scan(&v.open, &v.last); err != nil {
			return "", err
		}
		loads[k] = v
	}
	best, found := "", false
	var bestLoad load
	bestRuns := false
	for _, k := range members {
		v, ok := loads[k]
		if !ok {
			continue
		}
		runs := run != "" || handoffScope{}.canWork(s, st.Rows[k])
		better := !found
		switch {
		case !found:
		case runs != bestRuns:
			better = runs
		case v.open != bestLoad.open:
			better = v.open < bestLoad.open
		default:
			better = v.last < bestLoad.last
		}
		if better {
			best, bestLoad, bestRuns, found = k, v, runs, true
		}
	}
	if !found {
		return "", routeError{409, "no agent of this group exists yet"}
	}
	return best, nil
}

// prepare notes what the delivery of a message needs from the definition.
func (x *interactionRow) prepare(st *systemState) {
	x.wants = wantedResult(st, *x)
	x.payers = nil
	for _, k := range payersOf(st.Doc, x.To) {
		if a := st.Rows[k]; a != nil {
			x.payers = append(x.payers, a.ID)
		}
	}
}

// payersOf are the agents that added this one with a role of its own. It spends
// their budget too.
func payersOf(doc spec.System, agent string) []string {
	var out []string
	for k := doc.Agents[agent].SpendsFor; k != "" && !slices.Contains(out, k) && k != agent; k = doc.Agents[k].SpendsFor {
		out = append(out, k)
	}
	return out
}
