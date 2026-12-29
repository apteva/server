package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Events take the way of all other messages. So they wait for a stopped agent,
// reach one agent of a group, stay in their conversation and show up in the
// history. Subscriptions that end, or that watch for a task of another thread,
// belong to that task and go to it directly.

// maxEventText is how much of an event an agent gets to read.
const maxEventText = 8000

var errEventRejected = errors.New("invalid event payload")

// sendEvent delivers an event of a lasting subscription. It reports false if
// the subscription is not one.
func (s *Server) sendEvent(ctx context.Context, sub *Subscription, id, tag string, content []byte, event ...string) (bool, error) {
	if sub.DeleteOnMatch || sub.ExpiresAt != "" || sub.ThreadID != "" && sub.ThreadID != "main" {
		return false, nil
	}
	var pid, kind, group, raw string
	if err := s.store.dbQueryRowContext(ctx, "SELECT COALESCE(project_id,''),COALESCE(kind,'user'),COALESCE(wait_group_id,''),COALESCE(trigger_json,'') FROM subscriptions WHERE id=?", sub.ID).Scan(&pid, &kind, &group, &raw); err != nil || kind == "ephemeral" || group != "" {
		return false, nil
	}
	t := eventTrigger{Key: sub.Name}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &t); err != nil {
			return true, err
		}
	}
	if sub.AgentID != 0 {
		agent, err := s.store.GetAgentByIDContext(ctx, sub.AgentID)
		if err != nil || agent == nil || agent.Kind != "user" || agent.ProjectID == "" {
			return false, nil
		}
		pid = agent.ProjectID
	}
	st, err := s.store.deliveryState(pid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // It belongs to no project with a system.
	}
	if err != nil {
		return true, err
	}
	to := st.alias(sub.AgentID)
	if sub.AgentID == 0 {
		to = t.Group
	}
	if to == "" {
		return false, nil
	}
	tell := func(problem string) error {
		return s.tellOwner(ctx, pid, st, "event-"+sub.ID, "The trigger "+t.Key+" got an event that it could not pass on to "+to+": "+problem)
	}
	var payload map[string]any
	decodeErr := json.Unmarshal(content, &payload)
	trigger := st.Doc.Triggers[t.Key]
	if defs := st.Doc.Capabilities[trigger.Capability].Events; len(defs) > 0 {
		name := ""
		if len(event) > 0 {
			name = event[0]
		}
		if name == "" && len(trigger.Events) == 1 {
			name = trigger.Events[0]
		}
		def, ok := defs[name]
		if !ok || (def.Payload != nil && (decodeErr != nil || payload == nil || validateDeviceSchemaValue(def.Payload, payload, "payload", 0) != nil)) {
			if !ok {
				name = "unrecognized event"
			}
			if err := tell(name + " failed event validation"); err != nil {
				return true, err
			}
			return true, errEventRejected
		}
	}
	conversation, err := (spec.Trigger{Conversation: t.Conversation, ConversationName: t.ConversationName}).ConversationID(payload)
	if err != nil {
		return true, tell(err.Error())
	}
	if len(st.Doc.Members(to)) == 0 {
		return true, tell("no agent of this group exists")
	}
	if id == "" {
		id = rand.Text()
	}
	text := string(content)
	if len(text) > maxEventText {
		text = truncateText(text, maxEventText) + "...[truncated]"
	}
	actor := interactionActor{user: sub.UserID, trigger: t.Key, source: spec.Events, key: "event-" + sub.ID + "-" + systemDigest(id)[:32]}
	in := spec.Input{Action: "receive", Agent: to, Key: "event", Message: strings.TrimSpace(t.Message + "\n\n[" + tag + "] " + text),
		Title: t.Title, Conversation: conversation, Urgent: t.Urgent, Expires: t.Expires}
	for range 3 {
		_, err = s.interact(ctx, pid, actor, in)
		var problem routeError
		if !errors.As(err, &problem) || problem.status != http.StatusConflict {
			return true, err
		}
		var known bool
		if e := s.store.dbQueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND source_key=?)", pid, actor.key+"-0").Scan(&known); e != nil || known {
			return true, e // The same event again.
		}
		// The system changed at this moment.
	}
	return true, err
}

// eventNamed checks the name that a sender may put into the address of a
// trigger, such as ?event=order. A service that names none is trusted to send
// only what it was set up for.
func (s *Server) eventNamed(sub *Subscription, name string) bool {
	var raw string
	var events []string
	if name == "" || s.store.dbQueryRow("SELECT COALESCE(events,'') FROM subscriptions WHERE id=?", sub.ID).Scan(&raw) != nil || raw == "" || json.Unmarshal([]byte(raw), &events) != nil {
		return true
	}
	return len(events) == 0 || slices.ContainsFunc(events, func(k string) bool { return matchTopic(k, name) })
}

// eventID is how a provider numbers its deliveries, so that one it repeats is
// not handled twice.
func eventID(r *http.Request) string {
	for _, header := range []string{"webhook-id", "x-github-delivery", "idempotency-key"} {
		if id := r.Header.Get(header); id != "" {
			return id
		}
	}
	return ""
}

// tellOwner reports a problem that no agent can see, once an hour for each kind.
func (s *Server) tellOwner(ctx context.Context, pid string, st *systemState, kind, text string) error {
	key := "problem-" + kind + "-" + time.Now().UTC().Format("2006010215")
	id := systemDigest([]string{pid, key})
	row := interactionRow{Interaction: spec.Interaction{ID: id[:26], TraceID: id[26:58], Revision: st.Revision, Action: "send",
		From: systemSender, To: spec.Owner, Message: text, CreatedAt: systemNow()}, senderThread: "main", recipientThread: "main", key: key, digest: id}
	claimed, err := s.reserveInteraction(ctx, pid, &row, row.key)
	if err != nil || !claimed {
		return err
	}
	log.Printf("[TRIGGER] project %s: %s", pid, fmt.Sprintf("%.200s", text))
	return s.deliverInteraction(ctx, pid, &row, nil)
}
