package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"testing"
)

func TestBoundedConnectionCatalog(t *testing.T) {
	app := &AppTemplate{Tools: []AppToolDef{{Name: "lookup"}, {Name: "archive"}, {Name: "erase"}, {Name: "later", Method: "GET"}}}
	rules := connectionToolRules(1, "records", app)
	policy := spec.PermissionSet{Default: "deny", Rules: []spec.PermissionRule{
		{Permission: spec.PermissionTool, Resource: "lookup", Effect: "allow"},
		{Permission: spec.PermissionTool, Resource: "archive", Effect: "ask"},
		{Permission: spec.PermissionTool, Resource: "erase", Effect: "deny"},
	}}
	if err := checkConnectionRules(rules, policy); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"lookup": "allow", "archive": "ask", "erase": "deny", "later": "deny"} {
		effect, err := rules.effect(policy, name, nil)
		if err != nil || effect != want || rules.visible(policy, name) != (want != "deny") {
			t.Fatal(name, effect, err)
		}
	}
}
