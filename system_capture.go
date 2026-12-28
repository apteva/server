package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Drafts are never stored until reviewed. Do not copy raw app payloads,
// inference prompts, argument objects, provider responses or request headers.
var captureSecrets = []*regexp.Regexp{
	regexp.MustCompile(`(?is)-----BEGIN [^-]+-----.*?-----END [^-]+-----`),
	regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s]+`),
	regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`),
	regexp.MustCompile(`(?i)(?:api[_ -]?key|authorization|access[_ -]?token|password|passwd|passphrase|secret|token|cookie|credential|bearer|otp|signature|session)[\w-]*["']?\s*(?:[:=]|is\b|\s)[^\r\n]*`),
	regexp.MustCompile(`(?:\+?\d[ .()-]?){9,}`),
	regexp.MustCompile(`[a-zA-Z0-9_+/=-]{32,}`),
}

func captureData(v any) any {
	switch v := v.(type) {
	case string:
		return captureText(v)
	case []any:
		for i := range v {
			v[i] = captureData(v[i])
		}
	case map[string]any:
		for k := range v {
			v[k] = captureData(v[k])
		}
	}
	return v
}
func captureText(v string) string {
	for _, re := range captureSecrets {
		v = re.ReplaceAllString(v, "[redacted]")
	}
	return strings.TrimSpace(strings.ToValidUTF8(redactSecurityValue(v), ""))
}
func (s *Server) captureScenario(ctx context.Context, pid string, uid int64, in spec.CaptureRequest) (out spec.CapturedScenario, e error) {
	sources := 0
	for _, id := range []string{in.TraceID, in.ActivityID, in.ExecutionID} {
		if id != "" {
			sources++
		}
	}
	if sources != 1 {
		return out, invalidRoute("choose one trace, activity or agent execution")
	}
	st, e := s.store.systemCheckpoint(pid, uid, "Before capture")
	if e != nil {
		return out, e
	}
	var eventInput *spec.ScenarioInput
	if in.ActivityID != "" {
		var raw string
		var agent, peer int64
		if e = s.store.dbQueryRowContext(ctx, "SELECT agent_id,peer_id,data FROM project_activity WHERE project_id=? AND id=?", pid, in.ActivityID).Scan(&agent, &peer, &raw); e != nil {
			return out, deniedRoute()
		}
		var m sdk.ActivityMetadata
		if json.Unmarshal([]byte(raw), &m) != nil {
			return out, deniedRoute()
		}
		if m.Source == "app" && m.InstallID > 0 && in.Message == "" && m.EventID == in.ActivityID {
			eventInput = s.activityInput(ctx, pid, m.InstallID, in.ActivityID)
		}
		if m.Source == "server" && m.Contract == "agent" && m.Native != nil && slices.Contains([]string{"send", "request", "receive", "reply", "delegate", "publish"}, m.Native.Operation) {
			in.TraceID = m.TraceID
		}
		if agent == 0 {
			agent = peer
		}
		if in.AgentID != 0 && agent != 0 && in.AgentID != agent {
			return out, deniedRoute()
		}
		if agent != 0 {
			in.AgentID = agent
		}
	}
	var history []spec.Interaction
	if in.ExecutionID != "" {
		if st.alias(in.AgentID) == "" {
			return out, deniedRoute()
		}
		err := s.store.dbQueryRowContext(ctx, `SELECT trace_id FROM system_interactions WHERE project_id=? AND execution_id=? AND recipient_id=? AND json_extract(envelope,'$.simulation_id') IS NULL`, pid, in.ExecutionID, in.AgentID).Scan(&in.TraceID)
		if err == sql.ErrNoRows {
			var at string
			if e = s.store.dbQueryRowContext(ctx, "SELECT created_at FROM agent_event_executions WHERE project_id=? AND agent_id=? AND core_execution_id=?", pid, in.AgentID, in.ExecutionID).Scan(&at); e != nil {
				if e != sql.ErrNoRows {
					return out, e
				}
				if e = s.store.dbQueryRowContext(ctx, `SELECT t.time FROM telemetry t JOIN agents a ON t.agent_id=a.id WHERE a.project_id=? AND a.kind='user' AND t.agent_id=?
                AND CASE WHEN json_valid(t.data) THEN json_extract(t.data,'$.execution_id')=? OR EXISTS(SELECT 1 FROM json_each(t.data,'$.execution_ids') i WHERE i.value=?) ELSE 0 END ORDER BY t.time LIMIT 1`, pid, in.AgentID, in.ExecutionID, in.ExecutionID).Scan(&at); e != nil {
					return out, deniedRoute()
				}
			}
			root := spec.Interaction{ID: "input", ExecutionID: in.ExecutionID, RecipientID: in.AgentID, Action: "receive", From: spec.User, To: st.alias(in.AgentID), CreatedAt: at}
			root.Steps, e = s.store.interactionSteps(ctx, pid, root)
			if e != nil {
				return out, e
			}
			history = []spec.Interaction{root}
		} else if err != nil {
			return out, err
		}
	}
	if in.TraceID != "" {
		cursor := ""
		for {
			h, err := s.store.interactionHistory(ctx, pid, in.TraceID, cursor, 0)
			if err != nil {
				return out, err
			}
			history = append(history, h.Interactions...)
			if len(history) > 256 {
				return out, invalidRoute("trace exceeds 256 interactions")
			}
			if h.Next == "" {
				break
			}
			cursor = h.Next
		}
		if len(history) == 0 {
			return out, deniedRoute()
		}
		slices.Reverse(history)
	}
	if len(history) == 0 {
		target := st.alias(in.AgentID)
		if target == "" {
			return out, invalidRoute("select an activity with a project agent")
		}
		history = []spec.Interaction{{Action: "receive", To: target, ID: "input", RecipientID: in.AgentID}}
	}
	if eventInput != nil {
		in.Message = "Captured event"
	}
	out, e = s.draftFromHistory(pid, st, in, history)
	if e == nil && eventInput != nil {
		eventInput.Agent = out.Scenario.Input.Agent
		out.Scenario.Input = *eventInput
		out.Warnings = append(out.Warnings, "Check the event data before saving. Sensitive fields, free text and undeclared data were omitted or replaced.")
	}
	return out, e
}

func (s *Server) draftFromHistory(pid string, st *systemState, in spec.CaptureRequest, history []spec.Interaction) (out spec.CapturedScenario, e error) {
	out.Base = st.Tests
	warn := func(msg string) {
		if !slices.Contains(out.Warnings, msg) {
			out.Warnings = append(out.Warnings, msg)
		}
	}
	warn("Review and sanitize free text before saving. Only recognized sensitive patterns are removed.")
	first := history[0]
	if first.Action != "receive" {
		return out, invalidRoute("select a trace with a recorded incoming request")
	}
	if first.RecipientID == 0 || st.alias(first.RecipientID) != first.To {
		return out, invalidRoute("the original agent is no longer available")
	}
	out.SourceRevision = first.Revision
	if first.Revision > 0 && first.Revision != st.Revision {
		warn("The project changed after this request. Review routing and permissions.")
	}
	msg := first.Message
	if in.Message != "" {
		msg = in.Message
	}
	if strings.TrimSpace(msg) == "" {
		warn("Only routing metadata was recorded. Enter the original request before saving.")
	}
	c := &out.Scenario
	c.Scope = &spec.Scope{}
	for _, x := range history {
		for _, k := range []string{x.From, x.To} {
			if _, ok := st.Doc.Agents[k]; ok && !slices.Contains(c.Scope.Agents, k) {
				c.Scope.Agents = append(c.Scope.Agents, k)
			}
		}
	}
	c.Input = spec.ScenarioInput{Agent: first.To, Message: captureText(msg)}
	if at, err := time.Parse(time.RFC3339Nano, first.CreatedAt); err == nil {
		c.Clock = at.UTC().Format(time.RFC3339Nano)
	}
	if in.Snapshot != "" {
		if s.environments == nil || strings.ContainsAny(in.Snapshot, "/\\") || strings.Contains(in.Snapshot, "..") {
			return out, deniedRoute()
		}
		m, err := s.environments.Snapshots().Get(in.Snapshot)
		if err != nil || m.ProjectID != pid || m.OwnerInstallID != 0 || len(m.Subscriptions)+len(m.ManagedMCPs)+len(m.IntegrationSimulations) > 0 {
			return out, deniedRoute()
		}
		c.Snapshot = in.Snapshot
		warn("The chosen snapshot requires sandbox mode. Review its initial state.")
	}
	ids := map[string]string{first.ID: "input"}
	foundReply := false
	type step struct {
		at time.Time
		v  spec.ScriptStep
	}
	var steps []step
	var last time.Time
	for i, x := range history {
		if x.RecipientID != 0 && st.alias(x.RecipientID) != x.To || x.SenderID != 0 && st.alias(x.SenderID) != x.From {
			return out, invalidRoute("participant changed after this trace")
		}
		if i > 0 {
			key := fmt.Sprintf("step%d", i)
			ids[x.ID] = key
			v := spec.ScriptStep{ID: key, Parent: ids[x.Parent], Action: x.Action, Agent: x.From, To: x.To, Message: captureText(x.Message), Outcome: x.Outcome}
			v.Data, _ = captureData(x.Data).(map[string]any)
			if v.Message == "" {
				return out, invalidRoute("missing message in recorded trace")
			}
			for _, f := range x.Files {
				v.Files = append(v.Files, spec.ScenarioFile{Name: newAttachment("", "", captureText(f.Filename), "", nil).Filename})
			}
			if len(x.Files) > 0 {
				warn("Files were recorded by name only. Add their text if the agents read it.")
			}
			pair := &spec.Pair{From: x.From, To: x.To}
			check := spec.Expectation{}
			switch x.Action {
			case "publish":
				v.Action = "send"
				check.MessageSent = pair
				warn("Group delivery was expanded to the recorded recipients.")
			case "send":
				check.MessageSent = pair
			case "delegate":
				check.AgentDelegated = pair
			case "request":
				check.AgentRequested = pair
			case "reply":
				v.To = ""
				if x.Parent == first.ID {
					foundReply = true
					if in.Reply != "" {
						v.Message = captureText(in.Reply)
					}
				} else {
					check.ResponseReceived = pair
				}
			default:
				return out, invalidRoute("unsupported interaction in trace")
			}
			if x.Action != "reply" || x.Parent != first.ID {
				c.Expect = append(c.Expect, check)
			}
			at, _ := time.Parse(time.RFC3339Nano, x.CreatedAt)
			if at.Before(last) {
				at = last
			}
			last = at
			steps = append(steps, step{at, v})
		}
		for _, t := range x.Steps {
			if t.Type != "tool.call" {
				continue
			}
			tool := strings.TrimPrefix(t.Name, systemMCPName+"_")
			if strings.HasPrefix(tool, "system_") {
				continue
			}
			if !scenarioKey.MatchString(tool) || captureText(tool) != tool {
				warn("Skipped a tool without a portable name.")
				continue
			}
			cap := ""
			for _, k := range st.Doc.Agents[x.To].Capabilities {
				own, _ := st.Doc.Binding(x.To, k)
				name := own.Name
				if strings.HasPrefix(tool, k+"_") || name != "" && strings.HasPrefix(tool, name+"_") {
					cap = k
					break
				}
			}
			c.Expect = append(c.Expect, spec.Expectation{ToolCalled: &spec.ToolCheck{Tool: tool, Agent: x.To}})
			if in.Snapshot != "" {
				continue
			}
			if cap == "" {
				warn("An observed tool could not be matched to an attached capability. Add its mock manually.")
				continue
			}
			if c.Mocks == nil {
				c.Mocks = map[string]spec.ToolMock{}
			}
			mock := spec.ToolMock{Capability: cap, Returns: map[string]any{"mocked": true}}
			for _, result := range x.Steps {
				if result.Type == "tool.result" && result.Name == t.Name && result.Success != nil && !*result.Success {
					mock = spec.ToolMock{Capability: cap, Fail: "Recorded failure"}
					c.Expect = append(c.Expect, spec.Expectation{Observed: &spec.Observation{Agent: x.To, Tool: tool, Action: "failed_tool", AfterInput: 1}})
					warn("A tool failed. Review the mock before using it as a success test.")
				}
			}
			c.Mocks[tool] = mock
			at, _ := time.Parse(time.RFC3339Nano, t.Time)
			if at.Before(last) {
				at = last
			}
			steps = append(steps, step{at, spec.ScriptStep{Action: "tool", Tool: tool, Agent: x.To, Parent: ids[x.ID]}})
			warn("Tools use synthetic results. Review fixtures and assertions before testing.")
		}
	}
	// Insert tool actions in time order, without reordering causal messages.
	slices.SortStableFunc(steps, func(a, b step) int { return a.at.Compare(b.at) })
	if in.Snapshot == "" {
		for _, item := range steps {
			c.Script = append(c.Script, item.v)
		}
	}
	if !foundReply {
		if in.Reply != "" && in.Snapshot == "" {
			c.Script = append(c.Script, spec.ScriptStep{Agent: first.To, Action: "reply", Parent: "input", Message: captureText(in.Reply)})
		} else {
			warn("No final reply was recorded. Supply a fixture or test with a model.")
		}
	}
	c.Expect = append(c.Expect, spec.Expectation{Critical: true, ResponseReceived: &spec.Pair{From: first.To, To: spec.User, Contains: captureText(in.Expected)}}, spec.Expectation{Critical: true, Edge: &spec.EdgeCheck{Count: 0}})
	if in.Expected == "" {
		warn("Specify an expected result to check the content of the reply.")
	}
	if len(c.Script) > 256 || len(c.Expect) > 100 {
		return out, invalidRoute("narrow this recording before converting to a scenario")
	}
	check := *c
	if check.Input.Message == "" {
		check.Input.Message = "pending operator review"
	}
	if e = st.Doc.ValidateScenario(check); e != nil {
		return out, invalidRoute(e.Error())
	}
	return out, nil
}

// Activity IDs are hashes of publisher keys. Only reconstruct an exact,
// project-local journal match, never a nearby event or an app-supplied trace.
// This reads existing short-lived data and adds no payload retention.
func (s *Server) activityInput(ctx context.Context, pid string, install int64, id string) *spec.ScenarioInput {
	manifest, status, err := installedEventManifest(s.store.db, install)
	if err != nil || status != "running" {
		return nil
	}
	rows, err := s.store.dbQueryContext(ctx, `SELECT event_key FROM app_async_event_journal WHERE source_install_id=? AND project_id=? ORDER BY id DESC LIMIT 10000`, install, pid)
	if err != nil {
		return nil
	}
	var match string
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil && fmt.Sprintf("bus_%x", sha256.Sum256([]byte(key))) == id {
			match = key
			break
		}
	}
	rows.Close()
	if match == "" {
		return nil
	}
	var raw string
	var event AppEvent
	if s.store.dbQueryRowContext(ctx, `SELECT event_json FROM app_async_event_journal WHERE source_install_id=? AND project_id=? AND event_key=? AND length(event_json)<=1048576`, install, pid, match).Scan(&raw) != nil || json.Unmarshal([]byte(raw), &event) != nil || event.InstallID != install || event.ProjectID != pid || manifest.Name != event.App || captureText(event.Topic) != event.Topic {
		return nil
	}
	input := &spec.ScenarioInput{Kind: "app_event", Source: event.App, Topic: event.Topic, Payload: map[string]any{}}
	var data map[string]any
	if json.Unmarshal(event.Data, &data) != nil {
		return input
	}
	for _, decl := range manifest.Provides.Publishes {
		if !matchTopic(decl.Name, event.Topic) {
			continue
		}
		for field := range decl.Payload {
			v, ok := data[field]
			if !ok || privateEventKey.MatchString(field) || len(input.Payload) >= 64 {
				continue
			}
			switch x := v.(type) {
			case bool:
				input.Payload[field] = x
			case float64:
				if x < 1e8 && x > -1e8 {
					input.Payload[field] = x
				}
			case string:
				if safeCategory.MatchString(field) && categoryValue.MatchString(x) && captureText(x) == x {
					input.Payload[field] = x
				} else {
					input.Payload[field] = "[redacted]"
				}
			}
		}
	}
	return input
}

var privateEventKey = regexp.MustCompile(`(?i)secret|token|key|auth|pass|session|signature|cookie|credential|phone|email|address|headers?|^id$|_id$`)
var safeCategory = regexp.MustCompile(`(?i)^(status|state|type|kind|action|category|priority|result|severity)$`)
var categoryValue = regexp.MustCompile(`^[a-zA-Z][a-zA-Z_.-]{0,23}$`)
