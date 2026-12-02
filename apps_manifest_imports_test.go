package main

import (
	"testing"

	sdk "github.com/apteva/app-sdk"
)

// The server reads manifests strictly: a field it does not know is an error.
// An app that offers imports declares provides.imports, so the server must be
// built on an SDK that knows it, or the app cannot be installed at all.
func TestServerAcceptsAManifestThatDeclaresImports(t *testing.T) {
	manifest, err := sdk.ParseManifest([]byte(`schema: apteva-app/v1
name: notes
display_name: Notes
version: 0.4.0
description: Notes.
author: Apteva
scopes: [project]
requires:
  permissions: [db.write.app, platform.connections.execute]
  integrations:
    - { role: notion_source, kind: integration, compatible_slugs: [notion] }
provides:
  imports:
    - { source: notion, role: notion_source, label: Import pages from Notion }
  http_routes: [{ prefix: / }]
  mcp_tools: [{ name: imports_list, description: "List import sources." }]
runtime:
  kind: source
  source: { repo: github.com/apteva/apps, ref: main, entry: mcp/notes }
  port: 8080
  health_check: /health
upgrade_policy: manual
`))
	if err != nil {
		t.Fatalf("a manifest with provides.imports was refused: %v", err)
	}
	if len(manifest.Provides.Imports) != 1 || manifest.Provides.Imports[0].Source != "notion" {
		t.Fatalf("imports = %+v", manifest.Provides.Imports)
	}
	if err := sdk.ValidateManifest(manifest); err != nil {
		t.Fatalf("validate: %v", err)
	}
}
