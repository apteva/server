package main

import (
	"encoding/json"
	spec "github.com/apteva/app-sdk/agentsystem"
	"net/http"
	"slices"
	"strings"
)

func (s *Server) handleEvaluations(w http.ResponseWriter, r *http.Request, pid string, uid int64, role ProjectRole, op string) {
	parts := strings.Split(op, "/")
	var value any
	var e error
	switch {
	case r.Method == "GET" && op == "system/health":
		value, e = s.health(pid, uid, r.URL.Query().Get("summary") == "1")
	case r.Method == "GET" && len(parts) == 3 && parts[1] == "evaluations":
		value, e = s.store.evaluation(pid, parts[2])
	case r.Method == "POST" && op == "system/capture":
		var in spec.CaptureRequest
		if !decodeInteraction(w, r, &in) {
			return
		}
		value, e = s.captureScenario(r.Context(), pid, uid, in)
	case r.Method == "POST" && op == "system/evaluations":
		var in spec.EvaluationRequest
		if !decodeInteraction(w, r, &in) {
			return
		}
		value, e = s.startEvaluation(pid, uid, in, "operator", 0, 0)
	case r.Method == "POST" && len(parts) == 4 && parts[1] == "evaluations" && parts[3] == "cancel":
		value, e = s.cancelEvaluation(pid, parts[2])
	case r.Method == "POST" && op == "system/evaluation-consent":
		if role != ProjectOwner {
			writeRouteError(w, deniedRoute())
			return
		}
		var in spec.EvaluationRequest
		if !decodeInteraction(w, r, &in) {
			return
		}
		consent := 0
		if in.AllowModels {
			consent = in.Base
		}
		res, err := s.store.dbExec(`UPDATE system_evaluation_schedules SET owner=?,consent_revision=? WHERE project_id=? AND evaluation_key=? AND (SELECT max(revision) FROM system_revisions WHERE project_id=?)=?`, uid, consent, pid, evaluationKey(in.Key), pid, in.Base)
		if err != nil {
			e = err
		} else if n, _ := res.RowsAffected(); n != 1 {
			e = errSystemConflict
		} else {
			value, e = s.health(pid, uid, false)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if e != nil {
		writeRouteError(w, proposalProblem(e))
		return
	}
	writeJSON(w, value)
}

// An app gets a receipt or a draft for its own tracked execution. Triggering checks needs an explicit project
// allowlist, an enabled binding and a running install with an editor principal.
func (s *Server) appEvaluation(w http.ResponseWriter, r *http.Request, pid string, id int64, request *spec.EvaluationRequest, capture *spec.CaptureRequest) {
	deny := func() { writeRouteError(w, deniedRoute()) }
	if (capture == nil) == (request == nil) {
		deny()
		return
	}
	var in spec.EvaluationRequest
	if request != nil {
		in = *request
	}
	st, e := s.store.routingState(pid)
	if e != nil || in.AllowModels || (in.Base != 0 && in.Base != st.Revision) {
		deny()
		return
	}
	in.Base = st.Revision
	var uid int64
	if s.store.dbQueryRowContext(r.Context(), "SELECT installed_by FROM app_installs WHERE id=? AND status='running'", id).Scan(&uid) != nil {
		deny()
		return
	}
	for _, k := range st.Doc.AccessForEvaluations().AppTriggers {
		binding := systemAgentBindingMap(st.Doc)[k]
		if binding.Type != "app" {
			continue
		}
		resolved, err := s.resolveSystemBinding(uid, pid, binding)
		if err != nil || resolved != id {
			continue
		}
		for alias, a := range st.Rows {
			if !slices.Contains(st.Doc.Agents[alias].Capabilities, k) {
				continue
			}
			attached, e := s.store.agentAttachedToInstall(a.ID, id)
			if e != nil || !attached {
				continue
			}
			if _, e = s.callbackAgentForInstall(r, id, a.ID); e != nil {
				continue
			}
			if capture != nil {
				if capture.AgentID != a.ID || capture.TraceID != "" || capture.ActivityID != "" || capture.Snapshot != "" || capture.ExecutionID == "" || strings.TrimSpace(capture.Message) == "" || s.effectiveRoleOnProject(uid, pid).Rank() < ProjectEditor.Rank() {
					deny()
					return
				}
				var at string
				if s.store.dbQueryRowContext(r.Context(), "SELECT created_at FROM agent_event_executions WHERE project_id=? AND agent_id=? AND source_install_id=? AND core_execution_id=?", pid, a.ID, id, capture.ExecutionID).Scan(&at) != nil {
					deny()
					return
				}
				root := spec.Interaction{ID: "input", ExecutionID: capture.ExecutionID, RecipientID: a.ID, Action: "receive", From: "@operator", To: alias, CreatedAt: at}
				root.Steps, e = s.store.interactionSteps(r.Context(), pid, root)
				if e != nil {
					deny()
					return
				}
				draft, e := s.draftFromHistory(pid, st, *capture, []spec.Interaction{root})
				if e != nil {
					writeRouteError(w, proposalProblem(e))
					return
				}
				writeJSON(w, draft)
				return
			}
			job, e := s.startEvaluation(pid, uid, in, "app", id, 0)
			if e != nil {
				writeRouteError(w, proposalProblem(e))
				return
			}
			writeJSON(w, evaluationReceipt(&job))
			return
		}
	}
	deny()
}
func (s *Server) architect(a *Agent, pid string) bool {
	if a == nil || a.Kind != "user" || pid == "" || a.ProjectID != pid {
		return false
	}
	st, e := s.store.routingState(pid)
	return e == nil && slices.Contains(st.Doc.AccessForEvaluations().Architects, st.alias(a.ID)) && s.effectiveRoleOnProject(a.UserID, pid).Rank() >= ProjectEditor.Rank()
}
func evaluationTools(helper bool) []toolDef {
	var tools []toolDef
	for _, t := range []struct{ name, desc, required, optional string }{
		{"health", "Inspect project test reliability, cost, failures and pending improvements. Distinguish scripted checks from model behavior.", "", ""},
		{"evaluation_get", "Inspect failed checks and regression evidence. Use the evaluation_id on system_propose to address a failure.", "id", ""},
		{"evaluate", "Run a saved evaluation by key from system_health on the current revision. Allow model charges only with operator consent.", "base", "key allow_models"},
		{"evaluation_cancel", "Cancel the active evaluation.", "id", ""},
		{"scenario_capture", "Prepare an editable test from a live trace, activity, or agent plus execution ID. Review redactions, expected outcome and mocks before saving.", "", "trace_id activity_id agent_id execution_id message reply expected snapshot"},
	} {
		if !helper && (t.name == "scenario_capture" || t.name == "evaluation_cancel") {
			continue
		}
		fields := map[string]toolParam{}
		for _, k := range strings.Fields(t.required + " " + t.optional) {
			kind := "string"
			switch k {
			case "agent_id", "base":
				kind = "integer"
			case "allow_models":
				if !helper {
					continue
				}
				kind = "boolean"
			}
			fields[k] = toolParam{Type: kind}
		}
		tools = append(tools, toolDef{Name: "system_" + t.name, Description: t.desc, InputSchema: toolSchema{Type: "object", Properties: fields, Required: strings.Fields(t.required)}})
	}
	return tools
}
func (s *Server) evaluationRPC(w http.ResponseWriter, r *http.Request, body []byte, rpc systemRPC, pid string, a *Agent) bool {
	helper := a.Kind == "platform_helper"
	op := systemCatalogs[s.systemAudienceFor(a, pid, nil)].byName[rpc.Params.Name]
	if op.family != evaluationOps {
		// A recognized evaluation call stays handled if access was revoked
		// between discovery, dispatch and this execution-time role check.
		if helperOperation(rpc.Params.Name).family == evaluationOps {
			writePlatformGatewayToolError(w, body, deniedRoute())
			return true
		}
		return false
	}
	tool := op.tool
	var in struct {
		spec.CaptureRequest
		spec.EvaluationRequest
		ID string
	}
	if pid == "" || s.effectiveRoleOnProject(a.UserID, pid).Rank() < ProjectEditor.Rank() || len(rpc.Params.Arguments) > 0 && json.Unmarshal(rpc.Params.Arguments, &in) != nil {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return true
	}
	var value any
	var e error
	switch tool.Name {
	case "system_health":
		h, err := s.health(pid, a.UserID, false)
		value, e = h, err
		if !helper {
			h.CanDecide = false
			value = h
		}
	case "system_evaluation_get":
		var v spec.EvaluationRun
		v, e = s.store.evaluation(pid, in.ID)
		value = v
		if e == nil {
			failures := map[string][]string{}
			evidence := map[string][]string{}
			for _, test := range v.Results {
				// A free-text review can quote private scenario messages.
				// Keep numeric scores available to architects for diagnosis.
				if !helper {
					if test.Run.Quality != nil {
						test.Run.Quality.Explanation = ""
					}
					if test.Previous != nil && test.Previous.Quality != nil {
						test.Previous.Quality.Explanation = ""
					}
				}
				if test.Passed {
					continue
				}
				run, err := s.store.simulation(pid, test.Run.ID)
				if err != nil {
					continue
				}
				// Only route and tool metadata is exposed to agents, never message text, arguments or output.
				for _, x := range run.Trace {
					if len(evidence[run.ID]) >= 48 {
						break
					}
					evidence[run.ID] = append(evidence[run.ID], captureText(x.From+" "+x.Action+" "+x.To+" · "+x.Status))
				}
				for _, x := range run.Tools {
					if len(evidence[run.ID]) >= 64 {
						break
					}
					evidence[run.ID] = append(evidence[run.ID], captureText(x.Agent+" called "+x.Name))
				}
				for _, check := range run.Checks {
					if !check.Passed {
						failures[run.ID] = append(failures[run.ID], captureText(check.Name))
					}
				}
			}
			value = map[string]any{"evaluation": v, "failed_checks": failures, "execution_steps": evidence}
		}
	case "system_evaluate":
		origin := "helper"
		if !helper {
			origin = "architect"
			in.AllowModels = false
		}
		value, e = s.startEvaluation(pid, a.UserID, in.EvaluationRequest, origin, 0, 0)
	case "system_evaluation_cancel":
		if !helper {
			e = deniedRoute()
		} else {
			value, e = s.cancelEvaluation(pid, in.ID)
		}
	case "system_scenario_capture":
		value, e = s.captureScenario(r.Context(), pid, a.UserID, in.CaptureRequest)
	}
	if e != nil {
		writePlatformGatewayToolError(w, body, proposalProblem(e))
	} else {
		simulationToolResult(w, rpc, value)
	}
	return true
}
