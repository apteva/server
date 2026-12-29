package main

// AppEventDispatcher — server-side bridge from AppEventBus to
// subscriptions of source='app_event'. The agent gets woken up by
// sibling-app emits (tables.row.inserted, storage.file.added, ...)
// using exactly the same /event POST path that external webhooks
// already use, but the trigger source is the in-process bus instead
// of an HTTP webhook.
//
// Efficiency: one bus subscriber per (app, project) lane, regardless
// of how many subscription rows point at that lane. The lane's
// current row set is held in-memory; CRUD on subscriptions just
// mutates the slice + (de)allocates lane subscribers as the set of
// distinct (app, project) pairs changes. No goroutine churn on
// subscription edits.
//
// The bus ring is process-local, so it cannot replay events across a server
// restart. We do persist last_seq_delivered on every successful delivery and
// restore each lane's producer high-water mark before subscribing. That keeps
// newly published events deliverable after restart. Durable historical replay
// remains the source app's responsibility.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AppEventDispatcher owns the bus→subscription bridge. One per Server.
type AppEventDispatcher struct {
	server     *Server
	wake       chan struct{}
	stopOutbox context.CancelFunc
	stopped    bool
	wg         sync.WaitGroup

	mu    sync.Mutex
	lanes map[busKey]*appEventLane
}

type appEventLane struct {
	app       string
	projectID string

	// rows: every subscription row currently bound to this lane.
	// Replaced wholesale on reconcile rather than mutated in place
	// so the goroutine sees a stable snapshot per event.
	rows []*Subscription

	// Bus subscription handle: channel + cancel + the seq we joined at.
	ch     chan AppEvent
	cancel func()
}

// NewAppEventDispatcher constructs but does not start. Caller invokes
// Start() once the bus is up. Safe to call before subscriptions exist.
func NewAppEventDispatcher(server *Server) *AppEventDispatcher {
	return &AppEventDispatcher{
		server: server,
		wake:   make(chan struct{}, 1),
		lanes:  make(map[busKey]*appEventLane),
	}
}

// Start scans subscriptions and brings every (app, project) lane
// online. Idempotent — calling twice is a no-op as long as no rows
// have changed in between.
func (d *AppEventDispatcher) Start() {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return
	}
	if d.stopOutbox == nil {
		ctx, cancel := context.WithCancel(context.Background())
		d.stopOutbox = cancel
		d.server.store.dbExec("UPDATE app_event_target_outbox SET status='pending' WHERE status='sending'")
		d.server.store.dbExec("UPDATE app_subscription_outbox SET status='pending' WHERE status='sending'")
		d.wg.Add(1)
		go func() { defer d.wg.Done(); d.runOutbox(ctx) }()
	}
	d.mu.Unlock()
	if err := d.Reconcile(); err != nil {
		log.Printf("[APP-SUB] startup reconcile failed: %v", err)
	}
}

// Reconcile rebuilds the in-memory lane → row map from the database
// and brings the bus subscribers in line: starts new lanes that
// gained their first row, stops lanes that lost their last row, and
// updates the row slice on lanes that already existed.
//
// Called at boot and after every CRUD on subscriptions. Cheap — one
// query + a few map operations even at high subscription count.
func (d *AppEventDispatcher) Reconcile() error {
	if err := d.server.store.CleanupExpiredEphemeralSubscriptions(); err != nil {
		log.Printf("[APP-SUB] cleanup expired ephemeral subscriptions: %v", err)
	}
	rows, err := d.server.store.ListAllAppEventSubscriptions()
	if err != nil {
		return err
	}

	// Group rows by lane key, derived from slug (format "app:pattern").
	desired := make(map[busKey][]*Subscription)
	for _, sub := range rows {
		if !sub.Enabled {
			continue
		}
		app, _, ok := splitAppEventSlug(sub.Slug)
		if !ok {
			log.Printf("[APP-SUB] skip sub=%s: malformed slug %q (want 'app:topic_pattern')",
				sub.ID, sub.Slug)
			continue
		}
		k := busKey{app: app, projectID: sub.ProjectID}
		desired[k] = append(desired[k], sub)
	}

	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return nil
	}
	defer d.mu.Unlock()

	// Drop lanes that no longer have any subscribers.
	for k, lane := range d.lanes {
		if _, want := desired[k]; !want {
			lane.cancel()
			delete(d.lanes, k)
			log.Printf("[APP-SUB] lane stopped app=%s project=%s (no rows)", k.app, k.projectID)
		}
	}

	// Bring up new lanes; refresh row sets on existing ones.
	for k, subs := range desired {
		since, sequenceFloor := appEventLaneCursors(subs)
		// A fresh AppEventBus starts every counter at zero, while these
		// per-row cursors survive in SQLite. Restore the highest observed
		// cursor before any subscriber attaches so the next Publish cannot
		// be rejected as an old duplicate by every row in this lane.
		d.server.appBus.EnsureLaneSequenceAtLeast(k.app, k.projectID, sequenceFloor)
		if existing, ok := d.lanes[k]; ok {
			existing.rows = subs
			continue
		}
		lane := &appEventLane{app: k.app, projectID: k.projectID, rows: subs}
		// Use the lowest last_seq_delivered across the lane's rows
		// as the resubscribe cursor — anything newer than that is
		// owed to at least one subscriber, so we want the bus to
		// replay it. Each row's per-row delivery filter still
		// applies (rows that already received a higher seq just
		// see those replays as duplicates and skip via the
		// last_seq_delivered guard at deliver-time).
		ch, replay, cancel := d.server.appBus.Subscribe(k.app, k.projectID, since)
		lane.ch = ch
		lane.cancel = cancel
		d.lanes[k] = lane
		d.wg.Add(1)
		go func() { defer d.wg.Done(); d.run(lane, replay) }()
		log.Printf("[APP-SUB] lane started app=%s project=%s rows=%d since=%d floor=%d replay=%d",
			k.app, k.projectID, len(subs), since, sequenceFloor, len(replay))
	}
	return nil
}

// appEventLaneCursors returns two deliberately different cursors:
//
//   - replaySince is the lowest delivered sequence, so an in-process
//     reconciliation can replay anything still owed to at least one row.
//   - sequenceFloor is the highest delivered sequence, so a newly-created bus
//     never restarts its producer counter below any persisted row.
func appEventLaneCursors(subs []*Subscription) (replaySince, sequenceFloor uint64) {
	if len(subs) == 0 {
		return 0, 0
	}
	replaySince = subs[0].LastSeqDelivered
	sequenceFloor = replaySince
	for _, sub := range subs[1:] {
		if sub.LastSeqDelivered < replaySince {
			replaySince = sub.LastSeqDelivered
		}
		if sub.LastSeqDelivered > sequenceFloor {
			sequenceFloor = sub.LastSeqDelivered
		}
	}
	return replaySince, sequenceFloor
}

// run is the per-lane goroutine. Drains the lane's channel and
// dispatches each event to every row whose pattern matches. Replays
// from the ring fire first.
func (d *AppEventDispatcher) run(lane *appEventLane, replay []AppEvent) {
	for _, ev := range replay {
		d.dispatch(lane, ev)
	}
	for ev := range lane.ch {
		d.dispatch(lane, ev)
	}
}

// dispatch fans an event to every matching row in the lane. Rows are
// snapshot-stable per event (we copy the slice header to avoid
// holding the map mutex during HTTP delivery).
func (d *AppEventDispatcher) dispatch(lane *appEventLane, ev AppEvent) {
	d.mu.Lock()
	stopped := d.stopped
	d.mu.Unlock()
	if stopped {
		return
	}
	if ev.Durable {
		d.wakeOutbox()
		return
	}
	d.mu.Lock()
	rows := make([]Subscription, 0, len(lane.rows))
	for _, sub := range lane.rows {
		rows = append(rows, *sub)
	}
	d.mu.Unlock()
	for i := range rows {
		if appSubscriptionMatches(&rows[i], ev) {
			d.enqueueAndDeliver(&rows[i], ev)
		}
	}
}

func appSubscriptionMessage(ev AppEvent) string {
	// Truncate large payloads — same 2KB cap webhook delivery uses.
	dataStr := string(ev.Data)
	if len(dataStr) > 2000 {
		dataStr = dataStr[:2000] + "...[truncated]"
	}
	return fmt.Sprintf("[app:%s:%s] %s", ev.App, ev.Topic, dataStr)

}

// deliver is the actual core /event POST. Mirrors
// handleSubscriptionWebhook's delivery section: same instance lookup,
// same authorization, same payload shape — the only difference is
// the prefix tag.
func (d *AppEventDispatcher) deliver(sub *Subscription, ev AppEvent) error {
	// Events about messages must not become messages, or they never end.
	if ev.App != "apteva-server" {
		if sent, err := d.server.sendEvent(context.Background(), sub, ev.deliveryID, "app:"+ev.App+":"+ev.Topic, ev.Data, ev.Topic); sent {
			return err
		}
	}
	inst, err := d.server.store.GetAgent(sub.UserID, sub.AgentID)
	if err != nil {
		return fmt.Errorf("instance %d not found: %w", sub.AgentID, err)
	}
	port := d.server.agents.GetPort(inst.ID)
	if port == 0 {
		return fmt.Errorf("instance %d not running", inst.ID)
	}

	eventMsg := appSubscriptionMessage(ev)
	body := map[string]string{"message": eventMsg}
	if ev.deliveryID != "" {
		body["event_id"] = ev.deliveryID
	}
	if sub.ThreadID != "" {
		body["thread_id"] = sub.ThreadID
	}
	bodyJSON, _ := json.Marshal(body)
	url := fmt.Sprintf("http://127.0.0.1:%d/event", port)
	req, _ := http.NewRequest("POST", url, strings.NewReader(string(bodyJSON)))
	req.Header.Set("Content-Type", "application/json")
	if k := d.server.agents.GetCoreAPIKey(inst.ID); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("core rejected http %d", resp.StatusCode)
	}
	return nil
}

// markDelivered persists sub.LastSeqDelivered so a restart picks up
// where we left off. In-memory pointer is updated under the
// dispatcher mutex so the dispatch loop's seq guard reads a current
// value on the next event.
func (d *AppEventDispatcher) markDelivered(sub *Subscription, seq uint64) {
	d.mu.Lock()
	if seq > sub.LastSeqDelivered {
		sub.LastSeqDelivered = seq
	}
	d.mu.Unlock()
	if _, err := d.server.store.dbExec(
		`UPDATE subscriptions SET last_seq_delivered = ? WHERE id = ? AND last_seq_delivered < ?`,
		seq, sub.ID, seq,
	); err != nil {
		log.Printf("[APP-SUB] persist seq sub=%s: %v", sub.ID, err)
	}
}

// splitAppEventSlug parses 'app:topic_pattern' from the subscription
// slug. Returns ok=false on malformed input.
func splitAppEventSlug(slug string) (app, pattern string, ok bool) {
	idx := strings.IndexByte(slug, ':')
	if idx <= 0 || idx == len(slug)-1 {
		return "", "", false
	}
	return slug[:idx], slug[idx+1:], true
}

func appEventSubscriptionTopicMatches(sub *Subscription, legacyPattern, topic string) bool {
	if sub != nil && len(sub.Events) > 0 {
		for _, event := range sub.Events {
			if matchTopic(strings.TrimSpace(event), topic) {
				return true
			}
		}
		return false
	}
	return matchTopic(legacyPattern, topic)
}

func subscriptionPayloadMatches(sub *Subscription, payload json.RawMessage) bool {
	if sub == nil || strings.TrimSpace(sub.MatchJSON) == "" {
		return true
	}
	var want map[string]any
	wantDecoder := json.NewDecoder(strings.NewReader(sub.MatchJSON))
	wantDecoder.UseNumber()
	if err := wantDecoder.Decode(&want); err != nil {
		return false
	}
	if len(want) == 0 {
		return true
	}
	var got map[string]any
	gotDecoder := json.NewDecoder(bytes.NewReader(payload))
	gotDecoder.UseNumber()
	if err := gotDecoder.Decode(&got); err != nil {
		return false
	}
	for key, wantValue := range want {
		if !subscriptionFieldMatches(subscriptionFieldValues(got, key), wantValue) {
			return false
		}
	}
	return true
}

// subscriptionFieldValues finds a filter field in an event payload. A key
// that names a top-level field is used as is; otherwise a dotted key walks
// nested objects, and through arrays of objects it collects the field from
// every element ("to.email" over a list of recipients).
func subscriptionFieldValues(doc map[string]any, key string) []any {
	if value, ok := doc[key]; ok {
		return []any{value}
	}
	if !strings.Contains(key, ".") {
		return nil
	}
	current := []any{doc}
	for _, segment := range strings.Split(key, ".") {
		var next []any
		for _, value := range current {
			switch node := value.(type) {
			case map[string]any:
				if child, ok := node[segment]; ok {
					next = append(next, child)
				}
			case []any:
				for _, element := range node {
					if object, ok := element.(map[string]any); ok {
						if child, ok := object[segment]; ok {
							next = append(next, child)
						}
					}
				}
			}
		}
		if len(next) == 0 {
			return nil
		}
		current = next
	}
	return current
}

func subscriptionFieldMatches(values []any, want any) bool {
	for _, value := range values {
		if op, ok := want.(map[string]any); ok {
			if subscriptionOperatorMatches(value, op) {
				return true
			}
		} else if jsonFieldValueMatches(value, want) {
			return true
		}
	}
	return false
}

// subscriptionOperatorMatches applies one operator from
// normalizeSubscriptionFilterOperator. Array fields match when any element
// does, as for scalar filters.
func subscriptionOperatorMatches(got any, op map[string]any) bool {
	if values, ok := got.([]any); ok {
		for _, value := range values {
			if subscriptionOperatorMatches(value, op) {
				return true
			}
		}
		return false
	}
	for name, arg := range op {
		if name == "in" {
			options, _ := arg.([]any)
			for _, option := range options {
				if jsonScalarEqual(got, option) {
					return true
				}
			}
			return false
		}
		text, ok := got.(string)
		want, _ := arg.(string)
		if !ok || want == "" {
			return false
		}
		text, want = strings.ToLower(text), strings.ToLower(want)
		switch name {
		case "prefix":
			return strings.HasPrefix(text, want)
		case "suffix":
			return strings.HasSuffix(text, want)
		case "contains":
			return strings.Contains(text, want)
		}
	}
	return false
}

// jsonFieldValueMatches is intentionally small: scalar event fields compare
// directly, while array fields match when any element equals the requested
// scalar. This keeps the public filter shape to {"field": value} even for
// common identifiers such as {"list_ids": 2}.
func jsonFieldValueMatches(got, want any) bool {
	if values, ok := got.([]any); ok {
		for _, value := range values {
			if jsonScalarEqual(value, want) {
				return true
			}
		}
		return false
	}
	return jsonScalarEqual(got, want)
}

func jsonScalarEqual(a, b any) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case json.Number:
		bv, ok := b.(json.Number)
		return ok && jsonNumbersEqual(av.String(), bv.String())
	case float64:
		bv, ok := b.(float64)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	}
	return false
}

// Compare ordinary decimal/exponent spellings exactly without rounding large
// identifiers through float64. Bound rational parsing of hostile exponents.
func jsonNumbersEqual(a, b string) bool {
	if a == b {
		return true
	}
	for _, value := range []string{a, b} {
		if len(value) > 128 {
			return false
		}
		if index := strings.IndexAny(value, "eE"); index >= 0 {
			exponent, err := strconv.ParseInt(value[index+1:], 10, 32)
			if err != nil || exponent < -1024 || exponent > 1024 {
				return false
			}
		}
	}
	x, ok := new(big.Rat).SetString(a)
	if !ok {
		return false
	}
	y, ok := new(big.Rat).SetString(b)
	return ok && x.Cmp(y) == 0
}

// matchTopic — the topic pattern grammar:
//
//	"foo.bar"   exact match
//	"foo.*"     prefix match — matches "foo.x", "foo.x.y", but not "foo"
//	"*"         match anything
//
// Anything else falls back to exact match. Kept simple so consumers
// can reason about it without reaching for the regex chapter.
func matchTopic(pattern, topic string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, ".*") {
		prefix := strings.TrimSuffix(pattern, "*") // keeps the trailing dot
		return strings.HasPrefix(topic, prefix)
	}
	return pattern == topic
}
