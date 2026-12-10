package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// gatewayAgentGroupCap bounds the agents one label selector may act on.
const gatewayAgentGroupCap = 100

// gatewayLabelsArg reads the labels argument: an object of string values.
func gatewayLabelsArg(args map[string]any) (map[string]string, bool, error) {
	raw, ok := args["labels"]
	if !ok || raw == nil {
		return nil, false, nil
	}
	object, isObject := raw.(map[string]any)
	if !isObject {
		return nil, false, fmt.Errorf(`labels must be an object of text values, for example {"group":"launch"}`)
	}
	labels := make(map[string]string, len(object))
	for key, value := range object {
		text, isText := value.(string)
		if !isText {
			return nil, false, fmt.Errorf("labels: value of %q must be text", key)
		}
		labels[key] = text
	}
	labels, err := validAgentLabels(labels)
	return labels, err == nil, err
}

func gatewayAgentLabels(row map[string]any) map[string]string {
	object, _ := row["labels"].(map[string]any)
	labels := make(map[string]string, len(object))
	for key, value := range object {
		if text, ok := value.(string); ok {
			labels[key] = text
		}
	}
	return labels
}

// gatewayAgentRunControl starts, stops, pauses or resumes one agent by id, or
// every agent in the project that carries a label.
func gatewayAgentRunControl(name string, args map[string]any, projectID string, serverAPI gatewayAPIClient) (any, error) {
	action := strings.TrimPrefix(name, "agents_")
	one := func(id int64) (map[string]any, error) {
		var out any
		var body any
		if action == "pause" {
			// Without a body the route flips the state, for the dashboard.
			body = map[string]any{"paused": true}
		}
		if err := serverAPI.do(http.MethodPost, fmt.Sprintf("/agents/%d/%s", id, action), body, &out); err != nil {
			return nil, err
		}
		return compactGatewayAgent(out, false, nil), nil
	}
	rawLabel, _ := args["label"].(string)
	selector, err := parseAgentLabelSelector(rawLabel)
	if err != nil {
		return nil, err
	}
	_, hasID := args["id"]
	if selector == nil {
		id, err := parseIntArg(args["id"])
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("pass id, or label to act on every agent carrying it")
		}
		return one(id)
	}
	if hasID && args["id"] != nil {
		return nil, fmt.Errorf("pass id or label, not both")
	}
	pid := gatewayProjectIDArg(args, projectID)
	if pid == "" {
		return nil, fmt.Errorf("project_id is required to select agents by label")
	}
	var listed any
	if err := serverAPI.do(http.MethodGet, "/agents?project_id="+url.QueryEscape(pid), nil, &listed); err != nil {
		return nil, err
	}
	var targets []map[string]any
	for _, value := range gatewayArray(listed) {
		row := compactGatewayAgent(value, false, nil)
		if row != nil && selector.matches(gatewayAgentLabels(row)) {
			targets = append(targets, row)
		}
	}
	if len(targets) > gatewayAgentGroupCap {
		return nil, fmt.Errorf("label %q selects %d agents; one call acts on at most %d, so narrow it with key=value", rawLabel, len(targets), gatewayAgentGroupCap)
	}
	results := []any{}
	failed := 0
	for _, target := range targets {
		id, err := parseIntArg(target["id"])
		if err != nil {
			continue
		}
		row, err := one(id)
		if err != nil {
			failed++
			results = append(results, map[string]any{"id": id, "name": target["name"], "error": err.Error()})
			continue
		}
		results = append(results, row)
	}
	return map[string]any{"action": action, "label": rawLabel, "project_id": pid, "matched": len(targets), "failed": failed, "agents": results}, nil
}
