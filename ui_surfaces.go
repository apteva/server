package main

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	sdk "github.com/apteva/app-sdk"
)

type dashboardWidgetInstance struct {
	AgentID   int64                     `json:"agent_id,omitempty"`
	Setup     []ProjectPresetConnection `json:"setup,omitempty"`
	ID        string                    `json:"id"`
	Component string                    `json:"component"`
	Size      string                    `json:"size"`
	// Rows is the widget's height in canvas rows, 1 to 3. Zero (absent)
	// means the widget fits its content.
	Rows     int            `json:"rows,omitempty"`
	Settings map[string]any `json:"settings,omitempty"`
}

// validDashboardWidgetRows reports whether rows is a height a widget can be
// saved with. Zero is "fit content".
func validDashboardWidgetRows(rows int) bool {
	return rows >= 0 && rows <= 3
}

type dashboardWidgetNativeRenderer struct {
	Schema string `json:"schema"`
	Entry  string `json:"entry"`
}

type dashboardWidgetDefinition struct {
	HostUI          *sdk.HostUI                    `json:"host_ui,omitempty"`
	Component       string                         `json:"component"`
	Kind            string                         `json:"kind"`
	App             string                         `json:"app,omitempty"`
	InstallID       int64                          `json:"install_id,omitempty"`
	Label           string                         `json:"label"`
	Description     string                         `json:"description,omitempty"`
	Icon            string                         `json:"icon,omitempty"`
	IconStyle       string                         `json:"icon_style,omitempty"`
	SupportedSizes  []string                       `json:"supported_sizes"`
	DefaultSize     string                         `json:"default_size"`
	DefaultSettings map[string]any                 `json:"default_settings,omitempty"`
	SettingsUI      *sdk.WidgetSettingsUI          `json:"settings_ui,omitempty"`
	SettingsSchema  map[string]any                 `json:"settings_schema,omitempty"`
	RefreshTopics   []string                       `json:"refresh_topics,omitempty"`
	Suggested       bool                           `json:"suggested,omitempty"`
	Native          *dashboardWidgetNativeRenderer `json:"native,omitempty"`
	ProjectSurfaces []sdk.UISurface                `json:"project_surfaces,omitempty"`
}

// Widget widths in quarters of the dashboard canvas, narrowest first.
var dashboardWidgetSizes = []string{"quarter", "half", "three-quarter", "full"}

func validDashboardWidgetSize(size string) bool {
	return containsString(dashboardWidgetSizes, size)
}

var dashboardHomeBuiltins = []dashboardWidgetDefinition{
	{Component: "native:inbox", Kind: "builtin", Label: "Inbox", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:approvals", Kind: "builtin", Label: "Approvals", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:work", Kind: "builtin", Label: "Work", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:helper", Kind: "builtin", Label: "Apteva Helper", Description: "Talk to Apteva Helper in native Chat.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:testing", Kind: "builtin", Label: "Testing", Description: "Latest project evaluation and reliability.", SupportedSizes: []string{"half", "full"}, DefaultSize: "half"},
	{Component: "native:pending-changes", Kind: "builtin", Label: "Pending changes", Description: "Review pending project proposals.", SupportedSizes: []string{"half", "full"}, DefaultSize: "half"},
	{Component: "native:agent-message", Kind: "builtin", Label: "Message agent", Description: "Send live requests and inspect agent replies and delegations.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half", SettingsSchema: map[string]any{"type": "object", "properties": map[string]any{"agent_id": map[string]any{"type": "integer", "minimum": 1, "title": "Pinned agent"}}}},
	{Component: "native:live-team", Kind: "builtin", Label: "Live team", Description: "Watch agent creation, messages and tool calls across apps and integrations.", SupportedSizes: []string{"half", "full"}, DefaultSize: "full", SettingsSchema: map[string]any{"type": "object", "properties": map[string]any{"project_only": map[string]any{"type": "boolean", "title": "Only show project installs and tools attached to this team", "default": false}}}},
	{Component: "native:system-map", Kind: "builtin", Label: "System map", Description: "Explore agents and their configured capabilities.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "full"},
	{Component: "native:result-preview", Kind: "builtin", Label: "Result / preview", Description: "Inspect selected activity and app outputs.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:workspace-summary", Kind: "builtin", Label: "Workspace overview", Description: "A compact view of the resources and state in this workspace.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "full"},
	{Component: "native:quick-actions", Kind: "builtin", Label: "Quick actions", Description: "Start common workspace actions without leaving the page.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:context-inspector", Kind: "builtin", Label: "Inspector", Description: "Inspect and act on the item selected in another widget.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:readiness", Kind: "builtin", Label: "Needs attention", Description: "Reported resource issues in this scope.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half"},
	{Component: "native:agents", Kind: "builtin", Label: "Agents", Description: "Your agents and their current state.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half", DefaultSettings: map[string]any{"max_rows": 6}, SettingsSchema: map[string]any{"type": "object", "properties": map[string]any{"max_rows": map[string]any{"type": "integer", "title": "Rows", "minimum": 3, "maximum": 12, "default": 6}}}},
	{Component: "native:apps", Kind: "builtin", Label: "Apps", Description: "Installed apps available in this workspace.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half", DefaultSettings: map[string]any{"max_rows": 6}, SettingsSchema: map[string]any{"type": "object", "properties": map[string]any{"max_rows": map[string]any{"type": "integer", "title": "Rows", "minimum": 3, "maximum": 12, "default": 6}}}},
	{Component: "native:integrations", Kind: "builtin", Label: "Integrations", Description: "Connected services and the tools they provide.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half", DefaultSettings: map[string]any{"max_rows": 6}, SettingsSchema: map[string]any{"type": "object", "properties": map[string]any{"max_rows": map[string]any{"type": "integer", "title": "Rows", "minimum": 3, "maximum": 12, "default": 6}}}},
	{Component: "native:skills", Kind: "builtin", Label: "Skills", Description: "Reusable instructions available to your agents.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "half", DefaultSettings: map[string]any{"max_rows": 6}, SettingsSchema: map[string]any{"type": "object", "properties": map[string]any{"max_rows": map[string]any{"type": "integer", "title": "Rows", "minimum": 3, "maximum": 12, "default": 6}}}},
	{Component: "native:agent-activity", Kind: "builtin", Label: "Agent activity", Description: "Current work, progress, blockers, and next steps across your agents.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "full"},
	{Component: "native:usage", Kind: "builtin", Label: "Usage summary", Description: "Agents, calls, tokens, errors, and cost for the last 24 hours.", SupportedSizes: []string{"full"}, DefaultSize: "full"},
	{Component: "native:activity", Kind: "builtin", Label: "Live activity", Description: "Thoughts, tools, events, and results across this scope.", SupportedSizes: dashboardWidgetSizes, DefaultSize: "full"},
}

// GET /api/ui/surfaces/dashboard.home resolves the user's portable layout and
// every native-capable definition visible to a project. Layout entries whose
// definition is web-only remain in the response so a native edit can round-trip
// them without deleting another host's configuration.
func (s *Server) handleUISurfaceResolution(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	surface := strings.TrimPrefix(r.URL.Path, "/ui/surfaces/")
	projectID := r.URL.Query().Get("project_id")
	if surface != sdk.UIComponentSlotDashboardHome || projectID == "" {
		http.Error(w, "only dashboard.home with project_id is supported", http.StatusBadRequest)
		return
	}
	if _, _, ok := s.requireProjectAccess(w, r, projectID, ProjectViewer); !ok {
		return
	}
	userID := getUserID(r)
	if userID == 0 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	layoutDocument, revision := s.store.GetUserUILayoutWithRevision(userID)
	layout := resolvedDashboardHomeLayout(layoutDocument, projectID)
	definitions := append([]dashboardWidgetDefinition(nil), dashboardHomeBuiltins...)
	definitions = append(definitions, s.nativeDashboardWidgetDefinitions(projectID)...)

	w.Header().Set("ETag", `"`+itoa(revision)+`"`)
	writeJSON(w, map[string]any{
		"surface":     surface,
		"project_id":  projectID,
		"revision":    revision,
		"layout":      layout,
		"definitions": definitions,
	})
}

func (s *Server) nativeDashboardWidgetDefinitions(projectID string) []dashboardWidgetDefinition {
	return s.installedDashboardWidgetDefinitions(projectID, true)
}

// installedDashboardWidgetDefinitions resolves installed app contributions
// for dashboard.home. Preset compilation needs the full web catalog, while
// the native surface endpoint requests only definitions with a declarative
// native renderer.
func (s *Server) installedDashboardWidgetDefinitions(projectID string, nativeOnly bool) []dashboardWidgetDefinition {
	return s.installedWidgetDefinitionsForSlot(projectID, sdk.UIComponentSlotDashboardHome, nativeOnly)
}

func (s *Server) installedWidgetDefinitionsForSlot(projectID, slot string, nativeOnly bool) []dashboardWidgetDefinition {
	if s.installedApps == nil {
		return nil
	}
	apps := s.visibleWidgetInstallations(projectID)

	definitions := make([]dashboardWidgetDefinition, 0)
	for _, app := range apps {
		for _, component := range app.Manifest.Provides.UIComponents {
			if !containsString(component.Slots, slot) || (nativeOnly && component.Native == nil) {
				continue
			}
			sizes := normalizedDashboardWidgetSizes(component)
			label := component.Label
			if label == "" {
				label = component.Name
			}
			definition := dashboardWidgetDefinition{
				HostUI:    component.HostUI,
				Component: widgetAppNamespace(app) + ":" + component.Name,
				Kind:      "app", App: app.AppName, InstallID: app.InstallID,
				Label: label, Description: component.Description,
				Icon:           resolveInstalledAppIcon(app.AppName, app.Manifest.Icon, app.Manifest.Version, app.InstallID, projectID),
				IconStyle:      app.Manifest.IconStyle,
				SupportedSizes: sizes, DefaultSize: normalizedDashboardWidgetDefaultSize(component, sizes),
				DefaultSettings: dashboardWidgetDefaultSettings(component.SettingsSchema),
				SettingsSchema:  component.SettingsSchema, SettingsUI: component.SettingsUI,
				RefreshTopics: component.RefreshTopics, Suggested: component.Suggested,
				ProjectSurfaces: app.Manifest.Provides.UISurfaces,
			}
			if component.Native != nil {
				definition.Native = &dashboardWidgetNativeRenderer{Schema: component.Native.Schema, Entry: component.Native.Entry}
			}
			definitions = append(definitions, definition)
		}
	}
	return definitions
}

// normalizedDashboardWidgetSizes keeps the widths a manifest declares, in
// canvas order. A widget that works at half and full width also gets three
// quarters; quarter width is only offered when the app declares it.
func normalizedDashboardWidgetSizes(component sdk.UIComponent) []string {
	declared := map[string]bool{}
	for _, size := range component.SupportedSizes {
		if validDashboardWidgetSize(size) {
			declared[size] = true
		}
	}
	if len(declared) == 0 {
		if component.DefaultWidth == 2 {
			return []string{"full"}
		}
		return []string{"half"}
	}
	if declared["half"] && declared["full"] {
		declared["three-quarter"] = true
	}
	var sizes []string
	for _, size := range dashboardWidgetSizes {
		if declared[size] {
			sizes = append(sizes, size)
		}
	}
	return sizes
}

func normalizedDashboardWidgetDefaultSize(component sdk.UIComponent, sizes []string) string {
	for _, size := range sizes {
		if size == component.DefaultSize {
			return size
		}
	}
	return sizes[0]
}

func dashboardWidgetDefaultSettings(schema map[string]any) map[string]any {
	properties, _ := schema["properties"].(map[string]any)
	defaults := map[string]any{}
	for name, raw := range properties {
		property, _ := raw.(map[string]any)
		if value, ok := property["default"]; ok {
			defaults[name] = value
		}
	}
	if len(defaults) == 0 {
		return nil
	}
	return defaults
}

func resolvedDashboardHomeLayout(document json.RawMessage, projectID string) []dashboardWidgetInstance {
	return resolvedWidgetLayout(document, projectID, sdk.UIComponentSlotDashboardHome)
}

func resolvedWidgetLayout(document json.RawMessage, projectID, slot string) []dashboardWidgetInstance {
	var parsed struct {
		Projects map[string]struct {
			Slots map[string]json.RawMessage `json:"slots"`
		} `json:"projects"`
	}
	if json.Unmarshal(document, &parsed) != nil {
		return []dashboardWidgetInstance{}
	}
	project, ok := parsed.Projects[projectID]
	if !ok {
		return []dashboardWidgetInstance{}
	}
	raw, explicit := project.Slots[slot]
	if !explicit {
		return []dashboardWidgetInstance{}
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return []dashboardWidgetInstance{}
	}
	layout := make([]dashboardWidgetInstance, 0, len(entries))
	for index, entry := range entries {
		var legacy string
		if json.Unmarshal(entry, &legacy) == nil && legacy != "" {
			if retiredDashboardHomeWidget(legacy) {
				continue
			}
			layout = append(layout, dashboardWidgetInstance{ID: "legacy:" + itoa(int64(index)) + ":" + legacy, Component: legacy, Size: "half"})
			continue
		}
		var widget dashboardWidgetInstance
		if json.Unmarshal(entry, &widget) != nil || widget.Component == "" {
			continue
		}
		if retiredDashboardHomeWidget(widget.Component) {
			continue
		}
		if widget.ID == "" {
			widget.ID = "widget:" + itoa(int64(index)) + ":" + widget.Component
		}
		if !validDashboardWidgetSize(widget.Size) {
			widget.Size = "half"
		}
		if !validDashboardWidgetRows(widget.Rows) {
			widget.Rows = 0
		}
		layout = append(layout, widget)
	}
	return migrateStarterWidgets(layout)
}

// Retired starter cards now use the app-owned Tasks overview. Existing Tasks
// widgets take precedence, preserving their configuration and position.
func migrateStarterWidgets(widgets []dashboardWidgetInstance) []dashboardWidgetInstance {
	hasTasks := false
	for _, widget := range widgets {
		hasTasks = hasTasks || widget.Component == "tasks:task-overview"
	}
	result := make([]dashboardWidgetInstance, 0, len(widgets))
	for _, widget := range widgets {
		if widget.Component == "native:starter-assignments" {
			if hasTasks {
				continue
			}
			widget.Component = "tasks:task-overview"
			hasTasks = true
		}
		result = append(result, widget)
	}
	return result
}

func retiredDashboardHomeWidget(component string) bool {
	return false
}

// The permanent installation namespace keeps candidate widget schemas and UI
// modules separate. Legacy project installs still shadow globals by app name.
func widgetAppNamespace(app *InstalledApp) string {
	if app.MCPName != "" {
		return app.MCPName
	}
	return app.AppName
}

func (s *Server) visibleWidgetInstallations(projectID string) []*InstalledApp {
	if s.installedApps == nil {
		return nil
	}
	visible := map[string]*InstalledApp{}
	for _, app := range s.installedApps.ListForProject(projectID) {
		key := widgetAppNamespace(app)
		old := visible[key]
		if old == nil || (old.ProjectID == "" && app.ProjectID == projectID) {
			visible[key] = app
		}
	}
	apps := make([]*InstalledApp, 0, len(visible))
	for _, app := range visible {
		apps = append(apps, app)
	}
	sort.Slice(apps, func(i, j int) bool { return widgetAppNamespace(apps[i]) < widgetAppNamespace(apps[j]) })
	return apps
}

func (s *Server) pageWidgetDefinitions(projectID, surface string, global bool) []dashboardWidgetDefinition {
	definitions := append([]dashboardWidgetDefinition{}, dashboardHomeBuiltins...)
	for _, app := range s.visibleWidgetInstallations(projectID) {
		metadata, err := s.appMetadata(app.InstallID)
		if err != nil || metadata.status != "running" || metadata.project != app.ProjectID || metadata.name != app.AppName {
			continue
		}

		if global && app.ProjectID != "" {
			continue
		}
		for _, component := range app.Manifest.Provides.UIComponents {
			embeddable := containsString(component.Slots, surface)
			if strings.HasPrefix(surface, "page.") {
				embeddable = embeddable || containsString(component.Slots, "dashboard.home") || containsString(component.Slots, "project.page")
			}
			if !embeddable || component.Entry == "" || component.Name == "" {
				continue
			}
			if global && !containsString(component.DashboardScopes, "global") {
				continue
			}
			if !global && len(component.DashboardScopes) > 0 && !containsString(component.DashboardScopes, "project") {
				continue
			}
			sizes := normalizedDashboardWidgetSizes(component)
			label := component.Label
			if label == "" {
				label = component.Name
			}
			definitions = append(definitions, dashboardWidgetDefinition{
				Component: widgetAppNamespace(app) + ":" + component.Name, Kind: "app", App: app.AppName, InstallID: app.InstallID,
				Label: label, Description: component.Description, SupportedSizes: sizes, DefaultSize: normalizedDashboardWidgetDefaultSize(component, sizes),
				DefaultSettings: dashboardWidgetDefaultSettings(component.SettingsSchema), SettingsSchema: component.SettingsSchema, Suggested: component.Suggested,
			})
		}
	}
	return definitions
}

func nativeChatWidget(component string) string {
	switch component {
	case defaultConversationsWidget:
		return "native:inbox"
	case "conversations:agent-conversations", "conversations:project-conversations":
		return "native:agent-message"
	}
	return component
}
