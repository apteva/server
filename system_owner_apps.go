package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Apps reach the owner through the ledger that agents use. An app may ask, or
// show the inbox in its own page. It can never answer: that takes the session
// of a signed-in owner on top of the app's own token.

const (
	// Open questions of one app. It keeps a faulty app from hiding the others.
	maxAppQuestions   = 50
	ownerNotification = "system.owner_request"
)

type appQuestion struct {
	Card    *messageCard `json:"card,omitempty"`
	Key     string       `json:"key"`
	Message string       `json:"message"`
	Choices []string     `json:"choices"`
	Notify  bool         `json:"notify"`
}

func validChoices(choices []string) bool {
	return len(choices) <= 8 && !slices.ContainsFunc(choices, func(c string) bool { return strings.TrimSpace(c) == "" || len(c) > maxTitle })
}

// chosen returns the suggested answer that a message starts with. The owner can
// add a note below it.
func chosen(choices []string, message string) string {
	line, _, _ := strings.Cut(message, "\n")
	for _, c := range choices {
		if strings.TrimSpace(c) == strings.TrimSpace(line) {
			return c
		}
	}
	return ""
}

// isAppQuestion reports whether an app itself, not one of its agents, asked.
func isAppQuestion(x interactionRow) bool {
	return isOwnerRequest(x) && x.SenderID == 0 && x.InstallID > 0
}

// ownerApp checks that an installation may reach the owner of a project. No
// attached agent is needed, because the app speaks for itself.
func (s *Server) ownerApp(ctx context.Context, install int64, pid string, need sdk.Permission) (*appInstallMetadata, error) {
	app, err := s.appMetadataContext(ctx, install)
	if err != nil {
		return nil, err
	}
	if !app.permissions[need] {
		return nil, routeError{403, "this app needs the permission " + string(need)}
	}
	if app.source == "environment" {
		return nil, routeError{403, "an app in a test run cannot reach the owner"}
	}
	if pid == "" || app.status != "running" || app.project != "" && app.project != pid || s.effectiveRoleOnProject(app.owner, pid).Rank() < ProjectEditor.Rank() {
		return nil, routeError{403, "this app cannot reach the owner of this project"}
	}
	return app, nil
}

func (s *Server) handleCallbackOwner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	install, err := requireInstallID(r)
	if err != nil {
		http.Error(w, "app installation required", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var b struct {
		Project  string       `json:"project_id"`
		Ask      *appQuestion `json:"ask"`
		Withdraw *struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		} `json:"withdraw"`
		Inbox  bool         `json:"inbox"`
		Answer *spec.Answer `json:"answer"`
	}
	if !decodeInteraction(w, r, &b) {
		return
	}
	if boolToInt(b.Ask != nil)+boolToInt(b.Withdraw != nil)+boolToInt(b.Inbox)+boolToInt(b.Answer != nil) != 1 {
		writeRouteError(w, invalidRoute("choose exactly one operation"))
		return
	}
	need := sdk.PermOwnerInbox
	if b.Ask != nil || b.Withdraw != nil {
		need = sdk.PermOwnerAsk
	}
	app, err := s.ownerApp(r.Context(), install, b.Project, need)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	principal, _ := r.Context().Value(appCallbackPrincipalKey{}).(appCallbackPrincipal)
	signedIn := principal.userSession && principal.installID == install && principal.userID > 0
	var v any
	switch {
	case b.Ask != nil:
		if b.Ask.Notify && !app.permissions[sdk.PermEventsSubscribe] {
			err = routeError{403, "notify needs the permission " + string(sdk.PermEventsSubscribe)}
			break
		}
		v, err = s.askForApp(r.Context(), b.Project, install, app, *b.Ask)
	case b.Withdraw != nil:
		err = s.withdrawQuestion(r.Context(), b.Project, install, b.Withdraw.ID, b.Withdraw.Reason)
		v = map[string]bool{"ok": true}
	case b.Inbox:
		// A page must not show more than its signed-in user may see.
		if signedIn && s.effectiveRoleOnProject(principal.userID, b.Project) == "" {
			err = deniedRoute()
			break
		}
		v, err = s.store.ownerInbox(r.Context(), b.Project)
	default:
		if !signedIn {
			err = routeError{403, "an answer requires the session of a signed-in owner"}
			break
		}
		v, err = s.answerOwner(r.Context(), b.Project, interactionActor{user: principal.userID}, *b.Answer, false)
	}
	if err != nil {
		writeRouteError(w, err)
		return
	}
	writeJSON(w, v)
}

func (s *Store) ownerInbox(ctx context.Context, pid string) (spec.OwnerInbox, error) {
	out := spec.OwnerInbox{Requests: []spec.Interaction{}}
	rows, err := s.ownerRequests(ctx, pid, "", 0)
	if err != nil {
		return out, err
	}
	for _, x := range rows {
		out.Requests = append(out.Requests, x.Interaction)
	}
	news, err := s.ownerNews(ctx, pid, nil)
	out.Messages = news.Interactions
	return out, err
}

func (s *Server) askForApp(ctx context.Context, pid string, install int64, app *appInstallMetadata, in appQuestion) (spec.Interaction, error) {
	var none spec.Interaction
	if in.Key != strings.TrimSpace(in.Key) || !validTrustedMCPIdentity(in.Key) || strings.TrimSpace(in.Message) == "" || len(in.Message) > 32768 {
		return none, invalidRoute("provide a stable key and 1 to 32768 bytes of message text")
	}
	if !validChoices(in.Choices) {
		return none, invalidRoute("a question takes up to 8 short choices")
	}
	st, err := s.store.deliveryState(pid)
	if err != nil {
		return none, err
	}
	name := app.manifest.DisplayName
	if name == "" {
		name = app.name
	}
	owner := appExchangeOwner(pid, install, in.Key)
	x := interactionRow{Interaction: spec.Interaction{ID: rand.Text(), TraceID: owner[:32], Revision: st.Revision, Action: "request", From: "@app", To: spec.Owner,
		InstallID: install, App: name, Message: in.Message, Choices: in.Choices, CreatedAt: systemNow()},
		senderThread: "main", recipientThread: "main", key: appExchangeKey(pid, install, in.Key), digest: systemDigest([]any{"ask", in.Message, in.Choices}), route: appRoute{Notify: in.Notify}}
	if in.Card != nil {
		if in.Card.Component != "" {
			if !slices.ContainsFunc(app.manifest.Provides.UIComponents, func(c sdk.UIComponent) bool {
				return c.Name == in.Card.Component && slices.Contains(c.Slots, sdk.UIComponentSlotChatMessageAttachment)
			}) {
				return none, deniedRoute()
			}
		}
		if len(in.Choices) > 0 {
			return none, invalidRoute("choose actions or choices")
		}
		if _, err := parseCard(in.Card, true); err != nil {
			return none, err
		}
		x.Data = map[string]any{"card": in.Card}
		x.digest = systemDigest([]any{"ask", in.Message, in.Card})
	}
	// A repeated question must still return the first one, so only new ones count.
	var known, open int
	if err = s.store.dbQueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM system_interactions WHERE project_id=? AND source_key=?),
 (SELECT count(*) FROM system_interactions WHERE project_id=? AND sender_id=0 AND recipient_id=0 AND action='request' AND json_extract(envelope,'$.install_id')=? AND `+openQuestion+`)`,
		pid, x.key, pid, install).Scan(&known, &open); err != nil {
		return none, err
	}
	if known == 0 && open >= maxAppQuestions {
		return none, routeError{429, "this app already has too many open questions"}
	}
	claimed, err := s.reserveInteraction(ctx, pid, &x, in.Key)
	if err != nil {
		return none, err
	}
	if claimed {
		if err = s.deliverInteraction(ctx, pid, &x, nil); err != nil {
			return none, err
		}
		if err = s.notifyOwners(pid, x); err != nil {
			log.Printf("[AGENT-EVENTS] notify owners of %s: %v", x.ID, err)
		}
	}
	return x.Interaction, nil
}

func (s *Server) withdrawQuestion(ctx context.Context, pid string, install int64, id, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > maxReason {
		return invalidRoute("say why the question is withdrawn")
	}
	x, err := s.store.interaction(pid, id)
	if err != nil || !isAppQuestion(x) || x.InstallID != install {
		return routeError{404, "unknown question"}
	}
	if x.Status == spec.StatusCancelled {
		return nil
	}
	return s.withdraw(ctx, nil, pid, x, reason)
}

// withdraw closes a question that needs no answer any more.
func (s *Server) withdraw(ctx context.Context, st *systemState, pid string, x interactionRow, reason string) error {
	return s.closeQuestion(ctx, st, pid, x, reason, 0)
}
func (s *Server) dismissQuestion(ctx context.Context, st *systemState, pid string, x interactionRow, uid int64) error {
	return s.closeQuestion(ctx, st, pid, x, "Dismissed without an answer", uid)
}
func (s *Server) closeQuestion(ctx context.Context, st *systemState, pid string, x interactionRow, reason string, uid int64) error {
	tx, err := s.store.dbBegin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("UPDATE system_interactions SET status=?,problem='',state=json_set(state,'$.reason',?),updated_at=? WHERE project_id=? AND id=? AND "+openQuestion+`
 AND NOT EXISTS(SELECT 1 FROM system_interactions r WHERE r.project_id=system_interactions.project_id AND r.parent_id=system_interactions.id AND r.action='reply')`, spec.StatusCancelled, reason, systemNow(), pid, x.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, routeError{409, "this question is already answered"})
	}
	var n interactionRow
	if uid > 0 && !x.state.Silent && x.SimulationID == "" {
		n, err = reviewNotice(tx, pid, x, uid, "dismissed", 1)
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.questionClosed(ctx, st, pid, x, reason)
	if n.ID != "" {
		s.publishReviewNotice(ctx, pid, n)
	}
	return nil
}

// questionClosed takes a withdrawn question out of the inbox, or tells the agent
// that was asked.
func (s *Server) questionClosed(ctx context.Context, st *systemState, pid string, x interactionRow, reason string) {
	x.Status, x.Problem = spec.StatusCancelled, ""
	if x.Approval != nil {
		x.Status = "delivered"
	}
	s.notifyInteraction(pid, x.Interaction, false)
	if x.RecipientID == 0 {
		s.settleCard(x, "", "", 0)
		s.settleQuestion(x)
		return
	}
	if err := s.sendFollowUp(ctx, st, openHandoff{pid, x}, spec.ActionNotice, "cancel", x.RecipientID, x.recipientThread, "The question "+x.ID+" needs no answer any more. Reason: "+reason); err != nil {
		log.Printf("[AGENT-EVENTS] withdraw question %s: %v", x.ID, err)
	}
}

// notifyOwners puts a question of an app in the bell of everyone who can answer
// it, with the channels each of them chose.
func (s *Server) notifyOwners(pid string, x interactionRow) error {
	rows, err := s.store.dbQuery(`SELECT id FROM users WHERE role='admin' OR id IN (SELECT user_id FROM project_members WHERE project_id=?)`, pid)
	if err != nil {
		return err
	}
	var users []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		users = append(users, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, uid := range users {
		if s.effectiveRoleOnProject(uid, pid) != ProjectOwner {
			continue
		}
		channels, err := notificationPreferences(s.store.boundedDatabase(nil), uid)
		if err != nil {
			return err
		}
		if !anyNotificationChannel(channels) {
			continue
		}
		app, err := s.appMetadata(x.InstallID)
		if err != nil {
			return err
		}
		if _, err = s.store.dbExec(`INSERT OR IGNORE INTO user_notifications(user_id,install_id,project_id,type,event_key,app,title,body,url,group_key,channels,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			uid, x.InstallID, pid, ownerNotification, x.ID, app.name, x.App+" asks", truncateText(x.workTitle(), 500), "/inbox?"+url.Values{"project": {pid}}.Encode(), x.ID, notificationJSON(channels), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

// settleQuestion takes a question that needs no answer any more out of the bell.
func (s *Server) settleQuestion(x interactionRow) {
	if !isAppQuestion(x) {
		return
	}
	if _, err := s.store.dbExec(`UPDATE user_notifications SET is_read=1,dismissed=1 WHERE install_id=? AND type=? AND event_key=?`, x.InstallID, ownerNotification, x.ID); err != nil {
		log.Printf("[AGENT-EVENTS] settle question %s: %v", x.ID, err)
	}
}

// checkAppQuestion decides whether an installation may still read its own
// question and the answer to it.
func (s *Server) checkAppQuestion(pid string, install int64, x interactionRow) error {
	if install <= 0 || x.InstallID != install || x.SimulationID != "" {
		return deniedRoute()
	}
	_, err := s.ownerApp(context.Background(), install, pid, sdk.PermOwnerAsk)
	return err
}

func (s *Server) appQuestionHistory(ctx context.Context, pid string, x interactionRow) (spec.History, error) {
	out := spec.History{Interactions: []spec.Interaction{x.Interaction}}
	rows, err := s.store.dbQueryContext(ctx, "SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND parent_id=? AND (action='reply' OR (action='notice' AND json_extract(envelope,'$.install_id')=?)) ORDER BY seq", pid, x.ID, x.InstallID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		reply, e := scanInteraction(rows)
		if e != nil {
			return out, e
		}
		out.Interactions = append(out.Interactions, reply.Interaction)
	}
	return out, rows.Err()
}

// questionInstall names the app that gets the answer. Answers to agents go to
// the agent alone.
func questionInstall(x interactionRow) int64 {
	if isAppQuestion(x) {
		return x.InstallID
	}
	return 0
}
