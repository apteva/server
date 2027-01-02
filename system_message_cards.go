package main

import (
	"context"
	"encoding/json"
	"net/mail"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// Cards describe fields and answer choices only. The authenticated request
// determines the recipient. Tool approvals have their own permission checks.
type messageCard struct {
	Severity  *string      `json:"severity,omitempty"`
	Replaces  string       `json:"replaces,omitempty"`
	Component string       `json:"component,omitempty"`
	Type      string       `json:"type"`
	Title     string       `json:"title"`
	Fields    []cardField  `json:"fields,omitempty"`
	Actions   []cardAction `json:"actions,omitempty"`
}
type cardField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Value    string `json:"value,omitempty"`
	Required bool   `json:"required,omitempty"`
}
type cardAction struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}
type cardResponse struct {
	Version int               `json:"version,omitempty"`
	Action  string            `json:"action"`
	Values  map[string]string `json:"values,omitempty"`
}

func parseCard(value any, request bool) (messageCard, error) {
	var c messageCard
	raw := systemJSON(value)
	bad := invalidRoute("invalid message card")
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > maxResultData || d.Decode(&c) != nil || strings.TrimSpace(c.Title) == "" || len(c.Title) > maxTitle || len(c.Fields) > 12 || len(c.Actions) > 8 {
		return c, bad
	}
	if c.Severity != nil && (c.Type != "alert" || (*c.Severity != "info" && *c.Severity != "warn" && *c.Severity != "error")) {
		return c, invalidRoute("severity is only for alerts and must be info, warn or error")
	}
	if request {
		if (c.Type != "proposal" && c.Type != "confirmation" && c.Type != "form") || len(c.Actions) == 0 {
			return c, bad
		}
	} else if (c.Type != "report" && c.Type != "alert" && c.Type != "resource") || len(c.Actions) != 0 {
		return c, bad
	}
	if c.Replaces != "" && (c.Type != "proposal" || len(c.Replaces) > 100) {
		return c, bad
	}
	seen := map[string]bool{}
	for _, f := range c.Fields {
		if !validCardKey(f.Key) || seen[f.Key] || strings.TrimSpace(f.Label) == "" || len(f.Label) > maxTitle || len(f.Value) > 8000 || (f.Type != "text" && f.Type != "textarea" && f.Type != "email") {
			return c, bad
		}
		seen[f.Key] = true
	}
	for _, a := range c.Actions {
		if !validCardKey(a.ID) || seen[a.ID] || strings.TrimSpace(a.Label) == "" || len(a.Label) > maxTitle || a.ID == "approve" || a.ID == "reject" {
			return c, bad
		}
		seen[a.ID] = true
	}
	return c, nil
}
func validCardKey(k string) bool {
	if len(k) == 0 || len(k) > 64 || k == "__proto__" || k == "constructor" || k == "prototype" {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Parse the submitted values against the stored schema, including answers
// submitted through the SDK. No client-supplied action definitions are trusted.
func cardAnswer(x interactionRow, in *spec.Answer) (map[string]any, error) {
	raw, ok := x.Data["card"]
	if !ok || x.Approval != nil {
		return nil, nil
	}
	c, err := parseCard(raw, true)
	if err != nil {
		return nil, err
	}
	var a cardResponse
	bad := invalidRoute("choose a listed action and complete the required fields")
	if in.Decision != "" || len(in.Message) > maxResultData || !json.Valid([]byte(in.Message)) {
		return nil, bad
	}
	d := json.NewDecoder(strings.NewReader(in.Message))
	d.DisallowUnknownFields()
	if d.Decode(&a) != nil {
		return nil, bad
	}
	label := ""
	for _, v := range c.Actions {
		if v.ID == a.Action {
			label = v.Label
		}
	}
	if label == "" {
		return nil, bad
	}
	values := map[string]string{}
	for _, f := range c.Fields {
		v, provided := a.Values[f.Key]
		v = strings.TrimSpace(v)
		if (a.Action != "decline" && f.Required && v == "") || len(v) > 8000 {
			return nil, bad
		}
		if f.Type == "email" && v != "" {
			addr, e := mail.ParseAddress(v)
			if e != nil || addr.Address != v {
				return nil, bad
			}
		}
		if provided {
			values[f.Key] = v
		}
	}
	if len(values) != len(a.Values) || a.Action == "decline" && len(values) > 0 {
		return nil, bad
	}
	if x.From == helperAddress(x.SenderID) && (a.Action == "create_agent" && len(values["name"]) > 100 || a.Action == "create_work" && len(values["title"]) > maxTitle) {
		return nil, bad
	}
	in.Message = label
	return map[string]any{"action": a.Action, "values": values}, nil
}

// Current problems come directly from the affected resources. Recovery clears
// them automatically, even if nobody opened a conversation.
type attentionAlert struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (s *Store) attentionAlerts(ctx context.Context, pid string, uid int64) ([]attentionAlert, error) {
	rows, err := s.dbQueryContext(ctx, `SELECT 'connection',id,name FROM connections WHERE user_id=? AND project_id=? AND status IN ('failed','expired') AND coalesce(owner_app_install_id,0)=0 AND app_slug NOT LIKE '\_group:%' ESCAPE '\'
 UNION ALL SELECT 'agent',id,name FROM agents WHERE project_id=? AND user_id=? AND kind='user' AND substr(name,1,14)<>'__environment_' AND status IN ('failed','error','crashed')
 UNION ALL SELECT 'app',i.id,a.name FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE i.project_id=? AND i.installed_by=? AND i.status='error' AND i.owner_install_id=0`, uid, pid, pid, uid, pid, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var alerts []attentionAlert
	for rows.Next() {
		var v attentionAlert
		if err = rows.Scan(&v.Kind, &v.ID, &v.Name); err != nil {
			return nil, err
		}
		alerts = append(alerts, v)
	}
	return alerts, rows.Err()
}
