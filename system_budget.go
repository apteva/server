package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Budgets use the usage that telemetry already records. A budget never stops a
// call. At 80 percent the agents hear about it. At the limit they finish their
// turn, pause, and the owner is asked whether they may go on.
const budgetSchema = `
CREATE TABLE IF NOT EXISTS system_budgets(
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id INTEGER NOT NULL, state TEXT NOT NULL, PRIMARY KEY(project_id,agent_id));
`

const (
	budgetWarning = 80
	// An agent that never stops working is paused in the middle of a turn here.
	budgetHardStop = 120
	budgetIdle     = 20 * time.Second

	continueBudget, keepPaused = "Continue", "Keep paused"
)

// budgetState belongs to one period of one budget.
type budgetState struct {
	Start  string `json:"start"`
	Extra  int    `json:"extra,omitempty"`
	Warned bool   `json:"warned,omitempty"`
	Asked  bool   `json:"asked,omitempty"`
	// Full makes new messages wait. It is stored before the owner is asked,
	// because the agents may still finish a turn before they pause.
	Full bool `json:"full,omitempty"`
	// Held lists the agents that this budget paused. Agents a person paused are
	// not in it, so they never start again by themselves.
	Held []int64 `json:"held,omitempty"`
}

// budgetScope names one budget. Agent is 0 for the whole project.
type budgetScope struct {
	agent int64
	alias string
	spec.Budget
	members []int64
}

func projectBudgets(st *systemState) []budgetScope {
	var out []budgetScope
	var all []int64
	for _, k := range slices.Sorted(maps.Keys(st.Rows)) {
		id := st.Rows[k].ID
		all = append(all, id)
		if b := st.Doc.Resolve(k).Budget; b != nil {
			members := []int64{id}
			for _, other := range slices.Sorted(maps.Keys(st.Rows)) {
				if slices.Contains(payersOf(st.Doc, other), k) {
					members = append(members, st.Rows[other].ID)
				}
			}
			out = append(out, budgetScope{id, k, *b, members})
		}
	}
	if st.Doc.Policies != nil && st.Doc.Policies.Budget != nil && len(all) > 0 {
		out = append(out, budgetScope{0, "", *st.Doc.Policies.Budget, all})
	}
	return out
}

func (s *Store) budgetStates(pid string) (map[int64]budgetState, error) {
	rows, err := s.dbQuery("SELECT agent_id,state FROM system_budgets WHERE project_id=?", pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]budgetState{}
	for rows.Next() {
		var id int64
		var raw string
		var v budgetState
		if err = rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &v); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}

// budgetFull says whether new work for an agent has to wait for its own budget
// or the one of the project.
func (s *Store) budgetFull(pid string, agents ...int64) (full bool, err error) {
	err = s.dbQueryRow("SELECT EXISTS(SELECT 1 FROM system_budgets WHERE project_id=? AND agent_id IN (SELECT 0 UNION SELECT value FROM json_each(?)) AND json_extract(state,'$.full')=1)", pid, systemJSON(agents)).Scan(&full)
	return full, err
}
func (s *Store) saveBudget(pid string, agent int64, v budgetState) error {
	_, err := s.dbExec("INSERT INTO system_budgets(project_id,agent_id,state) VALUES(?,?,?) ON CONFLICT(project_id,agent_id) DO UPDATE SET state=excluded.state", pid, agent, systemJSON(v))
	return err
}

func (s *Store) budgetUse(ctx context.Context, b budgetScope, now time.Time) (spec.Usage, map[int64]spec.Usage, error) {
	var total spec.Usage
	each := map[int64]spec.Usage{}
	for _, id := range b.members {
		stats, err := s.TelemetryStatsContext(ctx, id, b.Start(now))
		if err != nil {
			return total, nil, err
		}
		u := spec.Usage{Unpriced: stats.UnpricedCalls > 0, CostUSD: stats.TotalCost, Tokens: int(stats.TotalTokensIn + stats.TotalTokensOut)}
		each[id] = u
		total.Unpriced = total.Unpriced || u.Unpriced
		total.CostUSD += u.CostUSD
		total.Tokens += u.Tokens
	}
	return total, each, nil
}

// followBudgets checks every project that has, or had, a budget.
func (s *Server) followBudgets(ctx context.Context, scope handoffScope, now time.Time) error {
	rows, err := s.store.dbQuery(`SELECT r.project_id FROM system_revisions r
 JOIN (SELECT project_id,MAX(revision) AS revision FROM system_revisions GROUP BY project_id) l ON l.project_id=r.project_id AND l.revision=r.revision
 WHERE instr(r.definition,'"budget":')>0 UNION SELECT project_id FROM system_budgets`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var pid string
		if err = rows.Scan(&pid); err != nil {
			return err
		}
		projects = append(projects, pid)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, pid := range projects {
		if err := s.followProjectBudgets(ctx, scope, pid, now); err != nil {
			log.Printf("[BUDGET] project %s: %v", pid, err)
		}
	}
	return nil
}

func (s *Server) followProjectBudgets(ctx context.Context, scope handoffScope, pid string, now time.Time) error {
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	st, err := s.store.routingState(pid)
	if err != nil {
		return err
	}
	saved, err := s.store.budgetStates(pid)
	if err != nil {
		return err
	}
	budgets := projectBudgets(st)
	for id, v := range saved {
		if slices.ContainsFunc(budgets, func(b budgetScope) bool { return b.agent == id }) {
			continue
		}
		// The budget was removed, so nothing holds its agents any more.
		if err := s.releaseBudget(ctx, pid, id, &v, "The budget was removed."); err != nil {
			return err
		}
		if _, err := s.store.dbExec("DELETE FROM system_budgets WHERE project_id=? AND agent_id=?", pid, id); err != nil {
			return err
		}
	}
	for _, b := range budgets {
		used, each, err := s.store.budgetUse(ctx, b, now)
		if err != nil {
			return err
		}
		if err := s.followBudget(ctx, scope, pid, st, b, saved[b.agent], used, each, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) followBudget(ctx context.Context, scope handoffScope, pid string, st *systemState, b budgetScope, v budgetState, used spec.Usage, each map[int64]spec.Usage, now time.Time) error {
	before := systemJSON(v)
	if start := b.Start(now).Format(time.RFC3339); v.Start != start {
		if err := s.releaseBudget(ctx, pid, b.agent, &v, "A new period of the budget started."); err != nil {
			return err
		}
		v = budgetState{Start: start}
	}
	// A person who starts a held agent again has decided.
	if slices.ContainsFunc(v.Held, func(id int64) bool { return !s.store.agentPaused(id) }) {
		if err := s.releaseBudget(ctx, pid, b.agent, &v, "The agent was started again."); err != nil {
			return err
		}
		v = budgetState{Start: v.Start, Extra: v.Extra + 1}
	}
	percent := b.Percent(used, v.Extra)
	if percent < 100 && v.Asked {
		if err := s.releaseBudget(ctx, pid, b.agent, &v, "The budget was raised."); err != nil {
			return err
		}
		v.Asked = false
	}
	if v.Full != (percent >= 100) {
		v.Full = !v.Full
		if err := s.store.saveBudget(pid, b.agent, v); err != nil {
			return err
		}
	}
	warnedNow := percent >= budgetWarning && !v.Warned && !(used.Unpriced && b.CostUSD > 0)
	if warnedNow {
		text := b.warning(used, percent, v.Extra)
		for _, id := range b.members {
			if scope.canWork(s, st.Rows[st.alias(id)]) {
				if err := s.budgetNotice(ctx, pid, "", st, id, fmt.Sprintf("%d-%s-%d", b.agent, v.Start, v.Extra), text); err != nil {
					return err
				}
			}
		}
		v.Warned = true
	}
	if percent >= 100 {
		if !v.Asked {
			// The agent that used most asks for the project.
			asker := b.agent
			if asker == 0 {
				asker = slices.MaxFunc(b.members, func(x, y int64) int {
					return b.Percent(each[x], 0) - b.Percent(each[y], 0)
				})
			}
			if err := s.askBudget(ctx, pid, interactionActor{}, st, b, asker, used, v); err != nil {
				return err
			}
			v.Asked = true
		}
		for _, id := range b.members {
			if slices.Contains(v.Held, id) || s.store.agentPaused(id) || !scope.canWork(s, st.Rows[st.alias(id)]) {
				continue
			}
			if percent < budgetHardStop && !(used.Unpriced && b.CostUSD > 0) {
				active, err := s.agentActiveSince(id, time.Now().Add(-budgetIdle))
				if err != nil {
					return err
				}
				if active || warnedNow {
					continue // It may finish what it does.
				}
			}
			if err := s.setAgentPause(ctx, id, true); err != nil {
				// The state is stored. The keeper applies it later.
				log.Printf("[BUDGET] pause agent=%d: %v", id, err)
			}
			v.Held = append(v.Held, id)
			s.budgetActivity(ctx, id, "paused")
		}
	}
	if systemJSON(v) == before {
		return nil
	}
	return s.store.saveBudget(pid, b.agent, v)
}

func (b budgetScope) who() string {
	if b.alias == "" {
		return "This project"
	}
	return "You"
}
func (b budgetScope) warning(used spec.Usage, percent, extra int) string {
	have := "have"
	if b.alias == "" {
		have = "has"
	}
	return fmt.Sprintf("%s %s used %d%% of the budget of %s%s. Finish the most important work first and avoid extra steps. At 100%% you are paused until the owner decides or the next %s starts.",
		b.who(), have, percent, b.Budget.String(), extensions(extra), b.Period)
}
func extensions(n int) string {
	if n == 0 {
		return ""
	}
	if n == 1 {
		return ", extended once"
	}
	return fmt.Sprintf(", extended %d times", n)
}

func budgetRequestKey(agent int64, start string, extra int) string {
	return "budget-" + strconv.FormatInt(agent, 10) + "/" + start + "/" + strconv.Itoa(extra)
}

type budgetRequest struct {
	agent int64
	start string
	extra int
}

// budgetOfRequest reads the budget from the key that only the Server sets.
func budgetOfRequest(x interactionRow) (budgetRequest, bool) {
	parts := strings.Split(strings.TrimSuffix(x.key, "-0"), "/")
	first, ok := strings.CutPrefix(parts[0], "budget-")
	if x.SimulationID != "" && strings.HasPrefix(x.key, "sim-budget-") && len(parts) == 4 {
		parts, first, ok = parts[1:], parts[1], true
	}
	if !ok || len(parts) != 3 {
		return budgetRequest{}, false
	}
	parts[0] = first
	agent, e1 := strconv.ParseInt(parts[0], 10, 64)
	extra, e2 := strconv.Atoi(parts[2])
	return budgetRequest{agent, parts[1], extra}, e1 == nil && e2 == nil
}

func (s *Server) askBudget(ctx context.Context, pid string, actor interactionActor, st *systemState, b budgetScope, asker int64, used spec.Usage, v budgetState) error {
	row := st.Rows[st.alias(asker)]
	if row == nil {
		return nil
	}
	subject := b.alias
	if a, ok := st.Doc.Agents[b.alias]; ok && a.Name != "" {
		subject = a.Name
	}
	if subject == "" {
		subject = "This project"
	}
	actor.agent, actor.thread = row, "main"
	actor.key = budgetRequestKey(b.agent, v.Start, v.Extra)
	if actor.sim != nil {
		actor.key = "sim-budget-" + actor.sim.id + "/" + strings.TrimPrefix(actor.key, "budget-")
	}
	if used.Unpriced && b.CostUSD > 0 {
		_, err := s.interact(ctx, pid, actor, spec.Input{Action: "request", To: spec.Owner, Key: "budget", Choices: []string{keepPaused}, Message: subject + " has an unknown model price. The dollar budget cannot be verified. Work is paused. Configure a priced model and review the budget."})
		return err
	}
	spent := spec.Budget{CostUSD: used.CostUSD, Tokens: used.Tokens}
	if b.CostUSD <= 0 {
		spent.CostUSD = 0
	}
	if b.Tokens <= 0 {
		spent.Tokens = 0
	}
	amount, _, _ := strings.Cut(spent.String(), " per ")
	_, err := s.interact(ctx, pid, actor, spec.Input{Action: "request", To: spec.Owner, Key: "budget", Choices: []string{continueBudget, keepPaused},
		Message: fmt.Sprintf("%s reached its budget\nUsed %s of %s%s. Work pauses until the next %s starts. Continue adds the same amount once for this %s.", subject, amount, b.Budget.String(), extensions(v.Extra), b.Period, b.Period)})
	return err
}

func (s *Server) budgetNotice(ctx context.Context, pid, run string, st *systemState, agent int64, variant, text string) error {
	alias := st.alias(agent)
	if alias == "" {
		return nil
	}
	in := []any{"budget", run, pid, agent, variant}
	id := systemDigest(in)
	row := interactionRow{Interaction: spec.Interaction{SimulationID: run, ID: id[:26], TraceID: id[26:58], Revision: st.Revision, Action: spec.ActionNotice,
		From: systemSender, To: alias, RecipientID: agent, Message: text, CreatedAt: systemNow()}, senderThread: "main", recipientThread: "main", key: "budget-notice-" + id[:26], digest: id}
	claimed, err := s.reserveInteraction(ctx, pid, &row, row.key)
	if err != nil || !claimed {
		return err
	}
	return s.deliverInteraction(ctx, pid, &row, st.Rows[alias])
}

// releaseBudget starts held agents again, tells them, and closes the open
// question. Without the notice an agent goes on believing the last warning.
func (s *Server) releaseBudget(ctx context.Context, pid string, agent int64, v *budgetState, reason string) error {
	for _, id := range v.Held {
		if !s.store.agentPaused(id) {
			continue
		}
		if err := s.setAgentPause(ctx, id, false); err != nil {
			log.Printf("[BUDGET] resume agent=%d: %v", id, err)
		}
		s.budgetActivity(ctx, id, "resumed")
		if err := s.tellReleased(ctx, pid, agent, id, *v); err != nil {
			log.Printf("[BUDGET] tell agent=%d: %v", id, err)
		}
	}
	v.Held = nil
	if !v.Asked {
		return nil
	}
	x, err := scanInteraction(s.store.dbQueryRow("SELECT "+interactionColumns+" FROM system_interactions WHERE project_id=? AND source_key=? AND "+openQuestion, pid, budgetRequestKey(agent, v.Start, v.Extra)+"-0"))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.withdraw(ctx, nil, pid, x, reason)
}

const budgetReleased = "The budget allows work again, so the last budget warning no longer applies. Go on with your open work."

func (s *Server) tellReleased(ctx context.Context, pid string, budget, agent int64, v budgetState) error {
	st, err := s.store.routingState(pid)
	if err != nil {
		return err
	}
	return s.budgetNotice(ctx, pid, "", st, agent, fmt.Sprintf("%d-%s-%d-released", budget, v.Start, v.Extra),
		budgetReleased)
}

func (s *Server) budgetActivity(ctx context.Context, id int64, kind string) {
	if agent, err := s.store.GetAgentByIDContext(ctx, id); err == nil && agent != nil {
		s.nativeActivity(agent.ProjectID, "agent."+kind, agent.ID, 0, "", sdk.NativeActivity{Operation: "budget"})
	}
}

// budgetAnswered applies the decision of the owner at once.
func (s *Server) budgetAnswered(ctx context.Context, pid string, sim *simulationRun, b budgetRequest, message string) {
	if message != continueBudget {
		return // Agents stay paused until the period ends.
	}
	if sim != nil {
		sim.extendBudget(b.agent)
		if err := sim.tellReleased(b); err != nil {
			log.Printf("[BUDGET] continue in run %s: %v", sim.id, err)
		}
		return
	}
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	saved, err := s.store.budgetStates(pid)
	v, ok := saved[b.agent]
	if err != nil || !ok || v.Start != b.start || v.Extra != b.extra {
		return
	}
	v.Asked = false // Answered, nothing is left to close.
	if v.Warned && len(v.Held) == 0 {
		// Nobody is paused yet, but the warning is out of date.
		st, err := s.store.routingState(pid)
		if err != nil {
			log.Printf("[BUDGET] continue project %s: %v", pid, err)
			return
		}
		for _, x := range projectBudgets(st) {
			if x.agent != b.agent {
				continue
			}
			for _, id := range x.members {
				if row := st.Rows[st.alias(id)]; row != nil && row.Status == "running" && !s.store.agentPaused(id) {
					if err := s.tellReleased(ctx, pid, b.agent, id, v); err != nil {
						log.Printf("[BUDGET] tell agent=%d: %v", id, err)
					}
				}
			}
		}
	}
	if err = s.releaseBudget(ctx, pid, b.agent, &v, ""); err == nil {
		err = s.store.saveBudget(pid, b.agent, budgetState{Start: v.Start, Extra: v.Extra + 1})
	}
	if err != nil {
		log.Printf("[BUDGET] continue project %s: %v", pid, err)
	}
}

func (s *Server) handleBudgets(w http.ResponseWriter, r *http.Request, pid string) {
	st, err := s.store.deliveryState(pid)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	saved, err := s.store.budgetStates(pid)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	now := time.Now()
	out := spec.Budgets{Budgets: []spec.BudgetStatus{}}
	for _, b := range projectBudgets(st) {
		used, _, err := s.store.budgetUse(r.Context(), b, now)
		if err != nil {
			writeRouteError(w, err)
			return
		}
		v := saved[b.agent]
		if v.Start != b.Start(now).Format(time.RFC3339) {
			v = budgetState{}
		}
		out.Budgets = append(out.Budgets, spec.BudgetStatus{Agent: b.alias, Budget: b.Budget, Used: used, Percent: b.Percent(used, v.Extra), Extra: v.Extra, Paused: len(v.Held) > 0, Resets: b.End(now).Format(time.RFC3339)})
	}
	writeJSON(w, out)
}

func (s *Store) projectParallel(pid string) (int, error) {
	var n int
	err := s.dbQueryRow(`SELECT coalesce(json_extract(definition,'$.policies.parallel'),0) FROM system_revisions WHERE project_id=? ORDER BY revision DESC LIMIT 1`, pid).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}
