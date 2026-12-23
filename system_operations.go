package main

import (
	"net/http"
	"slices"
	"strings"
)

// Each transport authenticates its own principal. All discovery and dispatch
// use the same operation catalog. Domain handlers recheck resource ownership,
// current revision, spending consent and any required approval at execution.
type systemFamily uint8

const (
	definitionOps systemFamily = iota + 1
	interactionOps
	simulationOps
	proposalOps
	evaluationOps
)

type systemAudience uint8

const (
	helperTools systemAudience = iota
	participantTools
	architectTools
	sandboxTools
)

type systemOperation struct {
	family systemFamily
	tool   toolDef
	hidden bool
}
type systemCatalog struct {
	byName map[string]systemOperation
	list   []toolDef
}

func buildSystemCatalog(role systemAudience) systemCatalog {
	c := systemCatalog{byName: map[string]systemOperation{}}
	add := func(family systemFamily, defs []toolDef) {
		for _, t := range defs {
			if _, ok := c.byName[t.Name]; ok {
				panic("duplicate system tool " + t.Name)
			}
			hidden := t.Name == "system_validate" || t.Name == "system_simulation_trace" || t.Name == "system_proposal_compare"
			c.byName[t.Name] = systemOperation{family, t, hidden}
			if !hidden {
				c.list = append(c.list, t)
			}
		}
	}
	helper := role == helperTools
	if helper {
		add(definitionOps, systemTools())
		add(simulationOps, simulationTools())
	}
	add(interactionOps, runtimeTools(helper))
	if role != sandboxTools {
		add(proposalOps, proposalTools(helper))
	}
	if role == architectTools {
		add(proposalOps, architectActions())
	}
	if helper || role == architectTools {
		add(evaluationOps, evaluationTools(helper))
	}
	// Compatibility only. Even the old "apply" tool can only request review.
	if op, ok := c.byName["system_proposal_request_review"]; ok {
		op.hidden = true
		c.byName["system_proposal_apply"] = op
	}
	return c
}

var systemCatalogs = [...]systemCatalog{
	helperTools:      buildSystemCatalog(helperTools),
	participantTools: buildSystemCatalog(participantTools),
	architectTools:   buildSystemCatalog(architectTools),
	sandboxTools:     buildSystemCatalog(sandboxTools),
}

func helperOperation(name string) systemOperation { return systemCatalogs[helperTools].byName[name] }
func projectToolAllowed(name string) bool {
	return projectConversationGatewayTools[name] || helperOperation(name).family != 0
}
func (s *Server) systemAudienceFor(a *Agent, pid string, sim *simulationRun) systemAudience {
	if sim != nil {
		return sandboxTools
	}
	if a.Kind == "platform_helper" {
		return helperTools
	}
	if s.architect(a, pid) {
		return architectTools
	}
	return participantTools
}

// Caller-supplied names are resolved before dispatch, including on direct calls
// from clients that cache tools/list. Mocks are scoped to a single sandbox.
func (s *Server) dispatchSystemTool(w http.ResponseWriter, r *http.Request, body []byte, rpc systemRPC, pid string, a *Agent, sim *simulationRun, thread string) bool {
	role := s.systemAudienceFor(a, pid, sim)
	op, ok := systemCatalogs[role].byName[rpc.Params.Name]
	if !ok || op.family == definitionOps {
		return false
	}
	rpc.Params.Name = op.tool.Name
	if role == helperTools && (pid == "" || s.effectiveRoleOnProject(a.UserID, pid).Rank() < ProjectEditor.Rank()) {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return true
	}
	switch op.family {
	case evaluationOps:
		return s.evaluationRPC(w, r, body, rpc, pid, a)
	case proposalOps:
		return s.proposalRPC(w, r, body, rpc, pid, a)
	case simulationOps:
		s.callSimulationTool(w, body, rpc, pid, a)
	case interactionOps:
		actor := interactionActor{sim: sim, agent: a, thread: thread}
		if role == helperTools {
			actor = interactionActor{user: a.UserID, thread: thread}
		}
		s.callRuntimeTool(w, r, body, rpc, pid, actor)
	default:
		return false
	}
	return true
}

type systemRoute struct {
	family systemFamily
	owner  bool
}

// Only operators can approve a deployment or consent to recurring spend.
// MCP review remains a distinct action, never an alias for HTTP apply.
func systemHTTPRoute(method, op string) (systemRoute, bool) {
	parts := strings.Split(op, "/")
	if parts[0] != "system" || slices.Contains(parts, "") {
		return systemRoute{}, false
	}
	suffix := strings.TrimPrefix(op, "system")
	switch method + " " + suffix {
	case "GET ", "GET /versions", "POST /validate", "POST /diff":
		return systemRoute{definitionOps, false}, true
	case "GET /package":
		return systemRoute{definitionOps, false}, true
	case "POST /apply", "POST /package/preview", "POST /package/apply":
		return systemRoute{definitionOps, true}, true
	case "GET /runtime", "GET /interactions", "POST /interactions":
		return systemRoute{interactionOps, false}, true
	case "GET /work", "POST /work", "GET /requests", "GET /budgets", "GET /news", "GET /schedules", "POST /schedules":
		return systemRoute{interactionOps, false}, true
	case "POST /requests":
		return systemRoute{interactionOps, true}, true
	case "GET /scenarios", "POST /scenarios", "GET /simulations", "POST /simulations":
		return systemRoute{simulationOps, false}, true
	case "GET /proposals", "POST /proposals":
		return systemRoute{proposalOps, false}, true
	case "GET /health", "POST /capture", "POST /evaluations":
		return systemRoute{evaluationOps, false}, true
	case "POST /evaluation-consent":
		return systemRoute{evaluationOps, true}, true
	}
	if len(parts) == 3 && method == "GET" {
		f := map[string]systemFamily{"files": interactionOps, "versions": definitionOps, "simulations": simulationOps, "evaluations": evaluationOps, "proposals": proposalOps}[parts[1]]
		return systemRoute{f, false}, f != 0
	}
	if len(parts) == 4 && method == "POST" {
		switch parts[1] + "/" + parts[3] {
		case "evaluations/cancel":
			return systemRoute{evaluationOps, false}, true
		case "simulations/evidence":
			return systemRoute{simulationOps, true}, true
		case "simulations/cancel", "simulations/judge":
			return systemRoute{simulationOps, false}, true
		case "proposals/test", "proposals/cancel":
			return systemRoute{proposalOps, false}, true
		case "proposals/reject", "proposals/apply":
			return systemRoute{proposalOps, true}, true
		}
	}
	if len(parts) == 4 && method == "GET" && parts[1] == "simulations" && parts[3] == "compare" {
		return systemRoute{simulationOps, false}, true
	}
	return systemRoute{}, false
}
