package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	spec "github.com/apteva/app-sdk/agentsystem"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (s *Server) handleProjectSystem(w http.ResponseWriter, r *http.Request, pid, op string) {
	if pid == "" {
		http.NotFound(w, r)
		return
	}
	route, found := systemHTTPRoute(r.Method, op)
	if !found {
		http.Error(w, "unsupported system operation", 405)
		return
	}
	need := ProjectEditor
	if route.owner {
		need = ProjectOwner
	}
	if route.people {
		need = ProjectViewer
	}
	uid, role, ok := s.requireProjectAccess(w, r, pid, need)
	if !ok {
		return
	}
	if caller := s.internalCallerAgent(r); caller != 0 {
		a, e := s.store.GetAgentByID(caller)
		if e != nil || a == nil || a.Kind != "platform_helper" || route.family != definitionOps || route.owner {
			http.Error(w, "operator required", 403)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	fail := func(err error) {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			http.NotFound(w, r)
		case errors.Is(err, errSystemConflict):
			http.Error(w, err.Error(), 409)
		default:
			http.Error(w, "could not access the project definition", 500)
		}
	}
	switch route.family {
	case evaluationOps:
		s.handleEvaluations(w, r, pid, uid, role, op)
		return
	case proposalOps:
		s.handleSystemProposals(w, r, pid, uid, role, op)
		return
	case simulationOps:
		s.handleSimulations(w, r, pid, uid, op)
		return
	case interactionOps:
		s.handleSystemRuntime(w, r, pid, uid, op)
		return
	}
	if strings.HasPrefix(op, "system/package") {
		s.handlePackage(w, r, pid, uid, op)
		return
	}
	if op == "system/apply" {
		agentAdmissionMu.Lock()
		defer agentAdmissionMu.Unlock()
	}
	st, e := s.store.systemCheckpoint(pid, uid, "Project configuration")
	if e != nil {
		fail(e)
		return
	}
	if r.Method == http.MethodGet {
		switch {
		case op == "system":
			writeJSON(w, st.snapshot())
		case op == "system/versions":
			list, e := s.store.systemVersions(pid)
			if e != nil {
				fail(e)
				return
			}
			writeJSON(w, list)
		case strings.HasPrefix(op, "system/versions/"):
			n, e := strconv.Atoi(strings.TrimPrefix(op, "system/versions/"))
			if e != nil || n < 1 {
				http.NotFound(w, r)
				return
			}
			v, e := s.store.systemVersion(pid, n)
			if e != nil {
				fail(e)
				return
			}
			writeJSON(w, v.snapshot())
		default:
			http.NotFound(w, r)
		}
		return
	}
	if r.Method != http.MethodPost || (op != "system/diff" && op != "system/apply" && op != "system/validate") {
		http.Error(w, "unsupported system operation", 405)
		return
	}
	var input struct {
		spec.Request
		Access []accessEdit `json:"access,omitempty"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*spec.MaxBytes+4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(&struct{}{}) != io.EOF || input.Restore < 0 {
		http.Error(w, "provide one definition or revision", 400)
		return
	}
	reason := "Applied system definition"
	if input.Access != nil {
		if len(input.Access) == 0 || input.Document != "" || input.Restore != 0 || input.KeepProjectName || s.internalCallerAgent(r) != 0 {
			http.Error(w, "provide only access changes", 400)
			return
		}
		if input.Base != st.Revision {
			fail(errSystemConflict)
			return
		}
		if input.Document, e = s.accessDocument(pid, uid, st, input.Access); e != nil {
			writeRouteError(w, e)
			return
		}
		reason = "Updated agent access"
	} else if (input.Document == "") == (input.Restore == 0) {
		http.Error(w, "provide one definition or revision", 400)
		return
	}
	if input.Restore > 0 {
		v, e := s.store.systemVersion(pid, input.Restore)
		if e != nil {
			fail(e)
			return
		}
		input.Document = systemJSON(v.Doc)
		reason = fmt.Sprintf("Restored revision %d", input.Restore)
	}
	target, e := spec.Parse([]byte(input.Document))
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	if input.KeepProjectName {
		target.Name = st.Doc.Name
	}
	if input.Restore == 0 {
		defaultNewReviews(st.Doc, &target)
	}
	// Preview running agents before the operator elects to stop them.
	// The apply pass always enforces the stopped-agent check.
	plan := s.planCandidate(r.Context(), pid, uid, st, target, input.Access != nil && op == "system/diff")
	plan.CanApply = role == ProjectOwner && s.internalCallerAgent(r) == 0
	if op != "system/apply" {
		writeJSON(w, plan.Plan)
		return
	}
	if input.Base != st.Revision || input.Plan != plan.Plan.Plan {
		fail(errSystemConflict)
		return
	}
	if len(plan.Problems) > 0 {
		http.Error(w, strings.Join(plan.Problems, "\n"), 422)
		return
	}
	plan.rest = input.Restore == 0
	v, e := s.applySystem(r.Context(), pid, uid, st, plan, reason)
	if e != nil {
		fail(e)
		return
	}
	writeJSON(w, v.snapshot())
}

func systemTools() []toolDef {
	var tools []toolDef
	for _, item := range []struct{ name, desc string }{
		{"system_get", "Inspect a project's portable system definition and revision. Local credentials and custom MCP settings are excluded."},
		{"system_validate", "Validate a proposed complete agent system YAML or JSON definition and resolve dependencies without applying it."},
		{"system_diff", "Validate and preview a proposed complete agent system definition. Present the diff and warnings to the operator. For a tested team plan, submit the document with system_propose and plan_mode."},
		{"system_versions", "List immutable project system revisions."},
	} {
		params := map[string]toolParam{"project_id": {Type: "string", Description: "Defaults to the current project."}}
		var required []string
		if item.name == "system_diff" || item.name == "system_validate" {
			params["document"] = toolParam{Type: "string", Description: "Full YAML or JSON document."}
			required = []string{"document"}
		}
		tools = append(tools, toolDef{Name: item.name, Description: item.desc + " " + noApprovalNeeded + ".", InputSchema: toolSchema{Type: "object", Properties: params, Required: required}, Annotations: map[string]any{"readOnlyHint": true}})
	}
	return tools
}

func gatewaySystemTool(name string, args map[string]any, scope string, api gatewayAPIClient) (any, error) {
	pid := gatewayProjectIDArg(args, scope)
	if pid == "" || pid == "." || pid == ".." || strings.ContainsAny(pid, "/\\") || scope != "" && scope != pid {
		return nil, fmt.Errorf("current project required")
	}
	path := "/projects/" + url.PathEscape(pid) + "/system"
	method := http.MethodGet
	var in, out any
	switch name {
	case "system_get":
	case "system_versions":
		path += "/versions"
	case "system_diff", "system_validate":
		method = http.MethodPost
		path += "/" + strings.TrimPrefix(name, "system_")
		doc, _ := args["document"].(string)
		in = spec.Request{Document: doc}
	default:
		return nil, fmt.Errorf("unsupported system operation")
	}
	if err := api.do(method, path, in, &out); err != nil {
		return nil, err
	}
	if name == "system_get" {
		delete(gatewayObject(out), "yaml")
	}
	return out, nil
}
