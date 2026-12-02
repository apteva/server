package main

import (
	"net/http"
	"sort"
	"strconv"
)

// Import sources: which installed apps can pull existing data in from which
// connected services. An app declares what it can import in its manifest
// (provides.imports, app-sdk v0.128.0); this endpoint joins those
// declarations with the project's connections, so a dashboard can say
// "you connected Notion: Notes can import from it" without knowing any app.
//
// The server only describes. Starting an import and following it go to the
// app's own routes (/api/apps/<name>/imports…), and binding a connection to
// the import's role is the ordinary bindings call.

type importSourceConnection struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"project_id,omitempty"` // empty: shared by every project
}

type importSourceEntry struct {
	InstallID      int64  `json:"install_id"`
	App            string `json:"app"`
	AppDisplayName string `json:"app_display_name"`
	// Source is the connector's slug; Role is the install binding the
	// import reads its connection from.
	Source      string `json:"source"`
	SourceName  string `json:"source_name"`
	Role        string `json:"role"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	// BoundConnectionID is the connection bound to Role, 0 when none is.
	BoundConnectionID int64 `json:"bound_connection_id"`
	// Connections are the caller's connections to this service that the
	// project can use.
	Connections []importSourceConnection `json:"connections"`
}

// GET /imports/sources?project_id=…[&connection_id=…][&install_id=…]
//
// connection_id keeps the sources that connection can feed; install_id keeps
// one install's sources.
func (s *Server) handleImportSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	projectID := r.URL.Query().Get("project_id")
	if projectID == "" {
		http.Error(w, "project_id required", http.StatusBadRequest)
		return
	}
	userID, _, ok := s.requireProjectAccess(w, r, projectID, ProjectViewer)
	if !ok {
		return
	}
	onlyConnection, _ := strconv.ParseInt(r.URL.Query().Get("connection_id"), 10, 64)
	onlyInstall, _ := strconv.ParseInt(r.URL.Query().Get("install_id"), 10, 64)

	connections, err := s.store.ListConnections(userID, projectID)
	if databaseHTTPFailure(w, err) {
		return
	}
	bySlug := map[string][]importSourceConnection{}
	for _, c := range connections {
		if isAppOwnedConnection(c) || IsMasterSlug(c.AppSlug) || c.Status == "disabled" {
			continue
		}
		bySlug[c.AppSlug] = append(bySlug[c.AppSlug], importSourceConnection{ID: c.ID, Name: c.Name, ProjectID: c.ProjectID})
	}

	// Installs the project uses: its own and the global ones.
	rows, err := s.store.dbQueryContext(r.Context(),
		`SELECT i.id, a.name FROM app_installs i JOIN apps a ON a.id = i.app_id
		  WHERE i.status = 'running' AND (COALESCE(i.project_id,'') = ? OR COALESCE(i.project_id,'') = '')
		  ORDER BY a.name, i.id`, projectID)
	if databaseHTTPFailure(w, err) {
		return
	}
	type install struct {
		id   int64
		name string
	}
	var installs []install
	for rows.Next() {
		var in install
		if rows.Scan(&in.id, &in.name) == nil {
			installs = append(installs, in)
		}
	}
	rows.Close()

	entries := []importSourceEntry{}
	for _, in := range installs {
		if onlyInstall > 0 && in.id != onlyInstall {
			continue
		}
		manifest, err := installManifestContext(r.Context(), s, in.id)
		if err != nil || manifest == nil || len(manifest.Provides.Imports) == 0 {
			continue
		}
		bindings := bindingsForInstall(s, in.id)
		for _, decl := range manifest.Provides.Imports {
			available := bySlug[decl.Source]
			if onlyConnection > 0 {
				feeds := false
				for _, c := range available {
					feeds = feeds || c.ID == onlyConnection
				}
				if !feeds {
					continue
				}
			}
			entry := importSourceEntry{
				InstallID: in.id, App: in.name, AppDisplayName: manifest.DisplayName,
				Source: decl.Source, SourceName: decl.Source, Role: decl.Role,
				Label: decl.Label, Description: decl.Description,
				Connections: append([]importSourceConnection{}, available...),
			}
			if entry.AppDisplayName == "" {
				entry.AppDisplayName = in.name
			}
			if s.catalog != nil {
				if app := s.catalog.Get(decl.Source); app != nil && app.Name != "" {
					entry.SourceName = app.Name
				}
			}
			if ids, preferred := appBindingIDs(bindings[decl.Role]); preferred > 0 {
				entry.BoundConnectionID = preferred
			} else if len(ids) > 0 {
				entry.BoundConnectionID = ids[0]
			}
			entries = append(entries, entry)
		}
	}
	sort.SliceStable(entries, func(a, b int) bool {
		// What can be imported right now comes first.
		return len(entries[a].Connections) > 0 && len(entries[b].Connections) == 0
	})
	writeJSON(w, map[string]any{"sources": entries})
}
