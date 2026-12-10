package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// gatewayAppListAgentCap bounds the agent names one apps_list row carries.
// attached_agent_count is always exact; apps_get returns every agent.
const gatewayAppListAgentCap = 20

// gatewayAttachAppAgents adds attached_agents and attached_agent_count to app
// rows, so "which agents have this app" needs no agents_get per agent.
//
// Attachments come from app_agent_bindings, which the server keeps derived
// from each agent's actual MCP configuration. Agents come from the same
// /agents listing agents_list uses, so a row never names an agent the caller
// could not otherwise see. An app nobody has gets an empty list, not a
// missing field: "no agent has it" is an answer.
func gatewayAttachAppAgents(rows []map[string]any, projectID string, api gatewayAPIClient, store *Store, limit int) error {
	if len(rows) == 0 {
		return nil
	}
	if store == nil {
		return fmt.Errorf("store unavailable")
	}
	path := "/agents"
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	var listed any
	if err := api.do(http.MethodGet, path, nil, &listed); err != nil {
		return fmt.Errorf("list agents: %w", err)
	}
	visible := map[int64]map[string]any{}
	for _, value := range gatewayArray(listed) {
		agent := gatewayObject(value)
		id, err := parseIntArg(agent["id"])
		if err != nil || id <= 0 {
			continue
		}
		visible[id] = map[string]any{"id": id, "name": agent["name"], "status": agent["status"]}
	}

	byInstall := map[int64][]map[string]any{}
	placeholders := make([]string, 0, len(rows))
	queryArgs := make([]any, 0, len(rows))
	for _, row := range rows {
		id, err := parseIntArg(row["install_id"])
		if err != nil || id <= 0 {
			continue
		}
		if _, seen := byInstall[id]; seen {
			continue
		}
		byInstall[id] = []map[string]any{}
		placeholders = append(placeholders, "?")
		queryArgs = append(queryArgs, id)
	}
	if len(queryArgs) > 0 {
		bindings, err := store.dbQuery(`SELECT install_id, agent_id FROM app_agent_bindings
			WHERE enabled=1 AND install_id IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY install_id, agent_id`, queryArgs...)
		if err != nil {
			return fmt.Errorf("load app attachments: %w", err)
		}
		for bindings.Next() {
			var installID, agentID int64
			if err := bindings.Scan(&installID, &agentID); err != nil {
				bindings.Close()
				return err
			}
			if agent, ok := visible[agentID]; ok {
				byInstall[installID] = append(byInstall[installID], agent)
			}
		}
		err = bindings.Err()
		bindings.Close()
		if err != nil {
			return err
		}
	}

	for _, row := range rows {
		id, _ := parseIntArg(row["install_id"])
		agents := byInstall[id]
		if agents == nil {
			agents = []map[string]any{}
		}
		row["attached_agent_count"] = len(agents)
		if limit > 0 && len(agents) > limit {
			agents = agents[:limit]
			row["attached_agents_truncated"] = true
		}
		row["attached_agents"] = agents
	}
	return nil
}
