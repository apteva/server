package main

// Private installations are ordinary installs of an app, made through the
// usual install flow, that serve only the apps an administrator allows. They
// keep their own data, config and connections like any second installation,
// and they never appear where people or agents find apps:
//
//   - never the default, so no lookup by name reaches them (the database
//     refuses it, see migrateAppInstallations);
//   - absent from /api/apps, the registry's lists, agent tool bridges,
//     agent attachments and default apps;
//   - the app proxy serves their public routes (provider webhooks), the API
//     keys an administrator lists, and a platform administrator's dashboard
//     session; nobody else;
//   - their events reach only their allowed apps;
//   - the Helper and agents cannot manage them by id, and only a platform
//     administrator can change their settings.
//
// The allowed apps call them by install id (sdk.WithAppInstallation, or
// install_id in a Functions call). A private installation may in turn call
// private installations that allow it, and the ordinary installations an
// administrator lists or binds to it (apps_private_access.go). That second
// kind of call is one-way, and what it writes there is as visible as
// anything else in that ordinary installation.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) isPrivateInstall(id int64) bool {
	private, _, err := s.privateInstallCallers(id)
	return err == nil && private
}

// privateInstallCallers reports whether the install is private and which
// installs may call it.
func (s *Server) privateInstallCallers(id int64) (bool, []int64, error) {
	var private bool
	var raw string
	err := s.store.dbQueryRow(`SELECT private,COALESCE(private_callers_json,'[]') FROM app_installs WHERE id=?`, id).Scan(&private, &raw)
	if err != nil {
		return false, nil, err
	}
	callers := []int64{}
	if private && json.Unmarshal([]byte(raw), &callers) != nil {
		return true, nil, errors.New("private installation callers unreadable")
	}
	return private, callers, nil
}

// privateAppCallError applies the call rule between two installs. A call
// that touches no private installation is unaffected.
func (s *Server) privateAppCallError(callerID, targetID int64) error {
	targetPrivate, callers, err := s.privateInstallCallers(targetID)
	if err != nil {
		return errors.New("target installation unavailable")
	}
	if targetPrivate {
		for _, id := range callers {
			if id == callerID {
				return nil
			}
		}
		return fmt.Errorf("private installation %d does not allow calls from installation %d", targetID, callerID)
	}
	if s.isPrivateInstall(callerID) && !s.privateTargetAllowed(callerID, targetID) {
		return fmt.Errorf("private installation %d is not allowed to call installation %d: a platform administrator must list or bind it", callerID, targetID)
	}
	return nil
}

// requestFromAgentGateway is true for calls the Helper and agent tools make
// through the platform gateway (instance secret from loopback).
func requestFromAgentGateway(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("X-Apteva-MCP-User-ID")) != "" &&
		(r.Header.Get("X-Agent-Secret") != "" || r.Header.Get("X-Instance-Secret") != "")
}

// hidePrivateInstallFromGateway answers 404 when the Helper or an agent
// addresses a private installation by id.
func (s *Server) hidePrivateInstallFromGateway(w http.ResponseWriter, r *http.Request, id int64) bool {
	if requestFromAgentGateway(r) && s.isPrivateInstall(id) {
		http.Error(w, "app install not found", http.StatusNotFound)
		return true
	}
	return false
}

type privateInstallCaller struct {
	InstallID int64  `json:"install_id"`
	App       string `json:"app"`
	Name      string `json:"installation_name"`
	ProjectID string `json:"project_id"`
}

type privateInstallView struct {
	InstallID     int64                  `json:"install_id"`
	App           string                 `json:"app"`
	DisplayName   string                 `json:"display_name"`
	Icon          string                 `json:"icon,omitempty"`
	ProjectID     string                 `json:"project_id"`
	Key           string                 `json:"installation_key"`
	Name          string                 `json:"installation_name"`
	Status        string                 `json:"status"`
	StatusMessage string                 `json:"status_message,omitempty"`
	ErrorMessage  string                 `json:"error_message,omitempty"`
	Version       string                 `json:"version"`
	Callers       []privateInstallCaller `json:"callers"`
	// CallerAPIKeys are the API keys that may call it; Targets the ordinary
	// installations it may call.
	CallerAPIKeys []privateInstallKey    `json:"caller_api_keys"`
	Targets       []privateInstallTarget `json:"targets"`
	// PanelOpens says whether the app's panel can address this installation
	// (the app declares it); the dashboard offers "Open" only then.
	PanelOpens bool `json:"panel_opens"`
}

// GET /api/apps/private
// PUT /api/apps/private/<id>/callers {"caller_install_ids":[...],"caller_api_key_ids":[...]}
// PUT /api/apps/private/<id>/targets {"target_install_ids":[...]}
//
// In the callers body a field that is left out keeps its current value.
func (s *Server) handlePrivateInstalls(w http.ResponseWriter, r *http.Request) {
	if requestFromAgentGateway(r) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if _, ok := s.requirePlatformAdmin(w, r); !ok {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/apps/private"), "/")
	if rest == "" {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		views, err := s.listPrivateInstalls()
		if err != nil {
			http.Error(w, "private installations unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, views)
		return
	}
	parts := strings.Split(rest, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 || len(parts) != 2 || (parts[1] != "callers" && parts[1] != "targets") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPut {
		http.Error(w, "PUT only", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Callers    *[]int64 `json:"caller_install_ids"`
		CallerKeys *[]int64 `json:"caller_api_key_ids"`
		Targets    *[]int64 `json:"target_install_ids"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body) != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	var view *privateInstallView
	var status int
	if parts[1] == "targets" {
		if body.Targets == nil {
			http.Error(w, "target_install_ids required", http.StatusBadRequest)
			return
		}
		view, status, err = s.setPrivateInstallTargets(id, *body.Targets)
	} else {
		if body.Callers == nil && body.CallerKeys == nil {
			http.Error(w, "caller_install_ids or caller_api_key_ids required", http.StatusBadRequest)
			return
		}
		if body.Callers != nil {
			view, status, err = s.setPrivateInstallCallers(id, *body.Callers)
		}
		if err == nil && body.CallerKeys != nil {
			view, status, err = s.setPrivateInstallCallerKeys(id, *body.CallerKeys)
		}
	}
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, view)
}

func (s *Server) privateInstallForEdit(id int64) (string, int, error) {
	var private bool
	var projectID string
	if s.store.dbQueryRow(`SELECT private,COALESCE(project_id,'') FROM app_installs WHERE id=?`, id).Scan(&private, &projectID) != nil {
		return "", http.StatusNotFound, errors.New("installation not found")
	}
	if !private {
		return "", http.StatusConflict, errors.New("installation is not private")
	}
	return projectID, 0, nil
}

func (s *Server) savePrivateInstallList(id int64, column string, ids []int64) (*privateInstallView, int, error) {
	raw, _ := json.Marshal(ids)
	if _, err := s.store.dbExec(`UPDATE app_installs SET `+column+`=? WHERE id=? AND private=1`, string(raw), id); err != nil {
		return nil, http.StatusInternalServerError, errors.New("save failed")
	}
	views, err := s.listPrivateInstalls(id)
	if err != nil || len(views) != 1 {
		return nil, http.StatusInternalServerError, errors.New("read installation failed")
	}
	return &views[0], 0, nil
}

func (s *Server) setPrivateInstallCallerKeys(id int64, requested []int64) (*privateInstallView, int, error) {
	if _, status, err := s.privateInstallForEdit(id); err != nil {
		return nil, status, err
	}
	keys, err := s.validatePrivateCallerKeys(requested)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	return s.savePrivateInstallList(id, "private_caller_keys_json", keys)
}

func (s *Server) setPrivateInstallTargets(id int64, requested []int64) (*privateInstallView, int, error) {
	projectID, status, err := s.privateInstallForEdit(id)
	if err != nil {
		return nil, status, err
	}
	targets, err := s.validatePrivateTargets(id, projectID, requested)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	return s.savePrivateInstallList(id, "private_targets_json", targets)
}

func (s *Server) setPrivateInstallCallers(id int64, requested []int64) (*privateInstallView, int, error) {
	private, _, err := s.privateInstallCallers(id)
	if err != nil {
		return nil, http.StatusNotFound, errors.New("installation not found")
	}
	if !private {
		return nil, http.StatusConflict, errors.New("installation is not private")
	}
	callers := []int64{}
	seen := map[int64]bool{}
	for _, caller := range requested {
		if caller <= 0 || caller == id {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid caller installation %d", caller)
		}
		if seen[caller] {
			continue
		}
		seen[caller] = true
		var exists int
		if s.store.dbQueryRow(`SELECT 1 FROM app_installs WHERE id=? AND owner_install_id=0`, caller).Scan(&exists) != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("caller installation %d not found", caller)
		}
		callers = append(callers, caller)
	}
	raw, _ := json.Marshal(callers)
	if _, err = s.store.dbExec(`UPDATE app_installs SET private_callers_json=? WHERE id=? AND private=1`, string(raw), id); err != nil {
		return nil, http.StatusInternalServerError, errors.New("save callers failed")
	}
	views, err := s.listPrivateInstalls(id)
	if err != nil || len(views) != 1 {
		return nil, http.StatusInternalServerError, errors.New("read installation failed")
	}
	return &views[0], 0, nil
}

func (s *Server) listPrivateInstalls(only ...int64) ([]privateInstallView, error) {
	q := `SELECT i.id,a.name,COALESCE(NULLIF(i.manifest_json,''),a.manifest_json),COALESCE(i.project_id,''),
	             i.installation_key,i.installation_name,i.status,COALESCE(i.status_message,''),COALESCE(i.error_message,''),
	             COALESCE(i.version,''),COALESCE(i.private_callers_json,'[]'),
	             COALESCE(i.private_caller_keys_json,'[]'),COALESCE(i.private_targets_json,'[]')
	      FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE i.private=1`
	args := []any{}
	if len(only) == 1 {
		q += ` AND i.id=?`
		args = append(args, only[0])
	}
	rows, err := s.store.dbQuery(q+` ORDER BY a.name,i.id`, args...)
	if err != nil {
		return nil, err
	}
	views := []privateInstallView{}
	callerIDs := [][]int64{}
	keyIDs := [][]int64{}
	targetIDs := [][]int64{}
	for rows.Next() {
		var v privateInstallView
		var manifestJSON, callersJSON, keysJSON, targetsJSON string
		if err = rows.Scan(&v.InstallID, &v.App, &manifestJSON, &v.ProjectID, &v.Key, &v.Name, &v.Status, &v.StatusMessage,
			&v.ErrorMessage, &v.Version, &callersJSON, &keysJSON, &targetsJSON); err != nil {
			rows.Close()
			return nil, err
		}
		var manifest struct {
			DisplayName string `json:"display_name"`
			Icon        string `json:"icon"`
			Provides    struct {
				UIPanels []struct {
					InstallScoped bool `json:"install_scoped"`
				} `json:"ui_panels"`
			} `json:"provides"`
		}
		_ = json.Unmarshal([]byte(manifestJSON), &manifest)
		for _, panel := range manifest.Provides.UIPanels {
			v.PanelOpens = v.PanelOpens || panel.InstallScoped
		}
		keys, targets := []int64{}, []int64{}
		_ = json.Unmarshal([]byte(keysJSON), &keys)
		_ = json.Unmarshal([]byte(targetsJSON), &targets)
		keyIDs = append(keyIDs, keys)
		targetIDs = append(targetIDs, targets)
		v.DisplayName = manifest.DisplayName
		if v.DisplayName == "" {
			v.DisplayName = v.App
		}
		v.Icon = manifest.Icon
		ids := []int64{}
		_ = json.Unmarshal([]byte(callersJSON), &ids)
		views = append(views, v)
		callerIDs = append(callerIDs, ids)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range views {
		views[i].Callers = []privateInstallCaller{}
		for _, id := range callerIDs[i] {
			c := privateInstallCaller{InstallID: id}
			if s.store.dbQueryRow(`SELECT a.name,i.installation_name,COALESCE(i.project_id,'') FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE i.id=?`, id).
				Scan(&c.App, &c.Name, &c.ProjectID) != nil {
				c.App = "removed"
			}
			views[i].Callers = append(views[i].Callers, c)
		}
		views[i].CallerAPIKeys = []privateInstallKey{}
		for _, id := range keyIDs[i] {
			k := privateInstallKey{ID: id, State: "removed"}
			var kind string
			var revoked, expired bool
			if s.store.dbQueryRow(`SELECT name,key_prefix,COALESCE(kind,'private'),revoked_at IS NOT NULL,
				expires_at IS NOT NULL AND datetime(expires_at) <= CURRENT_TIMESTAMP FROM api_keys WHERE id=?`, id).
				Scan(&k.Name, &k.Prefix, &kind, &revoked, &expired) == nil {
				switch {
				case revoked:
					k.State = "revoked"
				case expired:
					k.State = "expired"
				default:
					k.State = "active"
				}
			}
			views[i].CallerAPIKeys = append(views[i].CallerAPIKeys, k)
		}
		views[i].Targets = s.privateInstallTargets(views[i].InstallID, targetIDs[i])
	}
	return views, nil
}

// privateInstallTargets lists what a private installation may call: the
// entries an administrator listed, then the ordinary installations bound to
// its app roles.
func (s *Server) privateInstallTargets(id int64, manual []int64) []privateInstallTarget {
	out := []privateInstallTarget{}
	seen := map[int64]bool{}
	add := func(target int64, source string) {
		if seen[target] || target == id {
			return
		}
		t := privateInstallTarget{InstallID: target, Source: source}
		var private bool
		if s.store.dbQueryRow(`SELECT a.name,i.installation_name,COALESCE(i.project_id,''),i.private FROM app_installs i JOIN apps a ON a.id=i.app_id WHERE i.id=?`, target).
			Scan(&t.App, &t.Name, &t.ProjectID, &private) != nil {
			if source == "binding" {
				return
			}
			t.App = "removed"
		}
		if private {
			return // a private target is governed by its own caller list
		}
		seen[target] = true
		out = append(out, t)
	}
	for _, target := range manual {
		add(target, "manual")
	}
	if meta, err := s.appMetadata(id); err == nil && meta.manifestErr == nil {
		roles := []string{}
		for _, dep := range meta.manifest.Requires.Apps {
			roles = append(roles, dep.Name)
		}
		for _, dep := range meta.manifest.Requires.Integrations {
			if dep.Kind == "app" {
				roles = append(roles, dep.Role)
			}
		}
		for _, role := range roles {
			ids, _ := appBindingIDs(meta.bindings[role])
			for _, target := range ids {
				add(target, "binding")
			}
		}
	}
	return out
}
