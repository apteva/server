package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Decisions and their versions are server-owned. A decision only sends a message.
type reviewState struct {
	Status  string            `json:"status"`
	Version int               `json:"version"`
	Values  map[string]string `json:"values,omitempty"`
	History []reviewEvent     `json:"history,omitempty"`
}
type reviewEvent struct {
	Status string `json:"status"`
	Time   string `json:"time"`
	UserID int64  `json:"user_id,omitempty"`
	Choice string `json:"choice,omitempty"`
}
type reviewChange struct {
	Action  string            `json:"action"`
	Version int               `json:"version"`
	Choice  string            `json:"choice,omitempty"`
	Values  map[string]string `json:"values,omitempty"`
}

func isProposal(raw any) bool {
	if raw == nil {
		return false
	}
	c, e := parseCard(raw, true)
	return e == nil && c.Type == "proposal"
}

func proposalCard(x interactionRow) (messageCard, bool) {
	if x.Approval != nil || x.RecipientID != 0 || x.SimulationID != "" || x.Data["card"] == nil || x.Outcome == "failed" || !(isOwnerRequest(x) || x.Action == "reply" && x.SenderID > 0 && x.From == helperAddress(x.SenderID) && x.UserID > 0) {
		return messageCard{}, false
	}
	c, e := parseCard(x.Data["card"], true)
	return c, e == nil && c.Type == "proposal"
}

func projectCard(x *interactionRow) {
	if x.Data == nil {
		return
	}
	// Read historical Helper replies through the same schema; never accept this
	// format on the wire or mutate the original envelope/delivery digest.
	if d, ok := x.Data["agent_draft"].(map[string]any); ok && x.From == helperAddress(x.SenderID) && x.Action == "reply" {
		name, _ := d["name"].(string)
		inst, _ := d["instructions"].(string)
		x.Data["card"] = agentCard(name, inst, "")
		delete(x.Data, "agent_draft")
	}
	if x.Data["card"] == nil {
		return
	}
	delete(x.Data, "review")
	if _, ok := proposalCard(*x); ok && x.state.Review != nil {
		x.Data["review"] = *x.state.Review
	}
}

func (s *Store) reviewInbox(ctx context.Context, pid string, uid int64, addresses []string) ([]spec.Interaction, error) {
	// Pending requests already come from requestPage. Include actionable replies
	// and dismissed proposals exactly once, with their original audience.
	rows, err := s.dbQueryContext(ctx, `SELECT `+interactionColumns+` FROM system_interactions m WHERE project_id=? AND recipient_id=0
 AND (json_extract(envelope,'$.data.card.type')='proposal' OR json_type(envelope,'$.data.agent_draft')='object')
 AND ((action='reply' AND coalesce(json_extract(state,'$.review.status'),'pending') IN ('pending','dismissed'))
 OR (action='request' AND json_extract(state,'$.review.status')='dismissed'))
 AND ((json_extract(envelope,'$.from') LIKE 'helper:%' AND json_extract(envelope,'$.user_id')=?)
 OR (action='request' AND json_extract(envelope,'$.from') NOT LIKE 'helper:%'
 AND (? OR json_extract(envelope,'$.to') IN (SELECT value FROM json_each(?)))))
 AND NOT EXISTS (SELECT 1 FROM system_chat_retired r WHERE r.project_id=m.project_id AND r.agent_id=m.sender_id
 AND r.user_id=? AND r.conversation=coalesce(json_extract(m.envelope,'$.conversation'),''))
 ORDER BY seq DESC`, pid, uid, addresses == nil, systemJSON(addresses), uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []spec.Interaction
	for rows.Next() {
		x, e := scanInteraction(rows)
		if e != nil {
			return nil, e
		}
		if _, ok := proposalCard(x); ok {
			items = append(items, x.Interaction)
		}
	}
	return items, rows.Err()
}

func changeReview(tx *sql.Tx, pid string, uid int64, id string, c reviewChange, replacement *interactionRow) (interactionRow, error) {
	x, err := scanInteraction(tx.QueryRow(`SELECT `+interactionColumns+` FROM system_interactions m WHERE project_id=? AND id=?
 AND NOT EXISTS (SELECT 1 FROM system_chat_retired r WHERE r.project_id=m.project_id AND r.agent_id=m.sender_id
 AND r.user_id=json_extract(m.envelope,'$.user_id') AND r.conversation=coalesce(json_extract(m.envelope,'$.conversation'),''))`, pid, id))
	if errors.Is(err, sql.ErrNoRows) {
		return x, deniedRoute()
	}
	if err != nil {
		return x, err
	}
	card, ok := proposalCard(x)
	if !ok || (strings.HasPrefix(x.From, helperPrefix) && x.UserID != uid) {
		return x, deniedRoute()
	}
	state := reviewState{Status: "pending"}
	if x.state.Review != nil {
		state = *x.state.Review
	}
	stale := routeError{409, "This proposal has changed. Review the latest version."}
	if replacement == nil && c.Version != state.Version {
		return x, stale
	}
	if state.Status == "pending" && x.Action == "request" && x.Status != "pending" {
		return x, stale
	}
	status := x.Status
	switch c.Action {
	case "dismiss":
		if state.Status != "pending" {
			return x, stale
		}
		if c.Values != nil {
			keys := map[string]bool{}
			for _, f := range card.Fields {
				keys[f.Key] = true
			}
			for k, v := range c.Values {
				if !keys[k] || len(v) > 8000 {
					return x, invalidRoute("invalid proposal fields")
				}
			}
			state.Values = c.Values
		}
		state.Status = "dismissed"
		if x.Action == "request" {
			status = spec.StatusCancelled
		}
	case "reopen":
		if state.Status != "dismissed" {
			return x, stale
		}
		if _, err := tx.Exec("DELETE FROM system_notice_reads WHERE message_id=?", id); err != nil {
			return x, err
		}
		state.Status = "pending"
		if x.Action == "request" {
			status = "pending"
		}
	case "replace":
		if replacement == nil || replacement.Conversation != x.Conversation || replacement.SenderID != x.SenderID || replacement.InstallID != x.InstallID || replacement.From != x.From || replacement.To != x.To || replacement.ID == id || state.Status != "pending" {
			return x, stale
		}
		state.Status = "superseded"
		if x.Action == "request" {
			status = spec.StatusCancelled
		}
	case "answer":
		if state.Status != "pending" {
			return x, stale
		}
		state.Status = "answered"
		state.Values = nil
		if x.Action == "request" {
			status = "completed"
		}
	default:
		return x, deniedRoute()
	}
	state.History = append(state.History, reviewEvent{state.Status, systemNow(), uid, c.Choice})
	state.Version++
	result, err := tx.Exec(`UPDATE system_interactions SET status=?,state=json_set(state,'$.review',json(?)),updated_at=?
 WHERE project_id=? AND id=? AND status=? AND coalesce(json_extract(state,'$.review.version'),0)=?`, status, systemJSON(state), systemNow(), pid, id, x.Status, state.Version-1)
	if err != nil {
		return x, err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return x, stale
	}
	x.Status = status
	x.state.Review = &state
	x.Data["review"] = state
	return x, nil
}

// Persist the notification in the same commit as the review. The normal
// delivery/recovery loop owns retries, using the same stable interaction ID.
func reviewNotice(tx *sql.Tx, pid string, x interactionRow, uid int64, event string, version int) (interactionRow, error) {
	key := "review-" + x.ID + "-" + strconv.Itoa(version)
	data := map[string]any{"event": event, "version": version}
	msg := "Review update: " + event + ". This is a status notification only. Do not reply, repeat the proposal or take any action."
	n := interactionRow{Interaction: spec.Interaction{ID: systemDigest(key)[:26], TraceID: x.TraceID, Revision: x.Revision, Action: spec.ActionNotice, From: systemSender, To: x.From, Parent: x.ID, Conversation: x.Conversation, UserID: uid, RecipientID: x.SenderID, InstallID: questionInstall(x), Message: msg, Data: data, CreatedAt: systemNow()}, senderThread: "main", recipientThread: x.senderThread, key: key, digest: systemDigest(data)}
	status := "delivering"
	if x.SenderID == 0 {
		status = "delivered"
	}
	n.Status = status
	_, err := tx.Exec(`INSERT INTO system_interactions(project_id,id,trace_id,parent_id,action,sender_id,recipient_id,sender_thread,recipient_thread,source_key,digest,envelope,state,work_id,status,updated_at)
 VALUES(?,?,?,?,?,0,?,'main',?,?,?,?,'{}','',?,?)`, pid, n.ID, n.TraceID, n.Parent, n.Action, n.RecipientID, n.recipientThread, key, n.digest, systemJSON(interactionEnvelope{n.Interaction, n.route}), status, n.CreatedAt)
	if err == nil && isAppQuestion(x) && x.route.Notify {
		err = queueAppEventTarget(tx, interactionEvent(pid, n.Interaction), n.ID, x.InstallID, sdk.SystemReplySubscription, 1)
	}
	return n, err
}

func (s *Server) publishReviewNotice(ctx context.Context, pid string, n interactionRow) {
	if n.ID == "" {
		return
	}
	if n.RecipientID == 0 {
		s.notifyInteraction(pid, n.Interaction, false)
		return
	}
	st, e := s.store.deliveryState(pid)
	if e == nil {
		s.restoreHelper(st, pid, n)
		if a := st.Rows[n.To]; a != nil && a.ID == n.RecipientID {
			e = s.deliverInteraction(ctx, pid, &n, a)
		}
	}
	if e != nil {
		log.Printf("[REVIEW] delivery pending %s: %v", n.ID, e)
	}
}

func (s *Server) commitReview(ctx context.Context, pid string, uid int64, id string, c reviewChange) (interactionRow, error) {
	var n interactionRow
	tx, e := s.store.dbBegin()
	if e != nil {
		return n, e
	}
	defer tx.Rollback()
	x, e := changeReview(tx, pid, uid, id, c, nil)
	if e != nil {
		return x, e
	}
	event := x.state.Review.Status
	if c.Action == "reopen" {
		event = "reopened"
	}
	n, e = reviewNotice(tx, pid, x, uid, event, x.state.Review.Version)
	if e != nil {
		return x, e
	}
	if e = tx.Commit(); e != nil {
		return x, e
	}
	if c.Action == "dismiss" {
		s.settleQuestion(x)
	}
	if c.Action == "reopen" && isAppQuestion(x) {
		if e = s.notifyOwners(pid, x); e != nil {
			log.Printf("[REVIEW] notification: %v", e)
		}
	}
	s.notifyInteraction(pid, x.Interaction, false)
	s.publishReviewNotice(ctx, pid, n)
	return x, nil
}

func (s *Server) reviewProposal(r *http.Request, pid string, uid int64, id string, c reviewChange) (spec.Interaction, error) {
	var none spec.Interaction
	if uid <= 0 || c.Choice != "" || (c.Action != "dismiss" && c.Action != "reopen") {
		return none, deniedRoute()
	}
	x, e := s.store.interaction(pid, id)
	if e != nil {
		return none, deniedRoute()
	}
	_, ok := proposalCard(x)
	if !ok {
		return none, deniedRoute()
	}
	if isOwnerRequest(x) {
		if _, _, e = s.ownerRequestForAction(pid, interactionActor{user: uid}, id); e != nil {
			return none, e
		}
	} else if x.UserID != uid || s.effectiveRoleOnProject(uid, pid).Rank() < ProjectEditor.Rank() {
		return none, deniedRoute()
	}
	if isAppQuestion(x) && c.Action != "dismiss" {
		if e = s.checkAppQuestion(pid, x.InstallID, x); e != nil {
			return none, e
		}
	}
	saved, err := s.commitReview(r.Context(), pid, uid, id, c)
	return saved.Interaction, err
}
