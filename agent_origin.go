package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	sdk "github.com/apteva/app-sdk"
)

// Origin and labels are generic facts about an agent that any app managing
// groups of agents can build on. The server gives labels no meaning.
//
// Origin is written once, by the server, when the agent is created. An agent
// with no origin row predates this and was not created by an agent.

const (
	agentOriginUser = "user"
	// The Helper creates agents for the operator it is talking to, so an
	// agent it creates counts as created by a person for the limits.
	agentOriginHelper = "helper"
	agentOriginAgent  = "agent"

	// internalCallerAgentHeader carries the agent on whose behalf the
	// server's own gateway process is calling the API. It is trusted only on
	// a loopback request carrying the instance secret.
	internalCallerAgentHeader = "X-Apteva-MCP-Agent-ID"

	agentLabelMaxCount = 8
	agentLabelMaxValue = 64
)

var agentLabelKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,31}$`)

// AgentOrigin says how an agent came to exist.
type AgentOrigin struct {
	Via     string `json:"via"`
	AgentID int64  `json:"agent_id,omitempty"`
}

// validAgentLabels checks a label set and returns it normalized. nil in, nil
// out: the caller did not send labels.
func validAgentLabels(labels map[string]string) (map[string]string, error) {
	if labels == nil {
		return nil, nil
	}
	if len(labels) > agentLabelMaxCount {
		return nil, fmt.Errorf("labels: at most %d labels per agent", agentLabelMaxCount)
	}
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		if !agentLabelKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("labels: key %q must start with a lowercase letter and use only lowercase letters, digits, '_', '.' or '-' (at most 32 characters)", key)
		}
		value = strings.TrimSpace(value)
		if len(value) > agentLabelMaxValue || strings.ContainsAny(value, "\r\n\x00") {
			return nil, fmt.Errorf("labels: value of %q must be at most %d characters on one line", key, agentLabelMaxValue)
		}
		out[key] = value
	}
	return out, nil
}

// recordAgentOrigin writes the creation facts. It never overwrites an origin:
// an idempotent replay of agents_create keeps the first one.
func (s *Store) recordAgentOrigin(agentID int64, origin AgentOrigin, labels map[string]string) error {
	return recordAgentOrigin(s.dbExec, agentID, origin, labels)
}

func recordAgentOrigin(exec agentExec, agentID int64, origin AgentOrigin, labels map[string]string) error {
	encoded := "{}"
	if len(labels) > 0 {
		raw, err := json.Marshal(labels)
		if err != nil {
			return err
		}
		encoded = string(raw)
	}
	_, err := exec(`INSERT INTO agent_meta(agent_id, created_via, created_by_agent_id, labels) VALUES(?,?,?,?)
		ON CONFLICT(agent_id) DO NOTHING`, agentID, origin.Via, origin.AgentID, encoded)
	return err
}

// setAgentLabels replaces an agent's labels and leaves its origin alone.
func (s *Store) setAgentLabels(agentID int64, labels map[string]string) error {
	raw, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	if len(labels) == 0 {
		raw = []byte("{}")
	}
	_, err = s.dbExec(`INSERT INTO agent_meta(agent_id, labels) VALUES(?,?)
		ON CONFLICT(agent_id) DO UPDATE SET labels=excluded.labels`, agentID, string(raw))
	return err
}

// populateAgentMeta fills Origin and Labels on agents that have them.
func (s *Store) populateAgentMeta(agents []Agent) error {
	if len(agents) == 0 {
		return nil
	}
	index := make(map[int64]int, len(agents))
	for i := range agents {
		agents[i].Origin, agents[i].Labels, agents[i].Paused = nil, nil, false
		index[agents[i].ID] = i
	}
	for start := 0; start < len(agents); start += 500 {
		end := min(start+500, len(agents))
		args := make([]any, end-start)
		for i := start; i < end; i++ {
			args[i-start] = agents[i].ID
		}
		query := "SELECT agent_id, created_via, created_by_agent_id, labels, paused FROM agent_meta WHERE agent_id IN (" +
			strings.TrimSuffix(strings.Repeat("?,", end-start), ",") + ")"
		rows, err := s.dbQuery(query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, creator int64
			var via, labels string
			var paused int
			if err := rows.Scan(&id, &via, &creator, &labels, &paused); err != nil {
				rows.Close()
				return err
			}
			i, ok := index[id]
			if !ok {
				continue
			}
			agents[i].Paused = paused == 1
			if via != "" {
				agents[i].Origin = &AgentOrigin{Via: via, AgentID: creator}
			}
			var parsed map[string]string
			if json.Unmarshal([]byte(labels), &parsed) == nil && len(parsed) > 0 {
				agents[i].Labels = parsed
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// agentLabelSelector is a "key" or "key=value" filter.
type agentLabelSelector struct {
	Key, Value string
	HasValue   bool
}

func parseAgentLabelSelector(raw string) (*agentLabelSelector, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	key, value, hasValue := strings.Cut(raw, "=")
	key = strings.TrimSpace(key)
	if !agentLabelKeyPattern.MatchString(key) {
		return nil, fmt.Errorf("label must be a label key or key=value, for example group=launch")
	}
	return &agentLabelSelector{Key: key, Value: strings.TrimSpace(value), HasValue: hasValue}, nil
}

func (sel *agentLabelSelector) matches(labels map[string]string) bool {
	if sel == nil {
		return true
	}
	value, ok := labels[sel.Key]
	return ok && (!sel.HasValue || value == sel.Value)
}

// internalCallerAgent returns the agent the server's own gateway process says
// it is acting for, or 0. Any other request cannot name a creator: the header
// is honoured only from loopback with the instance secret.
func (s *Server) internalCallerAgent(r *http.Request) int64 {
	if s.instanceSecret == "" || !requestFromLoopback(r) {
		return 0
	}
	got := r.Header.Get("X-Agent-Secret")
	if got == "" {
		got = r.Header.Get("X-Instance-Secret")
	}
	if got != s.instanceSecret {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get(internalCallerAgentHeader)), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// Limits on agents created by agents. A person creating agents is never
// limited here.
func agentSpawnLimit(env string, fallback int) int {
	if value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(env))); err == nil && value >= 0 {
		return value
	}
	return fallback
}

func agentSpawnMaxDepth() int    { return agentSpawnLimit("APTEVA_AGENT_SPAWN_MAX_DEPTH", 3) }
func agentSpawnMaxChildren() int { return agentSpawnLimit("APTEVA_AGENT_SPAWN_MAX_CHILDREN", 25) }

// agentSpawnDepth counts how many agents stand between this agent and one a
// person created: 0 for an agent a person created.
func (s *Store) agentSpawnDepth(agentID int64) (int, error) {
	depth := 0
	seen := map[int64]bool{}
	for agentID > 0 && !seen[agentID] {
		seen[agentID] = true
		var via string
		var creator int64
		err := s.dbQueryRow(`SELECT created_via, created_by_agent_id FROM agent_meta WHERE agent_id=?`, agentID).Scan(&via, &creator)
		if err != nil || via != agentOriginAgent || creator <= 0 {
			return depth, nil
		}
		depth++
		agentID = creator
	}
	return depth, nil
}

func (s *Store) agentChildCount(agentID int64) (int, error) {
	var count int
	err := s.dbQueryRow(`SELECT COUNT(*) FROM agent_meta m JOIN agents a ON a.id=m.agent_id
		WHERE m.created_via=? AND m.created_by_agent_id=?`, agentOriginAgent, agentID).Scan(&count)
	return count, err
}

func (s *Store) agentAppInstallIDs(agentID int64) (map[int64]bool, error) {
	return readAgentInstallIDs(s.dbQuery, agentID)
}
func readAgentInstallIDs(query func(string, ...any) (*sql.Rows, error), agentID int64) (map[int64]bool, error) {
	rows, err := query(`SELECT install_id FROM app_agent_bindings WHERE agent_id=? AND enabled=1`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// agentModeRank orders approval modes from most to least restricted.
func agentModeRank(mode string) int {
	switch mode {
	case "learn":
		return 0
	case "cautious":
		return 1
	default:
		return 2
	}
}

// agentSpawnCheck decides whether creator may create one more agent.
//
// The Helper acts for the operator in their conversation and is not limited.
// Every other agent is bound by the depth and count limits. An agent that was
// itself created by an agent also cannot hand out more than it has: see
// agentGrantCheck.
func (s *Server) agentSpawnCheck(creator *Agent) error {
	if creator == nil || creator.Kind == "platform_helper" {
		return nil
	}
	depth, err := s.store.agentSpawnDepth(creator.ID)
	if err != nil {
		return err
	}
	if limit := agentSpawnMaxDepth(); depth+1 > limit {
		return fmt.Errorf("agent %q is %d levels below an agent a person created; agents may create agents at most %d levels deep", creator.Name, depth, limit)
	}
	children, err := s.store.agentChildCount(creator.ID)
	if err != nil {
		return err
	}
	if limit := agentSpawnMaxChildren(); children >= limit {
		return fmt.Errorf("agent %q has already created %d agents, the limit for one agent; delete agents it no longer needs or ask a person to create this one", creator.Name, children)
	}
	return nil
}

// agentGrantCheck stops an agent that was created by an agent from giving
// another agent apps it does not have itself, or a looser approval mode than
// its own. Agents a person created keep the authority that person gave them.
// It returns the app ids the grantor may not give, and whether mode is looser.
func (s *Server) agentGrantCheck(grantor *Agent, appInstallIDs []int64, mode string) error {
	if grantor == nil || grantor.Kind == "platform_helper" {
		return nil
	}
	depth, err := s.store.agentSpawnDepth(grantor.ID)
	if err != nil {
		return err
	}
	if depth == 0 {
		return nil
	}
	if mode != "" && agentModeRank(mode) > agentModeRank(grantor.Mode) {
		return fmt.Errorf("agent %q runs in %s mode and was created by an agent, so it cannot give another agent the looser %s mode", grantor.Name, grantor.Mode, mode)
	}
	if len(appInstallIDs) == 0 {
		return nil
	}
	own, err := s.store.agentAppInstallIDs(grantor.ID)
	if err != nil {
		return err
	}
	var refused []string
	for _, id := range appInstallIDs {
		if !own[id] {
			refused = append(refused, strconv.FormatInt(id, 10))
		}
	}
	if len(refused) > 0 {
		sort.Strings(refused)
		return fmt.Errorf("agent %q was created by an agent and can only give apps it has itself; it does not have app installation(s) %s", grantor.Name, strings.Join(refused, ", "))
	}
	return nil
}

type gatewayCallerAgentKey struct{}

// withGatewayCallerAgent marks ctx with the agent a gateway call acts for.
func withGatewayCallerAgent(ctx context.Context, agentID int64) context.Context {
	return context.WithValue(ctx, gatewayCallerAgentKey{}, agentID)
}

func gatewayCallerAgent(ctx context.Context) int64 {
	id, _ := ctx.Value(gatewayCallerAgentKey{}).(int64)
	return id
}

// callbackAgent is the agent record apps receive: the SDK's record plus the
// agent's labels, origin and pause. The outer fields win over same-named ones
// in an SDK that already carries them.
type callbackAgent struct {
	sdk.PlatformInstance
	Labels map[string]string `json:"labels,omitempty"`
	Origin *AgentOrigin      `json:"origin,omitempty"`
	Paused bool              `json:"paused,omitempty"`
}

// callbackAgentRecord expects agent to have been through
// populateAgentAppearance, which also fills labels, origin and pause.
func callbackAgentRecord(agent *Agent, base sdk.PlatformInstance) callbackAgent {
	return callbackAgent{PlatformInstance: base, Labels: agent.Labels, Origin: agent.Origin, Paused: agent.Paused}
}
