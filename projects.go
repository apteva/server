package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// GET /projects
//
// Lists every project the caller can see. For non-admin users that's
// the projects they're an explicit member of (project_members); for
// admins, every project on the server. ListProjectsForUser handles
// both via a UNION in one query.
func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	userID := getUserID(r)
	projects, err := s.store.ListProjectsForUser(userID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if projects == nil {
		projects = []Project{}
	}
	writeJSON(w, projects)
}

// POST /projects
//
// Creates a project AND a project_members owner row for the creator,
// so the Members tab reflects ownership honestly even when the creator
// is a platform admin. See the design proposal: "creator always lands
// as owner of their project, regardless of platform role".
func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	userID := getUserID(r)
	if s.store.GetPlatformRole(userID) != PlatformAdmin {
		projectAdmissionMu.Lock()
		defer projectAdmissionMu.Unlock()
		policy, err := s.loadAccessPolicy()
		if err != nil {
			http.Error(w, "access policy unavailable", http.StatusServiceUnavailable)
			return
		}
		if limit := policy.Limits.ProjectsPerUser; limit > 0 && s.store.CountProjectsForUser(userID) >= limit {
			writeJSONStatus(w, http.StatusConflict, map[string]any{
				"error": "resource_limit", "resource": "projects", "limit": limit,
			})
			return
		}
	}

	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Color       string `json:"color"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if body.Name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}

	project, err := s.store.CreateProject(userID, body.Name, body.Description, body.Color)
	if err != nil {
		http.Error(w, "failed to create project", http.StatusInternalServerError)
		return
	}
	writeJSON(w, project)
}

// GET/PUT/DELETE /projects/:id
//
// GET requires viewer+; PUT requires editor+; DELETE requires owner.
// The admin short-circuit in requireProjectAccess gives admins owner
// effective role on every project.
//
// Also dispatches the member + invite sub-routes via prefix-match —
// /projects/<id>/members[/...] is handled by handleProjectMembers,
// since Go's net/http mux only matches by prefix and we can't
// register a separate pattern that's more specific.
func (s *Server) handleProject(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/projects/")

	// Sub-routes are dispatched before the project id is used for auth.
	if i := strings.Index(id, "/"); i >= 0 {
		seg := id[i+1:]
		if seg == "system" || strings.HasPrefix(seg, "system/") {
			s.handleProjectSystem(w, r, id[:i], seg)
			return
		}
		if seg == "members" || strings.HasPrefix(seg, "members/") {
			s.handleProjectMembers(w, r)
			return
		}
		if seg == "setup/helper" {
			s.handleNativeSetupHelper(w, r, id[:i])
			return
		}
		if seg == "setup/session" {
			s.handleWorkspaceSetupSession(w, r, id[:i])
			return
		}
		if seg == "setup/proposal" {
			s.handleWorkspaceSetupProposal(w, r, id[:i])
			return
		}
		if seg == "setup/confirm" {
			s.handleWorkspaceSetupConfirm(w, r, id[:i])
			return
		}
		if seg == "setup/preview" {
			s.handleProjectPresetPreview(w, r, id[:i])
			return
		}
		if seg == "setup/apply" {
			s.handleProjectPresetApply(w, r, id[:i])
			return
		}
		if seg == "templates" || seg == "templates/capture" {
			s.handleProjectTemplates(w, r, id[:i], seg)
			return
		}
	}

	switch r.Method {
	case http.MethodGet:
		_, _, ok := s.requireProjectAccess(w, r, id, ProjectViewer)
		if !ok {
			return
		}
		// Use the admin-bypassing variant so admins viewing a project
		// they're not a member of still get the row back.
		project, err := s.store.GetProjectAny(id)
		if err != nil {
			http.Error(w, "project not found", http.StatusNotFound)
			return
		}
		writeJSON(w, project)

	case http.MethodPut:
		_, _, ok := s.requireProjectAccess(w, r, id, ProjectEditor)
		if !ok {
			return
		}
		var body struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Color       string `json:"color"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if err := s.store.UpdateProjectAny(id, body.Name, body.Description, body.Color); err != nil {
			http.Error(w, "update failed", http.StatusInternalServerError)
			return
		}
		project, _ := s.store.GetProjectAny(id)
		writeJSON(w, project)

	case http.MethodDelete:
		_, _, ok := s.requireProjectAccess(w, r, id, ProjectOwner)
		if !ok {
			return
		}
		if err := s.deleteProjectCompletely(id); err != nil {
			http.Error(w, "delete failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]string{"status": "deleted"})

	default:
		http.Error(w, "GET, PUT, or DELETE", http.StatusMethodNotAllowed)
	}
}
