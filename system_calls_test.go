package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func toolNamed(t *testing.T, list []toolDef, name string) toolDef {
	t.Helper()
	i := slices.IndexFunc(list, func(x toolDef) bool { return x.Name == name })
	if i < 0 {
		t.Fatal("missing", name)
	}
	return list[i]
}

func TestToolsNamePermittedTeammates(t *testing.T) {
	doc := spec.System{Agents: map[string]spec.Agent{
		"manager": {Communication: &spec.Communication{Delegate: []string{"files"}, Request: []string{"legal"}}},
		"files":   {Name: "File Manager", Capabilities: []string{"storage"}},
		"legal":   {},
		"secret":  {Name: "Not for the manager"},
	}, Policies: &spec.Policies{Communication: "deny"}}
	show := func(me string) (delegate, request, send string) {
		list := showTeam(slices.Clone(systemCatalogs[participantTools].list), doc, me)
		to := func(name string) string { return toolNamed(t, list, name).InputSchema.Properties["to"].Description }
		return to("system_delegate"), to("system_request"), to("system_send")
	}
	delegate, request, send := show("manager")
	if !strings.Contains(delegate, `started: files ("File Manager"; uses storage). Call`) {
		t.Fatal(delegate)
	}
	if !strings.Contains(request, "started: legal. Call") || strings.Contains(request, "files") {
		t.Fatal(request)
	}
	if strings.Contains(delegate+request+send, "secret") || strings.Contains(send, "started") {
		t.Fatal(delegate, request, send)
	}
	// Nobody else gets the names, and the shared catalog stays as it was.
	for _, me := range []string{"files", "", "unknown"} {
		if delegate, _, _ = show(me); delegate != "Recipient agent key." {
			t.Fatal(me, delegate)
		}
	}
	// A large team does not fill the context.
	var many []string
	for i := range shownTeammates + 5 {
		key := fmt.Sprintf("helper-%02d", i)
		doc.Agents[key] = spec.Agent{}
		many = append(many, key)
	}
	doc.Agents["manager"].Communication.Delegate = many
	if delegate, _, _ = show("manager"); !strings.Contains(delegate, "helper-19; and 5 more.") || strings.Contains(delegate, "helper-20") {
		t.Fatal(delegate)
	}
}

func TestOnlySuccessfulReplyLetsAgentRest(t *testing.T) {
	for _, role := range []systemAudience{participantTools, architectTools, sandboxTools} {
		for _, def := range systemCatalogs[role].list {
			quiet := def.Meta["io.apteva/wakeOnResult"] == "on_error"
			if quiet != (def.Name == "system_reply") {
				t.Fatal(role, def.Name, def.Meta)
			}
		}
	}
	if x := systemJSON(toolNamed(t, systemCatalogs[participantTools].list, "system_reply")); !strings.Contains(x, `"_meta":{"io.apteva/wakeOnResult":"on_error"}`) {
		t.Fatal(x)
	}
}
